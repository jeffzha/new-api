package main

import (
	"encoding/base64"
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestProviderStatements(t *testing.T) {
	prevRedis := common.RedisEnabled
	common.RedisEnabled = false
	defer func() { common.RedisEnabled = prevRedis }()
	for _, engine := range []string{"sqlite", "postgres", "mysql"} {
		t.Run(engine, func(t *testing.T) {
			var driver gorm.Dialector = sqlite.Open(":memory:")
			versionQuery := "SELECT sqlite_version()"
			if engine != "sqlite" {
				dsn := os.Getenv("AGENCY_HUB_TEST_" + strings.ToUpper(engine) + "_DSN")
				if os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" || dsn == "" {
					t.Skip("isolated database required")
				}
				if engine == "postgres" {
					driver = postgres.Open(dsn)
				} else {
					driver = mysql.Open(dsn)
				}
				versionQuery = "SELECT version()"
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			var v string
			require.NoError(t, db.Raw(versionQuery).Scan(&v).Error)
			t.Log(v)
			pool, err := db.DB()
			require.NoError(t, err)
			defer pool.Close()
			require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.User{}, &model.Token{}, &model.Log{}, &model.OpsFee{}, &model.OpsRequestEvent{}, &model.OpsUpstreamAttempt{}))
			require.NoError(t, model.MigrateAgency(db))
			require.NoError(t, model.MigrateCNFinance(db, "gateway-production"))
			tx := db.Begin()
			defer tx.Rollback()
			prev := model.DB
			model.DB = tx
			defer func() { model.DB = prev }()

			t.Setenv("OPS_CN_FINANCE_V2_ENABLED", "true")
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")

			for _, mode := range []string{"reverse", "linked", "paid", "grant", "old", "flash", "legacy", "nonstream"} {
				t.Run(mode, func(t *testing.T) {
					cid := "statement-" + mode
					u := model.User{Username: cid, AffCode: mode, Password: "fixture", Quota: 3300000000, UsedQuota: 39347, FundingVersion: 1, BillingMode: model.AgencyDurableBillingMode}
					if mode == "legacy" {
						u.BillingMode = "legacy"
					} else if mode == "paid" {
						u.Quota = 10000
					}
					require.NoError(t, tx.Create(&u).Error)
					uid := int64(u.Id)
					before := u.Quota
					tk := model.Token{UserId: u.Id, Key: cid, UnlimitedQuota: true}
					require.NoError(t, tx.Create(&tk).Error)
					tid := int64(tk.Id)
					ch := model.Channel{Name: cid, Key: "fixture", UsedQuota: 39347}
					require.NoError(t, tx.Create(&ch).Error)
					snap := agencycontract.PricingSnapshot{UserID: uid, TokenID: tid, FinancialChargeID: cid, AgencyID: 8, BindingID: 9, OriginModelName: "deepseek-v4-1-flash-1017", CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "7.3", SalesBPS: 7000, SettlementBPS: 4700, CommissionEligible: true}
					d := model.ProviderStatement{Channel: int64(ch.Id), Token: tid, Reserve: 533326, Provider: "locopal", Input: 202171, Output: 12, ProviderQuota: 84932, Actual: 19391, PostedAt: 1797489095, Backup: strings.Repeat("c", 64), Evidence: strings.Repeat("a", 64), ChargeHash: digest([]byte(cid)), RequestHash: digest([]byte("up-" + cid))}
					station := "0.574466"
					if mode == "paid" {
						d.Reserve = 7870
						d.Expected = 6004
						d.Actual = 7656
						d.Input = 100861
						d.Output = 1653
						d.PostedAt = 1797501988
						d.ProviderQuota = 22569
						station = "0.087658"
						require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: uid, Version: 1}).Error)
						require.NoError(t, model.RecordAgencyTopup(tx, uid, "payment_self", cid, "payment_callback", 10000, 0, &model.TopupFundingSnapshot{Payment: &model.TopupPaymentSnapshot{PaymentReference: cid, ActualMoney: "0.146", CurrencyCode: "CNY"}}))
						parent := int64(7)
						sale := 5200
						snap.SalesBPS = sale
						snap.SettlementBPS = sale
						snap.Hierarchy = []agencycontract.PricingTierNode{{AgencyID: parent, Depth: 1, CostBPS: 4700}, {AgencyID: 8, Depth: 2, ParentAgencyID: &parent, CostBPS: sale, SalesBPS: &sale}}
					} else if mode == "legacy" {
						snap.OriginModelName = "deepseek-v4.1-flash"
						d.Expected = 39347
						d.Actual = 0
						d.Reserve = 0
						d.Provider = "uzoom"
						d.ProviderQuota = 0
						require.NoError(t, tx.Model(&tk).Updates(map[string]any{"used_quota": 39347, "remain_quota": -39347}).Error)
					} else {
						require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: uid, Version: 1, NonpaidAvailable: int64(u.Quota)}).Error)
						lot := model.AgencyFundingLot{UserID: uid, SourceKind: "provisioning_opening", SourceID: cid, BonusInitial: int64(u.Quota), BonusAvailable: int64(u.Quota), Version: 1}
						if mode == "grant" {
							lot.SourceKind = "admin_adjustment"
							lot.CompletionSource = "quota_adjustment"
							lot.ActorUserID = 1
							require.NoError(t, tx.Create(&model.AgencyTopupFact{SourceOperationID: cid, SourceID: cid, UserID: uid, FundingSource: lot.SourceKind, PaymentStatus: "success", InitiatedByUserID: 1, BonusQuota: lot.BonusInitial, CreditedQuota: lot.BonusInitial}).Error)
						}
						if mode == "old" {
							lot.CreatedAt = d.PostedAt + 1
							lot.MoneySeq = 1
							d.Reserve = 0
							require.NoError(t, tx.Model(&model.AgencyFundingAccount{}).Where("user_id=?", uid).Updates(map[string]any{"money_seq": 1, "opening_snapshot": `{"basis":"verified_topup_legacy_reconstruction_v1","quota":3300000000,"nonpaid":3300000000,"paid":0,"paid_consumed":0,"debt":0}`}).Error)
							require.NoError(t, tx.Model(&tk).Updates(map[string]any{"used_quota": 39347, "remain_quota": -39347}).Error)
						}
						require.NoError(t, tx.Create(&lot).Error)
						if mode == "old" {
							require.NoError(t, tx.Create(&model.AgencyFundingLedger{UserID: uid, OperationID: cid, LotID: &lot.ID, MoneySeq: 1, NonpaidDelta: lot.BonusInitial, NonpaidAfter: lot.BonusInitial, SourceKind: lot.SourceKind}).Error)
						}
						if mode == "flash" || mode == "nonstream" {
							snap.OriginModelName = "deepseek-v4.1-flash"
							snap.SalesBPS = 5000
							snap.SettlementBPS = 5000
							d.Expected = 39347
							d.Actual = 0
							d.Output = 0
							if mode == "nonstream" {
								d.Output = 1
								snap.SalesBPS = 7000
							}
							d.Provider = "uzoom"
							d.ProviderQuota = 0
						}
						if mode == "reverse" || mode == "grant" || mode == "old" {
							snap.OriginModelName = "deepseek-v4-pro"
							d.Expected = 39347
							d.Actual = 0
							d.Provider = "uzoom"
							d.ProviderQuota = 0
						}
					}
					typ := model.LogTypeConsume
					var j model.AgencyBillingJournal
					var lot model.AgencyFundingLot
					if mode != "old" && mode != "legacy" {
						_, err := model.TryReserveAgencyWalletAndTokenWithSnapshot(u.Id, tk.Id, int(d.Reserve), tk.Key, cid, d.Reserve, true, &snap)
						require.NoError(t, err)

						if mode != "paid" {
							status := "success"
							if mode == "linked" {
								status = "cancelled"
								typ = model.LogTypeError
							}
							_, err = model.AgencyCommitWalletChargeTx(tx, agencycontract.BillingEvent{UserID: uid, FinancialChargeID: cid, BusinessStatus: status, ChargedTotalQuota: d.Expected, CommissionableQuota: d.Expected}, tk.Key)
							require.NoError(t, err)
						}
						require.NoError(t, tx.Where("charge_id=?", cid).Take(&j).Error)
					}
					if mode != "legacy" {
						require.NoError(t, tx.Where("user_id=?", uid).Take(&lot).Error)
					}
					d.Journal = j.ID
					d.Lot = lot.ID
					expr := base64.StdEncoding.EncodeToString([]byte(`tier("base", p * 0.273972602739726 + cr * 0.00547945205479452 + c * 1.095890410958904)`))
					l := model.Log{UserId: u.Id, TokenId: tk.Id, ChannelId: ch.Id, ModelName: snap.OriginModelName, RequestId: cid, UpstreamRequestId: "up-" + cid, IsStream: true, CreatedAt: d.PostedAt, Type: typ, Quota: int(d.Expected), Other: `{"billing_source":"wallet","stream_status":{"status":"error","end_reason":"client_gone"},"expr_b64":"` + expr + `"}`}
					if mode == "paid" {
						l.PromptTokens = 77710
						l.CompletionTokens = 1644
					}
					if mode == "flash" || mode == "nonstream" {
						l.PromptTokens = int(d.Input)
						l.Other = `{"billing_source":"wallet","stream_status":{"status":"ok","end_reason":"done"}}`
						if mode == "nonstream" {
							l.Other = `{"billing_source":"wallet"}`
							l.CompletionTokens = 1
							l.IsStream = false
						}
						require.NoError(t, tx.Model(&model.AgencyFundingAccount{}).Where("user_id=?", uid).Update("paid_available", 200).Error)
						require.NoError(t, tx.Model(&u).Update("quota", gorm.Expr("quota+?", 200)).Error)
						before += 200
					}
					require.NoError(t, tx.Create(&l).Error)
					d.Log = int64(l.Id)
					if mode != "linked" {
						require.NoError(t, tx.Create(&model.OpsFee{RequestID: cid, UserID: strconv.Itoa(u.Id), Model: l.ModelName, Connection: "fixture", Status: "available", Currency: "CNY", StationAmount: &station}).Error)
					}
					if mode == "old" || mode == "grant" {
						require.NoError(t, tx.Model(&lot).Update("bonus_revoked", 1).Error)
						_, _, e := model.ReviewProviderStatementTx(tx, uid, "fixture", d, "")
						require.Error(t, e)
						require.NoError(t, tx.Model(&lot).Update("bonus_revoked", 0).Error)
					}
					if mode == "flash" || mode == "nonstream" {
						bad := d
						bad.Input++
						_, _, er := model.ReviewProviderStatementTx(tx, uid, "fixture", bad, "")
						require.Error(t, er)
					}
					hash, _, err := model.ReviewProviderStatementTx(tx, uid, "fixture", d, "")
					require.NoError(t, err)
					apply := func(h string, rollback bool) error {
						return tx.Transaction(func(q *gorm.DB) error {
							_, _, e := model.ReviewProviderStatementTx(q, uid, "fixture", d, h)
							if e == nil && rollback {
								return errors.New("rollback")
							}
							return e
						})
					}
					d.ProviderQuota++
					require.Error(t, apply(hash, false))
					d.ProviderQuota--
					require.Error(t, apply("stale", false))
					require.EqualError(t, apply(hash, true), "rollback")
					require.NoError(t, apply(hash, false))
					require.Error(t, apply(hash, false))
					require.NoError(t, tx.First(&u, u.Id).Error)
					if mode == "old" || mode == "legacy" {
						require.Equal(t, before+int(d.Expected), u.Quota)
						var n int64
						require.NoError(t, tx.Model(&model.AgencyBillingJournal{}).Where("user_id=?", uid).Count(&n).Error)
						require.Zero(t, n)
					} else {
						require.Equal(t, before-int(d.Actual), u.Quota)
					}
					require.NoError(t, tx.First(&tk, tk.Id).Error)
					require.Equal(t, int(d.Actual), tk.UsedQuota)
					var logs []model.Log
					require.NoError(t, tx.Where("upstream_request_id=?", l.UpstreamRequestId).Order("id").Find(&logs).Error)
					require.Len(t, logs, 2)
					require.Equal(t, l.Type, logs[0].Type)
					if d.Provider == "uzoom" {
						require.Equal(t, model.LogTypeRefund, logs[1].Type)
						require.Equal(t, cid, logs[1].RequestId)
						require.Equal(t, 39347, logs[1].Quota)
					} else {
						require.Equal(t, int(d.Actual-d.Expected), logs[1].Quota)
						require.Equal(t, int(d.Input), logs[0].PromptTokens+logs[1].PromptTokens)
					}
				})
			}
		})
	}
}
