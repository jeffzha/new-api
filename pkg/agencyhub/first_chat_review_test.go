package agencyhub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/service/opsbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDomesticFirstChatSingleUse(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			tx, user, token, initial := paidChatFixture(t, dialect)
			uid, tid, key := int64(user.Id), int64(token.Id), token.Key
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

func paidChatFixture(t *testing.T, dialect string) (*gorm.DB, model.User, model.Token, model.AgencyBillingOutbox) {
	t.Helper()
	return paidChatAfterTrial(t, dialect, false)
}
func paidChatAfterTrial(t *testing.T, dialect string, trial bool) (*gorm.DB, model.User, model.Token, model.AgencyBillingOutbox) {
	t.Helper()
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
	if trial {
		require.NoError(t, tx.Model(&user).Update("quota", 0).Error)
		require.NoError(t, model.ApplyAgencyQuotaDeltaTx(tx, uid, 6849, "admin_adjustment"))
		id := common.NewRequestId()
		q := agencycontract.PricingSnapshot{AgencyID: 7, BindingID: uid, BindingRevision: 1, CommissionEligible: true, CurrencyCode: "CNY", QuotaPerUnit: "1000000", ExchangeRate: "1", OriginModelName: "fixture", SalesBPS: 10000, SettlementBPS: 6000, Hierarchy: []agencycontract.PricingTierNode{{AgencyID: 7, Depth: 1, CostBPS: 6000}}}
		_, err := model.TryReserveAgencyWalletAndTokenWithSnapshot(user.Id, token.Id, 55, token.Key, id, 55, false, &q)
		require.NoError(t, err)
		e, err := model.AgencyCommitWalletCharge(agencycontract.BillingEvent{FinancialChargeID: id, EventType: "agency.billing_finalized", UserID: uid, TokenID: &tid, BusinessStatus: "success", Endpoint: "/v1/chat/completions", BillingBasis: `{"version":"gateway-basis-v1"}`, StandardQuota: 51, ChargedTotalQuota: 51, CommissionableQuota: 51, SettlementCostQuota: 31, TheoreticalCommissionQuota: 20}, token.Key)
		require.NoError(t, err)
		require.EqualValues(t, 51, e.NonpaidAllocatedQuota)
		require.Zero(t, e.CommissionAmountMicros)
		require.NoError(t, model.ApplyAgencyQuotaDeltaTx(tx, uid, -6798, "admin_adjustment"))
		require.NoError(t, tx.Model(&user).Update("quota", 400).Error)
	}
	require.NoError(t, model.RecordAgencyTopup(tx, uid, "payment_self", key, "payment_callback", 400, 0, &model.TopupFundingSnapshot{Payment: &model.TopupPaymentSnapshot{PaymentReference: key, ActualMoney: "1", CurrencyCode: "CNY"}}))
	var initial model.AgencyBillingOutbox
	require.NoError(t, tx.Where("user_id = ? AND money_seq = 1", uid).Take(&initial).Error)
	return tx, user, token, initial
}
func TestDomesticAutomaticCommission(t *testing.T)          { testAutomaticSeries(t, false) }
func TestDomesticAutomaticCommissionAfterGift(t *testing.T) { testAutomaticSeries(t, true) }
func testAutomaticSeries(t *testing.T, trial bool) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			tx, user, token, first := paidChatAfterTrial(t, dialect, trial)
			uid, tid := int64(user.Id), int64(token.Id)
			now := time.Now().UnixMilli()
			rawPolicy := fmt.Sprintf("v1|gateway-production|t1|d1|7|%d|%d|%d|fixture|10000|6000|%s|%d|%d|%s", uid, tid, uid, first.PayloadHash, now-60000, now+60000, model.AgencyComponentKey("local review"))
			offset := int64(0)
			if trial {
				var history []model.AgencyBillingOutbox
				require.NoError(t, tx.Where("user_id=?", uid).Order("money_seq").Find(&history).Error)
				require.Len(t, history, 5)
				var hashes strings.Builder
				for _, h := range history[:4] {
					hashes.WriteString(h.PayloadHash)
				}
				rawPolicy = strings.Replace(rawPolicy, "v1|", "v2|", 1)
				rawPolicy = strings.Replace(rawPolicy, first.PayloadHash, history[4].PayloadHash, 1) + "|" + first.PayloadHash + "|" + model.AgencyComponentKey(hashes.String())
				offset = 4
			}
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "false")
			t.Setenv("AGENCY_DOMESTIC_FIRST_CHAT_DIR", "")
			t.Setenv("AGENCY_COMMISSION_OPS_TENANT", "t1")
			t.Setenv("AGENCY_DOMESTIC_AUTO_POLICY", rawPolicy)
			t.Setenv("AGENCY_DOMESTIC_AUTO_ADMIT", "1")
			p, err := model.DomesticAutoScope()
			require.NoError(t, err)
			app := &App{db: tx}
			var accepted []string
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data any
				switch r.URL.Path {
				case "/api/v1/gateway/agency-center/domestic-commission/receipt":
					var scope struct {
						opsbridge.DomesticReceiptScope
						Policy string `json:"autoPolicy"`
					}
					assert.NoError(t, common.DecodeJson(r.Body, &scope))
					assert.Equal(t, strconv.FormatInt(uid, 10), scope.User)
					var hashes strings.Builder
					for _, raw := range accepted {
						hashes.WriteString(model.AgencyComponentKey(raw))
					}
					data = struct {
						opsbridge.DomesticReceipt
						Policy string `json:"autoPolicy"`
					}{opsbridge.DomesticReceipt{DomesticReceiptScope: scope.DomesticReceiptScope, Confirmed: len(accepted), PrefixHash: model.AgencyComponentKey(hashes.String())}, scope.Policy}
				case "/api/v1/gateway/agency-center/billing-events":
					var batch struct {
						Raw []string `json:"rawEvents"`
					}
					assert.NoError(t, common.DecodeJson(r.Body, &batch))
					accepted = append(accepted, batch.Raw...)
					posts++
					data = map[string]int{"accepted": len(batch.Raw)}
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
				encoded, err := common.Marshal(map[string]any{"data": data})
				assert.NoError(t, err)
				_, _ = w.Write(encoded)
			}))
			defer server.Close()
			dir := t.TempDir()
			cfg := opsbridge.Config{URL: server.URL, GatewayID: "gateway-production", Key: "fixture", StateDir: dir}
			// Use the actual background reader for opening and the first
			// delivery. Wait for a durable receipt, then drain before the
			// next transaction. No test-only frequency or lease override.
			poll := func(seq int64) {
				t.Helper()
				ctx, stop := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() { defer close(done); app.pollAutomaticDelivery(ctx, p, cfg) }()
				defer func() {
					stop()
					select {
					case <-done:
					case <-time.After(4 * time.Second):
						t.Fatal("sender did not drain")
					}
				}()
				require.Eventually(t, func() bool {
					n, _, err := opsbridge.ReadAutomaticAdmission(dir, p.Digest, seq)
					return err == nil && n == seq-1
				}, 6*time.Second, 20*time.Millisecond)
			}
			send := func() {
				b, err := opsbridge.Open(cfg)
				require.NoError(t, err)
				defer b.Close()
				require.NoError(t, app.deliverAutomaticCommission(t.Context(), p, b))
			}
			var ids []string
			for i, seq := range []int64{2 + offset, 4 + offset} {
				_, _, err = opsbridge.ReadAutomaticAdmission(dir, p.Digest, seq)
				require.Error(t, err)
				poll(seq)
				require.Equal(t, i, posts)
				id := common.NewRequestId()
				ids = append(ids, id)
				q := agencycontract.PricingSnapshot{AgencyID: 7, BindingID: uid, BindingRevision: 1, CommissionEligible: true, CurrencyCode: "CNY", QuotaPerUnit: "1000000", ExchangeRate: "1", OriginModelName: "fixture", SalesBPS: 10000, SettlementBPS: 6000, Hierarchy: []agencycontract.PricingTierNode{{AgencyID: 7, Depth: 1, CostBPS: 6000}}}
				_, err = model.TryReserveAgencyWalletAndTokenWithSnapshot(user.Id, token.Id, 100, token.Key, id, 100, false, &q)
				require.NoError(t, err)
				var n int64
				var prefix string
				enroll := func() error {
					return model.AutoEnrollDomesticChat(t.Context(), tx, id, seq, model.AgencyComponentKey("fixture"), n, prefix)
				}
				t.Setenv("OPS_GATEWAY_ID", "foreign")
				require.Error(t, enroll())
				t.Setenv("OPS_GATEWAY_ID", "gateway-production")
				require.Error(t, enroll())
				n, prefix, err = opsbridge.ReadAutomaticAdmission(dir, p.Digest, seq)
				require.NoError(t, err)
				require.Equal(t, seq-1, n)
				if trial && i == 0 {
					bad := strings.Split(rawPolicy, "|")
					bad[16] = model.AgencyComponentKey("other prefix")
					t.Setenv("AGENCY_DOMESTIC_AUTO_POLICY", strings.Join(bad, "|"))
					require.Error(t, enroll())
					t.Setenv("AGENCY_DOMESTIC_AUTO_POLICY", rawPolicy)
					require.Error(t, model.AutoEnrollDomesticChat(t.Context(), tx, id, seq, model.AgencyComponentKey("fixture"), n, model.AgencyComponentKey("false confirmation")))
					// Changing the final release and the matching revocation by the
					// same unit preserves all running balances but not the charge.
					require.NoError(t, tx.SavePoint("trial_delta").Error)
					for _, amendment := range []struct {
						kind         string
						seq          int
						delta, after int64
					}{{"billing_finalize", 3, 5, 6799}, {"admin_adjustment", 4, -6799, 0}} {
						result := tx.Model(&model.AgencyFundingLedger{}).Where("user_id=? AND money_seq=? AND source_kind=?", uid, amendment.seq, amendment.kind).Updates(map[string]any{"nonpaid_delta": amendment.delta, "nonpaid_after": amendment.after})
						require.NoError(t, result.Error)
						require.EqualValues(t, 1, result.RowsAffected)
					}
					require.ErrorContains(t, enroll(), "unverified domestic nonpaid trial history")
					require.NoError(t, tx.RollbackTo("trial_delta").Error)
				}
				require.NoError(t, enroll())
				require.NoError(t, enroll())
				charge := int64(100)
				if i == 1 {
					charge = 80
				}
				event := agencycontract.BillingEvent{FinancialChargeID: id, EventType: "agency.billing_finalized", UserID: uid, TokenID: &tid, BusinessStatus: "success", Endpoint: "/v1/chat/completions", BillingBasis: `{"version":"gateway-basis-v1"}`, StandardQuota: charge, ChargedTotalQuota: charge, CommissionableQuota: charge, SettlementCostQuota: charge * 6 / 10, TheoreticalCommissionQuota: charge * 4 / 10}
				got, err := model.AgencyCommitWalletCharge(event, token.Key)
				require.NoError(t, err)
				assigned, err := model.DomesticCommissionAssigned(tx, got)
				require.NoError(t, err)
				require.True(t, assigned)
				duplicate, err := model.AgencyCommitWalletCharge(event, token.Key)
				require.NoError(t, err)
				require.Equal(t, got.EventID, duplicate.EventID)
				if i > 0 {
					send()
					send()
					require.Equal(t, i+1, posts)
				}
			}
			t.Setenv("AGENCY_DOMESTIC_AUTO_ADMIT", "0")
			for i, id := range []string{ids[0], ids[1], ids[0]} {
				_, err := model.AgencyRefundWalletCharge(model.AgencyComponentRefundInput{UserID: uid, ChargeID: id, ComponentID: "default", RefundID: fmt.Sprintf("%s-%d", id, i), CumulativeQuota: int64(25 * (i + 1)), Reason: "fixture"}, token.Key)
				require.NoError(t, err)
				send()
				send()
			}
			require.Len(t, accepted, 8+int(offset))
			require.Equal(t, 5, posts)
			// A missing attempt file must not cause an acknowledged suffix
			// to be sent again after a rollback of the remote cursor.
			require.NoError(t, os.Remove(filepath.Join(dir, "commission-attempt.json")))
			accepted = accepted[:7+offset]
			b, err := opsbridge.Open(cfg)
			require.NoError(t, err)
			require.Error(t, app.deliverAutomaticCommission(t.Context(), p, b))
			require.NoError(t, b.Close())
			require.Equal(t, 5, posts)
			var count int64
			for _, table := range []any{&model.AgencyCommissionLedger{}, &model.AgencyCommissionJob{}} {
				require.NoError(t, tx.Model(table).Where("event_id IN (?)", tx.Model(&model.AgencyBillingOutbox{}).Select("event_id").Where("user_id=?", uid)).Count(&count).Error)
				require.Zero(t, count)
			}
			t.Logf("2 paid originals, 3 refunds after admission stopped, %d confirmed events, 0 gateway commission jobs/entries", 8+offset)
		})
	}
}
