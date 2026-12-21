package service

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAgencyTierPaidDeltaReplay(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, _, u := agencyCommandAtomicFixture(t, dialect)
			require.NoError(t, db.AutoMigrate(&model.Token{}))
			tok := model.Token{UserId: u.Id, Key: "tier-delta-fixture", RemainQuota: 100}
			require.NoError(t, db.Create(&tok).Error)
			parent, sale := int64(7), 5200
			const id = "tier-paid-delta"
			snap := &agencycontract.PricingSnapshot{AgencyID: 8, BindingID: 9, FinancialChargeID: id, OriginModelName: "chat", CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "7.3", CommissionEligible: true, SettlementBPS: sale, SalesBPS: sale, Hierarchy: []agencycontract.PricingTierNode{
				{AgencyID: parent, Depth: 1, CostBPS: 4000}, {AgencyID: 8, ParentAgencyID: &parent, Depth: 2, CostBPS: sale, SalesBPS: &sale},
			}}
			info := &relaycommon.RelayInfo{UserId: u.Id, TokenId: tok.Id, TokenKey: tok.Key, RequestId: id, AgencyPricing: snap, AgencyStandardQuota: 100, AgencyInputTokens: 30, RequestURLPath: "/v1/chat/completions"}
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", info.RequestURLPath, nil)
			session, problem := NewAgencyBillingSession(info, 30)
			require.Nil(t, problem)
			info.Billing = session
			require.NoError(t, session.Reserve(40))
			require.EqualValues(t, 40, info.AgencyPaidAllocatedQuota)
			require.NoError(t, SettleBilling(ctx, info, 52))
			require.EqualValues(t, 52, info.AgencyPaidAllocatedQuota)
			seq := info.AgencyMoneySeq
			require.NoError(t, SettleBilling(ctx, info, 52))
			require.Equal(t, seq, info.AgencyMoneySeq)
			info.AgencyInputTokens++
			require.ErrorIs(t, SettleBilling(ctx, info, 52), model.ErrAgencyChargeConflict)
			info.AgencyInputTokens--
			info.AgencyStandardQuota = 102
			require.ErrorIs(t, session.Settle(53), model.ErrAgencyChargeConflict)
			var receipts []model.AgencyBillingOperation
			require.NoError(t, db.Where("charge_id=? AND operation=?", id, "finalize").Find(&receipts).Error)
			require.Len(t, receipts, 1)
			var count int64
			require.NoError(t, db.Model(&model.AgencyBillingOutbox{}).Where("operation_id=?", receipts[0].OperationID).Count(&count).Error)
			require.EqualValues(t, 1, count)
			var j model.AgencyBillingJournal
			require.NoError(t, db.Where("charge_id=?", id).Take(&j).Error)
			require.EqualValues(t, 52, j.PaidAllocatedQuota)
			require.EqualValues(t, 12, j.CommissionQuota)
			require.NoError(t, db.First(&tok, tok.Id).Error)
			require.NoError(t, db.First(&u, u.Id).Error)
			require.Equal(t, 48, u.Quota)
			require.Equal(t, 48, tok.RemainQuota)
		})
	}
}
