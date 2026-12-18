package agencyhub

import (
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestTierLedgerReplaysAndReversesEachBeneficiaryOnce(t *testing.T) {
	a := newAgencyTestApp(t)
	parent, leaf := int64(7), int64(8)
	e := agencycontract.BillingEvent{SchemaVersion: agencycontract.SchemaVersion, EventType: "agency.billing_finalized", EventID: "tier-1", OperationID: "op-tier-1", UserID: 101, AgencyID: &leaf, OriginModelName: "chat", CurrencyCode: "CNY", CommissionEligible: true, CommissionAmountMicros: 58, ChargedTotalQuota: 14, SettlementCostQuota: 10, TheoreticalCommissionQuota: 4, PaidAllocatedQuota: 14, CommissionQuota: 4, OccurredAtMS: 1,
		CommissionSplits: []agencycontract.CommissionSplit{{AgencyID: parent, Depth: 1, CostBPS: 5000, TheoreticalQuota: 2, PaidAllocatedQuota: 2, CommissionQuota: 2, CommissionAmountMicros: 29}, {AgencyID: leaf, Depth: 2, ParentAgencyID: &parent, CostBPS: 6000, TheoreticalQuota: 2, PaidAllocatedQuota: 2, CommissionQuota: 2, CommissionAmountMicros: 29}}}
	require.NoError(t, a.ProcessBillingEvent(e))
	require.NoError(t, a.ProcessBillingEvent(e))
	var entries []model.AgencyCommissionLedger
	require.NoError(t, a.db.Where("event_id=?", e.EventID).Order("hierarchy_depth").Find(&entries).Error)
	require.Len(t, entries, 2)
	require.NotEqual(t, entries[0].ComponentKey, entries[1].ComponentKey)
	// Simulate a pre-upgrade row from an order with one nonzero tier.
	require.NoError(t, a.db.Model(&entries[0]).Update("component_key", model.AgencyComponentKey("default")).Error)
	r := e
	r.EventType = "agency.billing_reversed"
	r.OriginalEventID = e.EventID
	r.EventID = "reversed-tier"
	r.CommissionAmountMicros = 0
	r.ReversedCommissionAmountMicros = 58
	for i := range r.CommissionSplits {
		r.CommissionSplits[i].CommissionAmountMicros = 0
		r.CommissionSplits[i].ReversedCommissionAmountMicros = 29
	}
	require.NoError(t, a.ProcessBillingEvent(r))
	require.NoError(t, a.ProcessBillingEvent(r))
	r.EventID = "reversed-twice"
	require.Error(t, a.ProcessBillingEvent(r))
	for _, entry := range entries {
		var b model.AgencyCommissionBalance
		require.NoError(t, a.db.Where("agency_id=?", entry.AgencyID).Take(&b).Error)
		require.Zero(t, b.AvailableMicros)
		require.EqualValues(t, 29, b.EarnedMicros)
		require.EqualValues(t, 29, b.ReversedMicros)
		var rows []model.AgencyCommissionLedger
		require.NoError(t, a.db.Where("original_entry_id=? AND agency_id=?", entry.ID, entry.AgencyID).Find(&rows).Error)
		require.Len(t, rows, 1)
	}
}

func TestZeroTierRefundOnlyHoldsAffectedBeneficiary(t *testing.T) {
	a := newAgencyTestApp(t)
	parent, leaf := int64(7), int64(8)
	e := agencycontract.BillingEvent{SchemaVersion: agencycontract.SchemaVersion, EventType: "agency.billing_finalized", EventID: "tier-zero", OperationID: "op-tier-zero", UserID: 101, AgencyID: &leaf, OriginModelName: "chat", CurrencyCode: "CNY", CommissionEligible: true, CommissionAmountMicros: 58, ChargedTotalQuota: 13, TheoreticalCommissionQuota: 4, PaidAllocatedQuota: 13, CommissionQuota: 4, OccurredAtMS: 1,
		CommissionSplits: []agencycontract.CommissionSplit{{AgencyID: parent, Depth: 1, TheoreticalQuota: 4, CommissionQuota: 4, CommissionAmountMicros: 58}, {AgencyID: leaf, Depth: 2, ParentAgencyID: &parent}}}
	require.NoError(t, a.ProcessBillingEvent(e))
	requests := []model.AgencyWithdrawal{
		{RequestNo: "parent", AgencyID: parent, CurrencyCode: "CNY", Status: "approved", Version: 1},
		{RequestNo: "child", AgencyID: leaf, CurrencyCode: "CNY", Status: "submitted", Version: 1},
		{RequestNo: "paid", AgencyID: parent, CurrencyCode: "CNY", Status: "paid", PaymentReference: "ref-old", Version: 1},
		{RequestNo: "other", AgencyID: parent, CurrencyCode: "USD", Status: "approved", Version: 1},
	}
	require.NoError(t, a.db.Create(&requests).Error)
	e.EventType = "agency.billing_reversed"
	e.OriginalEventID = e.EventID
	e.EventID = "refund-tier-zero"
	e.OperationID = "refund-op"
	e.CommissionAmountMicros = 0
	e.ReversedCommissionAmountMicros = 58
	e.CommissionSplits[0].CommissionAmountMicros = 0
	e.CommissionSplits[0].ReversedCommissionAmountMicros = 58
	for range 2 {
		require.NoError(t, a.ProcessBillingEvent(e))
	}
	for i, status := range []string{"on_hold", "submitted", "paid", "approved"} {
		var got model.AgencyWithdrawal
		require.NoError(t, a.db.Take(&got, requests[i].ID).Error)
		assert.Equal(t, status, got.Status)
		if i == 0 {
			assert.Equal(t, "approved", got.PreviousStatus)
			assert.EqualValues(t, 2, got.Version)
		} else {
			assert.EqualValues(t, 1, got.Version)
			assert.Equal(t, requests[i].PaymentReference, got.PaymentReference)
		}
	}
	var n int64
	require.NoError(t, a.db.Model(&model.AgencyWithdrawalTransition{}).Where("evidence=?", e.EventID).Count(&n).Error)
	assert.EqualValues(t, 1, n)
	var stat model.AgencyDailyStat
	require.NoError(t, a.db.Where("agency_id=?", leaf).Take(&stat).Error)
	assert.EqualValues(t, 58, stat.ReversalMicros)
}
