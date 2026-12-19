package agencyhub

import (
	"context"
	"errors"
	"gorm.io/gorm"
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

func tierFixture(t *testing.T, missing bool) (*gorm.DB, string, agencycontract.BillingEvent, model.AgencyEventDelivery, model.AgencyBillingJournal, model.AgencySourceEvent) {
	t.Helper()
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	db := reconciliationConcurrentDB(t, "postgres")
	var name string
	require.NoError(t, db.Raw("SELECT current_database()").Scan(&name).Error)
	e := reviewExample()
	// Isolate balances from other external suites and repeated runs on this DB.
	parent, leaf := e.UserID-2, e.UserID-1
	e.AgencyID = &leaf
	e.CommissionSplits[0].AgencyID = parent
	e.CommissionSplits[1].AgencyID = leaf
	e.CommissionSplits[1].ParentAgencyID = &parent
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
	if missing {
		_, err := ReviewTierDelivery(context.Background(), db, name, d.ID, e.UserID, 2)
		require.ErrorContains(t, err, "earlier delivery")
	}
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
	return db, name, e, d, j, source
}

func TestReviewTierDeliveryPostgres(t *testing.T) {
	db, name, e, d, j, source := tierFixture(t, true)
	priorHash := source.PayloadHash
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
	require.NoError(t, db.Model(&source).Update("payload_hash", billingPayloadHash("changed")).Error)
	check("earlier delivery")
	require.NoError(t, db.Model(&source).Update("payload_hash", priorHash).Error)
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
	require.NoError(t, db.Create(&model.AgencyCommissionLedger{EventID: e.EventID, AgencyID: *e.AgencyID, AmountMicros: 29, CurrencyCode: "CNY", EntryType: "earned"}).Error)
	check("existing ownership")
}

func TestRecoverTierDeliveryPostgres(t *testing.T) {
	db, name, e, d, j, _ := tierFixture(t, false)
	ctx := context.Background()
	review, err := ReviewTierDelivery(ctx, db, name, d.ID, e.UserID, 2)
	require.NoError(t, err)
	p := TierRecovery{Database: name, UserID: e.UserID, DeliveryID: d.ID, MoneySeq: 2, Evidence: review.Evidence, ApprovedAt: time.Now().Unix()}
	t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "false")
	t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
	t.Setenv("OPS_DISTRIBUTOR_STATS_COALESCE", "true")
	t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "true")
	reject := func(x TierRecovery, stage string) {
		t.Helper()
		r, err := RecoverTierDelivery(ctx, db, x, func() bool { return true })
		require.ErrorContains(t, err, stage)
		require.Zero(t, r)
	}
	for _, change := range []func(*TierRecovery){
		func(x *TierRecovery) { x.Database += "-wrong" },
		func(x *TierRecovery) { x.UserID++ },
		func(x *TierRecovery) { x.MoneySeq++ },
		func(x *TierRecovery) { x.DeliveryID++ },
		func(x *TierRecovery) { x.Evidence = billingPayloadHash("wrong") },
		func(x *TierRecovery) { x.ApprovedAt -= 31 },
		func(x *TierRecovery) { x.RetryAt = review.RetryAt + 1 },
	} {
		x := p
		change(&x)
		reject(x, "")
	}
	// A refund holding the journal lock wins without the recovery waiting for it.
	lock := db.Begin()
	require.NoError(t, lock.Error)
	require.NoError(t, model.AgencyLockForUpdate(lock).First(&model.AgencyBillingJournal{}, j.ID).Error)
	reject(p, "original")
	require.NoError(t, lock.Rollback().Error)
	legacy := New(db, nil, Config{InstanceID: d.LeaseOwner})
	ok, _, err := legacy.claimDeliveryContext(ctx, d)
	require.NoError(t, err)
	require.True(t, ok)
	reject(p, "original")
	require.NoError(t, db.Model(&d).Updates(map[string]any{"status": "retry", "lease_until": 0}).Error)
	reject(p, "evidence")
	review, err = ReviewTierDelivery(ctx, db, name, d.ID, e.UserID, 2)
	require.NoError(t, err)
	p.Evidence = review.Evidence
	p.RetryAt = review.RetryAt
	require.NoError(t, db.Model(&j).UpdateColumn("reversed_quota", 1).Error)
	reject(p, "evidence")
	require.NoError(t, db.Model(&j).UpdateColumn("reversed_quota", 0).Error)
	// Fail after the projections and sender hooks. No done row, ledger,
	// usage, receipt or queued OPS fact may escape the outer transaction.
	var before int64
	require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&before).Error)
	const hook = "test:fail_tier_finish"
	require.NoError(t, db.Callback().Update().After("gorm:update").Register(hook, func(tx *gorm.DB) {
		m, ok := tx.Statement.Dest.(map[string]any)
		if ok && tx.Statement.Table == d.TableName() && m["status"] == "done" {
			tx.AddError(errors.New("cancel before commit"))
		}
	}))
	reject(p, "projection")
	require.NoError(t, db.Callback().Update().Remove(hook))
	checks := 0
	_, err = RecoverTierDelivery(ctx, db, p, func() bool { checks++; return checks == 1 })
	require.ErrorContains(t, err, "receipt")
	require.Equal(t, 2, checks)
	after, err := ReviewTierDelivery(ctx, db, name, d.ID, e.UserID, 2)
	require.NoError(t, err)
	require.Equal(t, review, after)
	var n int64
	require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&n).Error)
	require.Equal(t, before, n)
	type result struct {
		r   TierReceipt
		err error
	}
	ch := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() { r, err := RecoverTierDelivery(ctx, db, p, func() bool { return true }); ch <- result{r, err} }()
	}
	a, b := <-ch, <-ch
	if a.err != nil {
		a, b = b, a
	}
	require.NoError(t, a.err)
	require.Error(t, b.err)
	require.EqualValues(t, 58, a.r.CommissionMicros)
	reject(p, "original")
	ok, _, err = legacy.claimDeliveryContext(ctx, d)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Where("payload::jsonb->>'kind'='commissions' AND payload::jsonb->'record'->>'event_id'=?", e.EventID).Count(&n).Error)
	require.EqualValues(t, 2, n)
}
