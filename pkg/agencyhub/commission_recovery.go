package agencyhub

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

func verifyDeferredCommission(job model.AgencyCommissionJob, source model.AgencySourceEvent, event agencycontract.BillingEvent, hash string) error {
	if source.ProcessingStatus != "facts_done" || source.SkipReason != "commission_deferred" ||
		source.EventID != event.EventID || source.SourceOperationID != event.OperationID || source.SchemaVersion != event.SchemaVersion ||
		source.JournalRevision != event.JournalRevision || source.UserID != event.UserID || source.MoneySeq != event.MoneySeq ||
		job.EventID != event.EventID || job.UserID != event.UserID || job.MoneySeq != event.MoneySeq || job.EventIndex != event.EventIndex ||
		source.PayloadHash != hash || job.PayloadHash != hash || job.Payload != source.Payload || billingPayloadHash(job.Payload) != hash {
		return errors.New("deferred commission evidence conflict")
	}
	return nil
}

// Only the fenced full worker may opt in, after the named predecessor has
// exited. One item per tick. Scan past disputes without altering their lease,
// evidence or retry state. Revisit after wrap, e.g. refund before original.
func (a *App) recoverPreviousCommission(ctx context.Context, previous string, after int64) (int64, error) {
	if !a.canConsumeDomesticCommission() || !a.config.CommissionEnabled || previous == "" || previous == a.config.InstanceID {
		return after, errors.New("commission recovery requires a distinct domestic predecessor")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var candidates []model.AgencyCommissionJob
	now := time.Now().Unix()
	err := a.db.WithContext(ctx).Select("id", "event_id", "lease_owner", "lease_token", "lease_until").
		Where("status = ? AND lease_owner = ? AND lease_until > 0 AND lease_until < ? AND id > ?", "claimed", previous, now, after).
		Order("id").Limit(1).Find(&candidates).Error
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	candidate := candidates[0]
	err = a.recoverCommissionLease(ctx, previous, candidate)
	if err != nil {
		return candidate.ID, fmt.Errorf("check job %d: %w", candidate.ID, err)
	}
	common.SysLog(fmt.Sprintf("agency commission recovered job=%d previous=%q instance=%q", candidate.ID, previous, a.config.InstanceID))
	return candidate.ID, nil
}

func (a *App) recoverCommissionLease(ctx context.Context, previous string, observed model.AgencyCommissionJob) error {
	if observed.LeaseToken <= 0 || observed.LeaseToken == math.MaxInt64 || observed.LeaseOwner != previous || observed.LeaseUntil <= 0 || observed.LeaseUntil >= time.Now().Unix() {
		return errors.New("invalid or active predecessor lease")
	}
	return model.AgencyOpsTransaction(a.db.WithContext(ctx), func(tx *gorm.DB) error {
		var job model.AgencyCommissionJob
		if err := model.AgencyLockForUpdate(tx).Where("id = ? AND status = ? AND lease_owner = ? AND lease_token = ? AND lease_until = ? AND completed_at_ms IS NULL",
			observed.ID, "claimed", previous, observed.LeaseToken, observed.LeaseUntil).Take(&job).Error; err != nil {
			return err
		}
		var event agencycontract.BillingEvent
		if job.EventID != observed.EventID || job.LeaseOwner != previous || common.UnmarshalJsonStr(job.Payload, &event) != nil || validateBillingEvent(event) != nil ||
			(event.SchemaVersion != agencycontract.SchemaVersion && event.SchemaVersion != agencycontract.ComponentSchemaVersion) ||
			event.CurrencyCode != "CNY" || event.SegmentNo != 0 || event.AgencyID == nil || *event.AgencyID <= 0 || !event.CommissionEligible ||
			len(event.CommissionSplits) != 0 || event.FinancialChargeID == "" || event.OperationID == "" || event.JournalRevision <= 0 ||
			event.OccurredAtMS <= 0 || event.MoneySeq <= 0 || event.EventCount != 1 || event.EventIndex != 0 ||
			!(event.EventType == "agency.billing_finalized" && event.CommissionAmountMicros > 0 ||
				event.EventType == "agency.billing_reversed" && event.OriginalEventID != "" && event.ReversedCommissionAmountMicros > 0) {
			return errors.New("unsupported prior commission event")
		}
		var source model.AgencySourceEvent
		if err := model.AgencyLockForUpdate(tx).Where("event_id = ?", event.EventID).Take(&source).Error; err != nil {
			return err
		}
		if err := verifyDeferredCommission(job, source, event, job.PayloadHash); err != nil {
			return err
		}
		var out model.AgencyBillingOutbox
		if err := tx.Where("event_id = ?", event.EventID).Take(&out).Error; err != nil {
			return err
		}
		if out.EventID != event.EventID || out.Payload != job.Payload || out.PayloadHash != job.PayloadHash || out.SchemaVersion != event.SchemaVersion ||
			out.UserID != event.UserID || out.OperationID != event.OperationID || out.EventKind != event.EventType || out.MoneySeq != event.MoneySeq ||
			out.EventCount != event.EventCount || out.EventIndex != event.EventIndex {
			return errors.New("commission outbox evidence conflict")
		}
		var delivery model.AgencyEventDelivery
		if err := tx.Where("event_id = ? AND status = ? AND lease_until = 0 AND processed_at IS NOT NULL", event.EventID, "done").Take(&delivery).Error; err != nil {
			return err
		}
		var n int64
		if err := tx.Model(&model.DomesticCommissionClaim{}).Where("charge_id = ?", event.FinancialChargeID).Count(&n).Error; err != nil {
			return err
		}
		if n != 0 {
			return errors.New("commission already assigned to OPS")
		}
		if err := tx.Model(&model.AgencyCommissionLedger{}).Where("event_id = ?", event.EventID).Count(&n).Error; err != nil {
			return err
		}
		if n != 0 {
			return errors.New("commission already present in Gateway ledger")
		}
		// Never leave a new claim behind on error. Authority validation,
		// posting, source receipt and lease transfer commit together.
		job.LeaseOwner, job.LeaseToken = a.config.InstanceID, max(time.Now().UnixNano(), observed.LeaseToken+1)
		if err := tx.Model(&job).Updates(map[string]any{"lease_owner": job.LeaseOwner, "lease_token": job.LeaseToken}).Error; err != nil {
			return err
		}
		return a.processCommissionJobTx(tx, &job, event, job.PayloadHash, time.Now().UnixMilli())
	})
}
