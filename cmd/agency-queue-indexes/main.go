package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/shirou/gopsutil/cpu"
	"github.com/shirou/gopsutil/disk"
)

// Set via -ldflags from a clean, pinned release checkout.
var revision string

const buildTimeout = 120 * time.Second
const maxObservedBuild = 10 * time.Minute

// Two cold heap passes are a planning scenario, not an IO throttle or a
// runtime prediction. Sort, index writes and waits require separate headroom.
type scanEstimate struct {
	HeapBytes       int64 `json:"heapBytes"`
	ColdReadBytes   int64 `json:"coldReadBytes"`
	ReferenceMiBps  int64 `json:"referenceMiBps"`
	ColdReadSeconds int64 `json:"coldReadSeconds"`
	TimeoutSeconds  int64 `json:"timeoutSeconds"`
	NoHeadroom      bool  `json:"noColdScanHeadroom"`
}

func estimateScan(heapBytes int64) scanEstimate {
	const rate = 128 << 20
	seconds := (2*heapBytes + rate - 1) / rate
	limit := int64(buildTimeout / time.Second)
	return scanEstimate{HeapBytes: heapBytes, ColdReadBytes: 2 * heapBytes, ReferenceMiBps: rate >> 20, ColdReadSeconds: seconds, TimeoutSeconds: limit, NoHeadroom: seconds >= limit}
}

// Only a separately observed, single concurrent build may use the longer
// window. Reserve time for index validation and writes, never for lock waits.
func (s *scanEstimate) observedWindow() {
	required := s.ColdReadSeconds + (s.ColdReadSeconds+1)/2 + 30
	ceiling := int64(maxObservedBuild / time.Second)
	s.TimeoutSeconds = min(ceiling, max(s.TimeoutSeconds, required))
	s.NoHeadroom = required > ceiling
}

func (r *report) statementBudget() time.Duration {
	if r.Observer != "" && r.Scan != nil && (r.Action == "prepare" || r.Action == "prepare-rollback") {
		return time.Duration(r.Scan.TimeoutSeconds) * time.Second
	}
	return buildTimeout
}

// The external observer atomically replaces this short-lived permit only
// while API, WAL, I/O, lock and host checks pass. A stale file cannot renew it.
func (r *report) checkObserver(now time.Time) error {
	if r.Observer == "" {
		return nil
	}
	info, err := os.Lstat(r.Observer)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != 65 ||
		now.Before(info.ModTime()) || now.Sub(info.ModTime()) >= 3*time.Second {
		return errors.New("observer expired")
	}
	permit, err := os.ReadFile(r.Observer)
	if err != nil || string(permit) != r.PlanHash+"\n" {
		return errors.New("observer plan mismatch")
	}
	return nil
}

type report struct {
	operation
	Site            string        `json:"site"`
	Database        string        `json:"database"`
	Expected        string        `json:"expectedLive"`
	Revision        string        `json:"revision"`
	Executable      string        `json:"toolSha256"`
	Registry        string        `json:"definitionsSha256"`
	At              time.Time     `json:"at"`
	Before          layout        `json:"before"`
	Verified        layout        `json:"verified"`
	AfterFailure    *layout       `json:"afterFailure,omitempty"`
	FailureState    string        `json:"failureState,omitempty"`
	Plan            []string      `json:"planned"`
	Skipped         []string      `json:"skipped"`
	Changed         []string      `json:"changed"`
	PlanHash        string        `json:"planHash"`
	Evidence        string        `json:"evidenceSha256,omitempty"`
	Stage           string        `json:"stage"`
	Applied         bool          `json:"applied"`
	Ready           bool          `json:"ready"`
	PeakCPU         float64       `json:"peakHostCPU"`
	PeakDisk        float64       `json:"peakDisk"`
	Scan            *scanEstimate `json:"scanEstimate,omitempty"`
	Observer        string        `json:"observerPermit,omitempty"`
	RebuildEvidence string        `json:"rollbackRehearsalSha256,omitempty"`
}

func main() {
	var op operation
	flag.StringVar(&op.Action, "action", "check", "check, prepare, promote, rollback, prepare-rollback or retire")
	flag.StringVar(&op.Lane, "lane", "", "one index: due, priority or lease (omitted for check and swap)")
	site := flag.String("site", "", "expected OPS_GATEWAY_ID")
	name := flag.String("database", "", "expected regional main database")
	live := flag.String("expect-live", "full", "required live layout before this action: full or active")
	apply := flag.String("apply-plan", "", "reviewed plan SHA-256; empty for read-only preview")
	evidence := flag.String("evidence", "", "release evidence SHA-256, required for changes")
	observer := flag.String("observer-permit", "", "absolute local permit renewed by the release observer for one concurrent build or retirement")
	rebuild := flag.String("rollback-rehearsal", "", "retire only: SHA-256 of this lane’s observed rollback rehearsal")
	flag.Parse()
	r := report{operation: op, Revision: revision, At: time.Now().UTC(), Stage: "arguments", Registry: digest([]any{fixed, lanes})}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	label := regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,62}$`)
	if flag.NArg() == 0 && label.MatchString(*site) && label.MatchString(*name) && *site == os.Getenv("OPS_GATEWAY_ID") && regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(revision) {
		r.Site, r.Database, r.Expected = *site, *name, *live
		r.Observer = *observer
		r.RebuildEvidence = *rebuild
		if err := run(ctx, &r, *apply, *evidence); err == nil {
			r.Stage = "verified"
			r.Ready = len(r.Plan) == 0 || r.Applied
		}
	}
	// Never print driver errors, SQL parameters or connection strings.
	b, err := common.Marshal(r)
	if err != nil {
		os.Exit(1)
	}
	fmt.Println(string(b))
	if r.Stage != "verified" {
		os.Exit(1)
	}
}

func run(ctx context.Context, r *report, apply, evidence string) error {
	path, err := os.Executable()
	if err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, file); err != nil {
		return err
	}
	r.Executable = fmt.Sprintf("%x", hash.Sum(nil))
	r.Stage = "database"
	dsn := os.Getenv("SQL_DSN")
	if dsn == "" {
		return errors.New("explicit SQL_DSN required")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	if cfg.Database != r.Database || cfg.Host == "" {
		return errors.New("database mismatch")
	}
	cfg.ConnectTimeout = 4 * time.Second
	cfg.RuntimeParams["application_name"] = "agency_queue_indexes"
	cfg.RuntimeParams["search_path"] = "pg_catalog"
	cfg.RuntimeParams["statement_timeout"] = "2s"
	cfg.RuntimeParams["lock_timeout"] = "80ms"
	if apply == "" {
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
	}
	cfg.BuildContextWatcherHandler = func(c *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: c, DeadlineDelay: 2 * time.Second}
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background()) // session-scoped lock; never return to a pool
	err = execute(ctx, conn, r, apply, evidence)
	if err != nil && apply != "" && (r.Stage == "ddl" || r.Stage == "recheck") {
		r.observeFailure(conn)
	}
	return err
}

// Cancellation can race a commit, and a failed concurrent build can leave
// an invalid index that still receives writes. Keep the failure and observe
// once under the original session's maintenance lock. Never reconnect or retry.
func (r *report) observeFailure(conn *pgx.Conn) {
	r.FailureState = "unknown"
	if conn.IsClosed() || conn.PgConn().IsBusy() || conn.PgConn().TxStatus() != 'I' {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	after, err := inspect(ctx, conn, r.Database)
	if after.DatabaseID != r.Before.DatabaseID || after.TableID != r.Before.TableID || after.File != r.Before.File {
		return
	}
	if len(after.Invalid) != 0 {
		r.AfterFailure = &after
		r.FailureState = "invalid_indexes"
		return
	}
	if err != nil {
		return
	}
	r.AfterFailure = &after
	switch {
	case after.identity() == r.Before.identity():
		r.FailureState = "unchanged"
	case matches(r.Before, after, r.operation):
		r.FailureState = "planned_layout_observed"
	default:
		r.FailureState = "unexpected_layout"
	}
}

func execute(ctx context.Context, conn *pgx.Conn, r *report, apply, evidence string) error {
	r.Stage = "maintenance-lock"
	var ok bool
	err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(72432027) AND NOT pg_is_in_recovery()
 AND pg_has_role(c.relowner,'USAGE') AND has_schema_privilege('public','CREATE')
 FROM pg_class c WHERE c.oid='public.agency_hub_ops_events'::regclass`).Scan(&ok)
	if err != nil || !ok {
		return errors.New("lock or privileges")
	}
	r.Stage = "catalog"
	r.Before, err = inspect(ctx, conn, r.Database)
	if err != nil {
		return err
	}
	r.Stage = "plan"
	// An observed fallback rebuild needs its own evidence. This never
	// extends the DROP statement or approves retirement on its own.
	observedRetire := r.Action == "retire" && r.Observer != "" && regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(r.RebuildEvidence) && r.RebuildEvidence != evidence && evidence != ""
	if r.RebuildEvidence != "" && !observedRetire {
		return errors.New("invalid rollback rehearsal scope")
	}
	if r.Observer != "" && ((r.Action != "prepare" && r.Action != "prepare-rollback" && !observedRetire) ||
		!filepath.IsAbs(r.Observer) || filepath.Clean(r.Observer) != r.Observer || !strings.HasPrefix(r.Observer, "/run/")) {
		return errors.New("invalid observer scope")
	}
	if (r.Expected != "full" && r.Expected != "active") || r.Before.ActiveOnly != (r.Expected == "active") {
		return errors.New("unexpected live indexes")
	}
	r.Plan, err = r.operation.plan(r.Before)
	if err != nil {
		return err
	}
	for name := range r.Before.Indexes {
		if !slices.Contains(r.Plan, name) {
			r.Skipped = append(r.Skipped, name)
		}
	}
	slices.Sort(r.Skipped)
	if evidence != "" {
		if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(evidence) {
			return errors.New("invalid evidence")
		}
		r.Evidence = evidence
	}
	var boot int64
	var port, version string
	err = conn.QueryRow(ctx, `SELECT floor(extract(epoch FROM pg_postmaster_start_time()))::bigint,
 current_setting('port'),current_setting('server_version_num')`).Scan(&boot, &port, &version)
	if err != nil {
		return err
	}
	data := os.Getenv("AGENCY_INDEX_PGDATA")
	mounts := os.Getenv("AGENCY_INDEX_MOUNTS")
	// Online DDL is qualified separately from the portable sender and ORM.
	// Fail closed outside the tested PostgreSQL major, including on replicas
	// and hosts that cannot prove ownership of the actual data directory.
	var systemID string
	if r.Action != "check" {
		n, err := strconv.Atoi(version)
		if err != nil || n/10000 != 16 {
			return errors.New("unqualified PostgreSQL major")
		}
		if err := conn.QueryRow(ctx, `SELECT system_identifier::text FROM pg_control_system()`).Scan(&systemID); err != nil {
			return err
		}
	}
	var scanSeconds, scanBudget int64
	if len(r.Plan) > 0 && (r.Action == "prepare" || r.Action == "prepare-rollback" || r.Action == "retire") {
		// Retiring the full fallback also means budgeting its potential rebuild.
		var heapBytes int64
		if err = conn.QueryRow(ctx, `SELECT pg_relation_size('public.agency_hub_ops_events'::regclass)`).Scan(&heapBytes); err != nil {
			return err
		}
		scan := estimateScan(heapBytes)
		if r.Observer != "" {
			scan.observedWindow()
		}
		r.Scan = &scan
		// Ordinary deliveries can grow the heap between preview and apply.
		// Re-approve a change in the rounded time budget, not each new page.
		scanSeconds, scanBudget = scan.ColdReadSeconds, scan.TimeoutSeconds
	}
	r.PlanHash = digest([]any{r.Site, r.Database, r.Expected, r.Registry, r.Revision, r.Executable, r.Evidence, r.operation, r.Before.identity(), conn.Config().Host, conn.Config().Port, boot, port, version, systemID, data, mounts, scanSeconds, r.Observer, r.RebuildEvidence, scanBudget, r.statementBudget()})
	if apply != "" {
		if apply != r.PlanHash || evidence == "" || r.Action == "check" {
			return errors.New("evidence or plan drift")
		}
		if len(r.Plan) > 0 {
			r.Stage = "guard"
			if r.Scan != nil && r.Scan.NoHeadroom {
				return errors.New("insufficient scan window")
			}
			paths, err := databaseMounts(data, mounts, boot, port, systemID)
			if err != nil {
				return err
			}
			if err = guarded(ctx, r, paths, func(job context.Context) error {
				return change(job, conn, r)
			}); err != nil {
				return err
			}
			r.Applied = true
			r.Changed = slices.Clone(r.Plan)
		}
	}
	r.Stage = "recheck"
	r.Verified, err = inspect(ctx, conn, r.Database)
	if err != nil {
		return err
	}
	expected := r.operation
	if !r.Applied {
		expected = operation{Action: "check"}
	}
	if !matches(r.Before, r.Verified, expected) {
		return errors.New("unexpected layout")
	}
	return nil
}

func change(ctx context.Context, conn *pgx.Conn, r *report) error {
	// Run only from the database host against the local cluster. One build at
	// a time, without parallel workers. Never clean up an interrupted build here.
	var busy bool
	err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted)
 OR EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
 AND pid<>pg_backend_pid() AND xact_start<clock_timestamp()-interval '15 seconds')
 OR EXISTS (SELECT 1 FROM pg_locks WHERE relation='public.agency_hub_ops_events'::regclass
 AND mode NOT IN ('AccessShareLock','RowShareLock','RowExclusiveLock'))`).Scan(&busy)
	if err != nil || busy {
		return errors.New("busy database")
	}
	if _, err = conn.Exec(ctx, fmt.Sprintf(`SET maintenance_work_mem='16MB'; SET statement_timeout='%dms'; SET max_parallel_workers_per_gather=0`, r.statementBudget().Milliseconds())); err != nil {
		return err
	}
	if _, err = conn.Exec(ctx, `SELECT set_config('max_parallel_maintenance_workers','0',false)
 WHERE current_setting('max_parallel_maintenance_workers',true) IS NOT NULL`); err != nil {
		return err
	}
	current, err := inspect(ctx, conn, r.Database)
	if err != nil || current.identity() != r.Before.identity() {
		return errors.New("catalog changed")
	}
	if err = r.checkObserver(time.Now()); err != nil {
		return err
	}
	r.Stage = "ddl"
	return r.operation.apply(ctx, conn, r.Database, current)
}

// This is additional protection, never a replacement for the external
// deployment observer (public API errors, CPU, disk IO, WAL and lock waits).
func databaseMounts(data, mounts string, boot int64, port, systemID string) ([]string, error) {
	paths := filepath.SplitList(mounts)
	if !slices.Contains(paths, "/") || !filepath.IsAbs(data) || filepath.Clean(data) != data || data == "/" || !slices.Contains(paths, data) {
		return nil, errors.New("explicit database mount required")
	}
	pid, err := os.Open(filepath.Join(data, "postmaster.pid"))
	if err != nil {
		return nil, err
	}
	defer pid.Close()
	body, err := io.ReadAll(io.LimitReader(pid, 4096))
	if err != nil || len(body) == 4096 {
		return nil, errors.New("invalid postmaster identity")
	}
	lines := strings.Split(string(body), "\n")
	if len(lines) < 4 || lines[2] != strconv.FormatInt(boot, 10) || lines[3] != port {
		return nil, errors.New("wrong PostgreSQL host or cluster")
	}
	control, err := os.Open(filepath.Join(data, "global", "pg_control"))
	if err != nil {
		return nil, err
	}
	defer control.Close()
	// PostgreSQL 16 ControlFileData starts with the native uint64 identifier.
	var localID uint64
	if err := binary.Read(control, binary.NativeEndian, &localID); err != nil || strconv.FormatUint(localID, 10) != systemID {
		return nil, errors.New("cluster identity mismatch")
	}
	return append(paths, filepath.Join(data, "pg_wal")), nil
}

func guarded(ctx context.Context, r *report, paths []string, job func(context.Context) error) error {
	if runtime.GOOS != "linux" {
		return errors.New("Linux host required")
	}
	sample := func(ctx context.Context) error {
		rates, err := cpu.PercentWithContext(ctx, 350*time.Millisecond, false)
		if err != nil || len(rates) != 1 || !(rates[0] >= 0 && rates[0] <= 100) {
			return errors.New("host CPU unavailable")
		}
		r.PeakCPU = max(r.PeakCPU, rates[0])
		for _, path := range paths {
			if !filepath.IsAbs(path) || filepath.Clean(path) != path {
				return errors.New("bad mount")
			}
			info, err := disk.UsageWithContext(ctx, path)
			if err != nil || info.Total == 0 {
				return errors.New("mount unavailable")
			}
			r.PeakDisk = max(r.PeakDisk, info.UsedPercent)
			if info.UsedPercent >= 90 || info.Free < 1<<30 {
				return errors.New("disk guard")
			}
		}
		return r.checkObserver(time.Now())
	}
	for range 3 {
		if err := sample(ctx); err != nil {
			return err
		}
	}
	if r.PeakCPU >= 75 {
		return errors.New("CPU admission")
	}
	child, cancel := context.WithTimeout(ctx, r.statementBudget()+10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- job(child) }()
	for {
		select {
		case err := <-done:
			return err
		default:
		}
		if err := sample(child); err != nil || r.PeakCPU >= 85 {
			cancel()
			<-done
			return errors.New("resource cancellation")
		}
	}
}
