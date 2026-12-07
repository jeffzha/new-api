package agencyhub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestProvisioningPreservesRechargeProvenanceAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			t.Setenv("AGENCY_ONBOARDING_ENABLED", "true")
			var dialector gorm.Dialector
			if dialect == "sqlite" {
				dialector = sqlite.Open(filepath.Join(t.TempDir(), "provisioning.sqlite"))
			} else {
				dsn := strings.TrimSpace(os.Getenv("AGENCY_HUB_TEST_" + strings.ToUpper(dialect) + "_DSN"))
				if os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" || dsn == "" {
					t.Skip("isolated external test database is not configured")
				}
				if dialect == "mysql" {
					dialector = mysql.Open(dsn)
				} else {
					dialector = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
				}
			}
			db, err := gorm.Open(dialector, &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			for range 2 {
				require.NoError(t, db.AutoMigrate(&model.User{}, &model.Task{}, &model.TopUp{}))
				require.NoError(t, model.MigrateAgency(db))
			}
			versionSQL := "SELECT VERSION()"
			if dialect == "sqlite" {
				versionSQL = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(versionSQL).Scan(&version).Error)
			t.Logf("database version: %s", version)
			for _, tc := range []struct {
				name                        string
				quota, used                 int
				wantConsumed, wantRemaining int64
				reject                      bool
			}{
				{"unspent_payment", 100, 0, 0, 1000, false},
				{"consumed_payment", 60, 40, 400, 600, false},
				{"payment_with_unknown_credit", 130, 40, 0, 1000, false},
				{"fully_consumed_with_debt", -20, 120, 1000, 0, false},
				{"unexplained_debit", 60, 0, 0, 600, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					tx := db.Begin()
					require.NoError(t, tx.Error)
					t.Cleanup(func() { require.NoError(t, tx.Rollback().Error) })
					previousDB := model.DB
					model.DB = tx
					t.Cleanup(func() { model.DB = previousDB })
					app := New(tx, tx, Config{PublicBaseURL: "https://gateway.example", SalesCapBPS: 30000})
					agency := model.Agency{Code: "provenance", InviteCode: "PROVENANCE", Status: AgencyStatusActive}
					require.NoError(t, tx.Create(&agency).Error)
					user := model.User{Username: "provenance-user", Quota: tc.quota, UsedQuota: tc.used, BillingMode: "legacy", AffCode: "provenance-user"}
					require.NoError(t, tx.Create(&user).Error)
					// Reverse insertion order proves allocation follows payment time, not row ID.
					topups := []model.TopUp{
						{UserId: user.Id, TradeNo: "later", FundingSource: "payment_assisted", InitiatedByUserId: 1, CompleteTime: 20, CreditedQuota: 60},
						{UserId: user.Id, TradeNo: "earlier", CompleteTime: 10},
					}
					for i := range topups {
						quota := []int{60, 40}[i]
						payment, err := common.Marshal(model.TopupPaymentSnapshot{ActualMoney: fmt.Sprint(quota / 10), CurrencyCode: "CNY", PaymentReference: topups[i].TradeNo + "-receipt"})
						require.NoError(t, err)
						conversion, err := common.Marshal(model.TopupQuotaConversion{SchemaVersion: 1, CreditedQuota: fmt.Sprint(quota)})
						require.NoError(t, err)
						topups[i].PaymentSnapshot, topups[i].QuotaConversionSnapshot = string(payment), string(conversion)
						topups[i].Status = common.TopUpStatusSuccess
						require.NoError(t, tx.Create(&topups[i]).Error)
					}
					unknown := model.TopUp{UserId: user.Id, TradeNo: "unknown-receipt", Status: common.TopUpStatusSuccess, CreditedQuota: 30}
					require.NoError(t, tx.Create(&unknown).Error)
					if tc.name == "consumed_payment" {
						require.NoError(t, tx.Model(&topups[1]).Updates(map[string]any{"invoice_reserved_cents": 50, "invoice_issued_cents": 100}).Error)
					}
					before, err := model.GetTopupTraces(context.Background(), user.Id)
					require.NoError(t, err)
					invoiceBefore, err := model.GetInvoiceSummary(user.Id)
					require.NoError(t, err)
					job, _, err := app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "preserve recharge provenance")
					require.NoError(t, err)
					_, err = app.ProcessProvisioningJobs(1)
					require.NoError(t, err)
					require.NoError(t, tx.First(&job, job.ID).Error)
					if tc.reject {
						require.Equal(t, provisioningFailed, job.Status)
						require.NoError(t, tx.First(&user, user.Id).Error)
						assert.Equal(t, "legacy", user.BillingMode)
						var count int64
						require.NoError(t, tx.Model(&model.AgencyFundingAccount{}).Where("user_id = ?", user.Id).Count(&count).Error)
						assert.Zero(t, count)
						return
					}
					require.Equal(t, provisioningCompleted, job.Status)
					after, err := model.GetTopupTraces(context.Background(), user.Id)
					require.NoError(t, err)
					invoiceAfter, err := model.GetInvoiceSummary(user.Id)
					require.NoError(t, err)
					assert.Equal(t, invoiceBefore, invoiceAfter, "binding preserves issued/reserved/available invoice amounts")
					var consumed, remaining int64
					for i := range after {
						assert.Equal(t, before[i].ConsumedCents, after[i].ConsumedCents)
						assert.Equal(t, before[i].RemainingCents, after[i].RemainingCents)
						if after[i].TradeNo == unknown.TradeNo {
							assert.Nil(t, after[i].ConsumedCents)
							continue
						}
						require.NotNil(t, after[i].ConsumedCents)
						require.NotNil(t, after[i].RemainingCents)
						consumed += *after[i].ConsumedCents
						remaining += *after[i].RemainingCents
					}
					assert.Equal(t, tc.wantConsumed, consumed)
					assert.Equal(t, tc.wantRemaining, remaining)
					var account model.AgencyFundingAccount
					require.NoError(t, tx.First(&account, user.Id).Error)
					assert.Equal(t, int64(tc.quota), account.PaidAvailable+account.NonpaidAvailable-account.DebtQuota)
					require.NoError(t, tx.First(&user, user.Id).Error)
					assert.Equal(t, tc.quota, user.Quota, "binding never credits the wallet again")
					var count int64
					require.NoError(t, tx.Model(&model.AgencyBillingOutbox{}).Count(&count).Error)
					assert.Zero(t, count, "historical funding must not emit a new payment or commission event")
					for range 2 {
						err = tx.Transaction(func(retry *gorm.DB) error {
							_, err := BindUserByInvite(retry, int64(user.Id), agency.InviteCode, "root_bind", 1)
							return err
						})
						require.Error(t, err)
					}
					require.NoError(t, tx.Model(&model.AgencyFundingLot{}).Where("user_id = ? AND source_kind IN ?", user.Id, []string{"payment_self", "payment_assisted"}).Count(&count).Error)
					assert.EqualValues(t, 2, count)
					if tc.name == "consumed_payment" {
						// Only new consumption is allocated; repeated settlement of the
						// same target must not consume the imported payment twice.
						require.NoError(t, model.AdjustAgencyChargeTx(tx, user.Id, 10, "post-binding-call", 10))
						paid, err := model.ReserveAgencyFundingTx(tx, int64(user.Id), "post-binding-call", 10)
						require.NoError(t, err)
						assert.Zero(t, paid)
						trace, err := model.GetTopupTrace(context.Background(), user.Id, "later")
						require.NoError(t, err)
						assert.EqualValues(t, 100, *trace.ConsumedCents)
						assert.EqualValues(t, 500, *trace.RemainingCents)
						for range 2 {
							_, err := model.ReleaseUserQuotaAndAgencyTx(tx, user.Id, 10, "post-binding-call")
							require.NoError(t, err)
						}
						invoiceAfter, err = model.GetInvoiceSummary(user.Id)
						require.NoError(t, err)
						assert.Equal(t, invoiceBefore, invoiceAfter, "model refund restores invoice eligibility once")
						// Available historical credit can be refunded using its exact source.
						input := model.AgencyFundingReversalInput{UserID: int64(user.Id), RefundID: "payment-refund", SourceOperationID: "later", Quota: 5, CurrencyCode: "CNY"}
						for _, wantCreated := range []bool{true, false} {
							_, created, err := model.ReverseAgencyTopupTx(tx, input)
							require.NoError(t, err)
							assert.Equal(t, wantCreated, created)
						}
						// No fabricated old charge allocations: a refund of already spent
						// legacy funding must roll back rather than inventing new debt.
						err = tx.Transaction(func(refundTx *gorm.DB) error {
							_, _, err := model.ReverseAgencyTopupTx(refundTx, model.AgencyFundingReversalInput{UserID: int64(user.Id), RefundID: "unknown-charge-refund", SourceOperationID: "earlier", Quota: 1})
							return err
						})
						require.Error(t, err)
						require.NoError(t, tx.First(&user, user.Id).Error)
						assert.Equal(t, tc.quota-5, user.Quota)
					}
					summary, err := app.Reconcile(context.Background())
					require.NoError(t, err)
					assert.Zero(t, summary.IssuesCreated)
				})
			}
		})
	}
}

func TestProvisioningOpeningBalancesRemainSpendableAndDebtRepayable(t *testing.T) {
	for _, quota := range []int{42, -25} {
		t.Run(map[int]string{42: "nonpaid", -25: "debt"}[quota], func(t *testing.T) {
			app := newAgencyTestApp(t)
			require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
			agency, _, err := app.CreateAgency(1, "Opening", "opening_operator", agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000})
			require.NoError(t, err)
			user := model.User{Username: "opening-user", Quota: quota, BillingMode: "legacy", AuthVersion: 1}
			require.NoError(t, app.db.Create(&user).Error)
			_, _, err = app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "Verified migration")
			require.NoError(t, err)
			_, err = app.ProcessProvisioningJobs(1)
			require.NoError(t, err)
			var account model.AgencyFundingAccount
			require.NoError(t, app.db.First(&account, user.Id).Error)
			var ledger model.AgencyFundingLedger
			require.NoError(t, app.db.Where("user_id = ?", user.Id).First(&ledger).Error)
			assert.Equal(t, int64(1), account.MoneySeq)
			assert.Equal(t, account.MoneySeq, ledger.MoneySeq)
			if quota > 0 {
				var lot model.AgencyFundingLot
				require.NoError(t, app.db.Where("user_id = ?", user.Id).First(&lot).Error)
				assert.Equal(t, int64(42), lot.BonusAvailable, "the migrated balance must exist on a usable lot")
				assert.Equal(t, int64(42), ledger.NonpaidDelta)
			} else {
				assert.Equal(t, int64(25), ledger.DebtDelta)
				// A real paid top-up must be able to repay the opening debt atomically.
				require.NoError(t, app.db.Transaction(func(tx *gorm.DB) error {
					if err := tx.Model(&model.User{}).Where("id = ?", user.Id).Update("quota", 5).Error; err != nil {
						return err
					}
					return model.RecordAgencyTopup(tx, int64(user.Id), "epay", "opening-repayment", "payment_callback", 30, 0)
				}))
				require.NoError(t, app.db.First(&account, user.Id).Error)
				assert.Equal(t, int64(0), account.DebtQuota)
				assert.Equal(t, int64(5), account.PaidAvailable)
				var repayment model.AgencyDebtRepayment
				require.NoError(t, app.db.First(&repayment).Error)
				assert.Equal(t, int64(25), repayment.Quota)
			}
			summary, err := app.Reconcile(context.Background())
			require.NoError(t, err)
			assert.Zero(t, summary.IssuesCreated, "opening balances and debt repayment must reconcile")
		})
	}
}

func TestProvisioningRechargeRemainsTraceableAfterFirstUsage(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	agency := model.Agency{Code: "recharge-trace", InviteCode: "RECHARGETRACE", Status: AgencyStatusActive}
	require.NoError(t, app.db.Create(&agency).Error)
	user := model.User{Username: "recharge-trace-user", BillingMode: "legacy", Quota: 500000}
	require.NoError(t, app.db.Create(&user).Error)
	payment, err := common.Marshal(model.TopupPaymentSnapshot{ActualMoney: "7.3", CurrencyCode: "CNY", PaymentReference: "trace-payment"})
	require.NoError(t, err)
	conversion, err := common.Marshal(model.TopupQuotaConversion{SchemaVersion: 1, CreditedQuota: "500000"})
	require.NoError(t, err)
	topup := model.TopUp{UserId: user.Id, TradeNo: "trace-recharge", Status: common.TopUpStatusSuccess,
		PaymentSnapshot: string(payment), QuotaConversionSnapshot: string(conversion)}
	require.NoError(t, app.db.Create(&topup).Error)
	job, _, err := app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "recharge trace regression")
	require.NoError(t, err)
	_, err = app.ProcessProvisioningJobs(1)
	require.NoError(t, err)
	require.NoError(t, app.db.First(&job, job.ID).Error)
	require.Equal(t, provisioningCompleted, job.Status)
	require.NoError(t, app.db.Transaction(func(tx *gorm.DB) error {
		return model.AdjustAgencyChargeTx(tx, user.Id, 7793, "trace-call", 7793)
	}))
	trace, err := model.GetTopupTrace(context.Background(), user.Id, topup.TradeNo)
	require.NoError(t, err)
	require.NotNil(t, trace.ConsumedCents)
	require.NotNil(t, trace.RemainingCents)
	assert.EqualValues(t, 11, *trace.ConsumedCents)
	assert.EqualValues(t, 718, *trace.RemainingCents)
	assert.EqualValues(t, 11, *trace.AvailableCents)
	assert.Empty(t, trace.AllocationIssue)
	require.NoError(t, app.db.First(&user, user.Id).Error)
	assert.Equal(t, 492207, user.Quota)
}

func TestProvisioningRejectsUnknownInvitationBeforeBlockingUser(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	user := model.User{Username: "invalid-invite-user", BillingMode: "legacy", Quota: 42}
	require.NoError(t, app.db.Create(&user).Error)
	_, _, err := app.enqueueProvisioningJob(int64(user.Id), "NONEXISTENT", 1, "Requested binding")
	require.Error(t, err)
	require.NoError(t, app.db.First(&user, user.Id).Error)
	assert.Equal(t, "legacy", user.BillingMode)
	var count int64
	require.NoError(t, app.db.Model(&model.AgencyProvisioningJob{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestProvisioningStaleFailureCannotReleaseNewOwnersBarrier(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	user := model.User{Username: "stale-failure-user", BillingMode: model.AgencyProvisioningBillingMode}
	require.NoError(t, app.db.Create(&user).Error)
	job := model.AgencyProvisioningJob{UserID: int64(user.Id), Status: provisioningProcessing, FencingToken: 22}
	require.NoError(t, app.db.Create(&job).Error)
	err := app.markProvisioningFailed(job.ID, 21, errors.New("old worker failed"))
	require.Error(t, err)
	require.NoError(t, app.db.First(&job, job.ID).Error)
	assert.Equal(t, provisioningProcessing, job.Status)
	require.NoError(t, app.db.First(&user, user.Id).Error)
	assert.Equal(t, model.AgencyProvisioningBillingMode, user.BillingMode)
}

func TestProvisioningCanBeCancelledAgainAfterRetryWithoutLosingHistory(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	agency := model.Agency{Code: "retry-agency", InviteCode: "RETRYINVITE", Status: AgencyStatusActive}
	require.NoError(t, app.db.Create(&agency).Error)
	user := model.User{Username: "retry-user", BillingMode: "legacy"}
	require.NoError(t, app.db.Create(&user).Error)
	first, _, err := app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "first migration attempt")
	require.NoError(t, err)
	require.NoError(t, app.cancelProvisioningJob(first.ID, "cancel first attempt", 1))
	retry, created, err := app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "second migration attempt")
	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, first.ID, retry.ID)
	require.NoError(t, app.cancelProvisioningJob(retry.ID, "cancel second attempt", 2))
	var jobs []model.AgencyProvisioningJob
	require.NoError(t, app.db.Where("user_id = ?", user.Id).Order("id ASC").Find(&jobs).Error)
	require.Len(t, jobs, 2)
	assert.Equal(t, provisioningCancelled, jobs[0].Status)
	assert.Equal(t, provisioningCancelled, jobs[1].Status)
	require.NoError(t, app.db.First(&user, user.Id).Error)
	assert.Equal(t, "legacy", user.BillingMode)
	var audit model.AgencyAuditLog
	require.NoError(t, app.db.Where("action = ? AND object_id = ?", "provisioning.cancel", fmt.Sprint(retry.ID)).First(&audit).Error)
	assert.Equal(t, int64(2), audit.ActorID, "record the cancelling administrator, not the original creator")
}
