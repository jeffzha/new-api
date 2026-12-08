package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestTopupTraceAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := agencyDialectDB(t, dialect)
			if db == nil {
				t.Skip("isolated external test database is not configured")
			}
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			require.NoError(t, db.Migrator().DropTable(append(AgencyModels(), &TopUp{}, &User{})...))
			require.NoError(t, db.AutoMigrate(&TopUp{}, &User{}))
			require.NoError(t, MigrateAgency(db))
			previous := DB
			DB = db
			t.Cleanup(func() { DB = previous })
			user := User{Username: "trace-owner", AffCode: "trace-aff", BillingMode: AgencyDurableBillingMode}
			require.NoError(t, db.Create(&user).Error)
			topup := createInvoiceTestTopUp(t, user.Id, "trace-paid", "epay-001", "100.00", 100, 25)
			require.NoError(t, db.Model(topup).Updates(map[string]any{"payment_provider": PaymentProviderEpay, "payment_method": "wxpay", "invoice_issued_cents": 1000, "invoice_reserved_cents": 500}).Error)
			require.NoError(t, db.Model(&AgencyFundingLot{}).Where("source_id = ?", topup.TradeNo).Updates(map[string]any{"paid_available": 40, "paid_reserved": 5, "paid_revoked": 20, "paid_debt_repaid": 10}).Error)
			// Non-model debt repayment and revoked money are not unspent funds.
			trace, err := GetTopupTrace(context.Background(), user.Id, topup.TradeNo)
			require.NoError(t, err)
			assert.Equal(t, int64(2500), *trace.ConsumedCents)
			assert.Equal(t, int64(4500), *trace.RemainingCents)
			assert.Equal(t, int64(1500), *trace.UninvoicedCents)
			assert.Equal(t, int64(1000), *trace.AvailableCents)
			assert.Equal(t, "epay-001", trace.WechatMerchantOrder)
			assert.Empty(t, trace.WechatMerchantID)
			assert.Equal(t, "funding_ledger", trace.AllocationBasis)
			_, err = GetTopupTrace(context.Background(), user.Id+1, topup.TradeNo)
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
			unknown := TopUp{UserId: user.Id, TradeNo: "trace-missing", Status: common.TopUpStatusSuccess}
			require.NoError(t, db.Create(&unknown).Error)
			trace, err = GetTopupTrace(context.Background(), user.Id, unknown.TradeNo)
			require.NoError(t, err)
			assert.Nil(t, trace.PaidCents)
			assert.Nil(t, trace.ConsumedCents)
			// A read-only report must not mutate invoice reservations.
			require.NoError(t, db.First(topup, topup.Id).Error)
			assert.Equal(t, int64(500), topup.InvoiceReservedCents)
		})
	}
}

func TestOpeningRechargeProvenanceAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := agencyDialectDB(t, dialect)
			if db == nil {
				t.Skip("isolated external test database is not configured")
			}
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			require.NoError(t, db.Migrator().DropTable(append(AgencyModels(), &TopUp{}, &User{})...))
			require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}, &InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
			// Upgrade from the released schema, then repeat migration without losing data.
			for _, item := range AgencyModels() {
				if _, added := item.(*AgencyRechargeProvenance); !added {
					require.NoError(t, db.AutoMigrate(item))
				}
			}
			sentinel := User{Username: "preserved-before-upgrade", AffCode: "preserved-before-upgrade", Quota: 12345, UsedQuota: 678}
			require.NoError(t, db.Create(&sentinel).Error)
			for range 2 {
				require.NoError(t, MigrateAgency(db))
			}
			var preserved User
			require.NoError(t, db.First(&preserved, sentinel.Id).Error)
			assert.Equal(t, sentinel.Quota, preserved.Quota)
			assert.Equal(t, sentinel.UsedQuota, preserved.UsedQuota)
			versionSQL := "SELECT VERSION()"
			if dialect == "sqlite" {
				versionSQL = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(versionSQL).Scan(&version).Error)
			t.Logf("database version: %s", version)
			old := DB
			DB = db
			t.Cleanup(func() { DB = old })
			for _, used := range []int64{0, 7793, 500000} {
				t.Run(fmt.Sprint(used), func(t *testing.T) {
					tx := db.Begin()
					require.NoError(t, tx.Error)
					t.Cleanup(func() { require.NoError(t, tx.Rollback().Error); DB = db })
					DB = tx
					root := User{Username: "provenance-reviewer", AffCode: "provenance-reviewer", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
					require.NoError(t, tx.Create(&root).Error)
					user := User{Username: "provenance-owner", AffCode: "provenance-owner", BillingMode: AgencyDurableBillingMode, Quota: int(500000 - used), UsedQuota: int(used)}
					require.NoError(t, tx.Create(&user).Error)
					topup := createLegacyInvoiceTestTopUp(t, user.Id, "opening-paid", "verified-receipt", "7.3", "500000")
					require.NoError(t, tx.Model(topup).Update("complete_time", 100).Error)
					account := AgencyFundingAccount{UserID: int64(user.Id), NonpaidAvailable: int64(user.Quota), MoneySeq: 17, Version: 17, OpeningSnapshot: "original-opening"}
					require.NoError(t, tx.Create(&account).Error)
					lot := AgencyFundingLot{UserID: int64(user.Id), SourceKind: "provisioning_opening", SourceID: "opening-owner", CompletionSource: "provisioning", BonusInitial: 500000, BonusAvailable: int64(user.Quota), BonusConsumed: used, MoneySeq: 1, Version: 17, CreatedAt: 200}
					require.NoError(t, tx.Create(&lot).Error)
					allocation := AgencyFundingAllocation{ChargeID: "historical-call", UserID: int64(user.Id), LotID: lot.ID, NonpaidConsumed: used, Version: 2}
					require.NoError(t, tx.Create(&allocation).Error)
					ledger := AgencyFundingLedger{OperationID: "original-opening", UserID: int64(user.Id), LotID: &lot.ID, MoneySeq: 1, SourceKind: "provisioning_opening", NonpaidDelta: 500000, NonpaidAfter: 500000}
					require.NoError(t, tx.Create(&ledger).Error)
					journal := AgencyBillingJournal{ChargeID: allocation.ChargeID, UserID: int64(user.Id), Status: "finalized", ChargedTotalQuota: used, Version: 1}
					require.NoError(t, tx.Create(&journal).Error)
					before, err := GetTopupTrace(context.Background(), user.Id, topup.TradeNo)
					require.NoError(t, err)
					assert.Nil(t, before.ConsumedCents)
					plan, err := LinkOpeningRecharge(tx, user.Id, topup.Id, lot.ID, root.Id, "approved evidence", "")
					require.NoError(t, err)
					assert.False(t, plan.Applied)
					for _, bad := range []struct {
						name   string
						mutate func(*gorm.DB) error
					}{
						{"mixed_opening", func(q *gorm.DB) error { return q.Model(&lot).Update("bonus_initial", 955582).Error }},
						{"missing_payment", func(q *gorm.DB) error { return q.Model(topup).Update("payment_snapshot", "").Error }},
						{"wrong_reviewer", func(q *gorm.DB) error { return q.Model(&root).Update("role", common.RoleCommonUser).Error }},
						{"wallet_changed", func(q *gorm.DB) error { return q.Model(&account).Update("version", 18).Error }},
						{"duplicate_source", func(q *gorm.DB) error {
							return q.Create(&AgencyFundingLot{UserID: int64(user.Id), SourceKind: "payment_self", SourceID: topup.TradeNo}).Error
						}},
					} {
						t.Run(bad.name, func(t *testing.T) {
							err := tx.Transaction(func(q *gorm.DB) error {
								require.NoError(t, bad.mutate(q))
								_, err := LinkOpeningRecharge(q, user.Id, topup.Id, lot.ID, root.Id, "approved evidence", plan.Hash)
								assert.ErrorIs(t, err, ErrRechargeProvenanceConflict)
								return ErrRechargeProvenanceConflict
							})
							assert.ErrorIs(t, err, ErrRechargeProvenanceConflict)
							// Reset in-memory models changed by GORM; SQL was rolled back.
							require.NoError(t, tx.First(&lot, lot.ID).Error)
							require.NoError(t, tx.First(&root, root.Id).Error)
							require.NoError(t, tx.First(&account, user.Id).Error)
							require.NoError(t, tx.First(topup, topup.Id).Error)
						})
					}
					_, err = LinkOpeningRecharge(tx, user.Id, topup.Id, lot.ID, root.Id, "approved evidence", "wrong-hash")
					assert.ErrorIs(t, err, ErrRechargeProvenanceConflict)
					for range 2 {
						applied, err := LinkOpeningRecharge(tx, user.Id, topup.Id, lot.ID, root.Id, "approved evidence", plan.Hash)
						require.NoError(t, err)
						assert.True(t, applied.Applied)
					}
					var unchangedAccount AgencyFundingAccount
					var unchangedLot AgencyFundingLot
					var unchangedAllocation AgencyFundingAllocation
					var unchangedLedger AgencyFundingLedger
					var unchangedJournal AgencyBillingJournal
					require.NoError(t, tx.First(&unchangedAccount, user.Id).Error)
					require.NoError(t, tx.First(&unchangedLot, lot.ID).Error)
					require.NoError(t, tx.First(&unchangedAllocation, allocation.ID).Error)
					require.NoError(t, tx.First(&unchangedLedger, ledger.ID).Error)
					require.NoError(t, tx.First(&unchangedJournal, journal.ID).Error)
					assert.Equal(t, account, unchangedAccount)
					assert.Equal(t, lot, unchangedLot)
					assert.Equal(t, allocation, unchangedAllocation)
					assert.Equal(t, ledger, unchangedLedger)
					assert.Equal(t, journal, unchangedJournal)
					var count int64
					require.NoError(t, tx.Model(&AgencyRechargeProvenance{}).Count(&count).Error)
					assert.EqualValues(t, 1, count)
					require.NoError(t, tx.Model(&AgencyAuditLog{}).Where("action = ?", "link_opening_recharge").Count(&count).Error)
					assert.EqualValues(t, 1, count)
					after, err := GetTopupTrace(context.Background(), user.Id, topup.TradeNo)
					require.NoError(t, err)
					assert.EqualValues(t, 730*used/500000, *after.ConsumedCents)
					assert.EqualValues(t, 730*(500000-used)/500000, *after.RemainingCents)
					summary, err := GetInvoiceSummary(user.Id)
					require.NoError(t, err)
					assert.EqualValues(t, 730*used/500000, summary.AvailableCents)
					if used > 0 {
						// A real old-charge refund follows its original non-paid allocation.
						_, err = ReleaseUserQuotaAndAgencyTx(tx, user.Id, int(used), allocation.ChargeID)
						require.NoError(t, err)
						after, err = GetTopupTrace(context.Background(), user.Id, topup.TradeNo)
						require.NoError(t, err)
						assert.Zero(t, *after.ConsumedCents)
						assert.EqualValues(t, 730, *after.RemainingCents)
					}
					// New consumption and its refund continue to update the same source.
					require.NoError(t, AdjustAgencyChargeTx(tx, user.Id, 10000, "next-call", 10000))
					_, err = ReserveAgencyFundingTx(tx, int64(user.Id), "next-call", 10000)
					require.NoError(t, err)
					after, err = GetTopupTrace(context.Background(), user.Id, topup.TradeNo)
					require.NoError(t, err)
					assert.EqualValues(t, 14, *after.ConsumedCents)
					for range 2 {
						_, err = ReleaseUserQuotaAndAgencyTx(tx, user.Id, 10000, "next-call")
						require.NoError(t, err)
					}
					after, err = GetTopupTrace(context.Background(), user.Id, topup.TradeNo)
					require.NoError(t, err)
					assert.Zero(t, *after.ConsumedCents)
					assert.EqualValues(t, 730, *after.RemainingCents)
					require.NoError(t, tx.Model(&AgencyBillingOutbox{}).Count(&count).Error)
					assert.Zero(t, count, "provenance correction must not replay payments or commissions")
				})
			}
			// Existing but incorrect definitions must block preparation, not be replaced.
			require.NoError(t, db.Migrator().DropIndex(&AgencyRechargeProvenance{}, "uidx_agency_recharge_provenance_topup"))
			require.NoError(t, db.Exec("CREATE UNIQUE INDEX uidx_agency_recharge_provenance_topup ON agency_hub_recharge_provenance (user_id)").Error)
			assert.ErrorIs(t, PrepareRechargeProvenanceSchema(db), ErrRechargeProvenanceConflict)
			require.NoError(t, db.Migrator().DropIndex(&AgencyRechargeProvenance{}, "uidx_agency_recharge_provenance_topup"))
			for range 2 {
				require.NoError(t, PrepareRechargeProvenanceSchema(db))
			}
		})
	}
}

func setupInvoiceTest(t *testing.T, actualMoney string) (*User, *TopUp) {
	t.Helper()
	user := setupPaymentSnapshotDB(t, AgencyDurableBillingMode)
	require.NoError(t, DB.AutoMigrate(&InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
	topUp := createInvoiceTestTopUp(t, user.Id, "invoice-test-topup", "invoice-test-receipt", actualMoney, 1, 1)
	return user, topUp
}

func createInvoiceTestTopUp(t *testing.T, userID int, tradeNo, paymentReference, actualMoney string, paidInitial, paidConsumed int64) *TopUp {
	t.Helper()
	snapshot, err := common.Marshal(TopupPaymentSnapshot{ActualMoney: actualMoney, CurrencyCode: "CNY", PaymentReference: paymentReference})
	require.NoError(t, err)
	conversion, err := common.Marshal(TopupQuotaConversion{SchemaVersion: 1, Calculation: "test", CreditedQuota: fmt.Sprint(paidInitial)})
	require.NoError(t, err)
	topUp := &TopUp{UserId: userID, TradeNo: tradeNo, Status: common.TopUpStatusSuccess, PaymentSnapshot: string(snapshot), QuotaConversionSnapshot: string(conversion), InvoiceReservedCents: 0, InvoiceIssuedCents: 0}
	require.NoError(t, DB.Create(topUp).Error)
	require.NoError(t, DB.Create(&AgencyFundingLot{
		UserID:        int64(userID),
		SourceKind:    "payment_self",
		SourceID:      tradeNo,
		PaidInitial:   paidInitial,
		PaidConsumed:  paidConsumed,
		PaidAvailable: paidInitial - paidConsumed,
		Version:       1,
		MoneySeq:      int64(topUp.Id),
	}).Error)
	return topUp
}

func createLegacyInvoiceTestTopUp(t *testing.T, userID int, tradeNo, paymentReference, actualMoney, creditedQuota string) *TopUp {
	t.Helper()
	snapshot, err := common.Marshal(TopupPaymentSnapshot{ActualMoney: actualMoney, CurrencyCode: "CNY", PaymentReference: paymentReference})
	require.NoError(t, err)
	conversion, err := common.Marshal(TopupQuotaConversion{SchemaVersion: 1, Calculation: "test", CreditedQuota: creditedQuota})
	require.NoError(t, err)
	topUp := &TopUp{UserId: userID, TradeNo: tradeNo, Status: common.TopUpStatusSuccess, PaymentSnapshot: string(snapshot), QuotaConversionSnapshot: string(conversion)}
	require.NoError(t, DB.Create(topUp).Error)
	return topUp
}

func validInvoiceInput(topUpID int, cents int64) InvoiceApplicationInput {
	return InvoiceApplicationInput{
		PurchaserName: "Example Buyer Ltd",
		TaxNumber:     "91310000TEST000001",
		ReceiverEmail: "billing@example.com",
		Lines:         []InvoiceApplicationLineInput{{TopUpID: topUpID, AllocatedCents: cents}},
	}
}

func recordInvoiceTestPayment(t *testing.T, userID int, source, actualMoney string, quota int64) *TopUp {
	t.Helper()
	topUp := createLegacyInvoiceTestTopUp(t, userID, source, source+"-receipt", actualMoney, fmt.Sprint(quota))
	var payment TopupPaymentSnapshot
	var conversion TopupQuotaConversion
	require.NoError(t, common.UnmarshalJsonStr(topUp.PaymentSnapshot, &payment))
	require.NoError(t, common.UnmarshalJsonStr(topUp.QuotaConversionSnapshot, &conversion))
	for _, replay := range []bool{false, true} {
		require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
			if err := RecordAgencyTopup(tx, int64(userID), "payment_self", source, "payment_callback", quota, 0,
				&TopupFundingSnapshot{Payment: &payment, Conversion: &conversion}); err != nil {
				return err
			}
			if replay {
				return nil
			}
			return tx.Model(&User{}).Where("id = ?", userID).Update("quota", gorm.Expr("quota + ?", quota)).Error
		}))
	}
	return topUp
}

func TestInvoicePaidDebtRepaymentsAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := agencyDialectDB(t, dialect)
			if db == nil {
				t.Skip("isolated external test database is not configured")
			}
			versionQuery := "SELECT VERSION()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("database version: %s", version)
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			require.NoError(t, db.Migrator().DropTable(append(AgencyModels(), &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}, &InvoiceApplication{}, &TopUp{}, &User{})...))
			require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}, &InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
			require.NoError(t, MigrateAgency(db))
			previousDB, previousRedis, previousBatch := DB, common.RedisEnabled, common.BatchUpdateEnabled
			DB, common.RedisEnabled, common.BatchUpdateEnabled = db, false, false
			t.Cleanup(func() { DB, common.RedisEnabled, common.BatchUpdateEnabled = previousDB, previousRedis, previousBatch })
			user := User{Username: "invoice-debt-user", AffCode: "invoice-debt-user-aff", BillingMode: AgencyDurableBillingMode, FundingVersion: 1}
			require.NoError(t, db.Create(&user).Error)

			// Two actual credit allocations have no invoiceable payment yet.
			for _, charge := range []struct {
				id     string
				amount int64
			}{{"invoice-debt-A", 100}, {"invoice-debt-B", 50}} {
				require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
					_, err := ReserveAgencyFundingTx(tx, int64(user.Id), charge.id, charge.amount)
					return err
				}))
			}
			require.NoError(t, db.Model(&User{}).Where("id = ?", user.Id).Update("quota", -150).Error)
			summary, err := GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Zero(t, summary.AvailableCents)

			first := recordInvoiceTestPayment(t, user.Id, "invoice-repayment-first", "40.00", 40)
			summary, err = GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Equal(t, int64(4000), summary.AvailableCents)
			application, err := CreateInvoiceApplication(user.Id, validInvoiceInput(first.Id, 4000))
			require.NoError(t, err)
			_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(first.Id, 1))
			require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
			require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, true, ""))
			require.NoError(t, IssueInvoiceApplication(44, common.RoleAdminUser, application.ID, InvoiceIssueInput{
				InvoiceNumber: "INVOICE-DEBT-PAID-001", InvoiceDate: common.GetTimestamp(), AmountCents: 4000,
				FileName: "invoice.pdf", Data: []byte("%PDF-1.7 test"),
			}))

			// One later payment settles two debts. Joining ungrouped repayment
			// rows would duplicate this payment's direct-consumption denominator.
			second := recordInvoiceTestPayment(t, user.Id, "invoice-repayment-second", "120.00", 120)
			_, err = ReserveAgencyFunding(int64(user.Id), "invoice-direct-consumption", 5)
			require.NoError(t, err)
			summary, err = GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Equal(t, &InvoiceSummary{AvailableCents: 11500, IssuedCents: 4000}, summary)
			_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(first.Id, 1))
			require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
			secondApplication, err := CreateInvoiceApplication(user.Id, validInvoiceInput(second.Id, 11500))
			require.NoError(t, err)
			require.NoError(t, WithdrawInvoiceApplication(user.Id, secondApplication.ID))

			// Refunding debt B restores only its own 50 paid units. The old
			// issued invoice stays unchanged and still occupies its first payment.
			_, err = ReleaseAgencyFunding("invoice-debt-B", 50)
			require.NoError(t, err)
			summary, err = GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Equal(t, &InvoiceSummary{AvailableCents: 6500, IssuedCents: 4000}, summary)
			_, err = ReserveAgencyFunding(int64(user.Id), "invoice-reuse-returned-payment", 50)
			require.NoError(t, err)
			summary, err = GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Equal(t, &InvoiceSummary{AvailableCents: 11500, IssuedCents: 4000}, summary)
			_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(second.Id, 11501))
			require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
			secondApplication, err = CreateInvoiceApplication(user.Id, validInvoiceInput(second.Id, 11500))
			require.NoError(t, err)
			_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(second.Id, 1))
			require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
			require.NoError(t, WithdrawInvoiceApplication(user.Id, secondApplication.ID))

			// A payment reversal reopens repaid debt. A replacement payment
			// earns eligibility only for its own repayment, never the old one.
			for i := range 2 {
				require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
					_, created, err := ReverseAgencyTopupTx(tx, AgencyFundingReversalInput{
						UserID: int64(user.Id), RefundID: "invoice-repayment-reversed",
						SourceOperationID: second.TradeNo, Quota: 20, Reason: "payment_refund",
					})
					if err == nil {
						assert.Equal(t, i == 0, created)
					}
					return err
				}))
			}
			summary, err = GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Equal(t, &InvoiceSummary{AvailableCents: 10000, IssuedCents: 4000}, summary)
			recordInvoiceTestPayment(t, user.Id, "invoice-repayment-replacement", "15.00", 15)
			summary, err = GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Equal(t, &InvoiceSummary{AvailableCents: 11500, IssuedCents: 4000}, summary)
			saved, err := GetInvoiceApplication(application.ID, user.Id, false)
			require.NoError(t, err)
			assert.Equal(t, int64(4000), saved.TotalCents)
			assert.Equal(t, InvoiceStatusIssued, saved.Status)

			if dialect != "sqlite" {
				pool.SetMaxOpenConns(4)
			}
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range errs {
				wg.Go(func() {
					_, errs[i] = CreateInvoiceApplication(user.Id, validInvoiceInput(second.Id, 10000))
				})
			}
			wg.Wait()
			successes := 0
			for _, err := range errs {
				if err == nil {
					successes++
				} else {
					require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
				}
			}
			assert.Equal(t, 1, successes)
			summary, err = GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Equal(t, &InvoiceSummary{AvailableCents: 1500, ReservedCents: 10000, IssuedCents: 4000}, summary)
		})
	}
}

func TestInvoiceRepaymentEligibilityAndHistoricalIssuedAmount(t *testing.T) {
	user := setupPaymentSnapshotDB(t, AgencyDurableBillingMode)
	require.NoError(t, DB.AutoMigrate(&InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
	topUp := createInvoiceTestTopUp(t, user.Id, "invoice-historical-payment", "invoice-historical-receipt", "146.00", 10000000, 9987275)
	var lot AgencyFundingLot
	require.NoError(t, DB.Where("source_id = ?", topUp.TradeNo).First(&lot).Error)
	require.NoError(t, DB.Model(&lot).Updates(map[string]any{"paid_available": 8772, "paid_debt_repaid": 3953}).Error)
	debt := AgencyFundingDebt{UserID: int64(user.Id), OriginOperationID: "historical-model-debt", DebtKind: AgencyDebtKindModelCharge, OriginalQuota: 3953}
	require.NoError(t, DB.Create(&debt).Error)
	repayment := AgencyDebtRepayment{DebtID: debt.ID, RepaymentID: "historical-repaid", FundingLotID: &lot.ID, SourceKind: "", Quota: 3953}
	require.NoError(t, DB.Create(&repayment).Error)
	// Preserve an issued amount from before this fix, allowing only the six
	// previously omitted cents rather than reserving the full amount again.
	require.NoError(t, DB.Model(topUp).Update("invoice_issued_cents", 14581).Error)
	summary, err := GetInvoiceSummary(user.Id)
	require.NoError(t, err)
	assert.Equal(t, &InvoiceSummary{AvailableCents: 6, IssuedCents: 14581}, summary)
	// Adding the source-kind column to older databases left NULL values.
	require.NoError(t, DB.Model(&repayment).Update("source_kind", nil).Error)
	summary, err = GetInvoiceSummary(user.Id)
	require.NoError(t, err)
	assert.Equal(t, &InvoiceSummary{AvailableCents: 6, IssuedCents: 14581}, summary)
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 7))
	require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 6))
	require.NoError(t, err)
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1))
	require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
}

func TestInvoiceRepaymentsExcludeNonPaymentAndNonModelSources(t *testing.T) {
	for _, source := range []struct {
		name     string
		kind     string
		debtKind string
		owner    int64
	}{
		{name: "bonus", kind: "nonpaid", debtKind: AgencyDebtKindModelCharge},
		{name: "external", kind: "external", debtKind: AgencyDebtKindModelCharge},
		{name: "chargeback", kind: "paid", debtKind: "payment_chargeback"},
		{name: "another-user", kind: "paid", debtKind: AgencyDebtKindModelCharge, owner: 999999},
	} {
		t.Run(source.name, func(t *testing.T) {
			user := setupPaymentSnapshotDB(t, AgencyDurableBillingMode)
			require.NoError(t, DB.AutoMigrate(&InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
			topUp := createInvoiceTestTopUp(t, user.Id, "excluded-repayment", "excluded-receipt", "100.00", 100, 10)
			var lot AgencyFundingLot
			require.NoError(t, DB.Where("source_id = ?", topUp.TradeNo).First(&lot).Error)
			require.NoError(t, DB.Model(&lot).Updates(map[string]any{"paid_available": 70, "paid_debt_repaid": 20}).Error)
			owner := int64(user.Id)
			if source.owner != 0 {
				owner = source.owner
			}
			debt := AgencyFundingDebt{UserID: owner, OriginOperationID: "excluded-debt", DebtKind: source.debtKind, OriginalQuota: 20}
			require.NoError(t, DB.Create(&debt).Error)
			require.NoError(t, DB.Create(&AgencyDebtRepayment{DebtID: debt.ID, RepaymentID: "excluded-repaid", FundingLotID: &lot.ID, SourceKind: source.kind, Quota: 20}).Error)
			summary, err := GetInvoiceSummary(user.Id)
			require.NoError(t, err)
			assert.Equal(t, int64(1000), summary.AvailableCents)
			_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1001))
			require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
		})
	}
}

func TestInvoiceRepaymentInvalidTotalsCannotIncreaseEligibility(t *testing.T) {
	for _, amounts := range []struct {
		name     string
		initial  int64
		consumed int64
		repaid   int64
		recorded int64
	}{
		{name: "negative-repaid", initial: 100, consumed: 10, repaid: -1},
		{name: "exceeds-paid-funding", initial: 100, consumed: 60, repaid: 50},
		{name: "missing-funding-evidence", initial: 100, consumed: 10, repaid: 20, recorded: 21},
		{name: "addition-overflow", initial: math.MaxInt64, consumed: math.MaxInt64 - 1, repaid: 2},
	} {
		t.Run(amounts.name, func(t *testing.T) {
			user := setupPaymentSnapshotDB(t, AgencyDurableBillingMode)
			require.NoError(t, DB.AutoMigrate(&InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
			topUp := createInvoiceTestTopUp(t, user.Id, "invalid-repayment", "invalid-repayment-receipt", "100.00", amounts.initial, amounts.consumed)
			var lot AgencyFundingLot
			require.NoError(t, DB.Where("source_id = ?", topUp.TradeNo).First(&lot).Error)
			require.NoError(t, DB.Model(&lot).Update("paid_debt_repaid", amounts.repaid).Error)
			if amounts.recorded > 0 {
				debt := AgencyFundingDebt{UserID: int64(user.Id), OriginOperationID: "invalid-repayment-debt", DebtKind: AgencyDebtKindModelCharge, OriginalQuota: amounts.recorded}
				require.NoError(t, DB.Create(&debt).Error)
				require.NoError(t, DB.Create(&AgencyDebtRepayment{DebtID: debt.ID, RepaymentID: "invalid-repaid", FundingLotID: &lot.ID, SourceKind: "paid", Quota: amounts.recorded}).Error)
			}
			_, err := GetInvoiceSummary(user.Id)
			require.ErrorIs(t, err, ErrInvoiceSourceUnavailable)
			_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1))
			require.ErrorIs(t, err, ErrInvoiceSourceUnavailable)
		})
	}
}

func TestInvoiceSourcesRequireVerifiedPositiveCNYPayment(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "12.34")
	otherSnapshot, err := common.Marshal(TopupPaymentSnapshot{PaymentReference: "reference-only"})
	require.NoError(t, err)
	missing := TopUp{UserId: user.Id, TradeNo: "invoice-missing-proof", Status: common.TopUpStatusSuccess, Money: 500, Amount: 50000, PaymentSnapshot: string(otherSnapshot)}
	require.NoError(t, DB.Create(&missing).Error)
	foreign := TopUp{UserId: user.Id + 10, TradeNo: "invoice-foreign", Status: common.TopUpStatusSuccess, PaymentSnapshot: topUp.PaymentSnapshot}
	require.NoError(t, DB.Create(&foreign).Error)
	sources, err := GetInvoiceSources(user.Id)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, topUp.Id, sources[0].TopUpID)
	assert.Equal(t, int64(1234), sources[0].AvailableCents)
}

func TestInvoiceSourcesRequireConsumedPaidFunding(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "100.00")
	require.NoError(t, DB.Model(&AgencyFundingLot{}).
		Where("user_id = ? AND source_id = ?", user.Id, topUp.TradeNo).
		Updates(map[string]any{"paid_consumed": 0, "paid_available": 1}).Error)

	sources, err := GetInvoiceSources(user.Id)
	require.NoError(t, err)
	assert.Empty(t, sources)
	summary, err := GetInvoiceSummary(user.Id)
	require.NoError(t, err)
	assert.Zero(t, summary.AvailableCents)
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1))
	require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
}

func TestInvoiceSourcesProratePartiallyConsumedPaidFunding(t *testing.T) {
	user := setupPaymentSnapshotDB(t, AgencyDurableBillingMode)
	require.NoError(t, DB.AutoMigrate(&InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
	topUp := createInvoiceTestTopUp(t, user.Id, "invoice-partial-topup", "invoice-partial-receipt", "100.00", 4, 1)

	sources, err := GetInvoiceSources(user.Id)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, int64(2500), sources[0].AvailableCents)
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 2501))
	require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
}

func TestInvoiceSourcesRejectVerifiedPaymentWithoutFundingEvidence(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "10.00")
	require.NoError(t, DB.Where("user_id = ? AND source_id = ?", user.Id, topUp.TradeNo).Delete(&AgencyFundingLot{}).Error)

	sources, err := GetInvoiceSources(user.Id)
	require.NoError(t, err)
	assert.Empty(t, sources)
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1))
	require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
}

func TestLegacyInvoiceSourcesUseOnlyConsumedRechargeBalance(t *testing.T) {
	user := setupPaymentSnapshotDB(t, "legacy")
	require.NoError(t, DB.AutoMigrate(&InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
	createLegacyInvoiceTestTopUp(t, user.Id, "legacy-invoice-topup", "legacy-receipt", "7.30", "500000")
	require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Update("quota", 500000).Error)

	sources, err := GetInvoiceSources(user.Id)
	require.NoError(t, err)
	assert.Empty(t, sources)
	// An administrative deduction without settled usage cannot be invoiced.
	require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Update("quota", 250000).Error)
	sources, err = GetInvoiceSources(user.Id)
	require.NoError(t, err)
	assert.Empty(t, sources)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Updates(map[string]any{"quota": 250000, "used_quota": 250000}).Error)
	sources, err = GetInvoiceSources(user.Id)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, int64(365), sources[0].AvailableCents)
}

func TestLegacyInvoiceApplicationAllocatesConsumptionAcrossAllTopUps(t *testing.T) {
	user := setupPaymentSnapshotDB(t, "legacy")
	require.NoError(t, DB.AutoMigrate(&InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
	first := createLegacyInvoiceTestTopUp(t, user.Id, "legacy-first-topup", "legacy-first-receipt", "7.30", "500000")
	second := createLegacyInvoiceTestTopUp(t, user.Id, "legacy-second-topup", "legacy-second-receipt", "7.30", "500000")
	require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Updates(map[string]any{"quota": 500000, "used_quota": 500000}).Error)

	_, err := CreateInvoiceApplication(user.Id, validInvoiceInput(first.Id, 730))
	require.NoError(t, err)
	var persistedSecond TopUp
	require.NoError(t, DB.First(&persistedSecond, second.Id).Error)
	assert.Zero(t, persistedSecond.InvoiceReservedCents)
	assert.Zero(t, persistedSecond.InvoiceIssuedCents)
	eligible, err := invoiceEligibleCentsByTopUp(DB, user.Id, []TopUp{persistedSecond}, false)
	require.NoError(t, err)
	assert.Zero(t, eligible[second.Id])
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(second.Id, 1))
	require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
}

func TestInvoiceConsumptionAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := agencyDialectDB(t, dialect)
			if db == nil {
				t.Skip("external database not configured")
			}
			previousDB := DB
			DB = db
			t.Cleanup(func() { DB = previousDB })
			models := []any{&InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}, &InvoiceApplication{}, &AgencyDebtRepayment{}, &AgencyFundingDebt{}, &AgencyFundingLot{}, &TopUp{}, &User{}, &AgencyOpsEvent{}, &AgencyOpsObjectRevision{}}
			require.NoError(t, db.Migrator().DropTable(models...))
			require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}, &AgencyFundingLot{}, &AgencyFundingDebt{}, &AgencyDebtRepayment{}, &InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}, &AgencyOpsEvent{}, &AgencyOpsObjectRevision{}))
			for i, mode := range []string{"legacy", AgencyDurableBillingMode} {
				user := User{Username: fmt.Sprintf("invoice-%d", i), AffCode: fmt.Sprintf("invoice-aff-%d", i), BillingMode: mode, Quota: 500000}
				require.NoError(t, db.Create(&user).Error)
				topUp := createInvoiceTestTopUp(t, user.Id, fmt.Sprintf("invoice-order-%d", i), fmt.Sprintf("invoice-receipt-%d", i), "7.30", 500000, 0)
				summary, err := GetInvoiceSummary(user.Id)
				require.NoError(t, err)
				require.Zero(t, summary.AvailableCents)
				_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1))
				require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
				balances, err := GetWalletBalanceBreakdown(int64(user.Id), 500000, mode)
				require.NoError(t, err)
				require.Equal(t, int64(500000), balances[0].Quota)
				require.NoError(t, db.Model(&User{}).Where("id = ?", user.Id).Updates(map[string]any{"quota": 250000, "used_quota": 250000}).Error)
				require.NoError(t, db.Model(&AgencyFundingLot{}).Where("source_id = ?", topUp.TradeNo).Updates(map[string]any{"paid_consumed": 250000, "paid_available": 250000}).Error)
				sources, err := GetInvoiceSources(user.Id)
				require.NoError(t, err)
				require.Len(t, sources, 1)
				require.Equal(t, int64(365), sources[0].AvailableCents)
				_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 366))
				require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
				_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 365))
				require.NoError(t, err)
				_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1))
				require.ErrorIs(t, err, ErrInvoiceSourceExhausted)
				summary, err = GetInvoiceSummary(user.Id)
				require.NoError(t, err)
				require.Zero(t, summary.AvailableCents)
				require.Equal(t, int64(365), summary.ReservedCents)
			}
		})
	}
}

func TestInvoiceApplicationRejectAndIssuePreserveAmountLedger(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "100.00")
	application, err := CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 7500))
	require.NoError(t, err)
	assert.Equal(t, InvoiceStatusPendingReview, application.Status)
	firstApplicationID := application.ID

	err = DB.First(topUp, topUp.Id).Error
	require.NoError(t, err)
	assert.Equal(t, int64(7500), topUp.InvoiceReservedCents)

	require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, false, "资料需要补充"))
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.Zero(t, topUp.InvoiceReservedCents)
	firstEvents, err := GetInvoiceApplicationEvents(firstApplicationID, user.Id, false)
	require.NoError(t, err)
	require.Len(t, firstEvents, 2)
	assert.Equal(t, "review_reject", firstEvents[1].Action)

	application, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 7500))
	require.NoError(t, err)
	require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, true, ""))
	require.NoError(t, IssueInvoiceApplication(45, common.RoleRootUser, application.ID, InvoiceIssueInput{
		InvoiceNumber: "REAL-INVOICE-001",
		InvoiceDate:   common.GetTimestamp(),
		AmountCents:   7500,
		FileName:      "invoice-1.pdf",
		SHA256:        "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Data:          []byte("%PDF-1.7 test"),
	}))
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.Zero(t, topUp.InvoiceReservedCents)
	assert.Equal(t, int64(7500), topUp.InvoiceIssuedCents)

	require.NoError(t, RequestInvoiceVoid(user.Id, application.ID, "重复申请"))
	require.NoError(t, ReviewInvoiceVoid(45, common.RoleRootUser, application.ID, true, "已完成外部作废"))
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.Zero(t, topUp.InvoiceIssuedCents)
	require.ErrorIs(t, UpdateInvoiceEmailStatus(application.ID, "sent", ""), ErrInvoiceInvalidStatus)

	events, err := GetInvoiceApplicationEvents(application.ID, user.Id, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"submit", "review_approve", "issue", "void_request", "void_confirm"}, func() []string {
		actions := make([]string, 0, len(events))
		for _, event := range events {
			actions = append(actions, event.Action)
		}
		return actions
	}())
}

func TestInvoiceIssueRejectsDuplicateNumberAndRecomputesDigest(t *testing.T) {
	user, firstTopUp := setupInvoiceTest(t, "100.00")
	first, err := CreateInvoiceApplication(user.Id, validInvoiceInput(firstTopUp.Id, 5000))
	require.NoError(t, err)
	require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, first.ID, true, ""))
	pdf := []byte("%PDF-1.7 first invoice")
	issueInput := InvoiceIssueInput{
		InvoiceNumber: "INV-2026-001",
		InvoiceDate:   common.GetTimestamp(),
		AmountCents:   4999,
		FileName:      "invoice-1.pdf",
		Data:          pdf,
	}
	require.ErrorIs(t, IssueInvoiceApplication(45, common.RoleRootUser, first.ID, issueInput), ErrInvoiceIssueAmountMismatch)
	issueInput.AmountCents = 5000
	require.NoError(t, IssueInvoiceApplication(45, common.RoleRootUser, first.ID, InvoiceIssueInput{
		InvoiceNumber: issueInput.InvoiceNumber,
		InvoiceDate:   issueInput.InvoiceDate,
		AmountCents:   issueInput.AmountCents,
		FileName:      issueInput.FileName,
		SHA256:        "not-the-document-digest",
		Data:          issueInput.Data,
	}))
	_, firstDocument, err := GetInvoiceDocument(first.ID)
	require.NoError(t, err)
	digest := sha256.Sum256(pdf)
	assert.Equal(t, hex.EncodeToString(digest[:]), firstDocument.SHA256)

	secondTopUp := createInvoiceTestTopUp(t, user.Id, "invoice-test-topup-2", "invoice-test-receipt-2", "100.00", 1, 1)
	second, err := CreateInvoiceApplication(user.Id, validInvoiceInput(secondTopUp.Id, 5000))
	require.NoError(t, err)
	require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, second.ID, true, ""))
	err = IssueInvoiceApplication(45, common.RoleRootUser, second.ID, InvoiceIssueInput{
		InvoiceNumber: " inv-2026-001 ",
		InvoiceDate:   common.GetTimestamp(),
		AmountCents:   5000,
		FileName:      "invoice-2.pdf",
		Data:          []byte("%PDF-1.7 second invoice"),
	})
	require.ErrorIs(t, err, ErrInvoiceDuplicateNumber)
}

func TestInvoiceIssueRejectsFutureDateAndInvalidSourceCounters(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "100.00")
	application, err := CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 5000))
	require.NoError(t, err)
	require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, true, ""))
	err = IssueInvoiceApplication(45, common.RoleRootUser, application.ID, InvoiceIssueInput{
		InvoiceNumber: "INV-2026-FUTURE",
		InvoiceDate:   common.GetTimestamp() + 1,
		AmountCents:   5000,
		FileName:      "invoice.pdf",
		Data:          []byte("%PDF-1.7 invoice"),
	})
	require.ErrorIs(t, err, ErrInvoiceAmountInvalid)

	require.NoError(t, DB.Model(&TopUp{}).Where("id = ?", topUp.Id).Update("invoice_reserved_cents", int64(math.MinInt64)).Error)
	sources, err := GetInvoiceSources(user.Id)
	require.NoError(t, err)
	assert.Empty(t, sources)
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1))
	require.ErrorIs(t, err, ErrInvoiceSourceUnavailable)
}

func TestInvoiceApplicationsCannotReserveMoreThanVerifiedPayment(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "100.00")
	_, err := CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 10001))
	require.ErrorIs(t, err, ErrInvoiceSourceExhausted)

	application, err := CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 10000))
	require.NoError(t, err)
	assert.Equal(t, int64(10000), application.TotalCents)
	_, err = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1))
	require.ErrorIs(t, err, ErrInvoiceSourceExhausted)

	require.NoError(t, WithdrawInvoiceApplication(user.Id, application.ID))
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.Zero(t, topUp.InvoiceReservedCents)
}

func TestConcurrentInvoiceApplicationsCannotDoubleReserveSource(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "100.00")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			_, errs[i] = CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 7500))
		})
	}
	wg.Wait()
	successes := 0
	for _, err := range errs {
		if err == nil {
			successes++
		}
	}
	assert.Equal(t, 1, successes)
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.LessOrEqual(t, topUp.InvoiceReservedCents+topUp.InvoiceIssuedCents, int64(10000))
}

func TestInvoiceCentsRejectFractionsAndInvalidValues(t *testing.T) {
	for _, value := range []string{"", "0", "-1.00", "1.001", "not-money"} {
		_, err := invoiceCentsFromDecimal(value)
		require.Error(t, err, value)
	}
	cents, err := invoiceCentsFromDecimal("1234.56")
	require.NoError(t, err)
	assert.Equal(t, int64(123456), cents)
	assert.Equal(t, "1234.56", FormatInvoiceCents(cents))
}

func TestInvoiceSummaryRejectsCentsOverflow(t *testing.T) {
	user, _ := setupInvoiceTest(t, "92233720368547758.07")
	createInvoiceTestTopUp(t, user.Id, "invoice-overflow-topup-2", "invoice-overflow-receipt", "92233720368547758.07", 1, 1)

	_, err := GetInvoiceSummary(user.Id)
	require.ErrorIs(t, err, ErrInvoiceAmountInvalid)
}

func TestInvoiceOwnershipAndStateGuardsPreserveReservations(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "10.00")
	application, err := CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1000))
	require.NoError(t, err)
	_, err = GetInvoiceApplication(application.ID, user.Id+1, false)
	require.ErrorIs(t, err, ErrInvoiceApplicationNotFound)
	require.ErrorIs(t, WithdrawInvoiceApplication(user.Id+1, application.ID), ErrInvoiceApplicationNotFound)
	_, err = GetInvoiceApplicationEvents(application.ID, user.Id+1, false)
	require.ErrorIs(t, err, ErrInvoiceApplicationNotFound)
	_, _, err = GetInvoiceDocument(application.ID)
	require.ErrorIs(t, err, ErrInvoiceInvalidStatus)
	require.ErrorIs(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, false, ""), ErrInvoiceReviewReasonMissing)
	require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, true, ""))
	require.ErrorIs(t, WithdrawInvoiceApplication(user.Id, application.ID), ErrInvoiceInvalidStatus)
	require.ErrorIs(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, true, ""), ErrInvoiceInvalidStatus)
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.Equal(t, int64(1000), topUp.InvoiceReservedCents)
}

func TestInvoiceDocumentRejectsUnsafeNamesAndFilesWithoutConsumingReservation(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "10.00")
	application, err := CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1000))
	require.NoError(t, err)
	require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, true, ""))
	input := InvoiceIssueInput{InvoiceNumber: "REAL-42", InvoiceDate: common.GetTimestamp(), AmountCents: 1000, FileName: "invoice.pdf", Data: []byte("%PDF-1.7 test")}
	for _, name := range []string{"../invoice.pdf", "bad\rname.pdf", "bad\nname.pdf", "C:\\invoice.pdf"} {
		input.FileName = name
		require.ErrorIs(t, IssueInvoiceApplication(44, common.RoleAdminUser, application.ID, input), ErrInvoiceDocumentInvalid)
	}
	input.FileName = "invoice.pdf"
	input.Data = []byte("<html>not a PDF</html>")
	require.ErrorIs(t, IssueInvoiceApplication(44, common.RoleAdminUser, application.ID, input), ErrInvoiceDocumentInvalid)
	input.Data = make([]byte, maxInvoiceDocumentBytes+1)
	require.ErrorIs(t, IssueInvoiceApplication(44, common.RoleAdminUser, application.ID, input), ErrInvoiceDocumentTooLarge)
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.Equal(t, int64(1000), topUp.InvoiceReservedCents)
	assert.Zero(t, topUp.InvoiceIssuedCents)
}

func TestInvoiceEmailFailureAndVoidRejectionRetainIssuedAmount(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "10.00")
	application, err := CreateInvoiceApplication(user.Id, validInvoiceInput(topUp.Id, 1000))
	require.NoError(t, err)
	require.NoError(t, ReviewInvoiceApplication(44, common.RoleAdminUser, application.ID, true, ""))
	require.NoError(t, IssueInvoiceApplication(44, common.RoleAdminUser, application.ID, InvoiceIssueInput{InvoiceNumber: "REAL-43", InvoiceDate: common.GetTimestamp(), AmountCents: 1000, FileName: "invoice.pdf", Data: []byte("%PDF-1.7 test")}))
	require.NoError(t, UpdateInvoiceEmailStatus(application.ID, "failed", "delivery failed"))
	require.NoError(t, RequestInvoiceVoid(user.Id, application.ID, "Incorrect buyer"))
	require.NoError(t, ReviewInvoiceVoid(44, common.RoleAdminUser, application.ID, false, "External invoice remains valid"))
	saved, err := GetInvoiceApplication(application.ID, user.Id, false)
	require.NoError(t, err)
	assert.Equal(t, InvoiceStatusIssued, saved.Status)
	assert.Equal(t, "failed", saved.EmailStatus)
	require.NoError(t, UpdateInvoiceEmailStatus(application.ID, "sent", ""))
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.Equal(t, int64(1000), topUp.InvoiceIssuedCents)
}

func TestInvoiceSQLiteUpgradeIsIdempotentAndPreservesExistingPayment(t *testing.T) {
	user, topUp := setupInvoiceTest(t, "12.34")
	require.NoError(t, DB.Migrator().DropColumn(&TopUp{}, "InvoiceReservedCents"))
	require.NoError(t, DB.Migrator().DropColumn(&TopUp{}, "InvoiceIssuedCents"))
	for range 2 {
		require.NoError(t, DB.AutoMigrate(&TopUp{}, &InvoiceApplication{}, &InvoiceApplicationLine{}, &InvoiceApplicationEvent{}, &InvoiceApplicationDocument{}))
	}
	require.NoError(t, DB.First(topUp, topUp.Id).Error)
	assert.Zero(t, topUp.InvoiceReservedCents)
	assert.Zero(t, topUp.InvoiceIssuedCents)
	sources, err := GetInvoiceSources(user.Id)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, int64(1234), sources[0].AvailableCents)
	assert.True(t, DB.Migrator().HasIndex(&InvoiceApplication{}, "idx_invoice_number_key"))
}
