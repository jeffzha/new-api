package agencyhub

import (
	"context"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/stretchr/testify/require"
)

func reviewExample() agencycontract.BillingEvent {
	parent, leaf, binding := int64(7), int64(8), int64(77)
	return agencycontract.BillingEvent{
		UserID: time.Now().UnixNano(), EventID: common.GetUUID(), OperationID: common.GetUUID(), FinancialChargeID: common.GetUUID(),
		AgencyID: &leaf, BindingID: &binding, SchemaVersion: agencycontract.SchemaVersion, CurrencyCode: "CNY", EventType: "agency.billing_finalized",
		JournalRevision: 1, MoneySeq: 2, EventCount: 1, OccurredAtMS: 123, BusinessStatus: "success", BillingStatus: "finalized", FinancialFinal: true,
		CommissionEligible: true, CommissionAmountMicros: 58, ChargedTotalQuota: 13, PaidAllocatedQuota: 13, CommissionableQuota: 13, SettlementCostQuota: 9,
		TheoreticalCommissionQuota: 4, CommissionQuota: 4, CommissionSplits: []agencycontract.CommissionSplit{
			{AgencyID: parent, Depth: 1, TheoreticalQuota: 2, CommissionQuota: 2, CommissionAmountMicros: 29},
			{AgencyID: leaf, ParentAgencyID: &parent, Depth: 2, TheoreticalQuota: 2, CommissionQuota: 2, CommissionAmountMicros: 29},
		},
	}
}

func TestReviewTierDeliveryRejectsOtherFundingAndIdentity(t *testing.T) {
	require.True(t, ordinaryPaidPair(reviewExample()))
	for _, change := range []func(*agencycontract.BillingEvent){
		func(e *agencycontract.BillingEvent) { e.PaidAllocatedQuota--; e.NonpaidAllocatedQuota++ },
		func(e *agencycontract.BillingEvent) { e.PaidAllocatedQuota--; e.DebtAllocatedQuota++ },
		func(e *agencycontract.BillingEvent) { e.CommissionSplits[1].ParentAgencyID = e.AgencyID },
		func(e *agencycontract.BillingEvent) { e.CommissionSplits[1].CommissionAmountMicros++ },
		func(e *agencycontract.BillingEvent) { e.CurrencyCode = "USD" },
		func(e *agencycontract.BillingEvent) { e.EventType = "agency.billing_reversed" },
		func(e *agencycontract.BillingEvent) { e.CommissionSplits = nil },
	} {
		e := reviewExample()
		change(&e)
		require.False(t, ordinaryPaidPair(e))
	}
}

func TestReviewTierDeliveryPostgres(t *testing.T) {
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	db := reconciliationConcurrentDB(t, "postgres")
	var name string
	require.NoError(t, db.Raw("SELECT current_database()").Scan(&name).Error)
	e := reviewExample()
	raw, err := common.Marshal(e)
	require.NoError(t, err)
	o := model.AgencyBillingOutbox{
		EventID: e.EventID, OperationID: e.OperationID, EventKind: e.EventType, UserID: e.UserID, MoneySeq: 2,
		EventCount: 1, SchemaVersion: e.SchemaVersion, Payload: string(raw),
		PayloadHash: billingPayloadHash(string(raw)),
	}
	j := model.AgencyBillingJournal{
		ChargeID: e.FinancialChargeID, UserID: e.UserID, Revision: 1, Version: 1, CurrencyCode: "CNY",
		Status: "finalized", BusinessStatus: "success", ChargedTotalQuota: 13, PaidAllocatedQuota: 13,
		CommissionableQuota: 13, SettlementCostQuota: 9, CommissionAmountMicros: 58, TheoreticalCommissionQuota: 4,
		CommissionQuota: 4,
	}
	op := model.AgencyBillingOperation{
		ChargeID: j.ChargeID, OperationID: e.OperationID, Revision: 1, Operation: "finalize",
		InputHash: o.PayloadHash, CommittedResult: o.Payload, MoneySeq: 2, EventCount: 1,
	}
	d := model.AgencyEventDelivery{
		EventID: e.EventID, Status: "retry", LeaseOwner: "cn-agency-d8ace7402-worker", LeaseToken: 11, Attempts: 2,
		NextRetryAt: 123,
		LastError:   `duplicate key value violates unique constraint "uidx_agency_commission_component_key" (SQLSTATE 23505)`,
	}
	for _, row := range []any{&j, &op, &o, &d} {
		require.NoError(t, db.Create(row).Error)
	}
	check := func(want string) TierReview {
		r, err := ReviewTierDelivery(context.Background(), db, name, d.ID, e.UserID, 2)
		if want != "" {
			require.ErrorContains(t, err, want)
			require.Zero(t, r)
		} else {
			require.NoError(t, err)
			require.True(t, r.ReadOnly)
			require.EqualValues(t, 1, r.PriorReceipts)
		}
		return r
	}
	check("earlier delivery")
	p := model.AgencyBillingOutbox{
		EventID: common.GetUUID(), OperationID: common.GetUUID(), EventKind: "agency.billing_reserved",
		SchemaVersion: e.SchemaVersion, UserID: e.UserID, MoneySeq: 1, EventCount: 1, Payload: "{}",
		PayloadHash: billingPayloadHash("{}"),
	}
	at := int64(3)
	source := model.AgencySourceEvent{
		EventID: p.EventID, SourceOperationID: p.OperationID, SchemaVersion: p.SchemaVersion, UserID: p.UserID,
		MoneySeq: 1, ProcessingStatus: "done", PayloadHash: p.PayloadHash, Payload: p.Payload,
	}
	for _, row := range []any{&p, &model.AgencyEventDelivery{EventID: p.EventID, Status: "done", ProcessedAt: &at}, &source} {
		require.NoError(t, db.Create(row).Error)
	}
	require.NoError(t, db.Model(&source).Update("payload_hash", billingPayloadHash("changed")).Error)
	check("earlier delivery")
	require.NoError(t, db.Model(&source).Update("payload_hash", p.PayloadHash).Error)
	one := check("")
	require.Equal(t, one, check(""))
	require.NoError(t, db.Model(&d).Update("lease_token", 12).Error)
	require.NotEqual(t, one.Evidence, check("").Evidence)
	require.NoError(t, db.Model(&d).Update("lease_until", 123).Error)
	check("unleased")
	require.NoError(t, db.Model(&d).Update("lease_until", 0).Error)
	require.NoError(t, db.Model(&j).Update("reversed_quota", 1).Error)
	check("refunded")
	require.NoError(t, db.Model(&j).Update("reversed_quota", 0).Error)
	require.NoError(t, db.Create(&model.AgencyCommissionLedger{EventID: e.EventID, AgencyID: 7, AmountMicros: 29, CurrencyCode: "CNY", EntryType: "earned"}).Error)
	check("existing ownership")
}
