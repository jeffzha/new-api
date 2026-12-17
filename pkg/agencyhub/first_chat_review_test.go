package agencyhub

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDomesticFirstChatSingleUse(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := reconciliationConcurrentDB(t, dialect)
			if dialect == "sqlite" {
				var version string
				require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
				t.Log("SQLite", version)
			}
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}))
			tx := db.Begin()
			require.NoError(t, tx.Error)
			oldDB, oldRedis := model.DB, common.RedisEnabled
			oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
			model.DB, common.RedisEnabled = tx, false
			common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
			t.Cleanup(func() {
				model.DB, common.RedisEnabled = oldDB, oldRedis
				common.SetDatabaseTypes(oldMain, oldLog)
				require.NoError(t, tx.Rollback().Error)
			})
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "true")
			t.Setenv("AGENCY_COMPONENT_BILLING_ENABLED", "false")
			key := common.GetUUID()[:12]
			user := model.User{Username: key, AffCode: key, Status: common.UserStatusEnabled, BillingMode: model.AgencyDurableBillingMode, FundingVersion: 1, Quota: 400}
			require.NoError(t, tx.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: key, RemainQuota: 400, Status: common.TokenStatusEnabled, ModelLimitsEnabled: true, ModelLimits: "fixture", Group: "default"}
			require.NoError(t, tx.Create(&token).Error)
			uid, tid := int64(user.Id), int64(token.Id)
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", fmt.Sprintf("7:%d:%d", uid, tid))
			require.NoError(t, tx.Create(&model.AgencyActiveUserBinding{UserID: uid, BindingID: uid, AgencyID: 7, Revision: 1}).Error)
			require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: uid, Version: 1}).Error)
			require.NoError(t, model.RecordAgencyTopup(tx, uid, "payment_self", key, "payment_callback", 400, 0, &model.TopupFundingSnapshot{Payment: &model.TopupPaymentSnapshot{PaymentReference: key, ActualMoney: "1", CurrencyCode: "CNY"}}))
			var initial model.AgencyBillingOutbox
			require.NoError(t, tx.Where("user_id = ? AND money_seq = 1", uid).Take(&initial).Error)
			plan := model.DomesticCommissionPlan{AgencyID: 7, UserID: uid, EvidenceHash: model.AgencyComponentKey("approved"), CutoverVersion: 1, EffectiveAtMS: time.Now().Add(-time.Minute).UnixMilli(), ExpiresAtMS: time.Now().Add(time.Minute).UnixMilli()}
			r := model.FirstChatReview{Plan: plan, TokenID: tid, BindingID: uid, Model: "fixture", SalesBPS: 10000, SettlementBPS: 6000, FundingHash: initial.PayloadHash, BodyHash: model.AgencyComponentKey("body")}
			check := func(r model.FirstChatReview, charge string) error { return r.CheckFirstChat(t.Context(), tx, charge) }
			require.NoError(t, check(r, ""))
			bad := r
			bad.FundingHash = model.AgencyComponentKey("other")
			require.Error(t, check(bad, ""))
			t.Setenv("OPS_GATEWAY_ID", "overseas")
			require.Error(t, check(r, ""))
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			var n int64
			require.NoError(t, tx.Model(&model.DomesticCommissionPlan{}).Where("user_id=?", uid).Count(&n).Error)
			require.Zero(t, n)
			reserve := func(id string) {
				q := agencycontract.PricingSnapshot{AgencyID: 7, BindingID: uid, BindingRevision: 1, CommissionEligible: true, CurrencyCode: "CNY", QuotaPerUnit: "1000000", ExchangeRate: "1", OriginModelName: "fixture", SalesBPS: 10000, SettlementBPS: 6000, Hierarchy: []agencycontract.PricingTierNode{{AgencyID: 7, Depth: 1, CostBPS: 6000}}}
				_, err := model.TryReserveAgencyWalletAndTokenWithSnapshot(user.Id, token.Id, 100, token.Key, id, 100, false, &q)
				require.NoError(t, err)
			}
			charge := common.NewRequestId()
			reserve(charge)
			require.Error(t, check(r, ""))
			require.Error(t, check(r, common.NewRequestId()))
			bad = r
			bad.BindingID++
			require.Error(t, check(bad, charge))
			bad = r
			bad.Model = "different"
			require.Error(t, check(bad, charge))
			bad = r
			bad.SalesBPS++
			require.Error(t, check(bad, charge))
			bad = r
			bad.TokenID++
			require.Error(t, check(bad, charge))
			bad = r
			bad.Plan.ExpiresAtMS = time.Now().UnixMilli()
			require.Error(t, check(bad, charge))
			for _, mutation := range []func(*gorm.DB) error{
				func(y *gorm.DB) error { return y.Model(&token).Update("unlimited_quota", true).Error },
				func(y *gorm.DB) error { return y.Model(&token).Update("cross_group_retry", true).Error },
				func(y *gorm.DB) error {
					return y.Model(&model.AgencyFundingAllocation{}).Where("charge_id=?", charge).Update("lot_id", 0).Error
				},
				func(y *gorm.DB) error {
					return y.Model(&model.AgencyTopupFact{}).Where("user_id=?", uid).Update("actual_money", "").Error
				},
			} {
				require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
					require.NoError(t, mutation(y))
					require.Error(t, r.CheckFirstChat(t.Context(), y, charge))
					return model.ErrAgencyChargeConflict
				}), model.ErrAgencyChargeConflict)
			}
			// A second reservation must not permit re-arming, even
			// if the command is launched again with the original review.
			require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
				model.DB = y
				defer func() { model.DB = tx }()
				other := common.NewRequestId()
				reserve(other)
				require.Error(t, r.CheckFirstChat(t.Context(), y, charge))
				require.Error(t, r.CheckFirstChat(t.Context(), y, other))
				return model.ErrAgencyChargeConflict
			}), model.ErrAgencyChargeConflict)
			require.NoError(t, check(r, charge))
			require.NoError(t, check(r, charge))
			bad = r
			bad.Plan.CutoverVersion++
			require.Error(t, check(bad, charge))
			event := agencycontract.BillingEvent{FinancialChargeID: charge, EventType: "agency.billing_finalized", UserID: uid, TokenID: &tid, BusinessStatus: "success", Endpoint: "/v1/chat/completions", BillingBasis: `{"version":"gateway-basis-v1"}`, StandardQuota: 100, ChargedTotalQuota: 100, CommissionableQuota: 100, SettlementCostQuota: 60, TheoreticalCommissionQuota: 40}
			got, err := model.AgencyCommitWalletCharge(event, key)
			require.NoError(t, err)
			require.Error(t, check(r, charge))
			require.Error(t, check(r, ""))
			var claim model.DomesticCommissionClaim
			require.NoError(t, tx.Where("charge_id=?", charge).Take(&claim).Error)
			require.Equal(t, got.EventID, claim.EventID)
			require.EqualValues(t, 40, got.CommissionAmountMicros)
			timeline, err := model.DomesticCommissionBatch(t.Context(), tx, claim, 7, tid)
			require.NoError(t, err)
			require.Len(t, timeline, 3)

			// A second, independently enrolled settlement must not strand a
			// delayed refund for the first. Neither is a second first-chat offer.
			digest := func(rows []model.AgencyBillingOutbox) string {
				var hashes strings.Builder
				for _, row := range rows {
					hashes.WriteString(row.PayloadHash)
				}
				return model.AgencyComponentKey(hashes.String())
			}
			next := r
			next.Plan.EvidenceHash = model.AgencyComponentKey("approved second")
			next.Plan.CutoverVersion++
			prior := []model.DomesticCommissionClaim{claim}
			advance := func(id string) error { return next.CheckNextChat(t.Context(), tx, id, prior, 3, digest(timeline)) }
			require.NoError(t, advance(""))
			require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
				require.NoError(t, y.Model(&model.AgencyBillingOutbox{}).Where("user_id = ? AND money_seq = 2", uid).Update("payload", strings.Repeat("x", (64<<10)-len(initial.Payload)+1)).Error)
				require.ErrorContains(t, next.CheckNextChat(t.Context(), y, "", prior, 3, digest(timeline)), "reversal byte budget")
				return model.ErrAgencyChargeConflict
			}), model.ErrAgencyChargeConflict)
			require.Error(t, r.CheckNextChat(t.Context(), tx, "", prior, 3, digest(timeline)))
			require.Error(t, next.CheckNextChat(t.Context(), tx, "", prior, 3, initial.PayloadHash))
			require.Error(t, next.CheckNextChat(t.Context(), tx, "", nil, 3, digest(timeline)))
			second := common.NewRequestId()
			reserve(second)
			require.Error(t, check(r, second))
			require.Error(t, advance(""))
			require.Error(t, advance(charge))
			require.Error(t, advance(common.NewRequestId()))
			require.NoError(t, advance(second))
			require.NoError(t, advance(second))
			event.FinancialChargeID = second
			secondResult, err := model.AgencyCommitWalletCharge(event, key)
			require.NoError(t, err)
			var other model.DomesticCommissionClaim
			require.NoError(t, tx.Where("charge_id=?", second).Take(&other).Error)
			require.Equal(t, secondResult.EventID, other.EventID)
			read := func(claims ...model.DomesticCommissionClaim) ([]model.AgencyBillingOutbox, error) {
				return model.DomesticCommissionSeries(t.Context(), tx, claims, 7, tid)
			}
			prefix, err := read(claim, other)
			require.NoError(t, err)
			require.Len(t, prefix, 5)
			require.Equal(t, timeline, prefix[:3])
			third := next
			third.Plan.EvidenceHash = model.AgencyComponentKey("approved third")
			third.Plan.CutoverVersion++
			both := []model.DomesticCommissionClaim{claim, other}
			stale := digest(prefix)
			require.NoError(t, third.CheckNextChat(t.Context(), tx, "", both, 5, stale))
			for i, id := range []string{charge, second, charge} {
				_, err = model.AgencyRefundWalletCharge(model.AgencyComponentRefundInput{UserID: uid, ChargeID: id, ComponentID: "default", RefundID: fmt.Sprintf("%s-%d", id, i), CumulativeQuota: int64(25 * (i + 1)), Reason: "fixture"}, key)
				require.NoError(t, err)
				rows, err := read(other, claim)
				require.NoError(t, err)
				require.Len(t, rows, 6+i)
				require.Equal(t, prefix, rows[:len(prefix)])
				var refund agencycontract.BillingEvent
				require.NoError(t, common.UnmarshalJsonStr(rows[5+i].Payload, &refund))
				require.Equal(t, id, refund.FinancialChargeID)
				require.Equal(t, []string{got.EventID, other.EventID, got.EventID}[i], refund.OriginalEventID)
				prefix = rows
				require.Error(t, third.CheckNextChat(t.Context(), tx, "", both, 5, stale))
				require.NoError(t, third.CheckNextChat(t.Context(), tx, "", both, int64(len(rows)), digest(rows)))
			}
			_, err = model.DomesticCommissionBatch(t.Context(), tx, claim, 7, tid)
			require.Error(t, err)
			wrong := other
			wrong.EvidenceHash = claim.EvidenceHash
			cross := other
			cross.UserID++
			for _, reviews := range [][]model.DomesticCommissionClaim{{claim}, {claim, claim}, {claim, wrong}, {claim, cross}} {
				rows, err := read(reviews...)
				require.Error(t, err)
				require.Nil(t, rows)
			}
			require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
				require.NoError(t, y.Create(&model.AgencyCommissionJob{EventID: prefix[6].EventID, Status: "pending"}).Error)
				_, err := model.DomesticCommissionSeries(t.Context(), y, []model.DomesticCommissionClaim{claim, other}, 7, tid)
				require.ErrorContains(t, err, "legacy projection")
				require.ErrorContains(t, third.CheckNextChat(t.Context(), y, "", both, 8, digest(prefix)), "legacy projection")
				return model.ErrAgencyChargeConflict
			}), model.ErrAgencyChargeConflict)
			thirdID := common.NewRequestId()
			reserve(thirdID)
			require.Error(t, third.CheckNextChat(t.Context(), tx, thirdID, both, 5, stale))
			require.Error(t, third.CheckNextChat(t.Context(), tx, thirdID, prior, 8, digest(prefix)))
			require.NoError(t, third.CheckNextChat(t.Context(), tx, thirdID, both, 8, digest(prefix)))
			_, err = read(claim, other)
			require.ErrorContains(t, err, "mixed or missing")
		})
	}
}
