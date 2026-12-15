package model

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// DomesticCommissionBatch is intentionally limited to a single pilot charge.
// A second charge on the same account requires a separate review, never a skip.
// Never print the returned billing evidence or store it in the bridge queue.
func DomesticCommissionBatch(ctx context.Context, db *gorm.DB, claim DomesticCommissionClaim, agency, token int64) ([]AgencyBillingOutbox, error) {
	if db == nil || agency <= 0 || token <= 0 || claim.UserID <= 0 || claim.EventID == "" || claim.ChargeID == "" ||
		claim.CutoverVersion <= 0 || claim.EffectiveAtMS <= 0 || !validCommissionDigest(claim.EvidenceHash) || !validCommissionDigest(claim.SourceHash) ||
		DomesticCommissionChatScope() != fmt.Sprintf("%d:%d:%d", agency, claim.UserID, token) {
		return nil, errors.New("domestic commission batch requires the exact approved scope")
	}
	var out []AgencyBillingOutbox
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var owner DomesticCommissionClaim
		if err := tx.Where("event_id = ?", claim.EventID).Take(&owner).Error; err != nil || owner != claim {
			return errors.New("commission batch does not match committed ownership")
		}
		var plan DomesticCommissionPlan
		if err := tx.Where("charge_id = ?", claim.ChargeID).Take(&plan).Error; err != nil || plan.ChargeID != claim.ChargeID ||
			plan.UserID != claim.UserID || plan.AgencyID != agency || plan.EvidenceHash != claim.EvidenceHash ||
			plan.CutoverVersion != claim.CutoverVersion || plan.EffectiveAtMS != claim.EffectiveAtMS {
			return errors.New("commission batch review mismatch")
		}
		var journal AgencyBillingJournal
		var snapshot agencycontract.PricingSnapshot
		if err := tx.Where("charge_id = ? AND segment_no = 0", claim.ChargeID).Take(&journal).Error; err != nil ||
			journal.UserID != claim.UserID || journal.TokenID == nil || *journal.TokenID != token || journal.CurrencyCode != "CNY" ||
			(journal.Status != "finalized" && journal.Status != "partially_reversed" && journal.Status != "reversed") ||
			common.UnmarshalJsonStr(journal.PricingSnapshot, &snapshot) != nil || snapshot.FinancialChargeID != claim.ChargeID ||
			snapshot.UserID != claim.UserID || snapshot.TokenID != token || snapshot.AgencyID != agency || snapshot.BindingID <= 0 ||
			!snapshot.CommissionEligible || snapshot.CurrencyCode != "CNY" || len(snapshot.Hierarchy) > 1 {
			return errors.New("commission batch frozen source mismatch")
		}
		var account AgencyFundingAccount
		if err := tx.Where("user_id = ?", claim.UserID).Take(&account).Error; err != nil || account.ReconcileBlocked || account.MoneySeq <= 0 || account.MoneySeq > 64 {
			return errors.New("commission batch funding requires review")
		}
		if err := tx.Where("user_id = ?", claim.UserID).Order("money_seq, event_index").Limit(65).Find(&out).Error; err != nil {
			return err
		}
		if int64(len(out)) != account.MoneySeq {
			return errors.New("commission batch incomplete")
		}
		return checkDomesticTimeline(tx, claim, plan, journal, snapshot, out, false)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func checkDomesticTimeline(tx *gorm.DB, claim DomesticCommissionClaim, plan DomesticCommissionPlan, journal AgencyBillingJournal, snapshot agencycontract.PricingSnapshot, rows []AgencyBillingOutbox, beforeSettlement bool) error {
	var revision, reversed, earned int64
	var selected []string
	var size int
	for i, row := range rows {
		size += len(row.Payload)
		var e agencycontract.BillingEvent
		if len(row.Payload) > 65536 || size > 256<<10 || row.UserID != claim.UserID || row.MoneySeq != int64(i+1) ||
			AgencyComponentKey(row.Payload) != row.PayloadHash || common.UnmarshalJsonStr(row.Payload, &e) != nil ||
			e.SchemaVersion != row.SchemaVersion || e.EventType != row.EventKind || e.EventID == "" || e.EventID != row.EventID ||
			e.OperationID == "" || e.OperationID != row.OperationID || e.EventCount != 1 || row.EventCount != 1 || row.EventIndex != 0 ||
			e.EventIndex != 0 || e.SegmentNo != 0 || e.MoneySeq != row.MoneySeq || e.UserID != row.UserID || e.CurrencyCode != "CNY" ||
			e.AgencyID == nil || *e.AgencyID != plan.AgencyID || e.BindingID == nil || *e.BindingID != snapshot.BindingID ||
			len(e.CommissionSplits) != 0 || agencycontract.ValidateBillingComponents(e) != nil {
			return errors.New("commission batch event integrity failure")
		}
		if e.EventType == "agency.topup_completed" && revision == 0 {
			var fact AgencyTopupFact
			if err := tx.Where("source_operation_id = ?", e.OperationID).Take(&fact).Error; err != nil ||
				e.SchemaVersion != agencycontract.SchemaVersion || e.FinancialChargeID != e.OperationID || e.EventID != "agency-topup-"+e.OperationID ||
				e.CommissionEligible || e.CommissionAmountMicros != 0 || e.OriginalEventID != "" || e.JournalRevision != 1 || e.BillingStatus != "funded" || e.BusinessStatus != "success" ||
				fact.UserID != e.UserID || fact.SourceOperationID != e.OperationID || fact.AgencyID == nil || *fact.AgencyID != plan.AgencyID ||
				fact.BindingID == nil || *fact.BindingID != snapshot.BindingID || fact.PaymentStatus != "success" || fact.CompletionSource != "payment_callback" ||
				fact.PaidQuota <= 0 || fact.RefundedQuota != 0 || fact.ExpiredQuota != 0 || fact.CurrencyCode != "CNY" || fact.OccurredAtMS != e.OccurredAtMS {
				return errors.New("commission batch funding source mismatch")
			}
			payment, err := (TopupPaymentSnapshot{ActualMoney: fact.ActualMoney, CurrencyCode: fact.CurrencyCode, PaymentReference: fact.PaymentReference}).normalized()
			if err != nil || payment.ActualMoney == "" || payment.ActualMoney == "0" {
				return errors.New("commission batch needs verified payment")
			}
			var entry AgencyFundingLedger
			if err := tx.Where("operation_id = ? AND entry_no = 0", e.OperationID).Take(&entry).Error; err != nil ||
				entry.UserID != e.UserID || entry.MoneySeq != e.MoneySeq || entry.SourceKind != fact.FundingSource || entry.LotID == nil ||
				entry.PaidDelta != fact.PaidQuota || entry.NonpaidDelta != fact.BonusQuota || entry.DebtDelta != 0 || entry.CurrencyCode != "CNY" {
				return errors.New("commission batch funding ledger mismatch")
			}
			continue
		}
		revision++
		if i == 0 || e.JournalRevision != revision || e.FinancialChargeID != claim.ChargeID || e.TokenID == nil || *e.TokenID != snapshot.TokenID {
			return errors.New("commission batch mixed or missing source operations")
		}
		var operation string
		switch {
		case earned == 0 && e.EventType == "agency.billing_reserved" && e.SchemaVersion == agencycontract.SchemaVersion && !e.CommissionEligible && e.OriginalEventID == "":
			operation = "reserve"
		case revision > 1 && earned == 0 && e.EventType == "agency.billing_finalized" && e.EventID == claim.EventID && row.PayloadHash == claim.SourceHash &&
			e.SchemaVersion == agencycontract.ComponentSchemaVersion && e.OriginalEventID == "" && e.FinancialFinal && e.BusinessStatus == "success" &&
			e.BillingStatus == "finalized" && e.Endpoint == "/v1/chat/completions" && e.CommissionEligible && e.CommissionAmountMicros > 0 &&
			e.CommissionAmountMicros == journal.CommissionAmountMicros && e.PaidAllocatedQuota > 0 && e.PaidAllocatedQuota == journal.PaidAllocatedQuota &&
			e.OccurredAtMS >= plan.EffectiveAtMS && e.OccurredAtMS < plan.ExpiresAtMS:
			operation, earned = "finalize", e.CommissionAmountMicros
		case earned > 0 && e.EventType == "agency.billing_reversed" && e.OriginalEventID == claim.EventID && e.SchemaVersion == agencycontract.ComponentSchemaVersion &&
			e.ReversedCommissionAmountMicros >= 0 && e.ReversedCommissionAmountMicros <= earned-reversed:
			operation = "reverse"
			reversed += e.ReversedCommissionAmountMicros
		default:
			return errors.New("commission batch unexpected event")
		}
		if operation != "reserve" {
			selected = append(selected, e.EventID)
		}
		var op AgencyBillingOperation
		if err := tx.Where("charge_id = ? AND segment_no = 0 AND revision = ? AND operation = ?", claim.ChargeID, revision, operation).Take(&op).Error; err != nil ||
			op.CommittedResult != row.Payload || op.OperationID != e.OperationID || op.MoneySeq != e.MoneySeq || op.EventCount != 1 {
			return errors.New("commission batch operation not confirmed")
		}
	}
	if beforeSettlement {
		if earned != 0 || revision != journal.Revision {
			return errors.New("commission preview must end before settlement")
		}
		return nil
	}
	if earned == 0 || revision != journal.Revision {
		return errors.New("commission batch missing settlement or refund")
	}
	for _, table := range []any{&AgencyCommissionLedger{}, &AgencyCommissionJob{}} {
		var count int64
		if err := tx.Model(table).Where("event_id IN ?", selected).Count(&count).Error; err != nil || count != 0 {
			return errors.New("commission batch legacy projection requires review")
		}
	}
	return nil
}
