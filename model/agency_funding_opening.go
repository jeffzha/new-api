package model

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// legacyConsumedPaidQuota matches legacy invoice reconstruction: a balance
// decrease is invoiceable only to the extent supported by settled model usage.
func legacyConsumedPaidQuota(user User, totalPaidQuota int64) int64 {
	remaining := min(max(int64(user.Quota), 0), totalPaidQuota)
	return min(totalPaidQuota-remaining, max(int64(user.UsedQuota), 0))
}

// ImportAgencyOpeningFundingTx preserves verified recharge sources when an
// existing user joins an agency. The caller holds the user lock and owns the
// binding transaction. This imports provenance, not a new credit/payment event.
func ImportAgencyOpeningFundingTx(tx *gorm.DB, user User, binding AgencyUserBinding) error {
	if tx == nil || user.Id <= 0 || binding.UserID != int64(user.Id) ||
		user.BillingMode == AgencyDurableBillingMode ||
		int64(user.Quota) < -common.MaxWalletQuota || int64(user.Quota) > common.MaxWalletQuota {
		return ErrAgencyFundingUnavailable
	}
	var topups []TopUp
	if err := lockForUpdate(tx).Where("user_id = ? AND status = ?", user.Id, common.TopUpStatusSuccess).
		Order("complete_time ASC, id ASC").Limit(TopupTraceMaxUserRows + 1).Find(&topups).Error; err != nil {
		return err
	}
	if len(topups) > TopupTraceMaxUserRows {
		return ErrTopupTraceTooLarge
	}
	verified := make([]TopUp, 0, len(topups))
	totalPaid := int64(0)
	for i := range topups {
		_, _, paymentOK := invoicePaymentCents(&topups[i])
		quota, quotaOK := topups[i].settledQuota()
		if !paymentOK || !quotaOK {
			continue
		}
		source := normalizedTopUpFundingSource(&topups[i])
		if (source != "payment_self" && source != "payment_assisted") ||
			strings.TrimSpace(topups[i].TradeNo) == "" || len(topups[i].TradeNo) > 120 ||
			quota > common.MaxWalletQuota || quota > math.MaxInt64-totalPaid ||
			topups[i].CompleteTime < 0 || topups[i].CompleteTime > math.MaxInt64/1000 {
			return ErrInvoiceSourceUnavailable
		}
		totalPaid += quota
		verified = append(verified, topups[i])
	}
	consumed := legacyConsumedPaidQuota(user, totalPaid)
	paidAvailable := totalPaid - consumed
	walletAvailable := max(int64(user.Quota), 0)
	if paidAvailable > walletAvailable {
		// Manual deductions/refunds without provenance cannot be invented as
		// usage or silently converted into a new invoiceable funding history.
		return errors.New("historical recharge balance requires reconciliation before agency binding")
	}
	nonpaid, debt := walletAvailable-paidAvailable, max(-int64(user.Quota), 0)
	now := time.Now().UnixMilli()
	opening, err := common.Marshal(map[string]any{
		"quota": user.Quota, "paid": paidAvailable, "nonpaid": nonpaid, "debt": debt,
		"paid_consumed": consumed, "basis": "verified_topup_legacy_reconstruction_v1",
	})
	if err != nil {
		return err
	}
	seq := int64(len(verified))
	if nonpaid > 0 || debt > 0 {
		seq++
	}
	if err := tx.Create(&AgencyFundingAccount{UserID: int64(user.Id), PaidAvailable: paidAvailable,
		NonpaidAvailable: nonpaid, DebtQuota: debt, MoneySeq: seq, Version: 1,
		OpeningSnapshot: string(opening), UpdatedAt: now / 1000}).Error; err != nil {
		return err
	}
	runningPaid := int64(0)
	for i := range verified {
		topup := &verified[i]
		quota, _ := topup.settledQuota()
		used := min(quota, consumed)
		consumed -= used
		payment, _, _ := invoicePaymentCents(topup)
		source := normalizedTopUpFundingSource(topup)
		snapshot, err := common.Marshal(map[string]any{
			"source_kind": source, "source_id": topup.TradeNo, "actor_user_id": topup.InitiatedByUserId,
			"actual_money": payment.ActualMoney, "currency_code": payment.CurrencyCode,
			"payment_reference": payment.PaymentReference, "quota_conversion": topup.QuotaConversionSnapshot,
			"imported_consumed_quota": used, "binding_id": binding.ID,
			"allocation_basis": "legacy_reconstruction",
		})
		if err != nil {
			return err
		}
		lot := AgencyFundingLot{UserID: int64(user.Id), SourceKind: source, SourceID: topup.TradeNo,
			ActorUserID: int64(topup.InitiatedByUserId), SourceSnapshotJSON: string(snapshot),
			CompletionSource: "provisioning_import", PaidInitial: quota, PaidConsumed: used,
			PaidAvailable: quota - used, MoneySeq: int64(i + 1), Version: 1, CreatedAt: now / 1000}
		if err := tx.Create(&lot).Error; err != nil {
			return err
		}
		runningPaid += lot.PaidAvailable
		if err := tx.Create(&AgencyFundingLedger{OperationID: topup.TradeNo, EntryNo: 0,
			UserID: int64(user.Id), MoneySeq: lot.MoneySeq, SourceKind: source, LotID: &lot.ID,
			PaidDelta: lot.PaidAvailable, PaidAfter: runningPaid, CurrencyCode: payment.CurrencyCode,
			AgencyID: &binding.AgencyID, BindingID: &binding.ID, CreatedAtMS: now}).Error; err != nil {
			return err
		}
		// Keep refund provenance but do not attribute pre-binding payments to
		// the new agency or replay payment/commission delivery. Refunds that
		// require unknown legacy charge allocations still fail closed.
		if err := tx.Create(&AgencyTopupFact{SourceOperationID: topup.TradeNo, SourceID: topup.TradeNo,
			UserID: int64(user.Id), InitiatedByUserID: int64(topup.InitiatedByUserId),
			CreditedQuota: quota, PaidQuota: quota, FundingSource: source, ActualMoney: payment.ActualMoney,
			CurrencyCode: payment.CurrencyCode, PaymentReference: payment.PaymentReference,
			QuotaConversionSnapshot: topup.QuotaConversionSnapshot, CompletionSource: "provisioning_import",
			PaymentStatus: "success", OccurredAtMS: topup.CompleteTime * 1000}).Error; err != nil {
			return err
		}
	}
	if nonpaid == 0 && debt == 0 {
		return nil
	}
	operationID := fmt.Sprintf("provisioning-opening-%d", user.Id)
	var lotID *int64
	if nonpaid > 0 {
		lot := AgencyFundingLot{UserID: int64(user.Id), SourceKind: "provisioning_opening",
			SourceID: fmt.Sprintf("provisioning-%d", user.Id), CompletionSource: "provisioning",
			BonusInitial: nonpaid, BonusAvailable: nonpaid, MoneySeq: seq, Version: 1, CreatedAt: now / 1000}
		if err := tx.Create(&lot).Error; err != nil {
			return err
		}
		lotID = &lot.ID
	}
	if debt > 0 {
		if err := tx.Create(&AgencyFundingDebt{UserID: int64(user.Id), OriginOperationID: operationID,
			DebtKind: "provisioning_opening", OriginalQuota: debt, OutstandingQuota: debt, CreatedAtMS: now}).Error; err != nil {
			return err
		}
	}
	return tx.Create(&AgencyFundingLedger{OperationID: operationID, EntryNo: 0, UserID: int64(user.Id),
		MoneySeq: seq, SourceKind: "provisioning_opening", LotID: lotID, NonpaidDelta: nonpaid, DebtDelta: debt,
		PaidAfter: paidAvailable, NonpaidAfter: nonpaid, DebtAfter: debt,
		AgencyID: &binding.AgencyID, BindingID: &binding.ID, CreatedAtMS: now}).Error
}
