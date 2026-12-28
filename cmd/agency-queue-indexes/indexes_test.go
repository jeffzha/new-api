package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestOnlineQueueIndexLifecycle(t *testing.T) {
	dsn := os.Getenv("AGENCY_HUB_TEST_POSTGRES_DSN")
	if dsn == "" || os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	// A dedicated database avoids conflicts with concurrently running packages.
	var dbname string
	require.NoError(t, conn.QueryRow(ctx, "select 'isolated_queue_'||pg_backend_pid()").Scan(&dbname))
	_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbname}.Sanitize())
	require.NoError(t, err)
	defer func() {
		_, e := conn.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{dbname}.Sanitize())
		require.NoError(t, e)
	}()
	cfg.Database = dbname
	cfg.RuntimeParams["search_path"] = "public"
	c, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer c.Close(context.Background())
	pool := stdlib.OpenDB(*cfg)
	defer pool.Close()
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	migrate := func() { t.Helper(); require.NoError(t, db.AutoMigrate(&model.AgencyOpsEvent{})) }
	migrate()
	migrate()
	event := model.AgencyOpsEvent{Status: "queued", EventID: "keep-original", Payload: `{"eventId":"keep-original"}`, PayloadHash: strings.Repeat("a", 64)}
	require.NoError(t, db.Create(&event).Error)
	_, err = c.Exec(ctx, "SET search_path=pg_catalog; SET lock_timeout='80ms'")
	require.NoError(t, err)
	get := func() layout { t.Helper(); v, e := inspect(ctx, c, dbname); require.NoError(t, e); return v }
	initial := get()
	require.False(t, initial.ActiveOnly)
	prepare := operation{Action: "prepare", Lane: "due"}
	preview := report{Database: dbname, Expected: "full", operation: prepare}
	require.NoError(t, execute(ctx, c, &preview, "", ""))
	require.NotNil(t, preview.Scan)
	require.Positive(t, preview.Scan.HeapBytes)
	require.Equal(t, preview.Scan.HeapBytes*2, preview.Scan.ColdReadBytes)
	require.False(t, preview.Scan.NoHeadroom)
	// A prior read snapshot can time out the last phase of a concurrent build.
	// The planner ignores the leftover, but writers are already maintaining it.
	hold, err := pool.Begin()
	require.NoError(t, err)
	defer hold.Rollback()
	_, err = hold.Exec(`SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY`)
	require.NoError(t, err)
	_, err = hold.Exec(`SELECT id FROM public.agency_hub_ops_events LIMIT 1`)
	require.NoError(t, err)
	require.Error(t, prepare.apply(ctx, c, dbname, initial))
	require.NoError(t, hold.Rollback())
	preview.observeFailure(c)
	require.Equal(t, "invalid_indexes", preview.FailureState)
	require.NotNil(t, preview.AfterFailure)
	require.Len(t, preview.AfterFailure.Invalid, 1)
	require.False(t, preview.Ready || preview.Applied)
	blocked := report{Database: dbname, Expected: "full", operation: operation{Action: "check"}}
	require.Error(t, execute(ctx, c, &blocked, "", ""))
	require.Equal(t, "catalog", blocked.Stage)
	require.Empty(t, blocked.PlanHash)
	require.Len(t, blocked.Before.Invalid, 1)
	residue := blocked.Before.Invalid[0]
	require.Equal(t, residue, preview.AfterFailure.Invalid[0])
	require.Equal(t, "idx_agency_ops_active_due", residue.Name)
	require.False(t, residue.Valid)
	require.True(t, residue.Ready && residue.Live)
	require.Positive(t, residue.ID)
	require.Positive(t, residue.File)
	_, err = c.Exec(ctx, `DROP INDEX CONCURRENTLY public.idx_agency_ops_active_due`)
	require.NoError(t, err)
	require.Equal(t, initial.identity(), get().identity())
	apply := func(op operation) {
		t.Helper()
		pre := get()
		require.NoError(t, op.apply(ctx, c, dbname, pre))
		require.True(t, matches(pre, get(), op))
	}
	promote := operation{Action: "promote"}
	rollback := operation{Action: "rollback"}
	require.Error(t, promote.apply(ctx, c, dbname, initial))
	_, err = c.Exec(ctx, "CREATE INDEX idx_agency_ops_active_priority ON public.agency_hub_ops_events(id)")
	require.NoError(t, err)
	_, err = inspect(ctx, c, dbname)
	require.Error(t, err)
	_, err = c.Exec(ctx, "DROP INDEX public.idx_agency_ops_active_priority")
	require.NoError(t, err)
	for _, l := range lanes {
		op := operation{Action: "prepare", Lane: l.Key}
		apply(op)
		before := get().identity()
		apply(op)
		require.Equal(t, before, get().identity())
	}
	full := get()
	require.Error(t, (operation{Action: "retire", Lane: "due"}).apply(ctx, c, dbname, full))
	blocker, err := pool.Begin()
	require.NoError(t, err)
	defer blocker.Rollback()
	_, err = blocker.Exec("COMMENT ON INDEX public.idx_agency_ops_active_lease IS 'held'")
	require.NoError(t, err)
	require.Error(t, promote.apply(ctx, c, dbname, full))
	require.NoError(t, blocker.Rollback())
	failedSwap := report{Database: dbname, Before: full, operation: promote}
	failedSwap.observeFailure(c)
	require.Equal(t, "unchanged", failedSwap.FailureState)
	require.Equal(t, full.identity(), get().identity())
	apply(promote)
	// The operator missed the commit receipt. A matching catalog after
	// cancellation is evidence, not authorization to advance the release.
	lost := report{Database: dbname, Before: full, operation: promote}
	lost.observeFailure(c)
	require.Equal(t, "planned_layout_observed", lost.FailureState)
	require.NotNil(t, lost.AfterFailure)
	require.True(t, lost.AfterFailure.ActiveOnly)
	require.False(t, lost.Ready || lost.Applied)
	require.True(t, get().ActiveOnly)
	// A known layout does not imply compatibility with the intended sender.
	check := report{Database: dbname, Expected: "full", operation: operation{Action: "check"}}
	require.Error(t, execute(ctx, c, &check, "", ""))
	check.Expected = "active"
	require.NoError(t, execute(ctx, c, &check, "", ""))
	require.True(t, check.Verified.ActiveOnly)
	observed := report{Database: dbname, Expected: "active", operation: operation{Action: "retire", Lane: "due"}, Observer: "/run/agency-queue-test/permit"}
	evidence := strings.Repeat("a", 64)
	require.Error(t, execute(ctx, c, &observed, "", evidence))
	observed.RebuildEvidence = evidence
	require.Error(t, execute(ctx, c, &observed, "", evidence))
	observed.RebuildEvidence = strings.Repeat("b", 64)
	require.NoError(t, execute(ctx, c, &observed, "", evidence))
	hash := observed.PlanHash
	observed.RebuildEvidence = strings.Repeat("c", 64)
	require.Error(t, execute(ctx, c, &observed, hash, evidence))
	require.NotEqual(t, hash, observed.PlanHash)
	require.Equal(t, check.Verified.identity(), get().identity())
	apply(rollback)
	require.Equal(t, full.identity(), get().identity())
	apply(promote)
	for _, l := range lanes {
		apply(operation{Action: "retire", Lane: l.Key})
		require.Error(t, rollback.apply(ctx, c, dbname, get()))
	}
	small := get()
	migrate()
	migrate()
	require.Equal(t, small.identity(), get().identity())
	for _, l := range lanes {
		apply(operation{Action: "prepare-rollback", Lane: l.Key})
	}
	apply(rollback)
	require.False(t, get().ActiveOnly)
	var original model.AgencyOpsEvent
	require.NoError(t, db.First(&original, event.ID).Error)
	require.Equal(t, event, original)
	event.ID = 0
	require.Error(t, db.Create(&event).Error)
}

func TestColdScanBudget(t *testing.T) {
	// A single pass on this heap fits into 120 s; two without headroom do not.
	boundary := estimateScan(7680 << 20)
	require.True(t, boundary.NoHeadroom)
	require.Equal(t, boundary.TimeoutSeconds, boundary.ColdReadSeconds)
	large := estimateScan(18928 << 20)
	require.True(t, large.NoHeadroom)
	require.Equal(t, int64(296), large.ColdReadSeconds)
	large.observedWindow()
	require.False(t, large.NoHeadroom)
	require.EqualValues(t, 474, large.TimeoutSeconds)
	plan := report{operation: operation{Action: "retire"}, Scan: &large, Observer: "/run/agency-queue-test/permit"}
	require.Equal(t, 120*time.Second, plan.statementBudget())
	plan.Action = "prepare-rollback"
	require.Equal(t, 474*time.Second, plan.statementBudget())
	over := estimateScan(25 << 30)
	over.observedWindow()
	require.True(t, over.NoHeadroom)
	require.EqualValues(t, 600, over.TimeoutSeconds)
}

func TestObserverPermitBoundToReviewedBuild(t *testing.T) {
	r := report{Observer: filepath.Join(t.TempDir(), "live"), PlanHash: strings.Repeat("a", 64)}
	require.Error(t, r.checkObserver(time.Now()))
	require.NoError(t, os.WriteFile(r.Observer, []byte(r.PlanHash+"\n"), 0600))
	st, err := os.Stat(r.Observer)
	require.NoError(t, err)
	require.NoError(t, r.checkObserver(st.ModTime().Add(time.Second)))
	require.Error(t, r.checkObserver(st.ModTime().Add(3*time.Second)))
	require.Error(t, r.checkObserver(st.ModTime().Add(-time.Second)))
	r.PlanHash = strings.Repeat("b", 64)
	require.Error(t, r.checkObserver(st.ModTime()))
}
