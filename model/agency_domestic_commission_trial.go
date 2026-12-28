package model

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// v2 reviews one closed, purely nonpaid trial before the first paid callback.
// The extra proofs pin the original first event and the entire four-event history.
// Never reconstruct, renumber, claim or discard any historical event.
func (p DomesticAutoPolicy) FundingSequence() int64 {
	if p.TrialHash != "" {
		return 5
	}
	return 1
}

func (p DomesticAutoPolicy) trialUsage(tx *gorm.DB, rows []AgencyBillingOutbox) (int64, error) {
	if p.TrialHash == "" {
		return 0, nil
	}
	invalid := errors.New("unverified domestic nonpaid trial history")
	if len(rows) < 5 || rows[0].PayloadHash != p.FirstHash || rows[4].PayloadHash != p.Funding || rows[4].EventKind != "agency.topup_completed" {
		return 0, invalid
	}
	var hashes strings.Builder
	var charge string
	var used, available, grant int64
	var events []string
	for i, kind := range []string{"agency.funding_adjusted", "agency.billing_reserved", "agency.billing_finalized", "agency.funding_adjusted"} {
		row := rows[i]
		var e agencycontract.BillingEvent
		if row.MoneySeq != int64(i+1) || row.EventKind != kind || row.UserID != p.User || row.EventCount != 1 || row.EventIndex != 0 || len(row.Payload) > 65536 || AgencyComponentKey(row.Payload) != row.PayloadHash || common.UnmarshalJsonStr(row.Payload, &e) != nil ||
			e.EventID == "" || e.EventID != row.EventID || e.OperationID == "" || e.OperationID != row.OperationID || e.SchemaVersion != agencycontract.SchemaVersion || row.SchemaVersion != e.SchemaVersion || e.EventType != kind || e.MoneySeq != row.MoneySeq || e.EventCount != 1 || e.EventIndex != 0 || e.SegmentNo != 0 || e.OriginalEventID != "" || e.UserID != p.User || e.AgencyID == nil || *e.AgencyID != p.Agency || e.BindingID == nil || *e.BindingID != p.Binding ||
			e.CommissionQuota != 0 || e.CommissionAmountMicros != 0 || e.ReversedCommissionAmountMicros != 0 || e.PaidAllocatedQuota != 0 || e.DebtAllocatedQuota != 0 || len(e.CommissionSplits) != 0 || len(e.Components) != 0 {
			return 0, invalid
		}
		hashes.WriteString(row.PayloadHash)
		events = append(events, e.EventID)
		var entry AgencyFundingLedger
		if err := tx.Where("operation_id = ? AND entry_no = 0", row.OperationID).Take(&entry).Error; err != nil || entry.UserID != p.User || entry.MoneySeq != row.MoneySeq || entry.PaidDelta != 0 || entry.DebtDelta != 0 || entry.PaidAfter != 0 || entry.DebtAfter != 0 || entry.NonpaidAfter < 0 || entry.NonpaidDelta != entry.NonpaidAfter-available {
			return 0, invalid
		}
		available = entry.NonpaidAfter
		if i == 0 {
			grant = available
		}
		if i == 3 && (used > grant || grant-used != -entry.NonpaidDelta) {
			return 0, invalid
		}
		if i == 0 || i == 3 {
			if e.CommissionEligible || e.FinancialFinal || e.FinancialChargeID != row.OperationID || e.JournalRevision != 1 || e.BusinessStatus != "admin_adjustment" || entry.SourceKind != e.BusinessStatus || e.BillingStatus != "funding_adjusted" || e.TokenID != nil || e.ChargedTotalQuota != 0 || i == 0 && available <= 0 || i == 3 && (available != 0 || entry.NonpaidDelta >= 0) {
				return 0, invalid
			}
			continue
		}
		if e.TokenID == nil || *e.TokenID != p.Token || e.CurrencyCode != "CNY" || e.JournalRevision != int64(i) || e.FinancialChargeID == "" {
			return 0, invalid
		}
		operation := "reserve"
		if i == 1 {
			charge = e.FinancialChargeID
			if e.BillingStatus != "reserved" || e.FinancialFinal || e.CommissionEligible || entry.NonpaidDelta >= 0 || entry.SourceKind != "billing_reserve" {
				return 0, invalid
			}
		} else {
			operation = "finalize"
			used = e.ChargedTotalQuota
			if charge != e.FinancialChargeID || !e.FinancialFinal || e.BillingStatus != "finalized" || e.BusinessStatus != "success" || used <= 0 || used != e.NonpaidAllocatedQuota || entry.SourceKind != "billing_finalize" {
				return 0, invalid
			}
		}
		var op AgencyBillingOperation
		if err := tx.Where("charge_id=? AND segment_no=0 AND revision=? AND operation=?", charge, i, operation).Take(&op).Error; err != nil || op.CommittedResult != row.Payload || op.OperationID != row.OperationID || op.MoneySeq != row.MoneySeq || op.EventCount != 1 {
			return 0, invalid
		}
	}
	if AgencyComponentKey(hashes.String()) != p.TrialHash {
		return 0, invalid
	}
	var journal AgencyBillingJournal
	if err := tx.Where("charge_id=? AND segment_no=0", charge).Take(&journal).Error; err != nil || journal.UserID != p.User || journal.TokenID == nil || *journal.TokenID != p.Token || journal.Status != "finalized" || journal.CurrencyCode != "CNY" || journal.Revision != 2 || journal.PaidAllocatedQuota != 0 || journal.ReversedQuota != 0 || journal.ChargedTotalQuota != used || journal.CommissionAmountMicros != 0 || journal.CommissionQuota != 0 {
		return 0, invalid
	}
	for _, table := range []any{&DomesticCommissionClaim{}, &AgencyCommissionLedger{}, &AgencyCommissionJob{}} {
		var n int64
		if err := tx.Model(table).Where("event_id IN ?", events).Count(&n).Error; err != nil || n != 0 {
			return 0, invalid
		}
	}
	var n int64
	if err := tx.Model(&DomesticCommissionPlan{}).Where("charge_id=?", charge).Count(&n).Error; err != nil || n != 0 {
		return 0, invalid
	}
	return used, nil
}
