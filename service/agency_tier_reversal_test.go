package service

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/pkg/agencyhub"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTierRefundBeforeHubReceiptAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			db, _, user := agencyCommandAtomicFixture(t, dialect)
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
