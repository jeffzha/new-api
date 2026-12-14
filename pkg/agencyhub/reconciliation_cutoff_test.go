package agencyhub

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDomesticDailySlowAuditJoinsDrainAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			f := newReconciliationScanFixture(t, dialect)
			now := time.Date(2026, 12, 14, 2, 30, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60))
			key, cutoff, _ := agencyDailyReconciliationSchedule(now, "")
			ctx, cancel := context.WithCancel(t.Context())
			var workers sync.WaitGroup
			started, release, returned := make(chan struct{}), make(chan struct{}), make(chan string, 1)
			unblock := sync.OnceFunc(func() { close(release) })
			defer func() { cancel(); unblock(); workers.Wait() }()
			block := sync.OnceFunc(func() { close(started); <-release })
			require.NoError(t, f.db.Callback().Create().Before("gorm:begin_transaction").Register("test:slow-close", func(tx *gorm.DB) {
				if tx.Statement.Table == (model.AgencyReconciliationRun{}).TableName() {
					block()
				}
			}))
			workers.Go(func() { returned <- f.app.runDailyIfDue(ctx, &workers, now, "", true) })
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("daily audit did not start")
			}
			select {
			case date := <-returned:
				require.Equal(t, "2026-12-14", date)
			case <-time.After(time.Second):
				t.Fatal("billing loop waited for the daily audit")
			}
			cancel()
			drained := make(chan struct{})
			go func() { workers.Wait(); close(drained) }()
			select {
			case <-drained:
				t.Fatal("released worker before the audit completed")
			case <-time.After(100 * time.Millisecond):
			}
			unblock()
			<-drained
			var run model.AgencyReconciliationRun
			require.NoError(t, f.db.Where("run_key = ?", key).First(&run).Error)
			f.rows = append(f.rows, &run)
			require.Equal(t, "failed", run.Status)
			require.Equal(t, errHistoricalReconciliationUnavailable.Error(), run.Error)
			require.ErrorIs(t, f.app.recordDomesticClose(t.Context(), key, cutoff), errReconciliationRunExists)
			require.ErrorContains(t, f.app.recordDomesticClose(t.Context(), key, cutoff+1), "conflicts")
			require.ErrorIs(t, f.app.recordDomesticClose(ctx, key, cutoff), context.Canceled)
			var original model.AgencyReconciliationRun
			require.NoError(t, f.db.Where("run_key = ?", key).First(&original).Error)
			require.Equal(t, run, original)
		})
	}
}

func TestReconciliationHistoricalCutoffCannotCertifyCurrentBalancesAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			f := newReconciliationScanFixture(t, dialect)
			// This balance is broken now; reading it says nothing about the
			// requested past close. A rejected historical run must not scan it
			// and publish a current discrepancy as evidence for that cutoff.
			user := model.User{Username: common.GetUUID()[:16], AffCode: common.GetUUID()[:16], Quota: 100}
			f.create(t, &user)
			account := model.AgencyFundingAccount{UserID: int64(user.Id), PaidAvailable: 99, Version: 2, UpdatedAt: time.Now().Unix()}
			f.create(t, &account)
			f.observe("funding_account", stringID(account.UserID))
			cutoff := time.Date(2026, 9, 11, 15, 59, 59, 999000000, time.UTC).UnixMilli()
			for _, request := range []struct {
				trigger string
				cutoff  int64
			}{
				{trigger: "daily", cutoff: cutoff},
				{trigger: "manual", cutoff: cutoff},
				{trigger: "scheduled", cutoff: cutoff},
				{trigger: "daily", cutoff: 0},
			} {
				key := common.GetUUID()
				run, err := f.app.RunReconciliation(context.Background(), request.trigger, key, request.cutoff)
				require.ErrorIs(t, err, errHistoricalReconciliationUnavailable)
				require.NotZero(t, run.ID)
				f.rows = append(f.rows, &run)
				assert.Equal(t, "failed", run.Status)
				assert.Equal(t, request.cutoff, run.CutoffAtMS)
				assert.Empty(t, run.SummaryJSON)
				assert.Equal(t, errHistoricalReconciliationUnavailable.Error(), run.Error)
				assert.NotNil(t, run.FinishedAtMS)

				// Replaying the durable key cannot turn the failed historical
				// close into a successful current scan.
				_, err = f.app.RunReconciliation(context.Background(), "manual", key, 0)
				require.ErrorIs(t, err, errReconciliationRunExists)
				var stored model.AgencyReconciliationRun
				require.NoError(t, f.db.First(&stored, run.ID).Error)
				assert.Equal(t, run, stored)
			}
			var issues int64
			require.NoError(t, f.db.Model(&model.AgencyReconciliationIssue{}).
				Where("object_type = ? AND object_id = ?", "funding_account", stringID(account.UserID)).Count(&issues).Error)
			assert.Zero(t, issues)
		})
	}
}

func TestReconciliationCurrentRunRecordsItsActualConsistencyScope(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}))
	for _, trigger := range []string{"manual", "scheduled"} {
		run, err := app.RunReconciliation(context.Background(), trigger, common.GetUUID(), 0)
		require.NoError(t, err)
		assert.Equal(t, "completed", run.Status)
		assert.Zero(t, run.CutoffAtMS)
		var summary struct {
			ReconcileSummary
			Consistency string `json:"consistency"`
		}
		require.NoError(t, common.Unmarshal([]byte(run.SummaryJSON), &summary))
		assert.Equal(t, "current_state_per_page", summary.Consistency)
		assert.Empty(t, run.Error)
	}
}

func TestAgencyDailyReconciliationScheduleUsesPreviousShanghaiDay(t *testing.T) {
	for _, test := range []struct {
		name     string
		now      string
		lastDate string
		key      string
		cutoff   string
		due      bool
	}{
		{name: "before 0230", now: "2026-09-12T02:29:59+08:00"},
		{name: "at 0230", now: "2026-09-12T02:30:00+08:00", key: "daily-20260912", cutoff: "2026-09-11T23:59:59.999+08:00", due: true},
		{name: "restart after 0300", now: "2026-09-12T09:45:00+08:00", key: "daily-20260912", cutoff: "2026-09-11T23:59:59.999+08:00", due: true},
		{name: "already attempted", now: "2026-09-12T09:45:00+08:00", lastDate: "2026-09-12"},
		{name: "UTC caller", now: "2026-09-11T18:30:00Z", key: "daily-20260912", cutoff: "2026-09-11T23:59:59.999+08:00", due: true},
		{name: "year boundary", now: "2027-01-01T02:30:00+08:00", lastDate: "2026-12-31", key: "daily-20270101", cutoff: "2026-12-31T23:59:59.999+08:00", due: true},
		{name: "leap day", now: "2028-03-01T02:30:00+08:00", key: "daily-20280301", cutoff: "2028-02-29T23:59:59.999+08:00", due: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339Nano, test.now)
			require.NoError(t, err)
			key, cutoff, due := agencyDailyReconciliationSchedule(now, test.lastDate)
			assert.Equal(t, test.due, due)
			assert.Equal(t, test.key, key)
			if !test.due {
				assert.Zero(t, cutoff)
				return
			}
			expected, err := time.Parse(time.RFC3339Nano, test.cutoff)
			require.NoError(t, err)
			assert.Equal(t, expected.UnixMilli(), cutoff)
		})
	}
}
