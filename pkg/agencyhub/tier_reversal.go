package agencyhub

import (
	"errors"
	"reflect"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// A v1 reversal reuses the original money sequence. The journal revision,
// not a new sequence or a different timestamp, orders multiple refunds.
type tierReversalState struct {
	Income   [2]model.AgencyCommissionLedger
	Balances [2]model.AgencyCommissionBalance
	Unpaid   []model.AgencyWithdrawal
}

func reviewTierReversalSnapshot(tx *gorm.DB, database string, id, user, seq int64) (TierReview, tierReversalState, error) {
	var state tierReversalState
	var d model.AgencyEventDelivery
	var target model.AgencyBillingOutbox
	var refund agencycontract.BillingEvent
	if tx.Where("id=?", id).Take(&d).Error != nil || d.Status != "retry" || d.LeaseOwner != "cn-agency-d8ace7402-worker" ||
		d.LastError != gorm.ErrRecordNotFound.Error() || d.Attempts <= 0 || d.LeaseUntil != 0 || d.LeaseToken <= 0 || d.NextRetryAt <= 0 || d.ProcessedAt != nil ||
		tx.Where("event_id=? AND user_id=? AND money_seq=?", d.EventID, user, seq).Take(&target).Error != nil ||
		common.UnmarshalJsonStr(target.Payload, &refund) != nil || refund.EventID != d.EventID || refund.OriginalEventID == "" || refund.EventType != "agency.billing_reversed" {
		return TierReview{}, state, errors.New("not a blocked legacy tier refund")
	}
	var j model.AgencyBillingJournal
	var original model.AgencyBillingOutbox
	var sale agencycontract.BillingEvent
	var done model.AgencyEventDelivery
	if tx.Where("event_id=?", refund.OriginalEventID).Take(&original).Error != nil || common.UnmarshalJsonStr(original.Payload, &sale) != nil ||
		!ordinaryPaidPair(sale) || sale.UserID != user || sale.MoneySeq != seq || sale.EventID != refund.OriginalEventID ||
		tx.Where("event_id=?", sale.EventID).Take(&done).Error != nil || done.LeaseOwner != tierRecoveryOwner || done.LeaseToken <= 0 || done.Attempts < 2 ||
		tx.Where("charge_id=? AND segment_no=0", sale.FinancialChargeID).Take(&j).Error != nil || j.UserID != user || j.CurrencyCode != "CNY" ||
		j.Version <= 0 || j.Revision <= sale.JournalRevision || j.Revision-sale.JournalRevision > 32 || j.ReversedQuota <= 0 || j.ReversedQuota > sale.ChargedTotalQuota ||
		j.CommissionQuota != sale.CommissionQuota || j.CommissionableQuota != sale.CommissionableQuota || j.SettlementCostQuota != sale.SettlementCostQuota || j.TheoreticalCommissionQuota != sale.TheoreticalCommissionQuota ||
		j.ChargedTotalQuota != sale.ChargedTotalQuota || j.PaidAllocatedQuota != sale.PaidAllocatedQuota || j.CommissionAmountMicros != sale.CommissionAmountMicros ||
		(j.Status != "reversed" && j.Status != "partially_reversed") || (j.Status == "reversed") != (j.ReversedQuota == j.ChargedTotalQuota) {
		return TierReview{}, state, errors.New("unverified original tier settlement")
	}
	if !verifyTierReceipt(tx, done, done.Attempts, sale, original) {
		return TierReview{}, state, errors.New("missing original recovery receipt")
	}
	for _, item := range []any{&model.DomesticCommissionClaim{}, &model.DomesticCommissionPlan{}, &model.AgencyCommissionJob{}, &model.AgencySourceEvent{}, &model.AgencyCommissionLedger{}, &model.AgencyUsageFact{}} {
		q := tx.Model(item).Where("event_id=?", refund.EventID)
		switch item.(type) {
		case *model.DomesticCommissionClaim, *model.DomesticCommissionPlan:
			q = tx.Model(item).Where("charge_id=?", j.ChargeID)
		}
		var n int64
		if q.Count(&n).Error != nil || n != 0 {
			return TierReview{}, state, errors.New("conflicting refund ownership or receipt")
		}
	}
	var earned []model.AgencyCommissionLedger
	if tx.Where("event_id=?", sale.EventID).Order("hierarchy_depth").Limit(3).Find(&earned).Error != nil || len(earned) != 2 {
		return TierReview{}, state, errors.New("missing original income")
	}
	copy(state.Income[:], earned)
	var before int64
	if tx.Table((model.AgencyBillingOutbox{}).TableName()+" AS o").
		Joins("LEFT JOIN "+(model.AgencyEventDelivery{}).TableName()+" AS d ON d.event_id=o.event_id").
		Joins("LEFT JOIN "+(model.AgencySourceEvent{}).TableName()+" AS s ON s.event_id=o.event_id").
		Select(`CASE WHEN count(*)=count(*) FILTER (WHERE d.status='done' AND d.lease_until=0 AND d.processed_at IS NOT NULL
 AND s.user_id=o.user_id AND s.money_seq=o.money_seq AND s.processing_status IN ('done','skipped')
 AND s.payload_hash=o.payload_hash AND s.payload=o.payload AND s.schema_version=o.schema_version AND s.source_operation_id=o.operation_id
 AND encode(sha256(convert_to(o.payload,'UTF8')),'hex')=o.payload_hash) THEN count(DISTINCT o.money_seq) ELSE -1 END`).
		Where("o.user_id=? AND o.money_seq>=1 AND o.money_seq<?", user, seq).Scan(&before).Error != nil || before != seq-1 {
		return TierReview{}, state, errors.New("prior money sequence incomplete")
	}
	// Every revision, including later pending refunds, must be present. A
	// trusted total alone cannot exclude an amount moved between beneficiaries.
	var group []model.AgencyBillingOutbox
	var ops []model.AgencyBillingOperation
	if tx.Where("user_id=? AND money_seq=?", user, seq).Order("id").Limit(34).Find(&group).Error != nil ||
		int64(len(group)) != 1+j.Revision-sale.JournalRevision || group[0].ID != original.ID ||
		tx.Where("charge_id=? AND segment_no=0 AND revision>=?", j.ChargeID, sale.JournalRevision).Order("revision").Limit(34).Find(&ops).Error != nil || len(ops) != len(group) ||
		ops[0].Operation != "finalize" || ops[0].EventCount != 1 || ops[0].Revision != sale.JournalRevision || ops[0].CommittedResult != original.Payload || ops[0].MoneySeq != seq || ops[0].OperationID != sale.OperationID ||
		original.PayloadHash != billingPayloadHash(original.Payload) || original.OperationID != sale.OperationID || original.EventKind != sale.EventType || original.SchemaVersion != sale.SchemaVersion || original.EventIndex != 0 || original.EventCount != 1 {
		return TierReview{}, state, errors.New("ambiguous refund series")
	}
	if !state.verifySeries(tx, sale, j, group, ops, target.ID) {
		return TierReview{}, state, errors.New("refund order, amount or attribution mismatch")
	}
	var affected []int64
	for i, split := range refund.CommissionSplits {
		if split.ReversedCommissionAmountMicros == 0 {
			continue
		}
		if tx.Where("agency_id=? AND currency_code='CNY'", split.AgencyID).Take(&state.Balances[i]).Error != nil {
			return TierReview{}, state, errors.New("missing beneficiary balance")
		}
		affected = append(affected, split.AgencyID)
	}
	if len(affected) > 0 && (tx.Select("id, request_no, agency_id, currency_code, amount_micros, status, version, payment_reference").Where("agency_id IN ? AND currency_code='CNY' AND status IN ?", affected, []string{"submitted", "reviewing", "approved"}).Order("id").Limit(33).Find(&state.Unpaid).Error != nil || len(state.Unpaid) > 32) {
		return TierReview{}, state, errors.New("manual withdrawal review required")
	}
	data, err := common.Marshal([]any{"tier-reversal/v1", database, user, seq, d, j.ID, j.Version, j.Revision, j.ReversedQuota, group, state})
	if err != nil {
		return TierReview{}, state, errors.New("cannot fingerprint refund review")
	}
	return TierReview{DeliveryID: d.ID, MoneySeq: seq, Attempts: d.Attempts, RetryAt: d.NextRetryAt, PriorReceipts: seq - 1 + (refund.JournalRevision - sale.JournalRevision), Evidence: billingPayloadHash(string(data)), ReadOnly: true}, state, nil
}

func (state tierReversalState) verifySeries(tx *gorm.DB, sale agencycontract.BillingEvent, j model.AgencyBillingJournal, group []model.AgencyBillingOutbox, ops []model.AgencyBillingOperation, target int64) bool {
	var cumulative [2]int64
	var previous int64
	found := false
	for i := 1; i < len(group); i++ {
		o, op := group[i], ops[i]
		var r agencycontract.BillingEvent
		if common.UnmarshalJsonStr(o.Payload, &r) != nil || validateBillingEvent(r) != nil || agencycontract.ValidateCommissionSplits(r) != nil ||
			r.EventType != "agency.billing_reversed" || r.EventID != o.EventID || r.OriginalEventID != sale.EventID || r.OperationID != "agency-reversal-"+r.EventID ||
			r.BillingStatus != "reversed" || r.OccurredAtMS <= 0 || r.JournalRevision != sale.JournalRevision+int64(i) || len(r.CommissionSplits) != 2 ||
			o.OperationID != r.OperationID || o.SchemaVersion != sale.SchemaVersion || o.EventKind != r.EventType || o.EventIndex != 0 || o.EventCount != 1 || o.PayloadHash != billingPayloadHash(o.Payload) ||
			op.Operation != "reverse" || op.Revision != r.JournalRevision || op.CommittedResult != o.Payload || op.InputHash != o.PayloadHash || op.EventCount != 1 ||
			(op.OperationID != "" && op.OperationID != r.OperationID) || (op.MoneySeq != 0 && op.MoneySeq != r.MoneySeq) {
			return false
		}
		// The producer copies the original. Only these reversal fields may differ.
		expected := sale
		expected.EventID, expected.OperationID, expected.JournalRevision, expected.OriginalEventID = r.EventID, r.OperationID, r.JournalRevision, sale.EventID
		expected.EventType, expected.BillingStatus, expected.BusinessStatus, expected.OccurredAtMS = r.EventType, r.BillingStatus, r.BusinessStatus, r.OccurredAtMS
		expected.CommissionAmountMicros, expected.ReversedCommissionAmountMicros = 0, r.ReversedCommissionAmountMicros
		if r.ReversedCommissionAmountMicros == 0 {
			expected.CommissionSkipReason = "zero_commission_refund"
		}
		expected.CommissionSplits = append([]agencycontract.CommissionSplit(nil), sale.CommissionSplits...)
		for k, split := range r.CommissionSplits {
			delta := split.ReversedCommissionAmountMicros
			if delta < 0 || delta > state.Income[k].AmountMicros-cumulative[k] {
				return false
			}
			cumulative[k] += delta
			expected.CommissionSplits[k].CommissionAmountMicros = 0
			expected.CommissionSplits[k].ReversedCommissionAmountMicros = delta
		}
		if !reflect.DeepEqual(expected, r) || previous >= j.ReversedQuota {
			return false
		}
		// Receipts omit the interim quota. Both beneficiaries must admit the
		// same strictly increasing integer watermark, not just the final total.
		low, high := previous+1, j.ReversedQuota
		if i == len(group)-1 {
			low = high
		}
		at := func(q int64) [2]int64 {
			var result [2]int64
			for k, entry := range state.Income {
				result[k] = decimal.NewFromInt(entry.AmountMicros).Mul(decimal.NewFromInt(q)).DivRound(decimal.NewFromInt(j.ChargedTotalQuota), 0).IntPart()
			}
			return result
		}
		for low < high {
			mid := low + (high-low)/2
			v := at(mid)
			if v[0] < cumulative[0] || v[1] < cumulative[1] {
				low = mid + 1
			} else {
				high = mid
			}
		}
		if at(low) != cumulative {
			return false
		}
		previous = low
		if o.ID == target {
			found = true
			continue
		}
		var d model.AgencyEventDelivery
		if tx.Where("event_id=?", r.EventID).Take(&d).Error != nil {
			return false
		}
		if !found {
			if !state.posted(tx, d, r, o) {
				return false
			}
		} else {
			if (d.Status != "pending" && d.Status != "retry") || d.LeaseUntil != 0 || d.ProcessedAt != nil {
				return false
			}
			for _, item := range []any{&model.AgencySourceEvent{}, &model.AgencyCommissionJob{}, &model.AgencyCommissionLedger{}, &model.AgencyUsageFact{}} {
				var n int64
				if tx.Model(item).Where("event_id=?", r.EventID).Count(&n).Error != nil || n != 0 {
					return false
				}
			}
		}
	}
	return found && cumulative[0]+cumulative[1] == j.ReversedCommissionQuota
}

func (state tierReversalState) posted(tx *gorm.DB, d model.AgencyEventDelivery, e agencycontract.BillingEvent, o model.AgencyBillingOutbox) bool {
	var source model.AgencySourceEvent
	var rows []model.AgencyCommissionLedger
	status := "done"
	if e.ReversedCommissionAmountMicros == 0 {
		status = "skipped"
	}
	if d.Status != "done" || d.ProcessedAt == nil || d.LeaseUntil != 0 || d.NextRetryAt != 0 || d.LastError != "" ||
		tx.Where("event_id=?", e.EventID).Take(&source).Error != nil || source.ProcessingStatus != status || source.JournalRevision != e.JournalRevision ||
		source.UserID != e.UserID || source.MoneySeq != e.MoneySeq || source.Payload != o.Payload || source.PayloadHash != o.PayloadHash || source.SourceOperationID != e.OperationID ||
		tx.Where("event_id=?", e.EventID).Order("hierarchy_depth").Limit(3).Find(&rows).Error != nil {
		return false
	}
	for i, s := range e.CommissionSplits {
		if s.ReversedCommissionAmountMicros == 0 {
			continue
		}
		if len(rows) == 0 {
			return false
		}
		r := rows[0]
		rows = rows[1:]
		if r.EntryType != "reversal" || r.AmountMicros != -s.ReversedCommissionAmountMicros || r.AgencyID != s.AgencyID || r.HierarchyDepth != s.Depth ||
			valueOrZero(r.OriginalEntryID) != state.Income[i].ID || r.UserID != e.UserID || r.CurrencyCode != "CNY" || r.BindingID != valueOrZero(e.BindingID) ||
			r.ComponentID != "default" || r.ComponentKey != model.AgencyTierComponentKey("default", s.AgencyID) {
			return false
		}
	}
	return len(rows) == 0
}

func (state tierReversalState) verify(tx *gorm.DB, d model.AgencyEventDelivery, e agencycontract.BillingEvent, o model.AgencyBillingOutbox) bool {
	var done model.AgencyEventDelivery
	if tx.Where("id=? AND event_id=? AND lease_owner=? AND lease_token=?", d.ID, e.EventID, d.LeaseOwner, d.LeaseToken).Take(&done).Error != nil ||
		done.Attempts != d.Attempts+1 || !state.posted(tx, done, e, o) {
		return false
	}
	var n int64
	if tx.Model(&model.AgencyUsageFact{}).Where("event_id=?", e.EventID).Count(&n).Error != nil || n != 0 {
		return false
	}
	for i, s := range e.CommissionSplits {
		if s.ReversedCommissionAmountMicros == 0 {
			continue
		}
		var after model.AgencyCommissionBalance
		before := state.Balances[i]
		if tx.Where("id=?", before.ID).Take(&after).Error != nil || after.AvailableMicros != before.AvailableMicros-s.ReversedCommissionAmountMicros ||
			after.ReversedMicros != before.ReversedMicros+s.ReversedCommissionAmountMicros || after.EarnedMicros != before.EarnedMicros ||
			after.PaidMicros != before.PaidMicros || after.LockedMicros != before.LockedMicros || after.Version != before.Version+1 {
			return false
		}
	}
	for _, w := range state.Unpaid {
		var after model.AgencyWithdrawal
		if tx.Where("id=?", w.ID).Take(&after).Error != nil || after.Status != "on_hold" || after.PreviousStatus != w.Status || after.Version != w.Version+1 ||
			after.RequestNo != w.RequestNo || after.PaymentReference != w.PaymentReference || after.AmountMicros != w.AmountMicros ||
			tx.Model(&model.AgencyWithdrawalTransition{}).Where("withdrawal_id=? AND evidence=? AND after_status='on_hold'", w.ID, e.EventID).Count(&n).Error != nil || n != 1 {
			return false
		}
	}
	return true
}
