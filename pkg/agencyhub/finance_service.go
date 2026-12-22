package agencyhub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var errBalanceOverflow = errors.New("agency financial balance overflow")

const commissionTaxBasisPoints int64 = 672

func commissionTaxAndWithdrawable(balance model.AgencyCommissionBalance) (int64, int64) {
	netEarned := new(big.Int).Sub(big.NewInt(balance.EarnedMicros), big.NewInt(balance.ReversedMicros))
	if netEarned.Sign() <= 0 {
		return 0, 0
	}
	// Ceil(net earned * 6.72%) using big.Int to avoid both floating point
	// drift and overflow for valid int64 ledger balances.
	taxNumerator := new(big.Int).Mul(netEarned, big.NewInt(commissionTaxBasisPoints))
	taxNumerator.Add(taxNumerator, big.NewInt(9999))
	taxBig := taxNumerator.Quo(taxNumerator, big.NewInt(10000))
	tax := taxBig.Int64()
	withdrawableBig := new(big.Int).Sub(netEarned, taxBig)
	withdrawableBig.Sub(withdrawableBig, big.NewInt(balance.PaidMicros))
	withdrawableBig.Sub(withdrawableBig, big.NewInt(balance.LockedMicros))
	if withdrawableBig.Sign() <= 0 {
		return tax, 0
	}
	return tax, withdrawableBig.Int64()
}

func checkedAdd(left, right int64) (int64, error) {
	if right > 0 && left > math.MaxInt64-right {
		return 0, errBalanceOverflow
	}
	if right < 0 && left < math.MinInt64-right {
		return 0, errBalanceOverflow
	}
	return left + right, nil
}

// RecordPaidFunding records a verified payment source and its exact credited
// quota. It is intended to be called from the gateway's payment transaction;
// it never infers paid quota from a provider's display amount.
func (a *App) RecordPaidFunding(tx *gorm.DB, userID int64, sourceKind, sourceID, completionSource string, paidQuota, bonusQuota int64, agencyID, bindingID *int64) error {
	if tx == nil || userID <= 0 || paidQuota < 0 || bonusQuota < 0 || strings.TrimSpace(sourceID) == "" {
		return errors.New("invalid funding source")
	}
	now := time.Now().UnixMilli()
	db := tx
	var account model.AgencyFundingAccount
	if err := model.AgencyLockForUpdate(db).Where("user_id = ?", userID).First(&account).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		account = model.AgencyFundingAccount{UserID: userID, Version: 1}
		if err := db.Create(&account).Error; err != nil {
			return err
		}
	}
	paid, err := checkedAdd(account.PaidAvailable, paidQuota)
	if err != nil {
		return err
	}
	nonpaid, err := checkedAdd(account.NonpaidAvailable, bonusQuota)
	if err != nil {
		return err
	}
	seq := account.MoneySeq + 1
	if seq <= account.MoneySeq {
		return errBalanceOverflow
	}
	lot := &model.AgencyFundingLot{UserID: userID, SourceKind: sourceKind, SourceID: sourceID, CompletionSource: completionSource, PaidInitial: paidQuota, BonusInitial: bonusQuota, PaidAvailable: paidQuota, BonusAvailable: bonusQuota, MoneySeq: seq, Version: 1, CreatedAt: now / 1000}
	if err := db.Create(lot).Error; err != nil {
		return err
	}
	if err := db.Model(&account).Updates(map[string]any{"paid_available": paid, "nonpaid_available": nonpaid, "money_seq": seq, "version": account.Version + 1, "updated_at": now / 1000}).Error; err != nil {
		return err
	}
	ledger := &model.AgencyFundingLedger{OperationID: sourceID, EntryNo: 0, UserID: userID, MoneySeq: seq, SourceKind: sourceKind, LotID: &lot.ID, PaidDelta: paidQuota, NonpaidDelta: bonusQuota, PaidAfter: paid, NonpaidAfter: nonpaid, DebtAfter: account.DebtQuota, AgencyID: agencyID, BindingID: bindingID, CreatedAtMS: now}
	return db.Create(ledger).Error
}

// ReservePaid moves paid quota from available to a durable charge allocation.
// The gateway can later consume/release this allocation during finalization.
func (a *App) ReservePaid(tx *gorm.DB, userID int64, chargeID string, amount int64) ([]model.AgencyFundingAllocation, error) {
	if tx == nil || userID <= 0 || strings.TrimSpace(chargeID) == "" || amount < 0 {
		return nil, errors.New("invalid funding reservation")
	}
	var account model.AgencyFundingAccount
	if err := model.AgencyLockForUpdate(tx).Where("user_id = ?", userID).First(&account).Error; err != nil {
		return nil, err
	}
	if account.ReconcileBlocked {
		return nil, errors.New("funding account is blocked for reconciliation")
	}
	if account.PaidAvailable < amount {
		return nil, errors.New("insufficient paid quota")
	}
	remaining := amount
	var lots []model.AgencyFundingLot
	if err := model.AgencyLockForUpdate(tx).Where("user_id = ? AND paid_available > 0", userID).Order("money_seq ASC, id ASC").Find(&lots).Error; err != nil {
		return nil, err
	}
	allocations := make([]model.AgencyFundingAllocation, 0)
	for _, lot := range lots {
		if remaining == 0 {
			break
		}
		take := lot.PaidAvailable
		if take > remaining {
			take = remaining
		}
		lot.PaidAvailable -= take
		lot.PaidReserved += take
		lot.Version++
		if err := tx.Model(&lot).Updates(map[string]any{"paid_available": lot.PaidAvailable, "paid_reserved": lot.PaidReserved, "version": lot.Version}).Error; err != nil {
			return nil, err
		}
		allocation := model.AgencyFundingAllocation{ChargeID: chargeID, SegmentNo: 0, ComponentID: "default", UserID: userID, LotID: lot.ID, Reserved: take, Version: 1}
		if err := tx.Create(&allocation).Error; err != nil {
			return nil, err
		}
		allocations = append(allocations, allocation)
		remaining -= take
	}
	if remaining != 0 {
		return nil, errors.New("funding lots are inconsistent")
	}
	seq := account.MoneySeq + 1
	if seq <= account.MoneySeq {
		return nil, errBalanceOverflow
	}
	if err := tx.Model(&account).Updates(map[string]any{"paid_available": account.PaidAvailable - amount, "money_seq": seq, "version": account.Version + 1, "updated_at": time.Now().Unix()}).Error; err != nil {
		return nil, err
	}
	if err := tx.Create(&model.AgencyFundingLedger{OperationID: fmt.Sprintf("funding-reserve:%d:%d", userID, seq),
		UserID: userID, MoneySeq: seq, SourceKind: "paid_reservation", PaidDelta: -amount,
		PaidAfter: account.PaidAvailable - amount, NonpaidAfter: account.NonpaidAvailable, DebtAfter: account.DebtQuota, CreatedAtMS: time.Now().UnixMilli()}).Error; err != nil {
		return nil, err
	}
	return allocations, nil
}

// ProcessBillingEvent is the sidecar consumer entry point. The gateway event
// contains final B/T/P/K/M snapshots, so this method never recomputes model
// prices and remains safe when the gateway is upgraded independently.
func (a *App) ProcessBillingEvent(event agencycontract.BillingEvent) error {
	if err := validateBillingEvent(event); err != nil {
		return err
	}
	if err := a.prepareConsumerPrefix(context.Background(), event); err != nil {
		return err
	}
	payload, err := common.Marshal(event)
	if err != nil {
		return err
	}
	payloadHash, err := agencycontract.CanonicalHash(event)
	if err != nil {
		return err
	}
	now := event.OccurredAtMS
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	return model.AgencyOpsTransaction(a.db, func(tx *gorm.DB) error {
		// Keep the direct recovery API consistent with the leased consumer:
		// usage/top-up facts may continue while commission settlement is paused,
		// but the commission job must remain deferred until its switch is enabled.
		return a.processBillingEventTx(tx, event, string(payload), payloadHash, now, a.commissionProcessingEnabled())
	})
}

// Both direct recovery and leased delivery must enforce the same contract.
func validateBillingEvent(event agencycontract.BillingEvent) error {
	if event.EventID == "" || event.UserID <= 0 {
		return errors.New("invalid billing event")
	}
	if err := agencycontract.ValidateBillingComponents(event); err != nil {
		return err
	}
	isCorrection := event.EventType == agencycontract.BillingEventCorrected
	if isCorrection && (strings.TrimSpace(event.OriginalEventID) == "" || event.OriginalEventID == event.EventID) {
		return errors.New("billing correction requires its original event")
	}
	if event.MoneySeq < 0 || event.StandardQuota < 0 || event.ChargedTotalQuota < 0 ||
		event.InputTokens < 0 || event.OutputTokens < 0 || event.CacheReadTokens < 0 || event.CacheWriteTokens < 0 ||
		event.CommissionableQuota < 0 || event.NoncommissionableQuota < 0 ||
		event.CommissionableQuota > event.ChargedTotalQuota ||
		event.NoncommissionableQuota > event.ChargedTotalQuota ||
		event.SettlementCostQuota < 0 || event.TheoreticalCommissionQuota < 0 ||
		event.PaidAllocatedQuota < 0 || event.NonpaidAllocatedQuota < 0 || event.DebtAllocatedQuota < 0 || event.CommissionQuota < 0 ||
		event.CommissionAmountMicros < 0 || event.ReversedCommissionAmountMicros < 0 {
		return errors.New("invalid billing event amounts")
	}
	if event.SchemaVersion == agencycontract.ComponentSchemaVersion &&
		(strings.TrimSpace(event.FinancialChargeID) == "" || strings.TrimSpace(event.OperationID) == "" ||
			event.JournalRevision <= 0 || event.MoneySeq <= 0 || event.EventCount != 1 || event.EventIndex != 0 ||
			(event.EventType != "agency.billing_finalized" && event.EventType != "agency.billing_reversed" && !isCorrection)) {
		return errors.New("invalid component billing event identity")
	}
	return nil
}

func (a *App) processBillingEventWithLease(ctx context.Context, event agencycontract.BillingEvent, delivery model.AgencyEventDelivery) error {
	if err := validateBillingEvent(event); err != nil {
		return err
	}
	payload, err := common.Marshal(event)
	if err != nil {
		return err
	}
	payloadHash, err := agencycontract.CanonicalHash(event)
	if err != nil {
		return err
	}
	return a.processBillingPayloadWithLease(ctx, event, string(payload), payloadHash, delivery)
}

// processBillingPayloadWithLease preserves the immutable bytes stored by the
// producer. Re-marshalling an old event with a newer BillingEvent struct can
// add newly introduced zero-value fields and must not make a valid historical
// event look tampered.
func (a *App) processBillingPayloadWithLease(ctx context.Context, event agencycontract.BillingEvent, payload, payloadHash string, delivery model.AgencyEventDelivery) error {
	if err := a.prepareConsumerPrefix(ctx, event); err != nil {
		return err
	}
	now := event.OccurredAtMS
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	return model.AgencyOpsTransaction(a.db.WithContext(ctx), func(tx *gorm.DB) error {
		var current model.AgencyEventDelivery
		if err := model.AgencyLockForUpdate(tx).Where(
			"id = ? AND status = ? AND lease_owner = ? AND lease_token = ? AND lease_until >= ?",
			delivery.ID, delivery.Status, delivery.LeaseOwner, delivery.LeaseToken, time.Now().Unix(),
		).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errors.New("agency event delivery lease lost")
			}
			return err
		}
		if err := a.processBillingEventTx(tx, event, payload, payloadHash, now, a.commissionProcessingEnabled()); err != nil {
			return err
		}
		return a.markDeliveryTx(tx, current, "done", nil)
	})
}

// commissionProcessingEnabled keeps Config literals created by older callers
// working as they did before fact projection was split from commission
// projection. Production configuration always sets FactProjectionEnabled via
// LoadConfig, so a false value here is only the legacy zero-value shape.
func (a *App) commissionProcessingEnabled() bool {
	if a == nil {
		return false
	}
	return a.config.CommissionEnabled || !a.config.FactProjectionEnabled
}

func (a *App) processBillingEventTx(tx *gorm.DB, event agencycontract.BillingEvent, payload string, payloadHash string, now int64, commissionEnabled bool) error {
	if event.OccurredAtMS == 0 {
		event.OccurredAtMS = now
	}
	var exists model.AgencySourceEvent
	var source *model.AgencySourceEvent
	if err := tx.Where("event_id = ?", event.EventID).First(&exists).Error; err == nil {
		if exists.PayloadHash != payloadHash {
			return errors.New("billing event payload hash conflict")
		}
		if exists.ProcessingStatus == "done" || exists.ProcessingStatus == "skipped" {
			return nil
		}
		if exists.ProcessingStatus == "facts_done" && os.Getenv("OPS_GATEWAY_ID") == "gateway-production" {
			// A replay is not permission to re-project usage, reset the job's
			// lease or bypass a paused commission worker.
			var job model.AgencyCommissionJob
			if err := tx.Where("event_id = ?", event.EventID).Take(&job).Error; err != nil {
				return err
			}
			return verifyDeferredCommission(job, exists, event, payloadHash)
		}
		source = &exists
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	} else {
		// Reversal events intentionally point back to the original
		// operation and may carry the same journal revision. They are
		// separate immutable source events keyed by event_id, so they
		// must not be collapsed into the original operation event.
		if event.EventType != "agency.billing_reversed" && strings.TrimSpace(event.OperationID) != "" {
			var duplicateSource model.AgencySourceEvent
			duplicateErr := tx.Where("source_operation_id = ? AND journal_revision = ? AND event_id <> ?", event.OperationID, event.JournalRevision, event.EventID).First(&duplicateSource).Error
			if duplicateErr == nil {
				if duplicateSource.PayloadHash != payloadHash {
					return errors.New("billing event payload hash conflict")
				}
				if duplicateSource.ProcessingStatus == "done" || duplicateSource.ProcessingStatus == "skipped" {
					return nil
				}
				source = &duplicateSource
			} else if !errors.Is(duplicateErr, gorm.ErrRecordNotFound) {
				return duplicateErr
			}
		}
		if source == nil {
			source = &model.AgencySourceEvent{EventID: event.EventID, SourceOperationID: event.OperationID, JournalRevision: event.JournalRevision, SchemaVersion: event.SchemaVersion, PayloadHash: payloadHash, UserID: event.UserID, MoneySeq: event.MoneySeq, ProcessingStatus: "processing", Payload: payload, CreatedAtMS: now}
			if err := tx.Create(source).Error; err != nil {
				return err
			}
		}
	}
	isReversal := event.EventType == "agency.billing_reversed"
	isCorrection := event.EventType == agencycontract.BillingEventCorrected
	isFundingReversal := event.EventType == "agency.funding_reversed"
	// Reservations and funding credits are money-sequence evidence, not model
	// calls. Their eventual finalization supplies the single usage record.
	isFundingOnly := isFundingReversal || isReservationCancellation(event) || event.EventType == "agency.billing_reserved" ||
		event.EventType == "agency.topup_completed" || event.EventType == "agency.funding_adjusted"
	// New component events require authoritative evidence even when no part
	// earns commission. This binds fee/free usage and refund source deltas too.
	if event.SchemaVersion == agencycontract.ComponentSchemaVersion ||
		(event.JournalRevision > 0 && strings.TrimSpace(event.FinancialChargeID) != "" &&
			(event.EventType == "agency.billing_finalized" || isReversal || isCorrection || event.CommissionEligible)) {
		if err := verifyAuthoritativeBillingEvent(tx, event, payloadHash); err != nil {
			return err
		}
	}
	// Gateway writers lock their journal before inserting the outbox (whose
	// trigger locks the prefix). Keep the same order to avoid blocking a
	// live settlement behind a consumer that is waiting for that journal.
	if err := requireConsumerPrefix(tx, event); err != nil {
		return err
	}
	if isCorrection && len(event.Components) > 1 {
		return errors.New("multi component billing corrections are not supported")
	}
	assigned, err := model.DomesticCommissionAssigned(tx, event)
	if err != nil {
		return err
	}
	commissionEnabled = commissionEnabled && !assigned
	amount := int64(0)
	if !isFundingOnly {
		baseline := correctionUsageBaseline{}
		if isCorrection {
			var err error
			if baseline, err = a.billingCorrectionBaselineTx(tx, event); err != nil {
				return err
			}
		}
		if len(event.Components) == 0 {
			var err error
			amount, err = a.projectBillingComponentMode(tx, event, "default", now, true, commissionEnabled)
			if err != nil {
				return err
			}
		} else {
			for index, component := range event.Components {
				componentEvent := agencycontract.ComponentEvent(event, component)
				if index > 0 {
					componentEvent.InputTokens = 0
					componentEvent.OutputTokens = 0
					componentEvent.CacheReadTokens = 0
					componentEvent.CacheWriteTokens = 0
				}
				componentAmount, err := a.projectBillingComponentMode(tx, componentEvent, component.ComponentID, now, true, commissionEnabled)
				if err != nil {
					return err
				}
				amount, err = checkedAdd(amount, componentAmount)
				if err != nil {
					return err
				}
			}
		}
		// Component rows share a single request. Count and sum the immutable
		// envelope once instead of multiplying calls by the component count.
		// A correction restates one existing call, so it must move or adjust the
		// previous daily bucket instead of counting the request twice.
		switch {
		case isCorrection:
			if err := a.recordCorrectionDailyStat(tx, event, baseline, amount); err != nil {
				return err
			}
		case !isReversal || amount != 0:
			if err := a.recordDailyStat(tx, event, amount, isReversal); err != nil {
				return err
			}
		}
	}
	commissionAmountPending := event.CommissionAmountMicros > 0 || event.ReversedCommissionAmountMicros > 0 ||
		(isCorrection && event.CommissionEligible)
	if !commissionEnabled && !assigned && event.AgencyID != nil && event.CommissionEligible && commissionAmountPending && !isFundingOnly {
		if err := a.ensureCommissionJobTx(tx, event, payload, payloadHash, now); err != nil {
			return err
		}
		source.ProcessingStatus = "facts_done"
		return tx.Model(source).Updates(map[string]any{"processing_status": source.ProcessingStatus, "skip_reason": "commission_deferred"}).Error
	}
	if amount == 0 && event.SchemaVersion != agencycontract.ComponentSchemaVersion {
		source.ProcessingStatus = "skipped"
		source.SkipReason = event.CommissionSkipReason
		if source.SkipReason == "" {
			switch {
			case event.AgencyID == nil:
				source.SkipReason = "no_agency_binding"
			case isFundingReversal:
				source.SkipReason = "funding_reversal_noncommissionable"
			case !event.CommissionEligible:
				source.SkipReason = "commission_ineligible"
			default:
				source.SkipReason = "zero_commission"
			}
		}
		return tx.Model(source).Updates(map[string]any{"processing_status": source.ProcessingStatus, "skip_reason": source.SkipReason}).Error
	}
	source.ProcessingStatus = "done"
	return tx.Model(source).Update("processing_status", "done").Error
}

func (a *App) ensureCommissionJobTx(tx *gorm.DB, event agencycontract.BillingEvent, payload, payloadHash string, now int64) error {
	var job model.AgencyCommissionJob
	err := tx.Where("event_id = ?", event.EventID).First(&job).Error
	if err == nil {
		if job.PayloadHash != payloadHash {
			return errors.New("commission job payload hash conflict")
		}
		if job.Status == "done" || job.Status == "skipped" {
			return nil
		}
		return tx.Model(&job).Updates(map[string]any{"status": "deferred", "last_error": ""}).Error
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return tx.Create(&model.AgencyCommissionJob{
		EventID: event.EventID, Payload: payload, PayloadHash: payloadHash,
		UserID: event.UserID, MoneySeq: event.MoneySeq, EventIndex: event.EventIndex,
		Status: "deferred", NextRetryAt: time.Now().Unix(), CreatedAtMS: now,
	}).Error
}

func (a *App) processCommissionJobTx(tx *gorm.DB, job *model.AgencyCommissionJob, event agencycontract.BillingEvent, payloadHash string, now int64) error {
	if job == nil {
		return errors.New("commission job is required")
	}
	if job.PayloadHash != payloadHash || job.EventID != event.EventID {
		return errors.New("commission job payload hash conflict")
	}
	if event.SchemaVersion == agencycontract.ComponentSchemaVersion || event.JournalRevision > 0 || strings.TrimSpace(event.FinancialChargeID) != "" {
		if err := verifyAuthoritativeBillingEvent(tx, event, payloadHash); err != nil {
			return err
		}
	}
	assigned, err := model.DomesticCommissionAssigned(tx, event)
	if err != nil {
		return err
	}
	amount := int64(0)
	if assigned {
		return errors.New("assigned domestic commission cannot have a Gateway commission job")
	} else if event.SchemaVersion == agencycontract.ComponentSchemaVersion && len(event.Components) > 0 {
		for _, component := range event.Components {
			part, err := a.projectBillingComponentMode(tx, agencycontract.ComponentEvent(event, component), component.ComponentID, now, false, true)
			if err != nil {
				return err
			}
			amount, err = checkedAdd(amount, part)
			if err != nil {
				return err
			}
		}
	} else if !isFundingOnlyEvent(event) {
		var err error
		amount, err = a.projectBillingComponentMode(tx, event, "default", now, false, true)
		if err != nil {
			return err
		}
	}
	if event.EventType == "agency.billing_reversed" && amount != 0 {
		if err := a.recordDailyStat(tx, event, amount, true); err != nil {
			return err
		}
	}
	if event.EventType == "agency.billing_finalized" && amount > 0 && useTierDailyStats(event) {
		if err := a.recordTierDailyStats(tx, event, false, false); err != nil {
			return err
		}
	} else if event.EventType == "agency.billing_finalized" && amount > 0 && event.AgencyID != nil && os.Getenv("OPS_GATEWAY_ID") == "gateway-production" {
		// The facts pass counted the call and usage, but had no commission.
		key, err := agencycontract.ModelKey(event.OriginModelName)
		if err != nil {
			key = "unknown"
		}
		bucket := "nonpaid"
		if event.PaidAllocatedQuota > 0 {
			bucket = "wallet"
		}
		if err := a.applyDailyStatDelta(tx, *event.AgencyID, agencyStatDate(event.OccurredAtMS), key, event.CurrencyCode, bucket, 0, 0, 0, amount); err != nil {
			return err
		}
	}
	var source model.AgencySourceEvent
	if err := model.AgencyLockForUpdate(tx).Where("event_id = ?", event.EventID).First(&source).Error; err != nil {
		return err
	}
	if err := tx.Model(&source).Updates(map[string]any{"processing_status": "done", "skip_reason": ""}).Error; err != nil {
		return err
	}
	completed := time.Now().UnixMilli()
	return tx.Model(job).Updates(map[string]any{"status": "done", "completed_at_ms": completed, "last_error": "", "lease_until": 0}).Error
}

func isFundingOnlyEvent(event agencycontract.BillingEvent) bool {
	return event.EventType == "agency.funding_reversed" || isReservationCancellation(event) ||
		event.EventType == "agency.billing_reserved" || event.EventType == "agency.topup_completed" ||
		event.EventType == "agency.funding_adjusted"
}

// The immutable operation, not the journal's latest mutable totals, proves an
// event. A refund may already have advanced the journal before delivery of the
// original finalize event; its committed result must still match exactly.
func verifyAuthoritativeBillingEvent(tx *gorm.DB, event agencycontract.BillingEvent, payloadHash string) error {
	var journal model.AgencyBillingJournal
	if err := model.AgencyLockForUpdate(tx).Where("charge_id = ? AND segment_no = ?", event.FinancialChargeID, event.SegmentNo).First(&journal).Error; err != nil {
		return fmt.Errorf("authoritative billing journal unavailable: %w", err)
	}
	if journal.UserID != event.UserID || journal.Revision < event.JournalRevision {
		return errors.New("authoritative billing journal identity mismatch")
	}
	if event.EventType == "agency.billing_finalized" || event.EventType == "agency.billing_reversed" ||
		event.EventType == agencycontract.BillingEventCorrected {
		cancelledReservation := journal.Status == "cancelled" && isReservationCancellation(event)
		if journal.Status != "finalized" && journal.Status != "settled" && journal.Status != "partially_reversed" && journal.Status != "reversed" && !cancelledReservation {
			return errors.New("authoritative billing journal is not finalized")
		}
	}
	var operation model.AgencyBillingOperation
	if err := tx.Where("charge_id = ? AND segment_no = ? AND revision = ?", event.FinancialChargeID, event.SegmentNo, event.JournalRevision).First(&operation).Error; err != nil {
		return fmt.Errorf("authoritative billing operation unavailable: %w", err)
	}
	operationID := operation.OperationID
	// Historical v1 refund operations did not duplicate operation_id or
	// money_seq into columns. Their complete committed payload below remains
	// authoritative; newly written v2 operations require both columns too.
	if (operationID != "" && operationID != event.OperationID) ||
		(operation.MoneySeq != 0 && operation.MoneySeq != event.MoneySeq) || operation.EventCount != event.EventCount ||
		(event.SchemaVersion == agencycontract.ComponentSchemaVersion && (operationID != event.OperationID || operation.MoneySeq != event.MoneySeq)) {
		return errors.New("authoritative billing operation identity mismatch")
	}
	var committed agencycontract.BillingEvent
	if err := common.Unmarshal([]byte(operation.CommittedResult), &committed); err != nil {
		return errors.New("authoritative billing operation has invalid committed result")
	}
	committedHash := billingPayloadHash(operation.CommittedResult)
	if committedHash != payloadHash {
		return errors.New("authoritative billing operation payload hash conflict")
	}
	return nil
}

func billingPayloadHash(payload string) string {
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

// A cancelled reservation is a final financial receipt that releases frozen
// funds. It neither billed a model nor earned commission. Still verify its
// immutable operation before completing the user's money-sequence chain.
func isReservationCancellation(event agencycontract.BillingEvent) bool {
	return event.EventType == "agency.billing_finalized" && event.BusinessStatus == "cancelled" &&
		event.BillingStatus == "cancelled" && !event.CommissionEligible &&
		event.ChargedTotalQuota == 0 && event.CommissionableQuota == 0 && event.NoncommissionableQuota == 0 &&
		event.SettlementCostQuota == 0 && event.TheoreticalCommissionQuota == 0 && event.PaidAllocatedQuota == 0 &&
		event.CommissionQuota == 0 && event.CommissionAmountMicros == 0 && event.ReversedCommissionAmountMicros == 0
}

func (a *App) projectBillingComponent(tx *gorm.DB, event agencycontract.BillingEvent, componentID string, now int64) (int64, error) {
	return a.projectBillingComponentMode(tx, event, componentID, now, true, true)
}

func (a *App) projectBillingComponentMode(tx *gorm.DB, event agencycontract.BillingEvent, componentID string, now int64, recordUsage bool, commissionEnabled bool) (int64, error) {
	isReversal := event.EventType == "agency.billing_reversed"
	isCorrection := event.EventType == agencycontract.BillingEventCorrected
	if recordUsage && !isReversal {
		if isCorrection {
			if err := a.correctUsageFact(tx, event, componentID); err != nil {
				return 0, err
			}
		} else if err := a.recordUsageFact(tx, event, componentID); err != nil {
			return 0, err
		}
	}
	if len(event.CommissionSplits) > 0 {
		if !commissionEnabled {
			return 0, nil
		}
		if isCorrection {
			return 0, errors.New("tiered commission corrections are not supported")
		}
		return a.projectCommissionSplits(tx, event, componentID, now)
	}
	if isCorrection {
		if !commissionEnabled {
			return 0, nil
		}
		return a.projectCommissionCorrection(tx, event, componentID, now)
	}
	zeroCommission := (!isReversal && event.CommissionAmountMicros == 0) || (isReversal && event.ReversedCommissionAmountMicros == 0)
	// Quota and currency micros have independent cumulative rounding. A
	// sub-micro refund can reverse nonzero K and still needs a ledger row.
	if event.SchemaVersion == agencycontract.ComponentSchemaVersion && event.CommissionQuota > 0 {
		zeroCommission = false
	}
	if !commissionEnabled {
		return 0, nil
	}
	if event.AgencyID == nil || !event.CommissionEligible || zeroCommission {
		return 0, nil
	}
	amount := event.CommissionAmountMicros
	entryType := "earned"
	originalID := (*int64)(nil)
	if isReversal {
		entryType = "reversal"
		amount = -event.ReversedCommissionAmountMicros
		var original model.AgencyCommissionLedger
		if event.OriginalEventID == "" {
			return 0, errors.New("reversal event is missing original_event_id")
		}
		if err := model.AgencyLockForUpdate(tx).Where("event_id = ? AND component_key = ? AND entry_type = ?", event.OriginalEventID, model.AgencyComponentKey(componentID), "earned").First(&original).Error; err != nil {
			return 0, err
		}
		if original.ComponentID != componentID || original.UserID != event.UserID || original.AgencyID != *event.AgencyID || original.BindingID != valueOrZero(event.BindingID) ||
			original.CurrencyCode != event.CurrencyCode || original.QuotaPerUnit != event.QuotaPerUnit || original.ExchangeRate != event.ExchangeRate {
			return 0, errors.New("commission reversal does not match original owner and currency snapshot")
		}
		originalID = &original.ID
		var reversed int64
		if err := tx.Model(&model.AgencyCommissionLedger{}).Where("original_entry_id = ? AND entry_type = ?", original.ID, "reversal").Select("COALESCE(SUM(-amount_micros),0)").Scan(&reversed).Error; err != nil {
			return 0, err
		}
		if original.AmountMicros < event.ReversedCommissionAmountMicros || reversed < 0 || reversed > original.AmountMicros-event.ReversedCommissionAmountMicros {
			return 0, errors.New("commission reversal exceeds original entry")
		}
		if event.SchemaVersion == agencycontract.ComponentSchemaVersion {
			var source model.AgencySourceEvent
			if err := tx.Where("event_id = ? AND schema_version = ? AND processing_status = ?", event.OriginalEventID, agencycontract.ComponentSchemaVersion, "done").First(&source).Error; err != nil {
				return 0, fmt.Errorf("original component billing receipt unavailable: %w", err)
			}
			var reversedQuota int64
			if err := tx.Model(&model.AgencyCommissionLedger{}).Where("original_entry_id = ? AND entry_type = ?", original.ID, "reversal").Select("COALESCE(SUM(commission_quota),0)").Scan(&reversedQuota).Error; err != nil {
				return 0, err
			}
			if original.CommissionQuota < event.CommissionQuota || reversedQuota < 0 || reversedQuota > original.CommissionQuota-event.CommissionQuota {
				return 0, errors.New("commission quota reversal exceeds original entry")
			}
		}
	}
	entry := &model.AgencyCommissionLedger{EventID: event.EventID, ComponentID: componentID, EntryType: entryType, OriginalEntryID: originalID, AgencyID: *event.AgencyID, BindingID: valueOrZero(event.BindingID), UserID: event.UserID, OriginModelName: event.OriginModelName, StandardQuota: event.StandardQuota, SettlementCostQuota: event.SettlementCostQuota, TheoreticalCommissionQuota: event.TheoreticalCommissionQuota, PaidAllocatedQuota: event.PaidAllocatedQuota, CommissionQuota: event.CommissionQuota, AmountMicros: amount, CurrencyCode: event.CurrencyCode, QuotaPerUnit: event.QuotaPerUnit, ExchangeRate: event.ExchangeRate, OccurredAtMS: now}
	if err := tx.Create(entry).Error; err != nil {
		return 0, err
	}
	var balance model.AgencyCommissionBalance
	if err := model.AgencyLockForUpdate(tx).Where("agency_id = ? AND currency_code = ?", *event.AgencyID, event.CurrencyCode).First(&balance).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, err
		}
		balance = model.AgencyCommissionBalance{AgencyID: *event.AgencyID, CurrencyCode: event.CurrencyCode, Version: 1}
		if err := tx.Create(&balance).Error; err != nil {
			return 0, err
		}
	}
	available, err := checkedAdd(balance.AvailableMicros, amount)
	// A reversal may legitimately drive available below zero when the
	// original commission has already been withdrawn. A later positive earning
	// must be able to replenish that negative balance, so the invariant is
	// enforced by earned/reversed totals and withdrawal locks rather than by
	// rejecting a negative available projection here.
	if err != nil {
		return 0, err
	}
	earned := balance.EarnedMicros
	reversed := balance.ReversedMicros
	if amount > 0 {
		earned, err = checkedAdd(earned, amount)
	} else {
		reversed, err = checkedAdd(reversed, -amount)
	}
	if err != nil {
		return 0, err
	}
	if err = tx.Model(&balance).Updates(map[string]any{"available_micros": available, "earned_micros": earned, "reversed_micros": reversed, "version": balance.Version + 1, "updated_at_ms": now}).Error; err != nil {
		return 0, err
	}
	if isReversal {
		if err := holdUnpaidWithdrawals(tx, *event.AgencyID, event.CurrencyCode, event.EventID, now); err != nil {
			return 0, err
		}
	}
	return amount, nil
}

// projectCommissionSplits writes one immutable ledger entry and balance
// update per agency in a tiered chain. Legacy events never enter this path,
// so their single-agency projection remains unchanged.
func (a *App) projectCommissionSplits(tx *gorm.DB, event agencycontract.BillingEvent, componentID string, now int64) (int64, error) {
	if err := agencycontract.ValidateCommissionSplits(event); err != nil {
		return 0, err
	}
	if event.EventType == "agency.billing_reversed" && event.OriginalEventID == "" {
		return 0, errors.New("tiered commission reversal is missing original event")
	}
	total := int64(0)
	for _, split := range event.CommissionSplits {
		amount := split.CommissionAmountMicros
		entryType := "earned"
		var originalID *int64
		if event.EventType == "agency.billing_reversed" {
			entryType = "reversal"
			amount = -split.ReversedCommissionAmountMicros
			if amount == 0 && (event.SchemaVersion != agencycontract.ComponentSchemaVersion || split.CommissionQuota == 0) {
				continue
			}
			// The prior key was shared across the chain. It may exist for a
			// legacy event with just one nonzero tier. Match exactly one
			// earned row for this beneficiary; never reverse a sibling.
			keys := []string{model.AgencyTierComponentKey(componentID, split.AgencyID), model.AgencyComponentKey(componentID)}
			var originals []model.AgencyCommissionLedger
			if err := model.AgencyLockForUpdate(tx).Where("event_id=? AND component_key IN ? AND agency_id=? AND entry_type=?", event.OriginalEventID, keys, split.AgencyID, "earned").Limit(2).Find(&originals).Error; err != nil {
				return 0, err
			}
			if len(originals) != 1 || originals[0].ComponentID != componentID || originals[0].HierarchyDepth != split.Depth || originals[0].UserID != event.UserID || originals[0].CurrencyCode != event.CurrencyCode {
				return 0, errors.New("tiered commission original entry mismatch")
			}
			original := originals[0]
			if original.BindingID != valueOrZero(event.BindingID) || original.QuotaPerUnit != event.QuotaPerUnit || original.ExchangeRate != event.ExchangeRate {
				return 0, errors.New("tiered commission original binding or exchange rate mismatch")
			}
			if split.ReversedCommissionAmountMicros < 0 || split.ReversedCommissionAmountMicros > original.AmountMicros {
				return 0, errors.New("tiered commission reversal exceeds original entry")
			}
			var reversed struct{ Micros, Quota int64 }
			if err := tx.Model(&model.AgencyCommissionLedger{}).
				Where("original_entry_id = ? AND entry_type = ?", original.ID, "reversal").
				Select("COALESCE(SUM(-amount_micros),0) AS micros, COALESCE(SUM(commission_quota),0) AS quota").Scan(&reversed).Error; err != nil {
				return 0, err
			}
			if split.ReversedCommissionAmountMicros < 0 || reversed.Micros < 0 || reversed.Micros > original.AmountMicros-split.ReversedCommissionAmountMicros ||
				(event.SchemaVersion == agencycontract.ComponentSchemaVersion && (split.CommissionQuota < 0 || reversed.Quota < 0 || reversed.Quota > original.CommissionQuota-split.CommissionQuota)) {
				return 0, errors.New("tiered commission cumulative reversal exceeds original entry")
			}
			originalID = &original.ID
		}
		if amount == 0 && split.CommissionQuota == 0 {
			continue
		}
		entry := &model.AgencyCommissionLedger{EventID: event.EventID, ComponentID: componentID, EntryType: entryType, OriginalEntryID: originalID, AgencyID: split.AgencyID, ParentAgencyID: split.ParentAgencyID, HierarchyDepth: split.Depth, BindingID: valueOrZero(event.BindingID), UserID: event.UserID, OriginModelName: event.OriginModelName, StandardQuota: event.StandardQuota, SettlementCostQuota: 0, TheoreticalCommissionQuota: split.TheoreticalQuota, PaidAllocatedQuota: split.PaidAllocatedQuota, CommissionQuota: split.CommissionQuota, AmountMicros: amount, CurrencyCode: event.CurrencyCode, QuotaPerUnit: event.QuotaPerUnit, ExchangeRate: event.ExchangeRate, OccurredAtMS: now}
		if err := tx.Create(entry).Error; err != nil {
			return 0, err
		}
		var balance model.AgencyCommissionBalance
		if err := model.AgencyLockForUpdate(tx).Where("agency_id = ? AND currency_code = ?", split.AgencyID, event.CurrencyCode).First(&balance).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return 0, err
			}
			balance = model.AgencyCommissionBalance{AgencyID: split.AgencyID, CurrencyCode: event.CurrencyCode, Version: 1}
			if err := tx.Create(&balance).Error; err != nil {
				return 0, err
			}
		}
		available, err := checkedAdd(balance.AvailableMicros, amount)
		if err != nil {
			return 0, err
		}
		earned, reversed := balance.EarnedMicros, balance.ReversedMicros
		if amount > 0 {
			earned, err = checkedAdd(earned, amount)
		} else {
			reversed, err = checkedAdd(reversed, -amount)
		}
		if err != nil {
			return 0, err
		}
		if err := tx.Model(&balance).Updates(map[string]any{"available_micros": available, "earned_micros": earned, "reversed_micros": reversed, "version": balance.Version + 1, "updated_at_ms": now}).Error; err != nil {
			return 0, err
		}
		// As with single-tier reversals, hold only affected beneficiaries
		// and pass a negative delta to the daily projection.
		if amount < 0 {
			if err := holdUnpaidWithdrawals(tx, split.AgencyID, event.CurrencyCode, event.EventID, now); err != nil {
				return 0, err
			}
		}
		total, err = checkedAdd(total, amount)
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

func (a *App) recordUsageFact(tx *gorm.DB, event agencycontract.BillingEvent, componentID string) error {
	if event.AgencyID == nil {
		return nil
	}
	modelKey, err := agencycontract.ModelKey(event.OriginModelName)
	if err != nil {
		modelKey = "unknown"
	}
	skipReason := event.CommissionSkipReason
	if skipReason == "" && event.NoncommissionableQuota > 0 {
		skipReason = "noncommissionable_charge"
	}
	if event.CommissionEligible && event.CommissionAmountMicros <= 0 {
		skipReason = "zero_commission"
	}
	fact := model.AgencyUsageFact{
		EventID:           event.EventID,
		FinancialChargeID: event.FinancialChargeID,
		ComponentID:       componentID,
		UsageHash:         event.UsageHash,
		CumulativeUsage:   event.CumulativeUsage,
		UserID:            event.UserID,
		AgencyID:          event.AgencyID,
		BindingID:         event.BindingID,
		OriginModelName:   event.OriginModelName,
		ModelKey:          modelKey,
		Endpoint:          event.Endpoint,
		BusinessStatus:    event.BusinessStatus,
		InputTokens:       event.InputTokens,
		OutputTokens:      event.OutputTokens,
		CacheReadTokens:   event.CacheReadTokens,
		CacheWriteTokens:  event.CacheWriteTokens,
		StandardQuota:     event.StandardQuota,
		SalesBPS:          event.SalesBPS,
		ChargedQuota:      event.ChargedTotalQuota,
		PaidQuota:         event.PaidAllocatedQuota,
		NonpaidQuota:      event.NonpaidAllocatedQuota,
		DebtQuota:         event.DebtAllocatedQuota,
		CurrencyCode:      event.CurrencyCode,
		OccurredAtMS:      event.OccurredAtMS,
		SkipReason:        skipReason,
	}
	if fact.BusinessStatus == "" {
		fact.BusinessStatus = event.BillingStatus
	}
	if err := tx.Create(&fact).Error; err != nil {
		return err
	}
	return nil
}

// correctionUsageSkipReason keeps the fact's explanation identical to the one
// the original projection would have written for the corrected amounts.
func correctionUsageSkipReason(event agencycontract.BillingEvent) string {
	skipReason := event.CommissionSkipReason
	if skipReason == "" && event.NoncommissionableQuota > 0 {
		skipReason = "noncommissionable_charge"
	}
	if event.CommissionEligible && event.CommissionAmountMicros <= 0 {
		skipReason = "zero_commission"
	}
	return skipReason
}

// correctUsageFact rewrites the usage row of the original charge in place so
// the agency record follows the amount the customer wallet actually paid. The
// original event id keeps the row identity, so the customer keeps one
// corrected call instead of gaining a duplicate entry.
func (a *App) correctUsageFact(tx *gorm.DB, event agencycontract.BillingEvent, componentID string) error {
	if event.AgencyID == nil || strings.TrimSpace(event.OriginalEventID) == "" {
		return errors.New("billing correction is missing its original event")
	}
	var fact model.AgencyUsageFact
	err := model.AgencyLockForUpdate(tx).
		Where("event_id = ? AND component_key = ?", event.OriginalEventID, model.AgencyComponentKey(componentID)).
		First(&fact).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// The original projection never reached this hub, so the corrected call
		// has to be recorded rather than rewritten.
		return a.recordUsageFact(tx, event, componentID)
	}
	if err != nil {
		return err
	}
	if fact.UserID != event.UserID || valueOrZero(fact.AgencyID) != *event.AgencyID {
		return errors.New("billing correction does not match the projected usage owner")
	}
	businessStatus := event.BusinessStatus
	if businessStatus == "" {
		businessStatus = event.BillingStatus
	}
	if businessStatus == "" {
		businessStatus = fact.BusinessStatus
	}
	return tx.Model(&fact).Where("id = ?", fact.ID).Updates(map[string]any{
		"charged_quota": event.ChargedTotalQuota, "paid_quota": event.PaidAllocatedQuota,
		"nonpaid_quota": event.NonpaidAllocatedQuota, "debt_quota": event.DebtAllocatedQuota,
		"standard_quota": event.StandardQuota, "sales_bps": event.SalesBPS,
		"business_status": businessStatus, "skip_reason": correctionUsageSkipReason(event),
		// The correction carries the occurrence of the original call so both
		// sides list the same timestamp.
		"occurred_at_ms": event.OccurredAtMS,
	}).Error
}

// projectCommissionCorrection applies only the difference between the
// corrected commission and the amount already recorded for the original call.
// A negative difference reuses the reversal entry so every report keeps
// subtracting it, while a positive difference is a plain earning. Pending
// withdrawals stay untouched: this restates a historical amount instead of
// creating a refund an operator must approve.
func (a *App) projectCommissionCorrection(tx *gorm.DB, event agencycontract.BillingEvent, componentID string, now int64) (int64, error) {
	if event.AgencyID == nil || strings.TrimSpace(event.OriginalEventID) == "" {
		return 0, errors.New("billing correction is missing its original event")
	}
	var original model.AgencyCommissionLedger
	found := true
	err := model.AgencyLockForUpdate(tx).
		Where("event_id = ? AND component_key = ? AND entry_type = ?", event.OriginalEventID, model.AgencyComponentKey(componentID), "earned").
		First(&original).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		found = false
	} else if err != nil {
		return 0, err
	}
	var previous, previousQuota int64
	if found {
		if original.AgencyID != *event.AgencyID || original.UserID != event.UserID || original.CurrencyCode != event.CurrencyCode {
			return 0, errors.New("billing correction does not match the projected commission owner")
		}
		previous, previousQuota = original.AmountMicros, original.CommissionQuota
	}
	corrected, correctedQuota := int64(0), int64(0)
	if event.CommissionEligible {
		corrected, correctedQuota = event.CommissionAmountMicros, event.CommissionQuota
	}
	delta := corrected - previous
	if delta == 0 {
		return 0, nil
	}
	entryType := "earned"
	var originalID *int64
	if delta < 0 {
		if !found {
			return 0, errors.New("billing correction reversal requires the original commission entry")
		}
		entryType, originalID = "reversal", &original.ID
	}
	entry := &model.AgencyCommissionLedger{EventID: event.EventID, ComponentID: componentID, EntryType: entryType,
		OriginalEntryID: originalID, AgencyID: *event.AgencyID, BindingID: valueOrZero(event.BindingID), UserID: event.UserID,
		OriginModelName: event.OriginModelName, StandardQuota: event.StandardQuota,
		SettlementCostQuota: event.SettlementCostQuota, TheoreticalCommissionQuota: event.TheoreticalCommissionQuota,
		PaidAllocatedQuota: event.PaidAllocatedQuota, CommissionQuota: correctedQuota - previousQuota, AmountMicros: delta,
		CurrencyCode: event.CurrencyCode, QuotaPerUnit: event.QuotaPerUnit, ExchangeRate: event.ExchangeRate, OccurredAtMS: now}
	if err := tx.Create(entry).Error; err != nil {
		return 0, err
	}
	if err := applyCommissionBalanceDelta(tx, *event.AgencyID, event.CurrencyCode, delta, now); err != nil {
		return 0, err
	}
	return delta, nil
}

func applyCommissionBalanceDelta(tx *gorm.DB, agencyID int64, currencyCode string, delta, now int64) error {
	var balance model.AgencyCommissionBalance
	if err := model.AgencyLockForUpdate(tx).Where("agency_id = ? AND currency_code = ?", agencyID, currencyCode).First(&balance).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		balance = model.AgencyCommissionBalance{AgencyID: agencyID, CurrencyCode: currencyCode, Version: 1}
		if err := tx.Create(&balance).Error; err != nil {
			return err
		}
	}
	available, err := checkedAdd(balance.AvailableMicros, delta)
	if err != nil {
		return err
	}
	earned, reversed := balance.EarnedMicros, balance.ReversedMicros
	if delta > 0 {
		earned, err = checkedAdd(earned, delta)
	} else {
		reversed, err = checkedAdd(reversed, -delta)
	}
	if err != nil {
		return err
	}
	return tx.Model(&balance).Updates(map[string]any{"available_micros": available, "earned_micros": earned,
		"reversed_micros": reversed, "version": balance.Version + 1, "updated_at_ms": now}).Error
}

// holdUnpaidWithdrawals freezes payout attempts after a commission reversal or
// agency disable changes the payability evidence. Paid/rejected/cancelled
// withdrawals are immutable; all other outstanding requests require manual
// review before they can move again.
func holdUnpaidWithdrawals(tx *gorm.DB, agencyID int64, currencyCode, eventID string, now int64) error {
	var rows []model.AgencyWithdrawal
	if err := model.AgencyLockForUpdate(tx).
		Where("agency_id = ? AND currency_code = ? AND status IN ?", agencyID, currencyCode, []string{"submitted", "reviewing", "approved"}).
		Find(&rows).Error; err != nil {
		return err
	}
	for _, withdrawal := range rows {
		if err := tx.Model(&withdrawal).Updates(map[string]any{"status": "on_hold", "version": withdrawal.Version + 1, "previous_status": withdrawal.Status, "on_hold_reason": "commission reversal " + eventID, "updated_at_ms": now}).Error; err != nil {
			return err
		}
		transitionID := fmt.Sprintf("%s-withdrawal-%d", eventID, withdrawal.ID)
		if err := tx.Create(&model.AgencyWithdrawalTransition{WithdrawalID: withdrawal.ID, OperationID: transitionID, BeforeStatus: withdrawal.Status, AfterStatus: "on_hold", ActorType: ActorTypeSystem, ActorID: 0, Evidence: eventID, CreatedAtMS: now}).Error; err != nil {
			return err
		}
	}
	return nil
}

// Older non-component receipts attributed the whole sale and its reversal to
// the leaf. Keep that contract for delayed and replayed events. New receipts
// carry an exact usage basis or itemized funding, frozen on the original sale.
func useTierDailyStats(event agencycontract.BillingEvent) bool {
	return len(event.CommissionSplits) > 0 && (event.StandardQuotaExact != "" || event.SchemaVersion == agencycontract.ComponentSchemaVersion)
}

func (a *App) recordDailyStat(tx *gorm.DB, event agencycontract.BillingEvent, amount int64, reversal bool) error {
	if amount != 0 && useTierDailyStats(event) {
		return a.recordTierDailyStats(tx, event, reversal, !reversal)
	}
	return a.recordAgencyStat(tx, event, amount, reversal, !reversal)
}

// The leaf owns the usage. Each agency owns only its own earnings and reversals.
// Deferred commission processing must not count the original call again.
func (a *App) recordTierDailyStats(tx *gorm.DB, event agencycontract.BillingEvent, reversal, countUsage bool) error {
	for _, split := range event.CommissionSplits {
		attributed := event
		attributed.AgencyID = &split.AgencyID
		amount := split.CommissionAmountMicros
		if reversal {
			amount = -split.ReversedCommissionAmountMicros
		}
		count := countUsage && split.AgencyID == valueOrZero(event.AgencyID)
		if amount == 0 && !count {
			continue
		}
		if err := a.recordAgencyStat(tx, attributed, amount, reversal, count); err != nil {
			return err
		}
	}
	return nil
}
func (a *App) recordAgencyStat(tx *gorm.DB, event agencycontract.BillingEvent, amount int64, reversal, countUsage bool) error {
	if event.AgencyID == nil {
		return nil
	}
	modelKey, err := agencycontract.ModelKey(event.OriginModelName)
	if err != nil {
		modelKey = "unknown"
	}
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	statDate := time.UnixMilli(event.OccurredAtMS).In(location).Format("2006-01-02")
	source := "nonpaid"
	if event.PaidAllocatedQuota > 0 {
		source = "wallet"
	}
	query := model.AgencyLockForUpdate(tx).Where("agency_id = ? AND stat_date = ? AND binding_id IS NULL AND user_id IS NULL AND model_key = ? AND currency_code = ? AND billing_source = ?", *event.AgencyID, statDate, modelKey, event.CurrencyCode, source)
	var stat model.AgencyDailyStat
	if err := query.First(&stat).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		stat = model.AgencyDailyStat{StatDate: statDate, AgencyID: *event.AgencyID, ModelKey: modelKey, CurrencyCode: event.CurrencyCode, BillingSource: source, Revision: 1}
	}
	if reversal {
		if stat.ReversalMicros, err = checkedAdd(stat.ReversalMicros, -amount); err != nil {
			return err
		}
	} else {
		if countUsage {
			if stat.Calls, err = checkedAdd(stat.Calls, 1); err != nil {
				return err
			}
			if stat.UsageQuota, err = checkedAdd(stat.UsageQuota, event.ChargedTotalQuota); err != nil {
				return err
			}
			if stat.ChargedQuota, err = checkedAdd(stat.ChargedQuota, event.ChargedTotalQuota); err != nil {
				return err
			}
		}
		if stat.CommissionMicros, err = checkedAdd(stat.CommissionMicros, amount); err != nil {
			return err
		}
	}
	if stat.Revision, err = checkedAdd(stat.Revision, 1); err != nil {
		return err
	}
	if stat.ID == 0 {
		return tx.Create(&stat).Error
	}
	return tx.Model(&stat).Updates(map[string]any{"calls": stat.Calls, "usage_quota": stat.UsageQuota, "charged_quota": stat.ChargedQuota, "commission_micros": stat.CommissionMicros, "reversal_micros": stat.ReversalMicros, "revision": stat.Revision}).Error
}

// correctionUsageBaseline is the projection a correction replaces. It is read
// before the usage row is rewritten so the daily statistics follow the
// corrected call instead of counting the same request twice.
type correctionUsageBaseline struct {
	Found        bool
	Calls        int64
	ChargedQuota int64
	Commission   int64
	OccurredAtMS int64
	Source       string
}

func (a *App) billingCorrectionBaselineTx(tx *gorm.DB, event agencycontract.BillingEvent) (correctionUsageBaseline, error) {
	var baseline correctionUsageBaseline
	var usage struct {
		Calls        int64
		ChargedQuota int64
		OccurredAtMS int64
		PaidQuota    int64
	}
	if err := tx.Model(&model.AgencyUsageFact{}).
		Where("event_id = ?", event.OriginalEventID).
		Select("COUNT(*) AS calls, COALESCE(SUM(charged_quota),0) AS charged_quota, COALESCE(MIN(occurred_at_ms),0) AS occurred_at_ms, COALESCE(SUM(paid_quota),0) AS paid_quota").
		Scan(&usage).Error; err != nil {
		return baseline, err
	}
	if usage.Calls == 0 {
		return baseline, nil
	}
	baseline = correctionUsageBaseline{Found: true, Calls: usage.Calls, ChargedQuota: usage.ChargedQuota,
		OccurredAtMS: usage.OccurredAtMS, Source: "nonpaid"}
	if usage.PaidQuota > 0 {
		baseline.Source = "wallet"
	}
	var commission int64
	if err := tx.Model(&model.AgencyCommissionLedger{}).
		Where("event_id = ? AND entry_type = ?", event.OriginalEventID, "earned").
		Select("COALESCE(SUM(amount_micros),0)").Scan(&commission).Error; err != nil {
		return baseline, err
	}
	baseline.Commission = commission
	return baseline, nil
}

// recordCorrectionDailyStat restates one previously recorded call. The request
// is counted once: the earlier bucket releases it and the corrected bucket
// takes it back, or the difference is applied in place when both share one
// day and funding source.
func (a *App) recordCorrectionDailyStat(tx *gorm.DB, event agencycontract.BillingEvent, baseline correctionUsageBaseline, commissionDelta int64) error {
	if event.AgencyID == nil || strings.TrimSpace(event.OriginalEventID) == "" {
		return nil
	}
	modelKey, err := agencycontract.ModelKey(event.OriginModelName)
	if err != nil {
		modelKey = "unknown"
	}
	source := "nonpaid"
	if event.PaidAllocatedQuota > 0 {
		source = "wallet"
	}
	statDate := agencyStatDate(event.OccurredAtMS)
	if baseline.Found {
		previousDate := agencyStatDate(baseline.OccurredAtMS)
		if previousDate == statDate && baseline.Source == source {
			delta := event.ChargedTotalQuota - baseline.ChargedQuota
			return a.applyDailyStatDelta(tx, *event.AgencyID, statDate, modelKey, event.CurrencyCode, source, 0, delta, delta, commissionDelta)
		}
		if err := a.applyDailyStatDelta(tx, *event.AgencyID, previousDate, modelKey, event.CurrencyCode, baseline.Source,
			-baseline.Calls, -baseline.ChargedQuota, -baseline.ChargedQuota, -baseline.Commission); err != nil {
			return err
		}
		return a.applyDailyStatDelta(tx, *event.AgencyID, statDate, modelKey, event.CurrencyCode, source, baseline.Calls,
			event.ChargedTotalQuota, event.ChargedTotalQuota, event.CommissionAmountMicros)
	}
	return a.applyDailyStatDelta(tx, *event.AgencyID, statDate, modelKey, event.CurrencyCode, source, 1,
		event.ChargedTotalQuota, event.ChargedTotalQuota, event.CommissionAmountMicros)
}

func agencyStatDate(ms int64) string {
	return time.UnixMilli(ms).In(time.FixedZone("Asia/Shanghai", 8*60*60)).Format("2006-01-02")
}

// applyDailyStatDelta keeps the daily aggregates equal to the sum of their
// calls. A correction moves a call between buckets, so a removal is skipped
// when the bucket never existed instead of writing negative totals.
func (a *App) applyDailyStatDelta(tx *gorm.DB, agencyID int64, statDate, modelKey, currencyCode, source string,
	calls, usageQuota, chargedQuota, commissionMicros int64) error {
	if calls == 0 && usageQuota == 0 && chargedQuota == 0 && commissionMicros == 0 {
		return nil
	}
	var stat model.AgencyDailyStat
	err := model.AgencyLockForUpdate(tx).
		Where("agency_id = ? AND stat_date = ? AND binding_id IS NULL AND user_id IS NULL AND model_key = ? AND currency_code = ? AND billing_source = ?",
			agencyID, statDate, modelKey, currencyCode, source).First(&stat).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if calls < 0 || usageQuota < 0 || chargedQuota < 0 || commissionMicros < 0 {
			return nil
		}
		stat = model.AgencyDailyStat{StatDate: statDate, AgencyID: agencyID, ModelKey: modelKey,
			CurrencyCode: currencyCode, BillingSource: source}
	} else if err != nil {
		return err
	}
	if stat.Calls, err = checkedAdd(stat.Calls, calls); err != nil {
		return err
	}
	if stat.UsageQuota, err = checkedAdd(stat.UsageQuota, usageQuota); err != nil {
		return err
	}
	if stat.ChargedQuota, err = checkedAdd(stat.ChargedQuota, chargedQuota); err != nil {
		return err
	}
	if stat.CommissionMicros, err = checkedAdd(stat.CommissionMicros, commissionMicros); err != nil {
		return err
	}
	if stat.Revision, err = checkedAdd(stat.Revision, 1); err != nil {
		return err
	}
	if stat.ID == 0 {
		return tx.Create(&stat).Error
	}
	return tx.Model(&stat).Updates(map[string]any{"calls": stat.Calls, "usage_quota": stat.UsageQuota,
		"charged_quota": stat.ChargedQuota, "commission_micros": stat.CommissionMicros, "revision": stat.Revision}).Error
}
func valueOrZero(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

func (a *App) commissionSummary(c *gin.Context) {
	agency, _, ok := a.ownAgency(c)
	if !ok {
		return
	}
	var balances []model.AgencyCommissionBalance
	if err := a.db.Where("agency_id = ?", agency.ID).Order("currency_code").Find(&balances).Error; err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
		return
	}
	items := make([]gin.H, 0, len(balances))
	for _, balance := range balances {
		// These are lifetime totals. Paying or locking a withdrawal only moves
		// available funds and must not subtract the same earnings a second time.
		netEarned := new(big.Int).Sub(big.NewInt(balance.EarnedMicros), big.NewInt(balance.ReversedMicros))
		tax, withdrawable := commissionTaxAndWithdrawable(balance)
		items = append(items, gin.H{
			"agency_id":           strconv.FormatInt(balance.AgencyID, 10),
			"currency_code":       balance.CurrencyCode,
			"earned_micros":       strconv.FormatInt(balance.EarnedMicros, 10),
			"reversed_micros":     strconv.FormatInt(balance.ReversedMicros, 10),
			"net_earned_micros":   netEarned.String(),
			"available_micros":    strconv.FormatInt(balance.AvailableMicros, 10),
			"tax_micros":          strconv.FormatInt(tax, 10),
			"withdrawable_micros": strconv.FormatInt(withdrawable, 10),
			"locked_micros":       strconv.FormatInt(balance.LockedMicros, 10),
			"paid_micros":         strconv.FormatInt(balance.PaidMicros, 10),
			"version":             strconv.FormatInt(balance.Version, 10),
			"updated_at_ms":       strconv.FormatInt(balance.UpdatedAtMS, 10),
		})
	}
	respondOK(c, gin.H{"items": items})
}
func (a *App) commissionLedger(c *gin.Context) {
	agency, _, ok := a.ownAgency(c)
	if !ok {
		return
	}
	identity := currentIdentity(c)
	if hasCursorPagingConflict(c) {
		respondError(c, http.StatusBadRequest, "invalid_cursor", "cursor不能与page或limit同时使用", nil)
		return
	}
	rawCursor := strings.TrimSpace(c.Query("cursor"))
	if rawCursor != "" || strings.TrimSpace(c.Query("page")) == "" {
		var cursor agencyCursor
		var err error
		if rawCursor != "" {
			cursor, err = a.decodeCursor(rawCursor, c, "commission_ledger", identity)
			if err != nil {
				respondError(c, http.StatusBadRequest, "invalid_cursor", "cursor无效或已过期", nil)
				return
			}
		}
		size, err := cursorPageSize(c)
		if err != nil {
			respondError(c, http.StatusBadRequest, "invalid_page_size", err.Error(), nil)
			return
		}
		query := a.db.Where("agency_id = ?", agency.ID)
		var total int64
		if err := query.Model(&model.AgencyCommissionLedger{}).Count(&total).Error; err != nil {
			respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
			return
		}
		if rawCursor != "" {
			query = query.Where("(occurred_at_ms < ? OR (occurred_at_ms = ? AND id < ?))", cursor.PositionMS, cursor.PositionMS, cursor.PositionID)
		}
		var rows []model.AgencyCommissionLedger
		if err := query.Order("occurred_at_ms DESC, id DESC").Limit(size + 1).Find(&rows).Error; err != nil {
			respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
			return
		}
		hasMore := len(rows) > size
		if hasMore {
			rows = rows[:size]
		}
		nextCursor := ""
		if hasMore && len(rows) > 0 {
			last := rows[len(rows)-1]
			nextCursor, err = a.encodeCursor(agencyCursor{
				Kind:       "commission_ledger",
				Scope:      cursorScope(c, "commission_ledger", identity),
				ActorType:  identity.ActorType,
				ActorID:    identity.ActorID,
				AgencyID:   agency.ID,
				PositionMS: last.OccurredAtMS,
				PositionID: last.ID,
			})
			if err != nil {
				respondError(c, http.StatusServiceUnavailable, "cursor_unavailable", "分页服务暂不可用", nil)
				return
			}
		}
		contexts, err := a.loadCommissionContexts(rows)
		if err != nil {
			respondError(c, http.StatusInternalServerError, "database_error", "读取客户名称失败", nil)
			return
		}
		items := make([]gin.H, 0, len(rows))
		for _, row := range rows {
			items = append(items, a.commissionLedgerView(row, contexts))
		}
		respondOK(c, gin.H{"items": items, "total": total, "meta": gin.H{"next_cursor": nextCursor}})
		return
	}
	page := 1
	if parsed, err := strconv.Atoi(c.Query("page")); err == nil && parsed > 0 {
		page = parsed
	}
	size := 50
	if parsed, err := strconv.Atoi(c.Query("page_size")); err == nil && parsed > 0 && parsed <= 200 {
		size = parsed
	}
	var rows []model.AgencyCommissionLedger
	query := a.db.Where("agency_id = ?", agency.ID)
	var total int64
	if err := query.Model(&model.AgencyCommissionLedger{}).Count(&total).Error; err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
		return
	}
	if err := query.Order("occurred_at_ms DESC, id DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
		return
	}
	contexts, err := a.loadCommissionContexts(rows)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取客户名称失败", nil)
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		items = append(items, a.commissionLedgerView(row, contexts))
	}
	respondOK(c, gin.H{"items": items, "total": total, "page": page, "page_size": size})
}

// commissionLedgerView serializes a commission ledger row with int64 money and
// timestamp fields as strings so the browser never loses precision, and uses
// snake_case keys that match the agency-web ledger table contract.
type commissionContext struct {
	AccountName     string
	AgencyName      string
	BindingAgencyID int64
}

func (a *App) commissionLedgerView(row model.AgencyCommissionLedger, contexts map[int64]commissionContext) gin.H {
	originalEntryID := any(nil)
	if row.OriginalEntryID != nil {
		originalEntryID = strconv.FormatInt(*row.OriginalEntryID, 10)
	}
	context := contexts[row.ID]
	source := "direct_customer"
	if context.BindingAgencyID > 0 && context.BindingAgencyID != row.AgencyID {
		source = "child_agency_spread"
	}
	return gin.H{
		"id":                           row.ID,
		"event_id":                     row.EventID,
		"component_id":                 row.ComponentID,
		"entry_type":                   row.EntryType,
		"original_entry_id":            originalEntryID,
		"agency_id":                    strconv.FormatInt(row.AgencyID, 10),
		"binding_id":                   strconv.FormatInt(row.BindingID, 10),
		"user_id":                      strconv.FormatInt(row.UserID, 10),
		"account_name":                 context.AccountName,
		"agency_name":                  context.AgencyName,
		"commission_source":            source,
		"origin_model_name":            row.OriginModelName,
		"standard_quota":               strconv.FormatInt(row.StandardQuota, 10),
		"settlement_cost_quota":        strconv.FormatInt(row.SettlementCostQuota, 10),
		"theoretical_commission_quota": strconv.FormatInt(row.TheoreticalCommissionQuota, 10),
		"paid_allocated_quota":         strconv.FormatInt(row.PaidAllocatedQuota, 10),
		"commission_quota":             strconv.FormatInt(row.CommissionQuota, 10),
		"amount_micros":                strconv.FormatInt(row.AmountMicros, 10),
		"currency_code":                row.CurrencyCode,
		"quota_per_unit":               row.QuotaPerUnit,
		"exchange_rate":                row.ExchangeRate,
		"occurred_at_ms":               strconv.FormatInt(row.OccurredAtMS, 10),
	}
}

func (a *App) loadCommissionContexts(rows []model.AgencyCommissionLedger) (map[int64]commissionContext, error) {
	ids := make([]int64, 0, len(rows))
	seen := make(map[int64]struct{}, len(rows))
	bindingIDs := make([]int64, 0, len(rows))
	bindingSeen := make(map[int64]struct{}, len(rows))
	for _, row := range rows {
		if row.UserID > 0 {
			if _, ok := seen[row.UserID]; !ok {
				seen[row.UserID] = struct{}{}
				ids = append(ids, row.UserID)
			}
		}
		if row.BindingID > 0 {
			if _, ok := bindingSeen[row.BindingID]; !ok {
				bindingSeen[row.BindingID] = struct{}{}
				bindingIDs = append(bindingIDs, row.BindingID)
			}
		}
	}
	result := make(map[int64]commissionContext, len(rows))
	if len(ids) > 0 {
		var users []model.User
		if err := a.db.Select("id, username, display_name").Where("id IN ?", ids).Find(&users).Error; err == nil {
			for _, user := range users {
				for _, row := range rows {
					if row.UserID == int64(user.Id) {
						context := result[row.ID]
						context.AccountName = userAccountName(user)
						result[row.ID] = context
					}
				}
			}
		}
	}
	if len(bindingIDs) > 0 {
		var bindings []model.AgencyUserBinding
		if err := a.db.Where("id IN ?", bindingIDs).Find(&bindings).Error; err == nil {
			agencyIDs := make([]int64, 0, len(bindings))
			for _, binding := range bindings {
				agencyIDs = append(agencyIDs, binding.AgencyID)
			}
			var agencies []model.Agency
			if err := a.db.Where("id IN ?", agencyIDs).Find(&agencies).Error; err == nil {
				names := make(map[int64]string, len(agencies))
				for _, agency := range agencies {
					names[agency.ID] = agency.DisplayName
				}
				for _, row := range rows {
					if binding, ok := findBinding(bindings, row.BindingID); ok {
						context := result[row.ID]
						context.BindingAgencyID = binding.AgencyID
						context.AgencyName = names[binding.AgencyID]
						result[row.ID] = context
					}
				}
			}
		}
	}
	for _, row := range rows {
		context := result[row.ID]
		if context.AgencyName == "" {
			var agency model.Agency
			if err := a.db.Select("display_name").First(&agency, row.AgencyID).Error; err == nil {
				context.AgencyName = agency.DisplayName
			}
		}
		result[row.ID] = context
	}
	return result, nil
}

func findBinding(bindings []model.AgencyUserBinding, id int64) (model.AgencyUserBinding, bool) {
	for _, binding := range bindings {
		if binding.ID == id {
			return binding, true
		}
	}
	return model.AgencyUserBinding{}, false
}

func (a *App) createWithdrawal(c *gin.Context) {
	if !a.config.WithdrawalsEnabled {
		respondError(c, http.StatusServiceUnavailable, "withdrawals_disabled", "提现功能暂未开放", nil)
		return
	}
	agency, _, ok := a.ownAgency(c)
	if !ok {
		return
	}
	if agency.Status != AgencyStatusActive {
		respondError(c, http.StatusForbidden, "agency_disabled", "代理商已停用，不能发起提现", nil)
		return
	}
	var request struct {
		CurrencyCode string       `json:"currency_code"`
		AmountMicros decimalInt64 `json:"amount_micros"`
		AccountID    decimalInt64 `json:"account_id"`
	}
	if err := c.ShouldBindJSON(&request); err != nil || request.AmountMicros <= 0 || request.AccountID <= 0 || strings.TrimSpace(request.CurrencyCode) == "" {
		respondError(c, http.StatusUnprocessableEntity, "invalid_withdrawal", "提现金额或币种无效", nil)
		return
	}
	amountMicros := request.AmountMicros.Int64()
	accountID := request.AccountID.Int64()
	currencyCode := strings.ToUpper(strings.TrimSpace(request.CurrencyCode))
	if currencyCode == "CNY" && (amountMicros < 10_000 || amountMicros%10_000 != 0) {
		respondError(c, http.StatusUnprocessableEntity, "invalid_withdrawal_precision", "人民币提现金额最低为0.01元，且最多保留两位小数", nil)
		return
	}
	identity := currentIdentity(c)
	var withdrawal model.AgencyWithdrawal
	err := model.AgencyOpsTransaction(a.db, func(tx *gorm.DB) error {
		// A request admitted by middleware before a writer change must not
		// create an order after that change commits. Lock before the account,
		// like the delegated create path.
		if retainedOpsWithdrawalsEnabled() {
			var writer model.AgencyOpsWriterState
			if err := model.AgencyLockForUpdate(tx).First(&writer, 1).Error; err != nil {
				return err
			}
			if writer.Mode != model.AgencyWriterSourcePrimary && writer.Mode != model.AgencyWriterShadow && writer.Mode != model.AgencyWriterRolledBack {
				return errors.New("source financial writer inactive")
			}
		}
		var account model.AgencyWithdrawalAccount
		if model.AgencyLockForUpdate(tx).Where("id = ? AND agency_id = ? AND status = ?", accountID, agency.ID, "active").First(&account).Error != nil {
			return errors.New("withdrawal account is invalid")
		}
		var err error
		withdrawal, err = submitWithdrawal(tx, agency.ID, currencyCode, amountMicros, account, identity, requestID(c))
		return err
	})
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "withdrawal_failed", err.Error(), nil)
		return
	}
	respondCreated(c, withdrawalView(withdrawal))
}

func withdrawalView(row model.AgencyWithdrawal) gin.H {
	return gin.H{
		"id":                row.ID,
		"request_no":        row.RequestNo,
		"currency_code":     row.CurrencyCode,
		"amount_micros":     strconv.FormatInt(row.AmountMicros, 10),
		"status":            row.Status,
		"version":           row.Version,
		"account_id":        row.AccountID,
		"account_version":   row.AccountVersion,
		"payment_channel":   row.PaymentChannel,
		"payment_reference": row.PaymentReference,
		"on_hold_reason":    row.OnHoldReason,
		"created_at_ms":     row.CreatedAtMS,
		"updated_at_ms":     row.UpdatedAtMS,
	}
}

func (a *App) withdrawalViewWithLabels(row model.AgencyWithdrawal, agencyNames map[int64]string, accountLabels map[int64]string) gin.H {
	view := withdrawalView(row)
	if label := strings.TrimSpace(accountLabels[row.AccountID]); label != "" {
		view["account_label"] = label
	} else {
		view["account_label"] = "收款账户"
	}
	if label := strings.TrimSpace(agencyNames[row.AgencyID]); label != "" {
		view["agency_name"] = label
	}
	return view
}

func (a *App) loadWithdrawalLabels(rows []model.AgencyWithdrawal) (map[int64]string, map[int64]string, error) {
	accountIDs := make([]int64, 0, len(rows))
	agencyIDs := make([]int64, 0, len(rows))
	seenAccounts := make(map[int64]struct{}, len(rows))
	seenAgencies := make(map[int64]struct{}, len(rows))
	for _, row := range rows {
		if row.AccountID > 0 {
			if _, ok := seenAccounts[row.AccountID]; !ok {
				seenAccounts[row.AccountID] = struct{}{}
				accountIDs = append(accountIDs, row.AccountID)
			}
		}
		if row.AgencyID > 0 {
			if _, ok := seenAgencies[row.AgencyID]; !ok {
				seenAgencies[row.AgencyID] = struct{}{}
				agencyIDs = append(agencyIDs, row.AgencyID)
			}
		}
	}
	accounts := make(map[int64]string, len(accountIDs))
	if len(accountIDs) > 0 {
		var rows []model.AgencyWithdrawalAccount
		if err := a.db.Select("id, last4").Where("id IN ?", accountIDs).Find(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, row := range rows {
			accounts[row.ID] = fmt.Sprintf("收款账户 · 尾号 %s", row.Last4)
		}
	}
	agencies := make(map[int64]string, len(agencyIDs))
	if len(agencyIDs) > 0 {
		var rows []model.Agency
		if err := a.db.Select("id, display_name").Where("id IN ?", agencyIDs).Find(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, row := range rows {
			agencies[row.ID] = row.DisplayName
		}
	}
	return agencies, accounts, nil
}

func (a *App) listWithdrawals(c *gin.Context) {
	agency, _, ok := a.ownAgency(c)
	if !ok {
		return
	}
	identity := currentIdentity(c)
	if hasCursorPagingConflict(c) {
		respondError(c, http.StatusBadRequest, "invalid_cursor", "cursor不能与page或limit同时使用", nil)
		return
	}
	rawCursor := strings.TrimSpace(c.Query("cursor"))
	if rawCursor != "" || strings.TrimSpace(c.Query("page")) == "" {
		var cursor agencyCursor
		var err error
		if rawCursor != "" {
			cursor, err = a.decodeCursor(rawCursor, c, "withdrawals", identity)
			if err != nil {
				respondError(c, http.StatusBadRequest, "invalid_cursor", "cursor无效或已过期", nil)
				return
			}
		}
		size, err := cursorPageSize(c)
		if err != nil {
			respondError(c, http.StatusBadRequest, "invalid_page_size", err.Error(), nil)
			return
		}
		query := a.db.Where("agency_id = ?", agency.ID)
		var total int64
		if err := query.Model(&model.AgencyWithdrawal{}).Count(&total).Error; err != nil {
			respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
			return
		}
		if rawCursor != "" {
			query = query.Where("id < ?", cursor.PositionID)
		}
		var rows []model.AgencyWithdrawal
		if err := query.Order("id DESC").Limit(size + 1).Find(&rows).Error; err != nil {
			respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
			return
		}
		hasMore := len(rows) > size
		if hasMore {
			rows = rows[:size]
		}
		agencyNames, accountLabels, err := a.loadWithdrawalLabels(rows)
		if err != nil {
			respondError(c, http.StatusInternalServerError, "database_error", "读取提现名称失败", nil)
			return
		}
		items := make([]gin.H, 0, len(rows))
		for _, row := range rows {
			items = append(items, a.withdrawalViewWithLabels(row, agencyNames, accountLabels))
		}
		nextCursor := ""
		if hasMore && len(rows) > 0 {
			last := rows[len(rows)-1]
			nextCursor, err = a.encodeCursor(agencyCursor{
				Kind:       "withdrawals",
				Scope:      cursorScope(c, "withdrawals", identity),
				ActorType:  identity.ActorType,
				ActorID:    identity.ActorID,
				AgencyID:   agency.ID,
				PositionID: last.ID,
			})
			if err != nil {
				respondError(c, http.StatusServiceUnavailable, "cursor_unavailable", "分页服务暂不可用", nil)
				return
			}
		}
		respondOK(c, gin.H{"items": items, "total": total, "meta": gin.H{"next_cursor": nextCursor}})
		return
	}
	var rows []model.AgencyWithdrawal
	if err := a.db.Where("agency_id = ?", agency.ID).Order("id DESC").Limit(200).Find(&rows).Error; err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
		return
	}
	// Never serialize the encrypted payout account snapshot or key identifier
	// to an agency operator. The snapshot is retained only so Root can prove
	// which account version was paid; it is not part of the operator-facing
	// history contract.
	agencyNames, accountLabels, err := a.loadWithdrawalLabels(rows)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取提现名称失败", nil)
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		items = append(items, a.withdrawalViewWithLabels(row, agencyNames, accountLabels))
	}
	respondOK(c, gin.H{"items": items})
}

func (a *App) listRootWithdrawals(c *gin.Context) {
	identity := currentIdentity(c)
	if identity == nil || identity.ActorType != ActorTypeRoot {
		respondError(c, http.StatusForbidden, "root_required", "仅超级管理员可操作", nil)
		return
	}
	if hasCursorPagingConflict(c) {
		respondError(c, http.StatusBadRequest, "invalid_cursor", "cursor不能与page同时使用", nil)
		return
	}
	pageSize, err := cursorPageSize(c)
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_page_size", err.Error(), nil)
		return
	}
	var cursor agencyCursor
	rawCursor := strings.TrimSpace(c.Query("cursor"))
	if rawCursor != "" {
		cursor, err = a.decodeCursor(rawCursor, c, "root_withdrawals", identity)
		if err != nil {
			respondError(c, http.StatusBadRequest, "invalid_cursor", "cursor无效或已过期", nil)
			return
		}
	}
	query := a.db.Model(&model.AgencyWithdrawal{})
	if status := strings.TrimSpace(c.Query("status")); status != "" {
		switch status {
		case "submitted", "reviewing", "approved", "paying", "payment_unknown", "on_hold", "paid", "rejected", "cancelled":
			query = query.Where("status = ?", status)
		default:
			respondError(c, http.StatusBadRequest, "invalid_status", "无效的提现状态", nil)
			return
		}
	}
	if currency := strings.TrimSpace(c.Query("currency_code")); currency != "" {
		if len(currency) > 16 {
			respondError(c, http.StatusBadRequest, "invalid_currency", "币种无效", nil)
			return
		}
		query = query.Where("currency_code = ?", currency)
	}
	if agencyName := strings.TrimSpace(c.Query("agency_name")); agencyName != "" {
		if len([]rune(agencyName)) > 191 {
			respondError(c, http.StatusBadRequest, "invalid_agency_name", "代理商名称过长", nil)
			return
		}
		query = query.Where("agency_id IN (?)", a.db.Model(&model.Agency{}).Select("id").Where("display_name = ?", agencyName))
	} else if rawAgency := strings.TrimSpace(c.Query("agency_id")); rawAgency != "" {
		agencyID, parseErr := strconv.ParseInt(rawAgency, 10, 64)
		if parseErr != nil || agencyID <= 0 {
			respondError(c, http.StatusBadRequest, "invalid_agency_id", "代理商ID无效", nil)
			return
		}
		query = query.Where("agency_id = ?", agencyID)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取提现记录失败", nil)
		return
	}
	if rawCursor != "" {
		query = query.Where("id < ?", cursor.PositionID)
	}
	var rows []model.AgencyWithdrawal
	if err := query.Order("id DESC").Limit(pageSize + 1).Find(&rows).Error; err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取提现记录失败", nil)
		return
	}
	hasMore := len(rows) > pageSize
	if hasMore {
		rows = rows[:pageSize]
	}
	agencyNames, accountLabels, err := a.loadWithdrawalLabels(rows)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取提现名称失败", nil)
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		item := a.withdrawalViewWithLabels(row, agencyNames, accountLabels)
		item["agency_id"] = row.AgencyID
		item["reviewer_id"] = row.ReviewerID
		item["previous_status"] = row.PreviousStatus
		item["payment_lease_until"] = row.PaymentLeaseUntil
		// Only the current lease owner may resume its payment after a page reload.
		if row.Status == "paying" && row.PaymentLeaseOwner == fmt.Sprintf("%s:%d", identity.ActorType, identity.ActorID) && row.PaymentLeaseUntil >= time.Now().Unix() {
			item["payment_lease_token"] = strconv.FormatInt(row.PaymentLeaseToken, 10)
		}
		items = append(items, item)
	}
	nextCursor := ""
	if hasMore && len(rows) > 0 {
		nextCursor, err = a.encodeCursor(agencyCursor{
			Kind: "root_withdrawals", Scope: cursorScope(c, "root_withdrawals", identity),
			ActorType: identity.ActorType, ActorID: identity.ActorID,
			PositionID: rows[len(rows)-1].ID,
		})
		if err != nil {
			respondError(c, http.StatusServiceUnavailable, "cursor_unavailable", "分页服务暂不可用", nil)
			return
		}
	}
	respondOK(c, gin.H{"items": items, "total": total, "meta": gin.H{"next_cursor": nextCursor}})
}

func (a *App) cancelOwnWithdrawal(c *gin.Context) {
	id, err := parseID(c.Param("id"))
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_id", "无效的提现ID", nil)
		return
	}
	agency, _, ok := a.ownAgency(c)
	if !ok {
		return
	}
	identity := currentIdentity(c)
	var request struct {
		ExpectedVersion int64  `json:"expected_version"`
		Reason          string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "请求格式错误", nil)
		return
	}
	if request.ExpectedVersion <= 0 {
		respondError(c, http.StatusUnprocessableEntity, "expected_version_required", "必须提供当前提现版本", nil)
		return
	}
	request.Reason = strings.TrimSpace(request.Reason)
	if len(request.Reason) > 1000 {
		respondError(c, http.StatusUnprocessableEntity, "invalid_reason", "撤回原因过长", nil)
		return
	}
	now := time.Now().UnixMilli()
	var withdrawal model.AgencyWithdrawal
	err = model.AgencyOpsTransaction(a.db, func(tx *gorm.DB) error {
		if err := model.AgencyLockForUpdate(tx).
			Where("id = ? AND agency_id = ?", id, agency.ID).
			First(&withdrawal).Error; err != nil {
			return gorm.ErrRecordNotFound
		}
		if request.ExpectedVersion != withdrawal.Version {
			return errors.New("withdrawal version conflict")
		}
		if withdrawal.Status != "submitted" && withdrawal.Status != "reviewing" {
			return errors.New("withdrawal can no longer be cancelled")
		}
		var balance model.AgencyCommissionBalance
		if err := model.AgencyLockForUpdate(tx).
			Where("agency_id = ? AND currency_code = ?", agency.ID, withdrawal.CurrencyCode).
			First(&balance).Error; err != nil {
			return err
		}
		if balance.LockedMicros < withdrawal.AmountMicros {
			return errors.New("locked balance is inconsistent")
		}
		before := withdrawal.Status
		available, err := checkedAdd(balance.AvailableMicros, withdrawal.AmountMicros)
		if err != nil {
			return err
		}
		if err := tx.Model(&balance).Updates(map[string]any{
			"available_micros": available,
			"locked_micros":    balance.LockedMicros - withdrawal.AmountMicros,
			"version":          balance.Version + 1,
			"updated_at_ms":    now,
		}).Error; err != nil {
			return err
		}
		if err := tx.Model(&withdrawal).Updates(map[string]any{
			"status":         "cancelled",
			"version":        withdrawal.Version + 1,
			"updated_at_ms":  now,
			"on_hold_reason": request.Reason,
		}).Error; err != nil {
			return err
		}
		return tx.Create(&model.AgencyWithdrawalTransition{
			WithdrawalID:      withdrawal.ID,
			OperationID:       requestID(c),
			BeforeStatus:      before,
			AfterStatus:       "cancelled",
			AmountDeltaMicros: withdrawal.AmountMicros,
			ActorType:         identity.ActorType,
			ActorID:           identity.ActorID,
			Evidence:          request.Reason,
			CreatedAtMS:       now,
		}).Error
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			respondError(c, http.StatusNotFound, "not_found", "提现记录不存在", nil)
			return
		}
		respondError(c, http.StatusConflict, "withdrawal_cancel_failed", err.Error(), nil)
		return
	}
	respondOK(c, gin.H{"status": "cancelled", "version": withdrawal.Version + 1})
}

func (a *App) validateWithdrawalPayingGate(tx *gorm.DB, withdrawal model.AgencyWithdrawal) error {
	var agency model.Agency
	if err := model.AgencyLockForUpdate(tx).Select("id, status").First(&agency, withdrawal.AgencyID).Error; err != nil {
		return err
	}
	if agency.Status != AgencyStatusActive {
		return errors.New("agency is disabled")
	}
	var account model.AgencyWithdrawalAccount
	if err := model.AgencyLockForUpdate(tx).
		Where("id = ? AND agency_id = ?", withdrawal.AccountID, withdrawal.AgencyID).
		First(&account).Error; err != nil {
		return errors.New("withdrawal account snapshot is unavailable")
	}
	if withdrawal.AccountID <= 0 ||
		account.Version != withdrawal.AccountVersion ||
		account.KeyID != withdrawal.AccountSnapshotKeyID ||
		account.Ciphertext != withdrawal.AccountSnapshot {
		return errors.New("withdrawal account snapshot changed")
	}
	hash := sha256.Sum256([]byte(withdrawal.AccountSnapshot))
	if hex.EncodeToString(hash[:]) != withdrawal.AccountSnapshotHash {
		return errors.New("withdrawal account snapshot hash mismatch")
	}
	var balance model.AgencyCommissionBalance
	if err := model.AgencyLockForUpdate(tx).
		Where("agency_id = ? AND currency_code = ?", withdrawal.AgencyID, withdrawal.CurrencyCode).
		First(&balance).Error; err != nil {
		return err
	}
	if balance.LockedMicros < withdrawal.AmountMicros || balance.AvailableMicros < 0 {
		return errors.New("withdrawal balance is not payable")
	}
	var issueCount int64
	if err := tx.Model(&model.AgencyReconciliationIssue{}).
		Where("(status = ? OR (status IN ? AND (resolution_evidence IS NULL OR resolution_evidence = ?)))", "open", []string{"ignored", "resolved"}, "").
		Where("object_type IN ? AND (object_id = ? OR object_id = ? OR object_id LIKE ?)", []string{"agency", "commission_balance", "withdrawal_lock"}, strconv.FormatInt(withdrawal.AgencyID, 10), withdrawal.CurrencyCode, strconv.FormatInt(withdrawal.AgencyID, 10)+":%").
		Count(&issueCount).Error; err != nil {
		return err
	}
	if issueCount > 0 {
		return errors.New("agency has open reconciliation issues")
	}
	return nil
}

func (a *App) reviewWithdrawal(c *gin.Context) { a.transitionWithdrawal(c, "approved") }
func (a *App) rejectWithdrawal(c *gin.Context) { a.transitionWithdrawal(c, "rejected") }

// This is an attestation of the original bank investigation, not a command to
// send money. The signed request and immutable transition bind it to one
// withdrawal version and preserve its author for later financial review.
type withdrawalUnpaidEvidence struct {
	Outcome                   string `json:"outcome"`
	PaymentChannel            string `json:"payment_channel"`
	OriginalPaymentReference  string `json:"original_payment_reference"`
	BankConfirmationReference string `json:"bank_confirmation_reference"`
	ConfirmedAt               string `json:"confirmed_at"`
}

type withdrawalTransitionRequest struct {
	TargetStatus    string                    `json:"target_status"`
	ExpectedVersion int64                     `json:"expected_version"`
	Reason          string                    `json:"reason"`
	UnpaidEvidence  *withdrawalUnpaidEvidence `json:"unpaid_evidence,omitempty"`
}

func (a *App) transitionWithdrawalCommand(c *gin.Context) {
	var request withdrawalTransitionRequest
	if err := c.ShouldBindJSON(&request); err != nil || strings.TrimSpace(request.TargetStatus) == "" {
		respondError(c, http.StatusBadRequest, "invalid_request", "必须提供目标状态", nil)
		return
	}
	switch request.TargetStatus {
	case "reviewing", "approved", "paying", "payment_unknown", "on_hold", "rejected", "cancelled":
		c.Set("agency_transition_request", request)
		a.transitionWithdrawal(c, request.TargetStatus)
	default:
		respondError(c, http.StatusUnprocessableEntity, "invalid_status", "不支持的提现状态", nil)
	}
}
func (a *App) transitionWithdrawal(c *gin.Context, target string) {
	id, err := parseID(c.Param("id"))
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_id", "无效的提现ID", nil)
		return
	}
	identity := currentIdentity(c)
	var request withdrawalTransitionRequest
	if value, exists := c.Get("agency_transition_request"); exists {
		request = value.(withdrawalTransitionRequest)
	} else if err := c.ShouldBindJSON(&request); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "无效的提现操作参数", nil)
		return
	}
	if request.ExpectedVersion <= 0 {
		respondError(c, http.StatusUnprocessableEntity, "expected_version_required", "必须提供当前提现版本", nil)
		return
	}
	response, err := a.transitionWithdrawalState(c, identity, id, request, target, requestID(c))
	if err != nil {
		respondError(c, http.StatusConflict, "withdrawal_transition_failed", err.Error(), nil)
		return
	}
	respondOK(c, response)
}

func (a *App) transitionWithdrawalState(c *gin.Context, identity *Identity, id int64, request withdrawalTransitionRequest, target, operation string) (map[string]any, error) {
	if request.ExpectedVersion <= 0 {
		return nil, errors.New("withdrawal version is required")
	}
	now := time.Now().UnixMilli()
	var withdrawal model.AgencyWithdrawal
	var paymentLeaseToken int64
	err := model.AgencyOpsTransaction(a.db, func(tx *gorm.DB) error {
		if err := model.AgencyLockForUpdate(tx).First(&withdrawal, id).Error; err != nil {
			return err
		}
		if request.ExpectedVersion != withdrawal.Version {
			return errors.New("withdrawal version conflict")
		}
		allowed := map[string]map[string]bool{
			"submitted":       {"reviewing": true, "approved": true, "rejected": true, "on_hold": true, "cancelled": true},
			"reviewing":       {"approved": true, "rejected": true, "on_hold": true, "cancelled": true},
			"approved":        {"paying": true, "on_hold": true, "rejected": true},
			"paying":          {"payment_unknown": true, "paid": true, "on_hold": true},
			"payment_unknown": {"paid": true, "on_hold": true, "approved": true},
			"on_hold":         {"reviewing": true, "approved": true, "rejected": true},
		}
		if !allowed[withdrawal.Status][target] {
			return errors.New("withdrawal status transition is not allowed")
		}
		before := withdrawal.Status
		if before == "paying" && withdrawal.PaymentLeaseToken != 0 && withdrawal.PaymentLeaseUntil >= time.Now().Unix() && withdrawal.PaymentLeaseOwner != fmt.Sprintf("%s:%d", identity.ActorType, identity.ActorID) {
			return errors.New("payment is being processed by another root")
		}
		heldPayment := before == "on_hold" && (withdrawal.PreviousStatus == "paying" || withdrawal.PreviousStatus == "payment_unknown")
		if heldPayment && (target == "reviewing" || target == "cancelled" || target == "rejected") {
			return errors.New("payment status must be verified before moving this withdrawal")
		}
		recovery := target == "approved" && (before == "payment_unknown" || heldPayment)
		if target == "approved" && before == "on_hold" && !heldPayment {
			return errors.New("held withdrawal must be reviewed before approval")
		}
		evidence := request.Reason
		if recovery {
			if withdrawal.PaymentReference != "" {
				return errors.New("withdrawal already has a confirmed payment reference")
			}
			bank := request.UnpaidEvidence
			if bank == nil || bank.Outcome != "not_paid" || strings.TrimSpace(request.Reason) == "" || len(request.Reason) > 1000 {
				return errors.New("structured bank evidence confirming the original payment was not paid is required")
			}
			bank.PaymentChannel = strings.TrimSpace(bank.PaymentChannel)
			bank.OriginalPaymentReference = strings.TrimSpace(bank.OriginalPaymentReference)
			bank.BankConfirmationReference = strings.TrimSpace(bank.BankConfirmationReference)
			if bank.PaymentChannel == "" || len(bank.PaymentChannel) > 64 || bank.OriginalPaymentReference == "" || len(bank.OriginalPaymentReference) > 191 || bank.BankConfirmationReference == "" || len(bank.BankConfirmationReference) > 191 {
				return errors.New("bank evidence requires the channel, original payment reference and bank confirmation reference")
			}
			var paidReferences int64
			if err := tx.Model(&model.AgencyWithdrawalPaymentReference{}).Where("payment_channel = ? AND payment_reference = ?", bank.PaymentChannel, bank.OriginalPaymentReference).Count(&paidReferences).Error; err != nil {
				return err
			}
			if paidReferences > 0 {
				return errors.New("original payment reference is already recorded as paid")
			}
			confirmedAt, err := time.Parse(time.RFC3339, bank.ConfirmedAt)
			if err != nil || confirmedAt.UnixMilli() > now || confirmedAt.UnixMilli() < withdrawal.UpdatedAtMS {
				return errors.New("bank confirmation must be dated after the payment investigation started and not in the future")
			}
			encoded, err := common.Marshal(map[string]any{"schema_version": 1, "reason": strings.TrimSpace(request.Reason), "unpaid_evidence": bank})
			if err != nil {
				return err
			}
			evidence = string(encoded)
		} else if request.UnpaidEvidence != nil {
			return errors.New("unpaid evidence is only accepted when recovering an uncertain payment")
		}
		if target == "paying" {
			if err := a.validateWithdrawalPayingGate(tx, withdrawal); err != nil {
				return err
			}
			paymentLeaseToken = time.Now().UnixNano()
			if paymentLeaseToken <= 0 {
				return errors.New("payment lease token generation failed")
			}
		}
		if target == "rejected" || target == "cancelled" {
			if withdrawal.Status == "paying" || withdrawal.Status == "payment_unknown" || withdrawal.Status == "paid" {
				return errors.New("paid withdrawal cannot be cancelled")
			}
			var balance model.AgencyCommissionBalance
			if err := model.AgencyLockForUpdate(tx).Where("agency_id = ? AND currency_code = ?", withdrawal.AgencyID, withdrawal.CurrencyCode).First(&balance).Error; err != nil {
				return err
			}
			if balance.LockedMicros < withdrawal.AmountMicros {
				return errors.New("locked balance is inconsistent")
			}
			available, err := checkedAdd(balance.AvailableMicros, withdrawal.AmountMicros)
			if err != nil {
				return err
			}
			if err := tx.Model(&balance).Updates(map[string]any{"available_micros": available, "locked_micros": balance.LockedMicros - withdrawal.AmountMicros, "version": balance.Version + 1, "updated_at_ms": now}).Error; err != nil {
				return err
			}
		}
		updates := map[string]any{"status": target, "version": withdrawal.Version + 1, "reviewer_id": identity.ActorID, "updated_at_ms": now, "on_hold_reason": request.Reason}
		if target == "on_hold" {
			updates["previous_status"] = before
		}
		if target == "paying" {
			updates["payment_lease_owner"] = fmt.Sprintf("%s:%d", identity.ActorType, identity.ActorID)
			updates["payment_lease_token"] = paymentLeaseToken
			updates["payment_lease_until"] = time.Now().Add(10 * time.Minute).Unix()
		}
		// A payment_unknown/on_hold transition ends the local payment lease.
		// Marking an already-attempted external payment as paid is a fact
		// recording operation and must remain possible after the old lease
		// expires; it must never create a second payment attempt.
		if target == "payment_unknown" || target == "on_hold" || recovery {
			updates["payment_lease_owner"] = ""
			updates["payment_lease_token"] = 0
			updates["payment_lease_until"] = 0
		}
		if target == "paid" {
			updates["payment_lease_owner"] = ""
			updates["payment_lease_token"] = 0
			updates["payment_lease_until"] = 0
		}
		result := tx.Model(&withdrawal).Where("version = ?", request.ExpectedVersion).Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("withdrawal version conflict")
		}
		if err := tx.Create(&model.AgencyWithdrawalTransition{WithdrawalID: withdrawal.ID, OperationID: operation, BeforeStatus: before, AfterStatus: target, ActorType: identity.ActorType, ActorID: identity.ActorID, Evidence: evidence, CreatedAtMS: now}).Error; err != nil {
			return err
		}
		action := "withdrawal.transition"
		after := gin.H{"status": target, "version": request.ExpectedVersion + 1}
		if recovery {
			action = "withdrawal.recover_unpaid"
			after["unpaid_evidence"] = request.UnpaidEvidence
		}
		return recordAuditTx(tx, c, identity, action, "withdrawal", strconv.FormatInt(withdrawal.ID, 10), request.Reason,
			gin.H{"status": before, "version": request.ExpectedVersion}, after)
	})
	if err != nil {
		return nil, err
	}
	response := gin.H{"status": target}
	if target == "paying" {
		response["payment_lease_token"] = strconv.FormatInt(paymentLeaseToken, 10)
		response["payment_lease_until"] = time.Now().Add(10 * time.Minute).Unix()
	}
	response["version"] = request.ExpectedVersion + 1
	return response, nil
}

type withdrawalPaidRequest struct {
	ExpectedVersion   int64        `json:"expected_version"`
	PaymentChannel    string       `json:"payment_channel"`
	PaymentLeaseToken decimalInt64 `json:"payment_lease_token"`
	PaymentReference  string       `json:"payment_reference"`
}

func (a *App) markWithdrawalPaid(c *gin.Context) {
	id, err := parseID(c.Param("id"))
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_id", "无效的提现ID", nil)
		return
	}
	identity := currentIdentity(c)
	var request withdrawalPaidRequest
	if err = c.ShouldBindJSON(&request); err != nil || strings.TrimSpace(request.PaymentReference) == "" {
		respondError(c, http.StatusBadRequest, "invalid_request", "必须提供付款凭证", nil)
		return
	}
	if request.ExpectedVersion <= 0 {
		respondError(c, http.StatusUnprocessableEntity, "expected_version_required", "必须提供当前提现版本", nil)
		return
	}
	request.PaymentChannel = strings.TrimSpace(request.PaymentChannel)
	if request.PaymentChannel == "" {
		request.PaymentChannel = "bank"
	}
	if len(request.PaymentChannel) > 64 || len(strings.TrimSpace(request.PaymentReference)) > 191 {
		respondError(c, http.StatusBadRequest, "invalid_request", "付款渠道或凭证过长", nil)
		return
	}
	response, err := a.markWithdrawalPaidState(identity, id, request, requestID(c))
	if err != nil {
		respondError(c, http.StatusConflict, "withdrawal_transition_failed", err.Error(), nil)
		return
	}
	respondOK(c, response)
}

func (a *App) markWithdrawalPaidState(identity *Identity, id int64, request withdrawalPaidRequest, operation string) (map[string]any, error) {
	if request.ExpectedVersion <= 0 || strings.TrimSpace(request.PaymentReference) == "" ||
		len(request.PaymentChannel) > 64 || len(request.PaymentReference) > 191 {
		return nil, errors.New("withdrawal payment evidence is invalid")
	}
	if request.PaymentChannel == "" {
		request.PaymentChannel = "bank"
	}
	var withdrawal model.AgencyWithdrawal
	now := time.Now().UnixMilli()
	err := model.AgencyOpsTransaction(a.db, func(tx *gorm.DB) error {
		if err := model.AgencyLockForUpdate(tx).First(&withdrawal, id).Error; err != nil {
			return err
		}
		before := withdrawal.Status
		if withdrawal.Status == "paid" && withdrawal.PaymentReference == request.PaymentReference && (withdrawal.PaymentChannel == "" || withdrawal.PaymentChannel == request.PaymentChannel) {
			return nil
		}
		if request.ExpectedVersion != withdrawal.Version {
			return errors.New("withdrawal version conflict")
		}
		if withdrawal.Status != "paying" && withdrawal.Status != "payment_unknown" &&
			!(withdrawal.Status == "on_hold" && (withdrawal.PreviousStatus == "paying" || withdrawal.PreviousStatus == "payment_unknown")) {
			return errors.New("withdrawal is not payable")
		}
		if withdrawal.Status == "paying" && withdrawal.PaymentLeaseToken != 0 {
			owner := fmt.Sprintf("%s:%d", identity.ActorType, identity.ActorID)
			if withdrawal.PaymentLeaseOwner != owner || request.PaymentLeaseToken.Int64() != withdrawal.PaymentLeaseToken || withdrawal.PaymentLeaseUntil < time.Now().Unix() {
				return errors.New("payment lease is invalid or expired")
			}
		}
		var duplicate int64
		if err := tx.Model(&model.AgencyWithdrawal{}).
			Where("payment_reference = ? AND id <> ? AND (payment_channel = ? OR payment_channel = ?)", request.PaymentReference, withdrawal.ID, request.PaymentChannel, "").
			Count(&duplicate).Error; err != nil {
			return err
		}
		if duplicate > 0 {
			return errors.New("payment reference already used")
		}
		if err := tx.Model(&model.AgencyWithdrawalPaymentReference{}).
			Where("payment_channel = ? AND payment_reference = ? AND withdrawal_id <> ?", request.PaymentChannel, request.PaymentReference, withdrawal.ID).
			Count(&duplicate).Error; err != nil {
			return err
		}
		if duplicate > 0 {
			return errors.New("payment reference already used")
		}
		if err := tx.Model(&withdrawal).Updates(map[string]any{"status": "paid", "version": withdrawal.Version + 1, "payment_channel": request.PaymentChannel, "payment_reference": request.PaymentReference, "payment_lease_owner": "", "payment_lease_token": 0, "payment_lease_until": 0, "reviewer_id": identity.ActorID, "updated_at_ms": now}).Error; err != nil {
			return err
		}
		if err := tx.Create(&model.AgencyWithdrawalPaymentReference{
			PaymentChannel: request.PaymentChannel, PaymentReference: request.PaymentReference,
			WithdrawalID: withdrawal.ID, CreatedAtMS: now,
		}).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return errors.New("payment reference already used")
			}
			return err
		}
		var balance model.AgencyCommissionBalance
		if err := model.AgencyLockForUpdate(tx).Where("agency_id = ? AND currency_code = ?", withdrawal.AgencyID, withdrawal.CurrencyCode).First(&balance).Error; err != nil {
			return err
		}
		if balance.LockedMicros < withdrawal.AmountMicros {
			return errors.New("locked balance is inconsistent")
		}
		paidMicros, err := checkedAdd(balance.PaidMicros, withdrawal.AmountMicros)
		if err != nil {
			return err
		}
		if err := tx.Model(&balance).Updates(map[string]any{"locked_micros": balance.LockedMicros - withdrawal.AmountMicros, "paid_micros": paidMicros, "version": balance.Version + 1, "updated_at_ms": now}).Error; err != nil {
			return err
		}
		return tx.Create(&model.AgencyWithdrawalTransition{WithdrawalID: withdrawal.ID, OperationID: operation, BeforeStatus: before, AfterStatus: "paid", ActorType: identity.ActorType, ActorID: identity.ActorID, Evidence: request.PaymentChannel + ":" + request.PaymentReference, CreatedAtMS: now}).Error
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": "paid", "version": withdrawal.Version + 1}, nil
}
