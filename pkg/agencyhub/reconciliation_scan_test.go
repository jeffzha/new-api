package agencyhub

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Every source is committed before Reconcile opens its own page snapshots.
// Cleanup is scoped to this fixture: external dialect suites share a database
// with other tests, whose findings must neither fail these tests nor be erased.
type reconciliationScanFixture struct {
	db      *gorm.DB
	app     *App
	rows    []any
	targets []model.AgencyReconciliationIssue
}

func newReconciliationScanFixture(t *testing.T, dialect string) *reconciliationScanFixture {
	t.Helper()
	db := reconciliationConcurrentDB(t, dialect)
	require.NoError(t, db.AutoMigrate(&model.User{}))
	f := &reconciliationScanFixture{db: db, app: New(db, db, Config{})}
	t.Cleanup(func() {
		for _, target := range f.targets {
			require.NoError(t, db.Where("object_type = ? AND object_id = ?", target.ObjectType, target.ObjectID).Delete(&model.AgencyReconciliationIssue{}).Error)
		}
		for i := len(f.rows) - 1; i >= 0; i-- {
			require.NoError(t, db.Unscoped().Delete(f.rows[i]).Error)
		}
	})
	return f
}

func (f *reconciliationScanFixture) create(t *testing.T, row any) {
	t.Helper()
	require.NoError(t, f.db.Create(row).Error)
	f.rows = append(f.rows, row)
}

func (f *reconciliationScanFixture) observe(kind, id string) {
	f.targets = append(f.targets, model.AgencyReconciliationIssue{ObjectType: kind, ObjectID: id})
}

func TestReconciliationScanRejectsConservingNegativeBucketsAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			f := newReconciliationScanFixture(t, dialect)
			for _, account := range []model.AgencyFundingAccount{
				{PaidAvailable: -1, NonpaidAvailable: 101},
				{PaidAvailable: 101, NonpaidAvailable: -1},
				{PaidAvailable: 99, DebtQuota: -1},
			} {
				user := model.User{Username: common.GetUUID()[:16], AffCode: common.GetUUID()[:16], Quota: 100}
				f.create(t, &user)
				account.UserID, account.Version = int64(user.Id), 1
				f.create(t, &account)
				f.observe("funding_account", stringID(account.UserID))
			}
			for _, lot := range []model.AgencyFundingLot{
				{PaidInitial: 100, PaidAvailable: 101, PaidReserved: -1},
				{BonusInitial: 10, BonusAvailable: 11, BonusConsumed: -1},
			} {
				lot.UserID, lot.SourceKind, lot.SourceID, lot.Version = 718291, "topup", common.GetUUID(), 1
				f.create(t, &lot)
				f.observe("funding_lot", stringID(lot.ID))
			}
			for _, balance := range []model.AgencyCommissionBalance{
				{EarnedMicros: -1, AvailableMicros: -1},
				{EarnedMicros: 100, ReversedMicros: -1, AvailableMicros: 101},
				{EarnedMicros: 100, LockedMicros: -1, AvailableMicros: 101},
				{EarnedMicros: 100, PaidMicros: -1, AvailableMicros: 101},
			} {
				id, err := strconv.ParseInt(common.GetUUID()[:12], 16, 64)
				require.NoError(t, err)
				balance.AgencyID, balance.CurrencyCode, balance.Version = id, "CNY", 1
				f.create(t, &balance)
				f.observe("commission_balance", stringID(id)+":CNY")
				// The negative lock also violates outstanding withdrawal totals.
				f.observe("withdrawal_lock", stringID(id)+":CNY")
			}
			_, err := f.app.Reconcile(context.Background())
			require.NoError(t, err)
			for _, target := range f.targets {
				if target.ObjectType == "withdrawal_lock" {
					continue
				}
				var issues []model.AgencyReconciliationIssue
				require.NoError(t, f.db.Where("object_type = ? AND object_id = ? AND status = ?", target.ObjectType, target.ObjectID, "open").Find(&issues).Error)
				require.Len(t, issues, 1, "%s:%s must be found even though its equation balances", target.ObjectType, target.ObjectID)
				assert.NotEmpty(t, issues[0].Difference)
				assert.NotEmpty(t, issues[0].EvidenceHash)
			}
		})
	}
}

func TestReconciliationScanProductionEvidenceAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			f := newReconciliationScanFixture(t, dialect)
			user := model.User{Username: common.GetUUID()[:16], AffCode: common.GetUUID()[:16], Quota: 100}
			f.create(t, &user)
			f.create(t, &model.AgencyFundingAccount{UserID: int64(user.Id), PaidAvailable: 80, NonpaidAvailable: 30, DebtQuota: 10, MoneySeq: 3, Version: 2})
			f.observe("funding_account", stringID(int64(user.Id)))
			lot := model.AgencyFundingLot{UserID: int64(user.Id), SourceKind: "topup", SourceID: common.GetUUID(), PaidInitial: 100, PaidAvailable: 20, PaidReserved: 20, PaidConsumed: 20, PaidRevoked: 20, PaidDebtRepaid: 20, BonusInitial: 12, BonusAvailable: 4, BonusReserved: 3, BonusConsumed: 2, BonusRevoked: 1, BonusExpired: 2, Version: 1}
			f.create(t, &lot)
			f.observe("funding_lot", stringID(lot.ID))
			agencyID, err := strconv.ParseInt(common.GetUUID()[:12], 16, 64)
			require.NoError(t, err)
			binding := model.AgencyUserBinding{UserID: int64(user.Id), AgencyID: agencyID, Revision: 2, InviteSnapshot: "SCAN", CreatedSource: "test"}
			f.create(t, &binding)
			f.create(t, &model.AgencyActiveUserBinding{UserID: binding.UserID, AgencyID: binding.AgencyID, BindingID: binding.ID, Revision: binding.Revision})
			f.observe("active_binding", stringID(binding.UserID))
			// Reversing commission after a payout creates legitimate available
			// debt. Positive locked funds are still explained by a withdrawal.
			f.create(t, &model.AgencyCommissionBalance{AgencyID: agencyID, CurrencyCode: "CNY", EarnedMicros: 100, ReversedMicros: 50, AvailableMicros: -70, LockedMicros: 20, PaidMicros: 100, Version: 3})
			f.create(t, &model.AgencyWithdrawal{RequestNo: common.GetUUID(), AgencyID: agencyID, CurrencyCode: "CNY", AmountMicros: 20, Status: "payment_unknown", Version: 1})
			f.observe("commission_balance", stringID(agencyID)+":CNY")
			f.observe("withdrawal_lock", stringID(agencyID)+":CNY")

			outboxes := make([]*model.AgencyBillingOutbox, 0, 3)
			receipts := make([]*model.AgencySourceEvent, 0, 2)
			for index, state := range []string{"pending", "done", "skipped"} {
				id := common.GetUUID()
				event := agencycontract.BillingEvent{EventID: id, OperationID: id, FinancialChargeID: id,
					SchemaVersion: agencycontract.SchemaVersion, EventType: "agency.topup_completed", JournalRevision: 1,
					UserID: int64(user.Id), MoneySeq: int64(index + 1), EventCount: 1, OccurredAtMS: time.Now().UnixMilli(),
					CommissionSkipReason: "topup_noncommissionable"}
				payload, err := common.Marshal(event)
				require.NoError(t, err)
				hash, err := agencycontract.CanonicalHash(event)
				require.NoError(t, err)
				outbox := &model.AgencyBillingOutbox{EventID: id, OperationID: id, SchemaVersion: event.SchemaVersion, EventKind: event.EventType,
					UserID: event.UserID, MoneySeq: event.MoneySeq, EventCount: 1, Payload: string(payload), PayloadHash: hash}
				f.create(t, outbox)
				f.create(t, &model.AgencyBillingOperation{ChargeID: id, OperationID: id, Revision: 1, Operation: "topup", InputHash: hash, CommittedResult: string(payload), MoneySeq: event.MoneySeq, EventCount: 1})
				deliveryState := "pending"
				if state != "pending" {
					deliveryState = "done"
					receipt := &model.AgencySourceEvent{EventID: id, SourceOperationID: id, JournalRevision: 1, SchemaVersion: event.SchemaVersion,
						PayloadHash: hash, Payload: string(payload), UserID: event.UserID, MoneySeq: event.MoneySeq, ProcessingStatus: state}
					f.create(t, receipt)
					receipts = append(receipts, receipt)
				}
				f.create(t, &model.AgencyEventDelivery{EventID: id, Status: deliveryState})
				f.observe("billing_operation", id)
				f.observe("billing_outbox", id)
				outboxes = append(outboxes, outbox)
			}
			_, err = f.app.Reconcile(context.Background())
			require.NoError(t, err)
			for _, target := range f.targets {
				var issues int64
				require.NoError(t, f.db.Model(&model.AgencyReconciliationIssue{}).Where("object_type = ? AND object_id = ?", target.ObjectType, target.ObjectID).Count(&issues).Error)
				assert.Zero(t, issues, "healthy %s:%s must not create a finding", target.ObjectType, target.ObjectID)
			}

			// Preserve the count but break exact operation identity and index;
			// counting rows alone cannot detect either corruption.
			require.NoError(t, f.db.Delete(receipts[0]).Error)
			wrongEventID := common.GetUUID()
			require.NoError(t, f.db.Model(outboxes[0]).Update("event_id", wrongEventID).Error)
			f.observe("billing_outbox", wrongEventID)
			require.NoError(t, f.db.Model(outboxes[2]).Update("event_index", 1).Error)
			_, err = f.app.Reconcile(context.Background())
			require.NoError(t, err)
			for _, target := range []model.AgencyReconciliationIssue{
				{ObjectType: "billing_outbox", ObjectID: outboxes[1].EventID},
				{ObjectType: "billing_operation", ObjectID: outboxes[0].OperationID},
				{ObjectType: "billing_operation", ObjectID: outboxes[2].OperationID},
			} {
				var issues []model.AgencyReconciliationIssue
				require.NoError(t, f.db.Where("object_type = ? AND object_id = ? AND status = ?", target.ObjectType, target.ObjectID, "open").Find(&issues).Error)
				require.Len(t, issues, 1, "scanner must find %s:%s", target.ObjectType, target.ObjectID)
				assert.NotEmpty(t, issues[0].EvidenceHash)
			}
		})
	}
}

func TestReconciliationScanFindsCorruptionBeyondFirstPageAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			for _, kind := range []string{"funding_account", "commission_balance"} {
				t.Run(kind, func(t *testing.T) {
					f := newReconciliationScanFixture(t, dialect)
					// 204 valid records plus one corruption in the second page
					// protect both the user_id and id pagination contracts.
					const recordCount, badIndex = 205, 201
					ids := make([]string, 0, recordCount)
					var before int64
					if kind == "funding_account" {
						require.NoError(t, f.db.Model(&model.AgencyFundingAccount{}).Count(&before).Error)
						users := make([]model.User, recordCount)
						for index := range users {
							users[index] = model.User{Username: common.GetUUID()[:16], AffCode: common.GetUUID()[:16], Quota: 100}
						}
						f.create(t, &users)
						accounts := make([]model.AgencyFundingAccount, recordCount)
						for index, user := range users {
							accounts[index] = model.AgencyFundingAccount{UserID: int64(user.Id), PaidAvailable: 100, MoneySeq: 1, Version: 1}
							ids = append(ids, stringID(int64(user.Id)))
						}
						accounts[badIndex].PaidAvailable, accounts[badIndex].NonpaidAvailable = -1, 101
						f.create(t, &accounts)
					} else {
						require.NoError(t, f.db.Model(&model.AgencyCommissionBalance{}).Count(&before).Error)
						balances := make([]model.AgencyCommissionBalance, recordCount)
						for index := range balances {
							id, err := strconv.ParseInt(common.GetUUID()[:12], 16, 64)
							require.NoError(t, err)
							balances[index] = model.AgencyCommissionBalance{AgencyID: id, CurrencyCode: "CNY", EarnedMicros: 100, AvailableMicros: 100, Version: 1}
							ids = append(ids, stringID(id)+":CNY")
						}
						balances[badIndex].ReversedMicros, balances[badIndex].AvailableMicros = -1, 101
						f.create(t, &balances)
					}
					for _, id := range ids {
						f.observe(kind, id)
					}
					summary, err := f.app.Reconcile(context.Background())
					require.NoError(t, err)
					checked := summary.CheckedFundingAccounts
					if kind == "commission_balance" {
						checked = summary.CheckedCommissionBalances
					}
					assert.Equal(t, int(before)+recordCount, checked)
					var issues []model.AgencyReconciliationIssue
					require.NoError(t, f.db.Where("object_type = ? AND object_id IN ? AND status = ?", kind, ids, "open").Find(&issues).Error)
					require.Len(t, issues, 1)
					assert.Equal(t, ids[badIndex], issues[0].ObjectID)
				})
			}
		})
	}
}

// A new App represents a replacement process. Advancing only the test lease
// clock avoids real sleeps; all page reads, commits and fences use the DB.
func TestScheduledReconciliationResumesAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			f := newReconciliationScanFixture(t, dialect)
			ctx := context.Background()
			db := f.db
			var existing int64
			require.NoError(t, db.Model(&model.AgencyWorkerLease{}).Where("name = ?", reconciliationLeaseName).Count(&existing).Error)
			require.Zero(t, existing)
			require.NoError(t, db.Model(&model.AgencyReconciliationRun{}).Where("run_key LIKE ?", scheduledRunPrefix+"%").Count(&existing).Error)
			require.Zero(t, existing)
			t.Cleanup(func() {
				require.NoError(t, db.Where("name = ?", reconciliationLeaseName).Delete(&model.AgencyWorkerLease{}).Error)
				require.NoError(t, db.Where("run_key LIKE ?", scheduledRunPrefix+"%").Delete(&model.AgencyReconciliationRun{}).Error)
			})
			expire := func() {
				require.NoError(t, db.Model(&model.AgencyWorkerLease{}).Where("name = ?", reconciliationLeaseName).Update("expires_at", 0).Error)
			}
			restart := func() *App { return New(db, db, Config{ReconcileInterval: time.Minute}) }
			old, ok, err := f.app.claimReconciliationPage(ctx)
			require.NoError(t, err)
			require.True(t, ok)
			_, ok, err = restart().claimReconciliationPage(ctx)
			require.NoError(t, err)
			require.False(t, ok)
			expire()
			_, ok, err = restart().claimReconciliationPage(ctx)
			require.NoError(t, err)
			require.True(t, ok)
			require.ErrorIs(t, finishReconciliationLease(db, old, 0), errReconciliationLeaseLost)
			expire()
			var before int64
			require.NoError(t, db.Model(&model.AgencyFundingLot{}).Count(&before).Error)
			lots := make([]model.AgencyFundingLot, 205)
			for i := range lots {
				lots[i] = model.AgencyFundingLot{UserID: 57129, SourceKind: "topup", SourceID: common.GetUUID(), Version: 1, PaidInitial: 100, PaidAvailable: 100}
			}
			lots[0].PaidAvailable = 101
			lots[204].PaidAvailable = 99
			f.create(t, &lots)
			f.observe("funding_lot", stringID(lots[0].ID))
			f.observe("funding_lot", stringID(lots[204].ID))
			latest := func() model.AgencyReconciliationRun {
				var run model.AgencyReconciliationRun
				require.NoError(t, db.Where("run_key LIKE ?", scheduledRunPrefix+"%").Order("id DESC").First(&run).Error)
				return run
			}
			var progress reconciliationProgress
			for range 24 {
				done, err := restart().scheduledReconciliationPage(ctx, reconciliationPageLimits{})
				require.NoError(t, err)
				require.False(t, done)
				run := latest()
				require.Equal(t, "running", run.Status)
				require.Nil(t, run.FinishedAtMS)
				require.NoError(t, common.UnmarshalJsonStr(run.SummaryJSON, &progress))
				if progress.Cursors["funding_lot"].After >= lots[0].ID {
					break
				}
				expire()
			}
			require.GreaterOrEqual(t, progress.Cursors["funding_lot"].After, lots[0].ID)
			first := latest()
			// The first row changes after it was read; a new row arrives beyond the
			// high-water mark. Both must be inspected on the next pass.
			require.NoError(t, db.Model(&lots[1]).Update("paid_available", 98).Error)
			f.observe("funding_lot", stringID(lots[1].ID))
			late := model.AgencyFundingLot{UserID: 57129, SourceKind: "topup", SourceID: common.GetUUID(), Version: 1, PaidInitial: 100, PaidAvailable: 92}
			f.create(t, &late)
			f.observe("funding_lot", stringID(late.ID))
			finish := func() model.AgencyReconciliationRun {
				for range 64 {
					expire()
					done, err := restart().scheduledReconciliationPage(ctx, reconciliationPageLimits{})
					require.NoError(t, err)
					if done {
						return latest()
					}
				}
				t.Fatal("scheduled reconciliation did not reach frozen boundaries")
				return model.AgencyReconciliationRun{}
			}
			countIssues := func() int64 {
				var count int64
				require.NoError(t, db.Model(&model.AgencyReconciliationIssue{}).Where("object_type = ? AND object_id IN ? AND status = ?", "funding_lot", []string{stringID(lots[0].ID), stringID(lots[1].ID), stringID(lots[204].ID), stringID(late.ID)}, "open").Count(&count).Error)
				return count
			}
			completed := finish()
			require.Equal(t, first.ID, completed.ID)
			require.Equal(t, "completed", completed.Status)
			require.NotNil(t, completed.FinishedAtMS)
			require.NoError(t, common.UnmarshalJsonStr(completed.SummaryJSON, &progress))
			assert.Equal(t, int(before)+205, progress.CheckedFundingLots)
			assert.EqualValues(t, 2, countIssues())
			next := finish()
			require.NotEqual(t, completed.ID, next.ID)
			require.NoError(t, common.UnmarshalJsonStr(next.SummaryJSON, &progress))
			assert.Equal(t, int(before)+206, progress.CheckedFundingLots)
			assert.EqualValues(t, 4, countIssues())
		})
	}
}

func TestScheduledReconciliationDeadlineResumesSmallerPage(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			f := newReconciliationScanFixture(t, dialect)
			db := f.db
			ctx := t.Context()
			lots := make([]model.AgencyFundingLot, 110)
			for i := range lots {
				lots[i] = model.AgencyFundingLot{UserID: 57131, SourceKind: "topup", SourceID: common.GetUUID(), Version: 1}
			}
			lots[0].PaidInitial, lots[25].PaidInitial = 11, 22
			f.create(t, &lots)
			f.observe("funding_lot", stringID(lots[0].ID))
			f.observe("funding_lot", stringID(lots[25].ID))
			// Isolate just this source, even with other fixtures in the same DB.
			p := reconciliationProgress{Consistency: "current_state_per_page", Cursors: map[string]reconciliationCursor{}}
			for _, source := range reconciliationSources(&p.ReconcileSummary) {
				p.Cursors[source.objectType] = reconciliationCursor{}
			}
			p.Cursors["funding_lot"] = reconciliationCursor{After: lots[0].ID - 1, Through: lots[109].ID}
			data, err := common.Marshal(p)
			require.NoError(t, err)
			run := model.AgencyReconciliationRun{RunKey: scheduledRunPrefix + common.GetUUID(), Status: "running", Trigger: "scheduled", SummaryJSON: string(data)}
			f.create(t, &run)
			lease := model.AgencyWorkerLease{Name: reconciliationLeaseName}
			f.create(t, &lease)
			expire := func() {
				require.NoError(t, db.Model(&lease).Update("expires_at", 0).Error)
			}
			read := func() model.AgencyReconciliationRun {
				var saved model.AgencyReconciliationRun
				require.NoError(t, db.First(&saved, run.ID).Error)
				return saved
			}
			count := func() int64 {
				var n int64
				require.NoError(t, db.Model(&model.AgencyReconciliationIssue{}).Where("object_type = ? AND object_id IN ?", "funding_lot", []string{stringID(lots[0].ID), stringID(lots[25].ID)}).Count(&n).Error)
				return n
			}
			// Delay the source read, then delay publication after real findings
			// have been inserted in the transaction. Neither may advance the run.
			stage := "read"
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:slow-source", func(tx *gorm.DB) {
				if stage == "read" && tx.Statement.Table == (model.AgencyFundingLot{}).TableName() {
					<-tx.Statement.Context.Done()
				}
			}))
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:slow-checkpoint", func(tx *gorm.DB) {
				if stage == "publish" && tx.Statement.Table == run.TableName() {
					<-tx.Statement.Context.Done()
				}
			}))
			limits := reconciliationPageLimits{}
			for _, step := range []struct {
				stage string
				next  int
			}{{"read", 50}, {"publish", 25}} {
				stage = step.stage
				short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
				done, err := f.app.scheduledReconciliationPage(short, limits)
				cancel()
				var timeout *reconciliationPageTimeout
				require.ErrorAs(t, err, &timeout)
				require.Equal(t, step.stage, timeout.stage)
				require.Equal(t, lots[0].ID-1, timeout.after)
				require.False(t, done)
				require.Equal(t, reconciliationPageLimits{"funding_lot": step.next}, limits)
				require.Equal(t, run, read())
				require.Zero(t, count())
				expire()
			}
			stage = ""
			done, err := f.app.scheduledReconciliationPage(ctx, limits)
			require.NoError(t, err)
			require.False(t, done)
			require.NoError(t, common.UnmarshalJsonStr(read().SummaryJSON, &p))
			require.Equal(t, lots[24].ID, p.Cursors["funding_lot"].After)
			require.Equal(t, 25, p.CheckedFundingLots)
			require.EqualValues(t, 1, count())
			// Fresh holder, no in-memory sizing hints or stale transaction.
			expire()
			done, err = New(db, db, Config{}).scheduledReconciliationPage(ctx, reconciliationPageLimits{})
			require.NoError(t, err)
			require.True(t, done)
			saved := read()
			require.Equal(t, "completed", saved.Status)
			require.NoError(t, common.UnmarshalJsonStr(saved.SummaryJSON, &p))
			require.Equal(t, 110, p.CheckedFundingLots)
			require.Equal(t, 2, p.IssuesCreated)
			require.EqualValues(t, 2, count())
		})
	}
}

func TestScheduledReconciliationFailedCheckpointRollsBackFindings(t *testing.T) {
	f := newReconciliationScanFixture(t, "sqlite")
	ctx := context.Background()
	lots := make([]model.AgencyFundingLot, 101)
	for i := range lots {
		lots[i] = model.AgencyFundingLot{UserID: 57130, SourceKind: "topup", SourceID: common.GetUUID(), Version: 1}
	}
	lots[100].PaidInitial = 50
	f.create(t, &lots)
	limits := reconciliationPageLimits{}
	done, err := f.app.scheduledReconciliationPage(ctx, limits)
	require.NoError(t, err)
	require.False(t, done)
	var first model.AgencyReconciliationRun
	require.NoError(t, f.db.First(&first).Error)
	require.NoError(t, f.db.Exec("CREATE TRIGGER reject_checkpoint BEFORE UPDATE ON agency_hub_reconciliation_runs BEGIN SELECT RAISE(ABORT, 'fixture rollback'); END").Error)
	expire := func() {
		require.NoError(t, f.db.Model(&model.AgencyWorkerLease{}).Where("name = ?", reconciliationLeaseName).Update("expires_at", 0).Error)
	}
	expire()
	done, err = f.app.scheduledReconciliationPage(ctx, limits)
	require.ErrorContains(t, err, "fixture rollback")
	require.Empty(t, limits)
	require.False(t, done)
	var after model.AgencyReconciliationRun
	require.NoError(t, f.db.First(&after).Error)
	require.Equal(t, first, after)
	var count int64
	require.NoError(t, f.db.Model(&model.AgencyReconciliationIssue{}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, f.db.Exec("DROP TRIGGER reject_checkpoint").Error)
	expire()
	done, err = f.app.scheduledReconciliationPage(ctx, limits)
	require.NoError(t, err)
	require.True(t, done)
	require.NoError(t, f.db.Model(&model.AgencyReconciliationIssue{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

// Compare the exact per-object evidence (including the digest) for a page of
// receipts and operations. Exercise both old-style charge IDs and native IDs.
type reconciliationQueryCounter struct {
	logger.Interface
	reads int
}

func (c *reconciliationQueryCounter) Trace(ctx context.Context, started time.Time, statement func() (string, int64), err error) {
	c.reads++
}

func TestReconciliationEvidenceBatchMatchesPointChecks(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			f := newReconciliationScanFixture(t, dialect)
			var rows []reconciliationRow
			var events []model.AgencyBillingOutbox
			var operations []model.AgencyBillingOperation
			var deliveries []model.AgencyEventDelivery
			var receipts []model.AgencySourceEvent
			for i := range 100 {
				id := common.GetUUID()
				opID := id
				emitted := id
				if i == 0 {
					opID = ""
					emitted = id + ":0:1:topup"
				}
				event := agencycontract.BillingEvent{EventID: id, OperationID: emitted, FinancialChargeID: id, SchemaVersion: agencycontract.SchemaVersion, EventType: "agency.topup_completed", JournalRevision: 1, UserID: 17, MoneySeq: int64(i + 1), EventCount: 1, CommissionSkipReason: "topup_noncommissionable"}
				payload, err := common.Marshal(event)
				require.NoError(t, err)
				hash := billingPayloadHash(string(payload))
				rows = append(rows, reconciliationRow{ChargeID: id, OperationID: opID, EventID: id})
				events = append(events, model.AgencyBillingOutbox{EventID: id, OperationID: emitted, SchemaVersion: event.SchemaVersion, EventKind: event.EventType, UserID: 17, MoneySeq: event.MoneySeq, EventCount: 1, Payload: string(payload), PayloadHash: hash})
				operations = append(operations, model.AgencyBillingOperation{ChargeID: id, OperationID: opID, Operation: "topup", Revision: 1, InputHash: hash, CommittedResult: string(payload), MoneySeq: event.MoneySeq, EventCount: 1})
				if i != 1 {
					deliveries = append(deliveries, model.AgencyEventDelivery{EventID: id, Status: "done"})
				}
				if i != 4 {
					receipts = append(receipts, model.AgencySourceEvent{EventID: id, SourceOperationID: emitted,
						JournalRevision: 1, SchemaVersion: event.SchemaVersion, ProcessingStatus: "done", UserID: 17,
						MoneySeq: event.MoneySeq, Payload: string(payload), PayloadHash: hash})
				}
			}
			events[2].Payload = "invalid"
			events[3].EventIndex = 1
			receipts[0].PayloadHash = "mismatch"
			deliveries[len(deliveries)-1].Status = "pending"
			f.create(t, &events)
			f.create(t, &operations)
			f.create(t, &deliveries)
			f.create(t, &receipts)
			for _, kind := range []string{"billing_outbox", "billing_operation"} {
				counter := &reconciliationQueryCounter{Interface: logger.Discard}
				db := f.db.Session(&gorm.Session{Logger: counter})
				var expected []reconciliationVerification
				for _, row := range rows {
					v, err := reconciliationEvidence(db, model.AgencyReconciliationIssue{ObjectType: kind, ObjectID: row.EventID, Status: "open"}, false)
					require.NoError(t, err)
					expected = append(expected, v)
				}
				single := counter.reads
				counter.reads = 0
				batch, err := loadReconciliationEvidence(db, kind, rows)
				require.NoError(t, err)
				for i, row := range rows {
					v, err := verifyReconciliationEvidence(db, model.AgencyReconciliationIssue{ObjectType: kind, ObjectID: row.EventID, Status: "open"}, false, batch)
					require.NoError(t, err)
					require.Equal(t, expected[i], v)
				}
				t.Logf("%s: %d evidence rows; individual statements=%d, page statements=%d", kind, len(rows), single, counter.reads)
				assert.Less(t, counter.reads, single/10)
			}
		})
	}
}

// A corrupt payload prevents the normal delivery check. Count missing deliveries
// without turning a page of unreadable events back into one query per event.
func TestReconciliationUnreadableOutboxPage(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres", "mysql"} {
		t.Run(dialect, func(t *testing.T) {
			f := newReconciliationScanFixture(t, dialect)
			events := make([]model.AgencyBillingOutbox, scheduledPageSize)
			var deliveries []model.AgencyEventDelivery
			for i := range events {
				id := common.GetUUID()
				events[i] = model.AgencyBillingOutbox{EventID: id, OperationID: id, Payload: "unreadable"}
				if i%2 == 0 {
					deliveries = append(deliveries, model.AgencyEventDelivery{EventID: id, Status: "pending"})
				}
			}
			f.create(t, &events)
			f.create(t, &deliveries)
			counter := &reconciliationQueryCounter{Interface: logger.Discard}
			db := f.db.Session(&gorm.Session{Logger: counter})
			app := New(db, db, Config{})
			counter.reads = 0
			source := reconciliationSource{objectType: "billing_outbox", table: events[0].TableName(), primaryKey: "id", fields: "id, event_id"}
			page, err := app.readReconciliationPage(t.Context(), source, events[0].ID-1, events[len(events)-1].ID, len(events))
			require.NoError(t, err)
			require.Equal(t, len(events), page.count)
			require.Equal(t, len(events)-len(deliveries), page.missing)
			require.Len(t, page.findings, len(events))
			for i, finding := range page.findings {
				require.Equal(t, events[i].EventID, finding.ObjectID)
				require.Contains(t, finding.Difference, "outbox_payload_decodes")
			}
			t.Logf("%d events, %d missing deliveries, %d statements", page.count, page.missing, counter.reads)
			if dialect != "mysql" { // MySQL deliberately retains collated point reads.
				require.Less(t, counter.reads, len(events)/10)
			}
		})
	}
}

func TestScheduledReconciliationLoadGuard(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		before, active, diskStart, diskActive float64
		admit                                 bool
	}{
		{"warning", 75, 0, 55, 55, false}, {"ceiling", 74, 85, 55, 55, true}, {"full before", 5, 0, 90, 90, false}, {"full during", 5, 50, 89, 90, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			samples := 0
			sample := func(context.Context, []string) (float64, float64, error) {
				samples++
				if samples == 1 {
					return tc.before, tc.diskStart, nil
				}
				return tc.active, tc.diskActive, nil
			}
			called := false
			complete, err := guardedReconciliationPage(ctx, nil, sample, func(page context.Context) (bool, error) { called = true; <-page.Done(); return false, page.Err() })
			assert.False(t, complete)
			assert.ErrorIs(t, err, errReconciliationLoad)
			assert.Equal(t, tc.admit, called)
			assert.NoError(t, ctx.Err())
		})
	}
	// A warning during a page allows its existing transaction to finish.
	observed := make(chan struct{})
	sampleNo := 0
	sample := func(ctx context.Context, _ []string) (float64, float64, error) {
		sampleNo++
		switch sampleNo {
		case 1:
			return 74, 89, nil
		case 2:
			return 80, 89, nil
		}
		close(observed)
		<-ctx.Done()
		return 0, 0, ctx.Err()
	}
	completed, err := guardedReconciliationPage(context.Background(), nil, sample, func(ctx context.Context) (bool, error) {
		select {
		case <-observed:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	})
	require.NoError(t, err)
	require.True(t, completed)
	_, _, err = reconciliationLoad(context.Background(), nil)
	require.ErrorIs(t, err, errReconciliationLoad)
}
