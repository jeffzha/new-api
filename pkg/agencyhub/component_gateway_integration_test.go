package agencyhub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDomesticCommissionClaimPreservesSinglePayerAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := reconciliationConcurrentDB(t, dialect)
			// Restore the pre-claim schema and exercise the additive upgrade twice.
			trigger := "DROP TRIGGER agency_dcc_block_ledger"
			if dialect == "postgres" {
				trigger += " ON " + (model.AgencyCommissionLedger{}).TableName()
			}
			require.NoError(t, db.Exec(trigger).Error)
			ledger := (model.AgencyCommissionLedger{}).TableName()
			noop := "CREATE TRIGGER agency_dcc_block_ledger BEFORE INSERT ON " + ledger + " FOR EACH ROW "
			switch dialect {
			case "postgres":
				require.NoError(t, db.Exec(`CREATE FUNCTION local_commission_noop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END; $$`).Error)
				noop += "EXECUTE PROCEDURE local_commission_noop()"
			case "mysql":
				noop += "BEGIN SET @commission_noop=1; END"
			default:
				noop += "BEGIN SELECT 1; END"
			}
			require.NoError(t, db.Exec(noop).Error)
			require.ErrorContains(t, model.ValidateDomesticCommissionClaims(db), "agency_dcc_block_ledger conflicts")
			require.ErrorContains(t, model.PrepareDomesticCommissionClaims(db), "agency_dcc_block_ledger conflicts")
			require.NoError(t, db.Exec(trigger).Error)
			if dialect == "postgres" {
				require.NoError(t, db.Exec(`DROP FUNCTION local_commission_noop()`).Error)
			}
			require.NoError(t, db.Migrator().DropTable(&model.DomesticCommissionPlan{}))
			require.NoError(t, db.Migrator().DropTable(&model.DomesticCommissionClaim{}))
			oldLedger := model.AgencyCommissionLedger{EventID: common.GetUUID(), ComponentID: "old", EntryType: "earned", AgencyID: 718392, CurrencyCode: "CNY", AmountMicros: 300}
			require.NoError(t, db.Create(&oldLedger).Error)
			for range 2 {
				require.NoError(t, model.MigrateAgency(db))
				require.NoError(t, model.ValidateDomesticCommissionClaims(db))
			}
			var persisted model.AgencyCommissionLedger
			require.NoError(t, db.First(&persisted, oldLedger.ID).Error)
			require.Equal(t, oldLedger, persisted)
			// A same-named non-unique index must not silently pass readiness.
			require.NoError(t, db.Migrator().DropIndex(&model.DomesticCommissionClaim{}, "uidx_agency_dcc_charge"))
			require.NoError(t, db.Exec("CREATE INDEX uidx_agency_dcc_charge ON "+(model.DomesticCommissionClaim{}).TableName()+" (charge_id)").Error)
			require.ErrorContains(t, model.ValidateDomesticCommissionClaims(db), "charge index is missing or conflicting")
			require.ErrorContains(t, model.PrepareDomesticCommissionClaims(db), "charge index is missing or conflicting")
			require.NoError(t, db.Migrator().DropIndex(&model.DomesticCommissionClaim{}, "uidx_agency_dcc_charge"))
			for range 2 {
				require.NoError(t, model.PrepareDomesticCommissionClaims(db))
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
			if dialect == "sqlite" {
				var version string
				require.NoError(t, tx.Raw("SELECT sqlite_version()").Scan(&version).Error)
				t.Logf("SQLite %s", version)
			}
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "false")
			t.Setenv("AGENCY_COMPONENT_BILLING_ENABLED", "false")
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", "")
			key := common.GetUUID()[:12]
			agency := model.Agency{Code: key, DisplayName: "Local enrolled charge", InviteCode: key, Status: "active", Version: 1}
			require.NoError(t, tx.Create(&agency).Error)
			user := model.User{Username: key, AffCode: key, Status: common.UserStatusEnabled,
				BillingMode: model.AgencyDurableBillingMode, FundingVersion: 1, Quota: 400}
			require.NoError(t, tx.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: key, RemainQuota: 400, Status: common.TokenStatusEnabled}
			require.NoError(t, tx.Create(&token).Error)
			require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: int64(user.Id), Version: 1}).Error)
			require.NoError(t, model.RecordAgencyTopup(tx, int64(user.Id), "payment", key, "payment_callback", 400, 0))
			reserve := func(label string) agencycontract.BillingEvent {
				charge := key + "-" + label
				snapshot := agencycontract.PricingSnapshot{AgencyID: agency.ID, BindingID: 1, CommissionEligible: true,
					CurrencyCode: "CNY", QuotaPerUnit: "1000000", ExchangeRate: "1"}
				_, err := model.TryReserveAgencyWalletAndTokenWithSnapshot(user.Id, token.Id, 100, token.Key, charge, 100, false, &snapshot)
				require.NoError(t, err)
				return agencycontract.BillingEvent{FinancialChargeID: charge, UserID: int64(user.Id), BusinessStatus: "success",
					StandardQuota: 100, ChargedTotalQuota: 100, CommissionableQuota: 100, SettlementCostQuota: 60, TheoreticalCommissionQuota: 40,
					Components: []agencycontract.BillingComponent{{ComponentID: "model", StandardQuota: 100, ChargedTotalQuota: 100,
						CommissionableQuota: 100, SettlementCostQuota: 60, TheoreticalCommissionQuota: 40, CommissionEligible: true}}}
			}
			selected, ordinary, outside, cancelled := reserve("selected"), reserve("ordinary"), reserve("outside-window"), reserve("cancelled")
			plan := model.DomesticCommissionPlan{ChargeID: selected.FinancialChargeID, UserID: selected.UserID, AgencyID: agency.ID,
				EvidenceHash: model.AgencyComponentKey("review fixture"), CutoverVersion: 7, EffectiveAtMS: time.Now().Add(-time.Minute).UnixMilli(),
				ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli()}
			enroll := func(plan model.DomesticCommissionPlan, apply bool) error {
				return model.EnrollDomesticCommissionPlan(t.Context(), tx, plan, apply)
			}
			require.ErrorContains(t, enroll(plan, true), "disabled")
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "true")
			wrong := plan
			wrong.AgencyID++
			require.ErrorContains(t, enroll(wrong, true), "frozen single-level")
			wrong = plan
			wrong.ExpiresAtMS = time.Now().Add(-time.Second).UnixMilli()
			require.ErrorContains(t, enroll(wrong, true), "unsettled and eligible")
			t.Setenv("OPS_GATEWAY_ID", "gateway-overseas")
			require.ErrorContains(t, enroll(plan, true), "disabled")
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			require.NoError(t, enroll(plan, false))
			var count int64
			require.NoError(t, tx.Model(&model.DomesticCommissionPlan{}).Count(&count).Error)
			require.Zero(t, count)
			require.NoError(t, enroll(plan, true))
			require.NoError(t, enroll(plan, true))
			wrong = plan
			wrong.CutoverVersion++
			require.ErrorContains(t, enroll(wrong, true), "committed review")
			require.ErrorContains(t, tx.Transaction(func(y *gorm.DB) error {
				return y.Model(&model.DomesticCommissionPlan{}).Where("charge_id = ?", plan.ChargeID).Update("cutover_version", 8).Error
			}), "ownership is immutable")
			future := plan
			future.ChargeID, future.EffectiveAtMS = outside.FinancialChargeID, time.Now().Add(time.Minute).UnixMilli()
			require.NoError(t, enroll(future, true))
			cancelPlan := plan
			cancelPlan.ChargeID = cancelled.FinancialChargeID
			require.NoError(t, enroll(cancelPlan, true))
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "false")
			rolledBack := errors.New("rehearse rollback")
			var original agencycontract.BillingEvent
			require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
				var err error
				original, err = model.AgencyCommitWalletChargeTx(y, selected, token.Key)
				require.NoError(t, err)
				return rolledBack
			}), rolledBack)
			for _, target := range []any{&model.DomesticCommissionClaim{}, &model.AgencyBillingOutbox{}, &model.AgencyEventDelivery{}} {
				require.NoError(t, tx.Model(target).Where("event_id = ?", original.EventID).Count(&count).Error)
				require.Zero(t, count, "rolled back settlement must not publish ownership or financial facts: %T", target)
			}
			// Normal chat does not supply components. The operator can close new
			// enrollments without abandoning an exact, previously reviewed charge.
			scope := fmt.Sprintf("%d:%d:%d", agency.ID, user.Id, token.Id)
			chat := func(event agencycontract.BillingEvent) agencycontract.BillingEvent {
				event.Components = nil
				event.Endpoint = "/v1/chat/completions"
				event.EventType = "agency.billing_finalized"
				event.BillingBasis = `{"version":"gateway-basis-v1","is_stream":true}`
				tokenID := int64(token.Id)
				event.TokenID = &tokenID
				return event
			}
			selected, ordinary, outside = chat(selected), chat(ordinary), chat(outside)
			legacyOnly := func(event agencycontract.BillingEvent) {
				t.Helper()
				require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
					got, err := model.AgencyCommitWalletChargeTx(y, event, token.Key)
					require.NoError(t, err)
					require.Equal(t, agencycontract.SchemaVersion, got.SchemaVersion)
					require.EqualValues(t, 40, got.CommissionAmountMicros)
					require.NoError(t, y.Model(&model.DomesticCommissionClaim{}).Count(&count).Error)
					require.Zero(t, count)
					return rolledBack
				}), rolledBack)
			}
			legacyOnly(selected)
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", scope+"0")
			legacyOnly(selected)
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", scope)
			// A pilot uses its own continuous, paid timeline. Exercise two funding
			// facts and two partial refunds in a rollback-only account fixture.
			require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
				model.DB = y
				defer func() { model.DB = tx }()
				customer := model.User{Username: key + "pilot", AffCode: key + "p", Status: common.UserStatusEnabled, BillingMode: model.AgencyDurableBillingMode, FundingVersion: 1, Quota: 100}
				require.NoError(t, y.Create(&customer).Error)
				pilotToken := model.Token{UserId: customer.Id, Key: key + "pilot", RemainQuota: 100, Status: common.TokenStatusEnabled}
				require.NoError(t, y.Create(&pilotToken).Error)
				uid, tid := int64(customer.Id), int64(pilotToken.Id)
				require.NoError(t, y.Create(&model.AgencyActiveUserBinding{AgencyID: agency.ID, UserID: uid, BindingID: uid, Revision: 1}).Error)
				require.NoError(t, y.Create(&model.AgencyFundingAccount{UserID: uid, Version: 1}).Error)
				for _, id := range []string{key + "1", key + "2"} {
					require.NoError(t, model.RecordAgencyTopup(y, uid, "payment_self", id, "payment_callback", 50, 0, &model.TopupFundingSnapshot{Payment: &model.TopupPaymentSnapshot{PaymentReference: id, ActualMoney: "1", CurrencyCode: "CNY"}}))
				}
				charge := key + "-pilot"
				quote := agencycontract.PricingSnapshot{AgencyID: agency.ID, BindingID: uid, CommissionEligible: true, CurrencyCode: "CNY", QuotaPerUnit: "1000000", ExchangeRate: "1"}
				_, err := model.TryReserveAgencyWalletAndTokenWithSnapshot(customer.Id, pilotToken.Id, 100, pilotToken.Key, charge, 100, false, &quote)
				require.NoError(t, err)
				p := plan
				p.ChargeID, p.UserID = charge, uid
				t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "true")
				require.NoError(t, model.EnrollDomesticCommissionPlan(t.Context(), y, p, true))
				t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "false")
				t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", fmt.Sprintf("%d:%d:%d", agency.ID, uid, tid))
				defer t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", scope)
				e := chat(selected)
				e.FinancialChargeID, e.UserID, e.TokenID = charge, uid, &tid
				got, err := model.AgencyCommitWalletCharge(e, pilotToken.Key)
				require.NoError(t, err)
				var owned model.DomesticCommissionClaim
				require.NoError(t, y.Where("event_id = ?", got.EventID).Take(&owned).Error)
				read := func(claim model.DomesticCommissionClaim, tokenID int64) ([]model.AgencyBillingOutbox, error) {
					return model.DomesticCommissionBatch(t.Context(), y, claim, agency.ID, tokenID)
				}
				for i, amount := range []int64{0, 20, 50} {
					if amount != 0 {
						_, err = model.AgencyRefundWalletCharge(model.AgencyComponentRefundInput{UserID: uid, ChargeID: charge, ComponentID: "default", RefundID: fmt.Sprintf("%s-%d", charge, i), CumulativeQuota: amount, Reason: "fixture"}, pilotToken.Key)
						require.NoError(t, err)
					}
					rows, err := read(owned, tid)
					require.NoError(t, err)
					require.Len(t, rows, i+4)
					require.Equal(t, got.EventID, rows[3].EventID)
				}
				_, err = read(owned, tid+1)
				require.Error(t, err)
				bad := owned
				bad.EvidenceHash = model.AgencyComponentKey("other distributor")
				_, err = read(bad, tid)
				require.Error(t, err)
				for _, change := range []func(*gorm.DB) error{
					func(z *gorm.DB) error {
						return z.Create(&model.AgencyCommissionJob{EventID: got.EventID, Status: "pending"}).Error
					},
					func(z *gorm.DB) error {
						return z.Model(&model.AgencyFundingLedger{}).Where("user_id=? AND money_seq=1", uid).Update("paid_delta", 0).Error
					},
					func(z *gorm.DB) error {
						return z.Model(&model.AgencyBillingOutbox{}).Where("user_id=? AND money_seq=3", uid).Update("payload_hash", bad.EvidenceHash).Error
					},
					func(z *gorm.DB) error {
						return z.Where("user_id=? AND money_seq=5", uid).Delete(&model.AgencyBillingOutbox{}).Error
					},
					func(z *gorm.DB) error {
						return z.Model(&model.AgencyTopupFact{}).Where("user_id=?", uid).Update("payment_reference", "").Error
					},
				} {
					require.ErrorIs(t, y.Transaction(func(z *gorm.DB) error {
						require.NoError(t, change(z))
						rows, err := model.DomesticCommissionBatch(t.Context(), z, owned, agency.ID, tid)
						require.Error(t, err)
						require.Nil(t, rows)
						return rolledBack
					}), rolledBack)
				}
				otherQuote := quote
				otherQuote.FinancialChargeID = ""
				_, err = model.TryReserveAgencyWalletAndTokenWithSnapshot(customer.Id, pilotToken.Id, 10, pilotToken.Key, charge+"-other", 10, false, &otherQuote)
				require.NoError(t, err)
				_, err = read(owned, tid)
				require.ErrorContains(t, err, "mixed or missing source operations")
				return rolledBack
			}), rolledBack)
			t.Setenv("OPS_GATEWAY_ID", "gateway-overseas")
			legacyOnly(selected)
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			stale := selected
			stale.OccurredAtMS = plan.EffectiveAtMS - 1
			legacyOnly(stale)
			task := selected
			task.Endpoint = "/v1/videos"
			legacyOnly(task)
			task = selected
			task.BillingBasis = fmt.Sprintf(`{"version":"gateway-basis-v1","frozen_task_basis":{"version":%q}}`, model.AgencyTaskChargeBasisVersion)
			legacyOnly(task)
			original, err := model.AgencyCommitWalletCharge(selected, token.Key)
			require.NoError(t, err)
			require.Equal(t, agencycontract.ComponentSchemaVersion, original.SchemaVersion)
			require.Len(t, original.Components, 1)
			require.Equal(t, "default", original.Components[0].ComponentID)
			require.EqualValues(t, 40, original.CommissionAmountMicros)
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", "")
			replay, err := model.AgencyCommitWalletCharge(selected, token.Key)
			require.NoError(t, err)
			assert.Equal(t, original, replay)
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", scope)
			legacy, err := model.AgencyCommitWalletCharge(ordinary, token.Key)
			require.NoError(t, err)
			require.Equal(t, agencycontract.SchemaVersion, legacy.SchemaVersion)
			other, err := model.AgencyCommitWalletCharge(outside, token.Key)
			require.NoError(t, err)
			require.Equal(t, agencycontract.SchemaVersion, other.SchemaVersion)
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", "")
			cancelled = agencycontract.BillingEvent{FinancialChargeID: cancelled.FinancialChargeID, UserID: cancelled.UserID, BusinessStatus: "cancelled"}
			cancel, err := model.AgencyCommitWalletCharge(cancelled, token.Key)
			require.NoError(t, err)
			require.Equal(t, "cancelled", cancel.BillingStatus)
			t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "true")
			late := plan
			late.ChargeID = legacy.FinancialChargeID
			require.ErrorContains(t, enroll(late, true), "unsettled and eligible")
			proof, err := agencycontract.CanonicalHash(original)
			require.NoError(t, err)
			var claim model.DomesticCommissionClaim
			require.NoError(t, tx.Where("event_id = ?", original.EventID).Take(&claim).Error)
			assert.Equal(t, model.DomesticCommissionClaim{EventID: original.EventID, ChargeID: plan.ChargeID, UserID: plan.UserID,
				SourceHash: proof, EvidenceHash: plan.EvidenceHash, CutoverVersion: plan.CutoverVersion, EffectiveAtMS: plan.EffectiveAtMS}, claim)
			require.NoError(t, tx.Model(&model.DomesticCommissionClaim{}).Count(&count).Error)
			require.EqualValues(t, 1, count)
			require.ErrorContains(t, tx.Transaction(func(y *gorm.DB) error { return y.Delete(&claim).Error }), "ownership is immutable")
			require.ErrorContains(t, tx.Transaction(func(y *gorm.DB) error {
				return y.Create(&model.AgencyCommissionLedger{EventID: original.EventID, ComponentID: "model",
					EntryType: "earned", AgencyID: agency.ID, CurrencyCode: "CNY", AmountMicros: 40}).Error
			}), "ownership is immutable")
			refundInput := model.AgencyComponentRefundInput{UserID: original.UserID, ChargeID: plan.ChargeID,
				ComponentID: "default", RefundID: "partial-after-selection", CumulativeQuota: 50, Reason: "fixture refund"}
			refund, err := model.AgencyRefundWalletCharge(refundInput, token.Key)
			require.NoError(t, err)
			assert.EqualValues(t, 20, refund.ReversedCommissionAmountMicros)
			refundReplay, err := model.AgencyRefundWalletCharge(refundInput, token.Key)
			require.NoError(t, err)
			assert.Equal(t, refund, refundReplay)
			for _, event := range []agencycontract.BillingEvent{original, refund} {
				var delivery model.AgencyEventDelivery
				require.NoError(t, tx.Where("event_id = ?", event.EventID).Take(&delivery).Error)
				require.Equal(t, model.DomesticCommissionDeliveryPending, delivery.Status)
				require.ErrorContains(t, tx.Transaction(func(y *gorm.DB) error {
					return y.Model(&model.AgencyEventDelivery{}).Where("id = ?", delivery.ID).Update("status", "pending").Error
				}), "ownership is immutable")
			}
			// Rebuilding via the old producer's pending shape must not let an
			// unmodified worker pick up the refund of an OPS-owned settlement.
			require.NoError(t, tx.Where("event_id = ?", refund.EventID).Delete(&model.AgencyEventDelivery{}).Error)
			require.NoError(t, tx.Create(&model.AgencyEventDelivery{EventID: refund.EventID, Status: "pending", NextRetryAt: time.Now().Unix(), CreatedAt: time.Now().Unix()}).Error)
			var repaired model.AgencyEventDelivery
			require.NoError(t, tx.Where("event_id = ?", refund.EventID).Take(&repaired).Error)
			require.Equal(t, model.DomesticCommissionDeliveryPending, repaired.Status)
			if dialect == "sqlite" {
				require.ErrorContains(t, model.WithDomesticCommissionHead(t.Context(), tx, claim.EventID, func(model.DomesticCommissionHead) error {
					t.Fatal("SQLite cannot provide the payout row lock")
					return nil
				}), "locking source transaction")
			} else {
				refundHash, err := agencycontract.CanonicalHash(refund)
				require.NoError(t, err)
				require.NoError(t, model.WithDomesticCommissionHead(t.Context(), tx, claim.EventID, func(head model.DomesticCommissionHead) error {
					assert.Equal(t, claim, head.Claim)
					assert.Equal(t, refund.JournalRevision, head.Revision)
					assert.Equal(t, model.AgencyComponentKey(proof+refundHash), head.TimelineHash)
					return nil
				}))
			}
			app := New(tx, tx, Config{InstanceID: "compatible-consumer", FactProjectionEnabled: true, CommissionEnabled: true})
			var delivery model.AgencyEventDelivery
			require.NoError(t, tx.Where("event_id = ?", original.EventID).Take(&delivery).Error)
			leasing, lease, err := app.claimDelivery(delivery)
			require.NoError(t, err)
			require.True(t, leasing)
			delivery.Status, delivery.LeaseOwner, delivery.LeaseToken = model.DomesticCommissionDeliveryClaimed, app.config.InstanceID, lease
			require.NoError(t, app.markDelivery(delivery, "retry", errors.New("fixture transient error")))
			require.NoError(t, tx.Where("event_id = ?", original.EventID).Take(&delivery).Error)
			require.Equal(t, model.DomesticCommissionDeliveryRetry, delivery.Status)
			require.NoError(t, tx.Model(&model.AgencyEventDelivery{}).Where("event_id = ?", original.EventID).Update("next_retry_at", time.Now().Unix()).Error)
			// The new lane must coexist with the unchanged full worker: it
			// neither reclaims an expired ordinary lease nor bypasses that
			// user's earlier funding/reservation evidence.
			lane := New(tx, tx, Config{InstanceID: "selected-only-consumer", FactProjectionEnabled: true})
			var predecessor model.AgencyEventDelivery
			require.NoError(t, tx.Table((model.AgencyEventDelivery{}).TableName()+" AS d").Select("d.*").
				Joins("JOIN "+(model.AgencyBillingOutbox{}).TableName()+" AS o ON o.event_id=d.event_id").
				Where("o.user_id=? AND d.status='pending'", user.Id).Order("o.money_seq").Take(&predecessor).Error)
			// A runnable reservation is still the ordinary worker's job. Polling
			// the selected lane first must not claim a later settlement or spend
			// its retry budget before that reservation has a durable receipt.
			for _, state := range []string{"pending", "retry"} {
				require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
					ordinary := y.Model(&model.AgencyBillingOutbox{}).Select("event_id").Where("user_id = ?", user.Id)
					require.NoError(t, y.Model(&model.AgencyEventDelivery{}).
						Where("event_id IN (?) AND status = ?", ordinary, "pending").Updates(map[string]any{"status": state, "next_retry_at": time.Now().Unix() - 1}).Error)
					var before, after []model.AgencyEventDelivery
					require.NoError(t, y.Order("id").Find(&before).Error)
					selectedLane := New(y, y, Config{InstanceID: "selected-first", FactProjectionEnabled: true})
					n, err := selectedLane.RunDomesticCommissionConsumerOnce(t.Context(), 20)
					require.NoError(t, err)
					require.Zero(t, n)
					require.NoError(t, y.Order("id").Find(&after).Error)
					require.Equal(t, before, after, "ordinary predecessor: %s", state)
					return rolledBack
				}), rolledBack)
			}
			require.NoError(t, tx.Model(&predecessor).Updates(map[string]any{"status": "claimed", "lease_owner": "unchanged-old-worker",
				"lease_token": 7, "lease_until": time.Now().Add(-time.Minute).Unix()}).Error)
			require.NoError(t, tx.Model(&model.AgencyEventDelivery{}).Where("event_id=?", original.EventID).
				Updates(map[string]any{"status": model.DomesticCommissionDeliveryClaimed, "lease_until": time.Now().Add(-time.Minute).Unix()}).Error)
			// The ordinary-only replacement must not recover the independent
			// consumer's expired lease, or skip the selected settlement to bill
			// the same customer's next ordinary charge.
			require.ErrorIs(t, tx.Transaction(func(y *gorm.DB) error {
				worker := New(y, y, Config{InstanceID: "ordinary", FactProjectionEnabled: true, CommissionEnabled: true, KeepSelectedConsumer: true})
				independent := New(y, y, Config{InstanceID: "independent", FactProjectionEnabled: true})
				var expired, after, next model.AgencyEventDelivery
				require.NoError(t, y.Where("event_id = ?", original.EventID).Take(&expired).Error)
				require.NoError(t, worker.RunConsumerOnce(t.Context(), 50))
				require.NoError(t, y.First(&after, expired.ID).Error)
				require.Equal(t, expired, after)
				peer := componentBillingFixture()
				peer.EventID, peer.FinancialChargeID, peer.OperationID = key+"-peer", key+"-peer-charge", key+"-peer-op"
				peerDelivery := commitComponentBillingFixture(t, y, peer)
				require.NoError(t, y.Model(&after).Update("status", model.DomesticCommissionDeliveryRetry).Error)
				require.NoError(t, y.First(&after, expired.ID).Error)
				claimed, _, err := worker.claimDelivery(after)
				require.Error(t, err)
				require.False(t, claimed)
				require.NoError(t, worker.RunConsumerOnce(t.Context(), 1))
				require.NoError(t, y.First(&peerDelivery, peerDelivery.ID).Error)
				require.Equal(t, "done", peerDelivery.Status, "another customer's first charge must not wait for the selected customer")
				require.NoError(t, worker.RunConsumerOnce(t.Context(), 50))
				require.NoError(t, y.Where("event_id = ?", legacy.EventID).Take(&next).Error)
				require.Equal(t, "pending", next.Status)
				require.Zero(t, next.Attempts)
				processed, err := independent.RunDomesticCommissionConsumerOnce(t.Context(), 20)
				require.NoError(t, err)
				require.Equal(t, 1, processed, "only the original is ready")
				require.NoError(t, worker.RunConsumerOnce(t.Context(), 50))
				var waitingRefund model.AgencyEventDelivery
				require.NoError(t, y.Where("event_id = ?", refund.EventID).Take(&waitingRefund).Error)
				require.Equal(t, model.DomesticCommissionDeliveryPending, waitingRefund.Status)
				require.Zero(t, waitingRefund.Attempts)
				processed, err = independent.RunDomesticCommissionConsumerOnce(t.Context(), 20)
				require.NoError(t, err)
				require.Equal(t, 1, processed, "refund follows the intervening ordinary charges")
				processed, err = independent.RunDomesticCommissionConsumerOnce(t.Context(), 20)
				require.NoError(t, err)
				require.Zero(t, processed)
				for id, owner := range map[string]string{original.EventID: "independent", refund.EventID: "independent", legacy.EventID: "ordinary", other.EventID: "ordinary"} {
					var item model.AgencyEventDelivery
					require.NoError(t, y.Where("event_id = ?", id).Take(&item).Error)
					require.Equal(t, "done", item.Status)
					require.Equal(t, owner, item.LeaseOwner)
				}
				for _, target := range []any{&model.AgencyCommissionLedger{}, &model.AgencyCommissionJob{}} {
					require.NoError(t, y.Model(target).Where("event_id IN ?", []string{original.EventID, refund.EventID}).Count(&count).Error)
					require.Zero(t, count)
				}
				return rolledBack
			}), rolledBack)
			var ordinaryBefore, ordinaryAfter []model.AgencyEventDelivery
			ordinaryQuery := tx.Where("event_id NOT IN ?", []string{original.EventID, refund.EventID}).Order("id")
			require.NoError(t, ordinaryQuery.Find(&ordinaryBefore).Error)
			t.Setenv("OPS_GATEWAY_ID", "gateway-overseas")
			// Even the full worker must leave the domestic expired claim alone.
			require.NoError(t, tx.SavePoint("region_probe").Error)
			require.NoError(t, app.RunConsumerOnce(t.Context(), 1))
			require.NoError(t, tx.Where("event_id=?", original.EventID).Take(&delivery).Error)
			assert.Equal(t, model.DomesticCommissionDeliveryClaimed, delivery.Status)
			require.NoError(t, tx.RollbackTo("region_probe").Error)
			_, err = lane.RunDomesticCommissionConsumerOnce(t.Context(), 20)
			require.ErrorContains(t, err, "exact domestic gateway")
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			_, err = app.RunDomesticCommissionConsumerOnce(t.Context(), 20)
			require.ErrorContains(t, err, "fact-only")
			canceled, stop := context.WithCancel(t.Context())
			stop()
			_, err = lane.RunDomesticCommissionConsumerOnce(canceled, 20)
			require.ErrorIs(t, err, context.Canceled)
			processed, err := lane.RunDomesticCommissionConsumerOnce(t.Context(), 20)
			require.NoError(t, err)
			assert.Zero(t, processed)
			require.NoError(t, ordinaryQuery.Find(&ordinaryAfter).Error)
			assert.Equal(t, ordinaryBefore, ordinaryAfter, "selected lane must leave all ordinary leases and rows untouched")
			require.NoError(t, tx.Where("event_id=?", original.EventID).Take(&delivery).Error)
			assert.Equal(t, model.DomesticCommissionDeliveryRetry, delivery.Status)
			// A stop racing an ordinary claim must finish that row and yield.
			// Let the old lane complete only the preceding funding events.
			require.NoError(t, tx.Model(&predecessor).Updates(map[string]any{"status": "pending", "lease_until": 0}).Error)
			require.NoError(t, tx.Model(&model.AgencyEventDelivery{}).Where("event_id=?", original.EventID).
				Update("next_retry_at", time.Now().Add(time.Hour).Unix()).Error)
			ordinaryCtx, stopOrdinary := context.WithCancel(t.Context())
			ordinaryHook := "test:stop-after-ordinary-claim"
			require.NoError(t, tx.Callback().Update().After("gorm:update").Register(ordinaryHook, func(update *gorm.DB) {
				if values, ok := update.Statement.Dest.(map[string]any); ok && values["status"] == "claimed" && update.RowsAffected == 1 {
					stopOrdinary()
				}
			}))
			processed, err = app.runConsumerBatch(ordinaryCtx, 50)
			stopOrdinary()
			require.NoError(t, tx.Callback().Update().Remove(ordinaryHook))
			if err != nil {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.Equal(t, 1, processed)
			require.NoError(t, app.RunConsumerOnce(t.Context(), 50))
			require.NoError(t, tx.Model(&model.AgencyEventDelivery{}).Where("event_id=?", original.EventID).Update("next_retry_at", time.Now().Unix()).Error)
			require.NoError(t, ordinaryQuery.Find(&ordinaryBefore).Error)
			draining, stopClaiming := context.WithCancel(t.Context())
			callback := "test:selected-lane-stop-after-claim"
			require.NoError(t, tx.Callback().Update().After("gorm:update").Register(callback, func(update *gorm.DB) {
				if values, ok := update.Statement.Dest.(map[string]any); ok && values["status"] == model.DomesticCommissionDeliveryClaimed && update.RowsAffected == 1 {
					stopClaiming()
				}
			}))
			processed, err = app.runConsumerBatch(draining, 20)
			require.NoError(t, tx.Callback().Update().Remove(callback))
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, 1, processed, "original completes; refund waits for intervening ordinary money sequences")
			require.NoError(t, ordinaryQuery.Find(&ordinaryAfter).Error)
			assert.Equal(t, ordinaryBefore, ordinaryAfter)
			require.NoError(t, tx.Where("event_id=?", original.EventID).Take(&delivery).Error)
			assert.Equal(t, "done", delivery.Status, "cancellation waits for the claimed financial transaction")
			processed, err = lane.RunDomesticCommissionConsumerOnce(t.Context(), 20)
			require.NoError(t, err)
			assert.Zero(t, processed)
			require.NoError(t, tx.Where("event_id=?", refund.EventID).Take(&repaired).Error)
			require.Equal(t, model.DomesticCommissionDeliveryPending, repaired.Status)
			require.Zero(t, repaired.Attempts)
			// Drain the intervening ordinary charges without relying on a failed
			// selected attempt to delay the refund until the successor starts.
			ordinaryOnly := New(tx, tx, Config{InstanceID: "ordinary-drain", FactProjectionEnabled: true, CommissionEnabled: true, KeepSelectedConsumer: true})
			for range 2 {
				require.NoError(t, ordinaryOnly.RunConsumerOnce(t.Context(), 50))
			}
			var stillPending model.AgencyEventDelivery
			require.NoError(t, tx.Where("event_id=?", refund.EventID).Take(&stillPending).Error)
			require.Equal(t, repaired, stillPending)
			// A restarted full Hub must finish the refund, even though the
			// compatibility consumer recovered its expired claim earlier.
			replacement := New(tx, tx, Config{InstanceID: "next-full-worker", FactProjectionEnabled: true, CommissionEnabled: true})
			processed, err = replacement.runConsumerBatch(t.Context(), 20)
			require.NoError(t, err)
			assert.Equal(t, 1, processed)
			require.NoError(t, tx.Where("event_id=?", refund.EventID).Take(&repaired).Error)
			assert.Equal(t, "done", repaired.Status)
			assert.Equal(t, replacement.config.InstanceID, repaired.LeaseOwner)
			assert.Equal(t, app.config.InstanceID, delivery.LeaseOwner)
			assert.Zero(t, repaired.LeaseUntil)
			assert.Zero(t, delivery.LeaseUntil)
			processed, err = lane.RunDomesticCommissionConsumerOnce(t.Context(), 20)
			require.NoError(t, err)
			assert.Zero(t, processed, "completed selected deliveries are not replayed")
			for _, target := range []any{&model.AgencyCommissionLedger{}, &model.AgencyCommissionJob{}} {
				require.NoError(t, tx.Model(target).Where("event_id IN ?", []string{original.EventID, refund.EventID}).Count(&count).Error)
				assert.Zero(t, count)
			}
			require.NoError(t, tx.Model(&model.AgencySourceEvent{}).Where("event_id IN ? AND processing_status = 'done'",
				[]string{original.EventID, refund.EventID, legacy.EventID, other.EventID, cancel.EventID}).Count(&count).Error)
			assert.EqualValues(t, 4, count, "non-component cancellation may be skipped")
			require.NoError(t, tx.Model(&model.AgencyUsageFact{}).Where("event_id = ?", original.EventID).Count(&count).Error)
			assert.EqualValues(t, 1, count)
			require.NoError(t, tx.Model(&model.AgencyCommissionLedger{}).Where("event_id IN ? AND entry_type = 'earned'", []string{legacy.EventID, other.EventID}).Count(&count).Error)
			assert.EqualValues(t, 2, count)
		})
	}
}

// This crosses the real wallet transaction, immutable outbox, worker, reports
// and refund transaction. It does not manufacture committed financial events.
func TestComponentGatewayRefundAndProjectionAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := reconciliationConcurrentDB(t, dialect)
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}))
			tx := db.Begin()
			require.NoError(t, tx.Error)
			priorDB, priorRedis := model.DB, common.RedisEnabled
			priorMain, priorLog := common.MainDatabaseType(), common.LogDatabaseType()
			model.DB, common.RedisEnabled = tx, false
			common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
			t.Cleanup(func() {
				model.DB, common.RedisEnabled = priorDB, priorRedis
				common.SetDatabaseTypes(priorMain, priorLog)
				require.NoError(t, tx.Rollback().Error)
			})
			t.Setenv("AGENCY_COMPONENT_BILLING_ENABLED", "true")
			app := New(tx, tx, Config{BasePath: "/agency", InstanceID: "component-integration"})
			prefix := "integrated-" + common.GetUUID()[:10]
			agency := model.Agency{Code: prefix, DisplayName: "Component integration", InviteCode: common.GetUUID()[:10], Status: "active", Version: 1}
			require.NoError(t, tx.Create(&agency).Error)
			policyJSON, err := common.Marshal(agencycontract.Policy{DefaultSettlementBPS: 6000, DefaultSalesBPS: 9000, SalesCapBPS: 30000})
			require.NoError(t, err)
			policy := model.AgencyPricePolicyVersion{AgencyID: agency.ID, Revision: 1, PolicyJSON: string(policyJSON), PolicyHash: "fixture-policy"}
			require.NoError(t, tx.Create(&policy).Error)
			require.NoError(t, tx.Model(&agency).Update("current_policy_version_id", policy.ID).Error)
			user := model.User{Username: prefix, AffCode: prefix, Status: common.UserStatusEnabled,
				BillingMode: model.AgencyDurableBillingMode, FundingVersion: 1, Quota: 100}
			require.NoError(t, tx.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: prefix, RemainQuota: 100, Status: common.TokenStatusEnabled}
			require.NoError(t, tx.Create(&token).Error)
			require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: int64(user.Id), Version: 1}).Error)
			require.NoError(t, model.RecordAgencyTopup(tx, int64(user.Id), "payment", prefix+"-topup", "payment_callback", 60, 40))
			snapshot := &agencycontract.PricingSnapshot{AgencyID: agency.ID, BindingID: 1, CommissionEligible: true,
				OriginModelName: "frozen-model", SettlementBPS: 6000, SalesBPS: 9000, CurrencyCode: "TOKENS", QuotaPerUnit: "1", ExchangeRate: "1"}
			_, _, err = model.TryReserveAgencyWalletAndTokenWithSequence(user.Id, token.Id, 100, token.Key, prefix, 100, false, snapshot)
			require.NoError(t, err)
			original, err := model.AgencyCommitWalletCharge(agencycontract.BillingEvent{FinancialChargeID: prefix, UserID: int64(user.Id),
				OriginModelName: "untrusted-recovery-metadata", BusinessStatus: "success", ChargedTotalQuota: 100,
				CommissionableQuota: 90, NoncommissionableQuota: 10, SettlementCostQuota: 60, TheoreticalCommissionQuota: 30,
				Components: []agencycontract.BillingComponent{
					{ComponentID: "Model", ChargedTotalQuota: 45, CommissionableQuota: 45, SettlementCostQuota: 30, TheoreticalCommissionQuota: 15, CommissionEligible: true},
					{ComponentID: "model", ChargedTotalQuota: 45, CommissionableQuota: 45, SettlementCostQuota: 30, TheoreticalCommissionQuota: 15, CommissionEligible: true},
					{ComponentID: "fee", ChargedTotalQuota: 10, NoncommissionableQuota: 10},
				}}, token.Key)
			require.NoError(t, err)
			assert.Equal(t, "frozen-model", original.OriginModelName)
			assert.Equal(t, 6000, original.SettlementBPS)
			assert.Equal(t, int64(18), original.CommissionAmountMicros)
			verifyComponentFundingEvidence(t, app, prefix)
			for _, refund := range []struct {
				component, id        string
				cumulative, reversed int64
			}{
				{"fee", "fee-full", 10, 0}, {"model", "lower-partial", 15, 3},
				{"model", "lower-full", 45, 6}, {"Model", "upper-full", 45, 9},
			} {
				input := model.AgencyComponentRefundInput{UserID: int64(user.Id), ChargeID: prefix, ComponentID: refund.component,
					RefundID: prefix + refund.id, CumulativeQuota: refund.cumulative, Reason: "model_after_sale"}
				event, err := model.AgencyRefundWalletCharge(input, token.Key)
				require.NoError(t, err)
				assert.Equal(t, refund.reversed, event.ReversedCommissionAmountMicros)
				replay, err := model.AgencyRefundWalletCharge(input, token.Key)
				require.NoError(t, err)
				assert.Equal(t, event.EventID, replay.EventID)
				verifyComponentFundingEvidence(t, app, prefix)
			}
			// The original is deliberately delivered after all refunds committed.
			require.NoError(t, app.RunConsumerOnce(context.Background(), 20))
			var deliveries []model.AgencyEventDelivery
			require.NoError(t, tx.Where("event_id IN (?)", tx.Model(&model.AgencyBillingOutbox{}).Select("event_id").Where("user_id = ?", user.Id)).Find(&deliveries).Error)
			require.Len(t, deliveries, 7, "topup, reservation, finalization and four refund operations")
			for _, delivery := range deliveries {
				assert.Equal(t, "done", delivery.Status, delivery.EventID)
			}
			var balances []model.AgencyCommissionBalance
			require.NoError(t, tx.Where("agency_id = ?", agency.ID).Find(&balances).Error)
			require.Len(t, balances, 1)
			assert.Equal(t, int64(18), balances[0].EarnedMicros)
			assert.Equal(t, int64(18), balances[0].ReversedMicros)
			assert.Zero(t, balances[0].AvailableMicros)
			var lower, upper model.AgencyCommissionLedger
			require.NoError(t, tx.Where("event_id = ? AND component_key = ?", original.EventID, model.AgencyComponentKey("model")).First(&lower).Error)
			require.NoError(t, tx.Where("event_id = ? AND component_key = ?", original.EventID, model.AgencyComponentKey("Model")).First(&upper).Error)
			assert.NotEqual(t, upper.ID, lower.ID)
			var lowerReversed int64
			require.NoError(t, tx.Model(&model.AgencyCommissionLedger{}).Where("original_entry_id = ?", lower.ID).Select("SUM(amount_micros)").Scan(&lowerReversed).Error)
			assert.Equal(t, int64(-9), lowerReversed)
			require.NoError(t, tx.First(&user, user.Id).Error)
			require.NoError(t, tx.First(&token, token.Id).Error)
			assert.Equal(t, 100, user.Quota)
			assert.Equal(t, 100, token.RemainQuota)
			assert.Zero(t, token.UsedQuota)
			var source model.AgencyFundingLot
			require.NoError(t, tx.Where("source_id = ?", prefix+"-topup").First(&source).Error)
			assert.Equal(t, int64(60), source.PaidAvailable)
			assert.Equal(t, int64(40), source.BonusAvailable)
			response := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(response)
			now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*60*60)).Format("2006-01-02")
			ctx.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/reports/summary?start_date="+now+"&end_date="+now, nil)
			ctx.Set("agency_identity", &Identity{ActorType: ActorTypeOperator, ActorID: 1, AgencyID: &agency.ID})
			app.reportSummary(ctx)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var report struct {
				Data struct {
					Calls            string
					ChargedQuota     string `json:"charged_quota"`
					CommissionMicros string `json:"commission_micros"`
					ReversalMicros   string `json:"reversal_micros"`
				}
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &report))
			assert.Equal(t, "1", report.Data.Calls, "three billed components represent one request")
			assert.Equal(t, "100", report.Data.ChargedQuota)
			assert.Equal(t, "18", report.Data.CommissionMicros)
			assert.Equal(t, "18", report.Data.ReversalMicros)
		})
	}
}

func verifyComponentFundingEvidence(t *testing.T, app *App, chargeID string) {
	t.Helper()
	var operations []model.AgencyBillingOperation
	require.NoError(t, app.db.Where("charge_id = ? AND operation IN ?", chargeID, []string{"finalize", "reverse"}).Find(&operations).Error)
	require.NotEmpty(t, operations)
	for _, operation := range operations {
		result, err := reconciliationEvidence(app.db, model.AgencyReconciliationIssue{ObjectType: "billing_operation", ObjectID: operation.OperationID, Status: "open"}, false)
		require.NoError(t, err)
		assert.Equal(t, "consistent", result.State, "%s: %+v", operation.OperationID, result.Checks)
	}
	var components []model.AgencyChargeComponent
	require.NoError(t, app.db.Where("charge_id = ?", chargeID).Find(&components).Error)
	require.NotEmpty(t, components)
	for _, component := range components {
		result, err := reconciliationEvidence(app.db, model.AgencyReconciliationIssue{ObjectType: "charge_component", ObjectID: stringID(component.ID), Status: "open"}, false)
		require.NoError(t, err)
		assert.Equal(t, "consistent", result.State, "%s: %+v", component.ComponentID, result.Checks)
		assert.Equal(t, []string{"verify_resolved"}, result.AllowedActions)
	}
}

func TestComponentReadinessRejectsMissingFinancialUniqueness(t *testing.T) {
	app := newAgencyTestApp(t)
	app.SetReady(true)
	require.NoError(t, app.db.Migrator().DropIndex(&model.AgencyCommissionLedger{}, "uidx_agency_commission_component_key"))
	response := httptest.NewRecorder()
	app.Router().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/agency/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.Contains(t, response.Body.String(), "uidx_agency_commission_component_key")
	require.NoError(t, model.MigrateAgency(app.db))
	response = httptest.NewRecorder()
	app.Router().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/agency/readyz", nil))
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "agency-billing-v2")
}

func TestTieredGatewaySettlementRefundAndDailyStats(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := reconciliationConcurrentDB(t, dialect)
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.SystemTask{}))
			prior, redis := model.DB, common.RedisEnabled
			main, log := common.MainDatabaseType(), common.LogDatabaseType()
			common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
			t.Cleanup(func() { model.DB, common.RedisEnabled = prior, redis; common.SetDatabaseTypes(main, log) })
			t.Setenv("AGENCY_COMPONENT_BILLING_ENABLED", "true")
			for _, paid := range []int64{100, 60, 0} {
				t.Run(fmt.Sprintf("paid-%d", paid), func(t *testing.T) {
					tx := db.Begin()
					require.NoError(t, tx.Error)
					defer tx.Rollback()
					model.DB, common.RedisEnabled = tx, false
					app := New(tx, tx, Config{InstanceID: "tiered-integration"})
					ref := "tier-" + common.GetUUID()[:10]
					user := model.User{Username: ref, AffCode: ref, Status: common.UserStatusEnabled, BillingMode: model.AgencyDurableBillingMode, FundingVersion: 1, Quota: 100}
					require.NoError(t, tx.Create(&user).Error)
					token := model.Token{UserId: user.Id, Key: ref, RemainQuota: 100, Status: common.TokenStatusEnabled}
					require.NoError(t, tx.Create(&token).Error)
					uid := int64(user.Id)
					require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: uid, Version: 1}).Error)
					require.NoError(t, model.RecordAgencyTopup(tx, uid, "payment", ref+"-topup", "payment_callback", paid, 100-paid))
					parent, child, sales := int64(581), int64(582), 9000
					snapshot := &agencycontract.PricingSnapshot{AgencyID: child, BindingID: 1, CommissionEligible: true, OriginModelName: "tier-test", SettlementBPS: 8000, SalesBPS: sales, CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "1", PlatformCostBPS: 5000, Hierarchy: []agencycontract.PricingTierNode{{AgencyID: parent, Depth: 1, CostBPS: 6000}, {AgencyID: child, Depth: 2, CostBPS: 8000, ParentAgencyID: &parent, SalesBPS: &sales}}}
					_, _, err := model.TryReserveAgencyWalletAndTokenWithSequence(user.Id, token.Id, 20, token.Key, ref, 20, false, snapshot)
					require.NoError(t, err)
					input := agencycontract.BillingEvent{FinancialChargeID: ref, UserID: uid, StandardQuota: 100, BusinessStatus: "success", ChargedTotalQuota: 100, CommissionableQuota: 90, NoncommissionableQuota: 10, SettlementCostQuota: 80, TheoreticalCommissionQuota: 10, Components: []agencycontract.BillingComponent{
						{ComponentID: "model", StandardQuota: 100, ChargedTotalQuota: 90, CommissionableQuota: 90, SettlementCostQuota: 80, TheoreticalCommissionQuota: 10, CommissionEligible: true},
						{ComponentID: "fee", ChargedTotalQuota: 10, NoncommissionableQuota: 10}}}
					// The gateway restarts after the upstream succeeded and the final funding transaction failed.
					input.TokenID, input.OriginModelName, input.CurrencyCode = &snapshot.TokenID, snapshot.OriginModelName, snapshot.CurrencyCode
					input.Endpoint, input.OccurredAtMS = "/v1/chat/completions", time.Now().UnixMilli()
					require.NoError(t, model.DeferAgencyChatSettlement(input))
					require.NoError(t, model.DeferAgencyChatSettlement(input))
					conflict := input
					conflict.ChargedTotalQuota--
					require.ErrorIs(t, model.DeferAgencyChatSettlement(conflict), model.ErrAgencyChargeConflict)
					_, err = model.AgencyCommitWalletCharge(conflict, token.Key)
					require.ErrorIs(t, err, model.ErrAgencyChargeConflict)
					model.DB = tx.Session(&gorm.Session{NewDB: true})
					for range 2 {
						require.NoError(t, model.RecoverAgencyChatSettlements(10))
					}
					var finalOps int64
					require.NoError(t, tx.Model(&model.AgencyBillingOperation{}).Where("charge_id = ? AND operation = ?", ref, "finalize").Count(&finalOps).Error)
					require.EqualValues(t, 1, finalOps)
					var messages int64
					require.NoError(t, tx.Model(&model.SystemTask{}).Where("type = ?", model.AgencySettlementReceiptTask).Count(&messages).Error)
					require.EqualValues(t, 1, messages)
					original, err := model.AgencyCommitWalletCharge(input, token.Key)
					require.NoError(t, err)
					require.Equal(t, paid, original.PaidAllocatedQuota)
					require.Equal(t, 100-paid, original.NonpaidAllocatedQuota)
					require.EqualValues(t, paid*3/10, original.CommissionQuota)
					require.Len(t, original.CommissionSplits, 2)
					again, err := model.AgencyCommitWalletCharge(input, token.Key)
					require.NoError(t, err)
					require.Equal(t, original.EventID, again.EventID)
					input.ChargedTotalQuota++
					_, err = model.AgencyCommitWalletCharge(input, token.Key)
					require.ErrorIs(t, err, model.ErrAgencyChargeConflict)
					for i, cumulative := range []int64{1, 37, 100} {
						cmd := model.AgencyComponentRefundInput{UserID: uid, ChargeID: ref, RefundID: fmt.Sprintf("%s-%d", ref, i), CumulativeQuota: cumulative, Reason: "model_after_sale"}
						result, err := model.AgencyRefundWalletCharge(cmd, token.Key)
						require.NoError(t, err)
						replay, err := model.AgencyRefundWalletCharge(cmd, token.Key)
						require.NoError(t, err)
						require.Equal(t, result.EventID, replay.EventID)
						cmd.CumulativeQuota++
						_, err = model.AgencyRefundWalletCharge(cmd, token.Key)
						require.ErrorIs(t, err, model.ErrAgencyChargeConflict)
						require.NoError(t, tx.First(&user, user.Id).Error)
						require.NoError(t, tx.First(&token, token.Id).Error)
						require.EqualValues(t, cumulative, user.Quota)
						require.EqualValues(t, cumulative, token.RemainQuota)
					}
					verifyComponentFundingEvidence(t, app, ref)
					for range 2 {
						require.NoError(t, app.RunConsumerOnce(t.Context(), 32))
					}
					var pending int64
					require.NoError(t, tx.Model(&model.AgencyEventDelivery{}).Where("status <> ?", "done").Count(&pending).Error)
					require.Zero(t, pending)
					for _, id := range []int64{parent, child} {
						earned, calls := paid*4/10, int64(0)
						if id == child {
							earned, calls = paid*2/10, 1
						}
						var stats []model.AgencyDailyStat
						require.NoError(t, tx.Where("agency_id = ?", id).Find(&stats).Error)
						var sum model.AgencyDailyStat
						for _, row := range stats {
							sum.Calls += row.Calls
							sum.CommissionMicros += row.CommissionMicros
							sum.ReversalMicros += row.ReversalMicros
							sum.ChargedQuota += row.ChargedQuota
						}
						assert.Equal(t, calls, sum.Calls)
						assert.Equal(t, calls*100, sum.ChargedQuota)
						assert.Equal(t, earned, sum.CommissionMicros)
						assert.Equal(t, earned, sum.ReversalMicros)
						var balance model.AgencyCommissionBalance
						require.NoError(t, tx.Where("agency_id = ?", id).Find(&balance).Error)
						assert.Equal(t, earned, balance.EarnedMicros)
						assert.Equal(t, earned, balance.ReversedMicros)
						assert.Zero(t, balance.AvailableMicros)
					}
				})
			}
		})
	}
}
