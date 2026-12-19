package service

import (
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/pkg/agencyhub"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestTierRefundBeforeHubReceiptAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			db, _, user := agencyCommandAtomicFixture(t, dialect)
			if dialect == "sqlite" {
				var version string
				require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
				t.Log("SQLite", version)
			}
			hub := agencyhub.New(db, db, agencyhub.Config{FactProjectionEnabled: true, CommissionEnabled: true, InstanceID: "tier-test", KeepSelectedConsumer: true})
			parent, leaf := int64(7), int64(8)
			now := time.Now().UnixMilli()
			e := agencycontract.BillingEvent{
				SchemaVersion: agencycontract.SchemaVersion, EventID: "tier-final", OperationID: "tier-op",
				FinancialChargeID: "tier-charge", JournalRevision: 1, EventCount: 1, EventType: "agency.billing_finalized",
				OccurredAtMS: now, UserID: int64(user.Id), AgencyID: &leaf, CurrencyCode: "CNY", OriginModelName: "chat",
				ChargedTotalQuota: 13, PaidAllocatedQuota: 13, CommissionableQuota: 13, CommissionEligible: true,
				CommissionQuota: 4, TheoreticalCommissionQuota: 4, CommissionAmountMicros: 58,
				CommissionSplits: []agencycontract.CommissionSplit{
					{AgencyID: parent, Depth: 1, TheoreticalQuota: 2, CommissionQuota: 2, CommissionAmountMicros: 29},
					{AgencyID: leaf, ParentAgencyID: &parent, Depth: 2, TheoreticalQuota: 2, CommissionQuota: 2, CommissionAmountMicros: 29},
				},
			}
			data, err := common.Marshal(e)
			require.NoError(t, err)
			hash, err := agencycontract.CanonicalHash(e)
			require.NoError(t, err)
			journal := model.AgencyBillingJournal{ChargeID: e.FinancialChargeID, UserID: e.UserID, ChargedTotalQuota: 13, CommissionAmountMicros: 58, Status: "finalized", CurrencyCode: "CNY", Revision: 1, Version: 1}
			require.NoError(t, db.Create(&journal).Error)
			op := model.AgencyBillingOperation{ChargeID: journal.ChargeID, Revision: 1, Operation: "finalize", CommittedResult: string(data), EventCount: 1, OperationID: e.OperationID}
			require.NoError(t, db.Create(&op).Error)
			out := model.AgencyBillingOutbox{EventID: e.EventID, OperationID: e.OperationID, EventCount: 1, EventKind: e.EventType, UserID: e.UserID, Payload: string(data), PayloadHash: hash, SchemaVersion: e.SchemaVersion, CreatedAtMS: now}
			require.NoError(t, db.Create(&out).Error)
			require.NoError(t, db.Create(&model.AgencyEventDelivery{EventID: e.EventID, Status: "pending", NextRetryAt: 1, CreatedAt: 1}).Error)
			refund := func(quota int64) error {
				return RecordAgencyRefundByReferenceTx(db, e.EventID, e.FinancialChargeID, quota, "fixture-refund")
			}
			require.NoError(t, db.Model(&out).Update("payload_hash", "wrong").Error)
			require.ErrorContains(t, refund(5), "receipt mismatch")
			require.NoError(t, db.Model(&out).Update("payload_hash", hash).Error)
			// Two times round(29*5/13) is 22, and at 6/13 two times 13 is 26, not round(58*6/13)=27.
			require.NoError(t, refund(5))
			require.NoError(t, RecordAgencyRefundByReferenceTx(db, "", e.FinancialChargeID, 1, "fixture-chargeback"))
			require.NoError(t, db.Take(&journal, journal.ID).Error)
			assert.EqualValues(t, 26, journal.ReversedCommissionQuota)
			require.NoError(t, db.Model(&journal).Update("reversed_commission_quota", 27).Error)
			require.ErrorContains(t, refund(7), "requires reconciliation")
			require.NoError(t, db.Model(&journal).Update("reversed_commission_quota", 26).Error)
			require.NoError(t, refund(7))
			require.NoError(t, refund(7))
			var events []model.AgencyBillingOperation
			require.NoError(t, db.Where("charge_id=? AND operation=?", e.FinancialChargeID, "reverse").Order("revision").Find(&events).Error)
			require.Len(t, events, 3)
			for i, amount := range []int64{22, 4, 32} {
				var r agencycontract.BillingEvent
				require.NoError(t, common.Unmarshal([]byte(events[i].CommittedResult), &r))
				assert.Equal(t, amount, r.ReversedCommissionAmountMicros)
				require.NoError(t, agencycontract.ValidateCommissionSplits(r))
			}
			for range 2 {
				require.NoError(t, hub.RunConsumerOnce(t.Context(), 20))
			}
			var receipts int64
			require.NoError(t, db.Model(&model.AgencySourceEvent{}).Where("user_id=? AND processing_status='done'", e.UserID).Count(&receipts).Error)
			assert.EqualValues(t, 4, receipts)
			var stat model.AgencyDailyStat
			require.NoError(t, db.Where("agency_id=?", leaf).Take(&stat).Error)
			assert.EqualValues(t, 1, stat.Calls)
			assert.EqualValues(t, 58, stat.CommissionMicros)
			assert.EqualValues(t, 58, stat.ReversalMicros)
			var balances []model.AgencyCommissionBalance
			require.NoError(t, db.Where("agency_id IN ?", []int64{parent, leaf}).Find(&balances).Error)
			require.Len(t, balances, 2)
			for _, b := range balances {
				assert.EqualValues(t, 29, b.EarnedMicros)
				assert.EqualValues(t, 29, b.ReversedMicros)
				assert.Zero(t, b.AvailableMicros)
			}
		})
	}
}

func TestTieredReversalRetainsZeroBeneficiary(t *testing.T) {
	original := agencycontract.BillingEvent{
		EventType: "agency.billing_finalized", ChargedTotalQuota: 7656, CommissionAmountMicros: 10760,
		CommissionSplits: []agencycontract.CommissionSplit{
			{AgencyID: 7, Depth: 1, CommissionAmountMicros: 10760},
			{AgencyID: 8, Depth: 2},
		},
	}
	parts, amount, err := buildTieredReversalSplits(original, 0, 7656, 0)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	assert.EqualValues(t, 10760, amount)
	assert.EqualValues(t, 10760, parts[0].ReversedCommissionAmountMicros)
	assert.Zero(t, parts[1].ReversedCommissionAmountMicros)
	assert.EqualValues(t, 10760, original.CommissionSplits[0].CommissionAmountMicros)
}

func TestRecoverTierReversalPostgres(t *testing.T) {
	dsn := os.Getenv("AGENCY_HUB_TEST_POSTGRES_DSN")
	if os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" || dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(4)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(t, model.MigrateAgency(db))
	var name string
	require.NoError(t, db.Raw("SELECT current_database()").Scan(&name).Error)
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "false")
	t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
	t.Setenv("OPS_DISTRIBUTOR_STATS_COALESCE", "true")
	t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "true")
	user := time.Now().UnixNano()
	parent, leaf, binding := user-2, user-1, user-3
	e := agencycontract.BillingEvent{EventID: common.GetUUID(), FinancialChargeID: common.GetUUID(), OperationID: common.GetUUID(), UserID: user,
		SchemaVersion: agencycontract.SchemaVersion, EventType: "agency.billing_finalized", JournalRevision: 1, EventCount: 1, MoneySeq: 1,
		AgencyID: &leaf, BindingID: &binding, OccurredAtMS: time.Now().UnixMilli(), OriginModelName: "fixture", CurrencyCode: "CNY", BusinessStatus: "success", BillingStatus: "finalized", FinancialFinal: true,
		CommissionEligible: true, ChargedTotalQuota: 13, CommissionableQuota: 13, PaidAllocatedQuota: 13, CommissionQuota: 4, TheoreticalCommissionQuota: 4, CommissionAmountMicros: 58,
		CommissionSplits: []agencycontract.CommissionSplit{{AgencyID: parent, Depth: 1, TheoreticalQuota: 2, CommissionQuota: 2, CommissionAmountMicros: 29}, {AgencyID: leaf, ParentAgencyID: &parent, Depth: 2, TheoreticalQuota: 2, CommissionQuota: 2, CommissionAmountMicros: 29}}}
	data, err := common.Marshal(e)
	require.NoError(t, err)
	hash, err := agencycontract.CanonicalHash(e)
	require.NoError(t, err)
	j := model.AgencyBillingJournal{ChargeID: e.FinancialChargeID, UserID: user, ChargedTotalQuota: 13, CommissionableQuota: 13, PaidAllocatedQuota: 13, CommissionQuota: 4, TheoreticalCommissionQuota: 4, CommissionAmountMicros: 58, Status: "finalized", CurrencyCode: "CNY", Revision: 1, Version: 1}
	op := model.AgencyBillingOperation{ChargeID: j.ChargeID, Revision: 1, Operation: "finalize", InputHash: hash, CommittedResult: string(data), EventCount: 1, OperationID: e.OperationID, MoneySeq: 1}
	out := model.AgencyBillingOutbox{EventID: e.EventID, OperationID: e.OperationID, EventCount: 1, EventKind: e.EventType, UserID: user, MoneySeq: 1, Payload: string(data), PayloadHash: hash, SchemaVersion: e.SchemaVersion}
	const owner = "cn-agency-d8ace7402-worker"
	d := model.AgencyEventDelivery{EventID: e.EventID, Status: "retry", LeaseOwner: owner, LeaseToken: 12, Attempts: 1, NextRetryAt: 1, LastError: `unique constraint "uidx_agency_commission_component_key" (SQLSTATE 23505)`}
	for _, item := range []any{&j, &op, &out, &d} {
		require.NoError(t, db.Create(item).Error)
	}
	ctx := t.Context()
	live := func() bool { return true }
	obs, err := agencyhub.ReviewTierDelivery(ctx, db, name, d.ID, user, 1)
	require.NoError(t, err)
	scope := agencyhub.TierRecovery{Database: name, DeliveryID: d.ID, UserID: user, MoneySeq: 1, Evidence: obs.Evidence, ApprovedAt: time.Now().Unix()}
	_, err = agencyhub.RecoverTierDelivery(ctx, db, scope, live)
	require.NoError(t, err)
	for _, status := range []string{"submitted", "approved", "payment_unknown", "paying", "paid"} {
		w := model.AgencyWithdrawal{AgencyID: parent, Status: status, CurrencyCode: "CNY", RequestNo: common.GetUUID(), Version: 1}
		if status == "paid" {
			w.PaymentReference = "fixture-reference"
		}
		require.NoError(t, db.Create(&w).Error)
	}
	// Real production-format producer: several partial refunds arrive before
	// the legacy worker can read any. All retain the original money sequence.
	var ids []int64
	for i, quota := range []int64{5, 1, 7} {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			return RecordAgencyRefundByReferenceTx(tx, e.EventID, j.ChargeID, quota, "fixture")
		}))
		var row model.AgencyBillingOutbox
		require.NoError(t, db.Where("user_id=? AND event_kind=?", user, "agency.billing_reversed").Order("id desc").Take(&row).Error)
		var target model.AgencyEventDelivery
		require.NoError(t, db.Where("event_id=?", row.EventID).Take(&target).Error)
		require.NoError(t, db.Model(&target).Updates(map[string]any{"lease_owner": owner, "status": "retry", "lease_token": 100 + i, "attempts": 1, "last_error": "record not found", "next_retry_at": 1}).Error)
		ids = append(ids, target.ID)
	}
	_, err = agencyhub.ReviewTierReversal(ctx, db, name, ids[1], user, 1)
	require.Error(t, err)
	// Move one micro between beneficiaries and offset it in the next
	// revision. Even consistent operation/outbox hashes and totals cannot
	// make these interim splits possible for the same cumulative refund.
	var originals []model.AgencyBillingOutbox
	require.NoError(t, db.Where("user_id=? AND event_kind=?", user, "agency.billing_reversed").Order("id").Find(&originals).Error)
	require.Len(t, originals, 3)
	write := func(row model.AgencyBillingOutbox, revision int64) {
		require.NoError(t, db.Model(&row).Updates(map[string]any{"payload": row.Payload, "payload_hash": row.PayloadHash}).Error)
		require.NoError(t, db.Model(&model.AgencyBillingOperation{}).Where("charge_id=? AND revision=?", j.ChargeID, revision).Updates(map[string]any{"committed_result": row.Payload, "input_hash": row.PayloadHash}).Error)
	}
	for i, shift := range []int64{1, -1} {
		row := originals[i]
		var r agencycontract.BillingEvent
		require.NoError(t, common.UnmarshalJsonStr(row.Payload, &r))
		r.CommissionSplits[0].ReversedCommissionAmountMicros += shift
		r.CommissionSplits[1].ReversedCommissionAmountMicros -= shift
		require.NoError(t, agencycontract.ValidateCommissionSplits(r))
		payload, err := common.Marshal(r)
		require.NoError(t, err)
		row.Payload = string(payload)
		row.PayloadHash, err = agencycontract.CanonicalHash(r)
		require.NoError(t, err)
		write(row, r.JournalRevision)
	}
	_, err = agencyhub.ReviewTierReversal(ctx, db, name, ids[0], user, 1)
	require.ErrorContains(t, err, "refund order, amount or attribution")
	write(originals[0], 2)
	write(originals[1], 3)
	obs, err = agencyhub.ReviewTierReversal(ctx, db, name, ids[0], user, 1)
	require.NoError(t, err)
	scope.DeliveryID, scope.Evidence = ids[0], obs.Evidence
	require.NoError(t, db.Model(&model.AgencyWithdrawal{}).Where("agency_id=? AND status='submitted'", parent).Updates(map[string]any{"version": 2, "status": "reviewing"}).Error)
	_, err = agencyhub.RecoverTierReversal(ctx, db, scope, live)
	require.ErrorContains(t, err, "evidence")
	for i, delta := range []int64{-22, -4, -32} {
		scope.DeliveryID = ids[i]
		obs, err = agencyhub.ReviewTierReversal(ctx, db, name, ids[i], user, 1)
		require.NoError(t, err)
		scope.Evidence = obs.Evidence
		_, err = agencyhub.RecoverTierDelivery(ctx, db, scope, live)
		require.Error(t, err)
		checks := 0
		_, err = agencyhub.RecoverTierReversal(ctx, db, scope, func() bool { checks++; return checks == 1 })
		require.ErrorContains(t, err, "receipt")
		r, err := agencyhub.RecoverTierReversal(ctx, db, scope, live)
		require.NoError(t, err)
		assert.Equal(t, delta, r.CommissionMicros)
		_, err = agencyhub.RecoverTierReversal(ctx, db, scope, live)
		require.Error(t, err)
	}
	var withdrawals []model.AgencyWithdrawal
	require.NoError(t, db.Where("agency_id=?", parent).Order("id").Find(&withdrawals).Error)
	require.Len(t, withdrawals, 5)
	for i, status := range []string{"on_hold", "on_hold", "payment_unknown", "paying", "paid"} {
		assert.Equal(t, status, withdrawals[i].Status)
	}
	assert.Equal(t, "fixture-reference", withdrawals[4].PaymentReference)
	var balances []model.AgencyCommissionBalance
	require.NoError(t, db.Where("agency_id IN ?", []int64{parent, leaf}).Find(&balances).Error)
	require.Len(t, balances, 2)
	for _, b := range balances {
		assert.Zero(t, b.AvailableMicros)
		assert.EqualValues(t, 29, b.EarnedMicros)
		assert.EqualValues(t, 29, b.ReversedMicros)
	}
	var stat model.AgencyDailyStat
	require.NoError(t, db.Where("agency_id=?", leaf).Take(&stat).Error)
	assert.EqualValues(t, 1, stat.Calls)
	assert.EqualValues(t, 58, stat.ReversalMicros)
}
