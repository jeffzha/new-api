package agencyhub

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/shirou/gopsutil/cpu"
	"github.com/shirou/gopsutil/disk"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	reconciliationLeaseName = "agency-current-reconciliation-v1"
	scheduledRunPrefix      = "scheduled-pages-v1-"
	scheduledPageSize       = 100
)

var errReconciliationLeaseLost = errors.New("scheduled reconciliation ownership changed")

// Every cycle starts at zero. Freeze all high-water marks at the start so
// traffic cannot keep the cycle open indefinitely. Rotate sources after each
// page so a large financial outbox does not starve withdrawal verification.
type reconciliationCursor struct {
	After   int64 `json:"after"`
	Through int64 `json:"through"`
}

type reconciliationProgress struct {
	ReconcileSummary
	Consistency string                          `json:"consistency"`
	Cursors     map[string]reconciliationCursor `json:"cursors"`
	Next        int                             `json:"next"`
	Pages       int64                           `json:"pages"`
	UpdatedMS   int64                           `json:"updated_ms"`
}

func (p *reconciliationProgress) nextSource() (reconciliationSource, error) {
	sources := reconciliationSources(&p.ReconcileSummary)
	if p.Consistency != "current_state_per_page" || len(p.Cursors) != len(sources) || p.Next < 0 || p.Next >= len(sources) {
		return reconciliationSource{}, errors.New("incompatible reconciliation checkpoint")
	}
	var selected reconciliationSource
	start := p.Next
	for offset := range len(sources) {
		i := (start + offset) % len(sources)
		source := sources[i]
		cursor, ok := p.Cursors[source.objectType]
		if !ok || cursor.After < 0 || cursor.Through < cursor.After {
			return reconciliationSource{}, errors.New("invalid reconciliation source boundary")
		}
		if selected.objectType == "" && cursor.After < cursor.Through {
			selected = source
			p.Next = (i + 1) % len(sources)
		}
	}
	return selected, nil
}

// The scheduler's lease is separate from the delivery consumer. No database
// lock is held across evidence reads. A previous holder can never publish a
// page after another instance has acquired the lease.
func (a *App) claimReconciliationPage(ctx context.Context) (model.AgencyWorkerLease, bool, error) {
	db := a.db.WithContext(ctx)
	var lease model.AgencyWorkerLease
	if err := db.Where("name = ?", reconciliationLeaseName).Limit(1).Find(&lease).Error; err != nil {
		return lease, false, err
	}
	if lease.Name == "" {
		lease.Name = reconciliationLeaseName
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&lease).Error; err != nil {
			return lease, false, err
		}
	}
	now := time.Now().UnixMilli()
	if lease.ExpiresAt > now {
		return lease, false, nil
	}
	lease.HolderID = common.GetUUID()
	lease.ExpiresAt = now + (15 * time.Second).Milliseconds()
	result := db.Model(&model.AgencyWorkerLease{}).
		Where("name = ? AND fencing_token = ? AND expires_at <= ?", lease.Name, lease.FencingToken, now).
		Updates(map[string]any{"holder_id": lease.HolderID, "expires_at": lease.ExpiresAt, "fencing_token": lease.FencingToken + 1})
	lease.FencingToken++
	return lease, result.RowsAffected == 1, result.Error
}

func finishReconciliationLease(tx *gorm.DB, lease model.AgencyWorkerLease, delay time.Duration) error {
	now := time.Now()
	result := tx.Model(&model.AgencyWorkerLease{}).
		Where("name = ? AND holder_id = ? AND fencing_token = ? AND expires_at > ?", lease.Name, lease.HolderID, lease.FencingToken, now.UnixMilli()).
		Updates(map[string]any{"holder_id": "", "expires_at": now.Add(delay).UnixMilli()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errReconciliationLeaseLost
	}
	return nil
}

func (a *App) scheduledProgress(ctx context.Context) (model.AgencyReconciliationRun, reconciliationProgress, error) {
	db := a.db.WithContext(ctx)
	var run model.AgencyReconciliationRun
	var p reconciliationProgress
	// Match only scheduler-owned checkpoints, never an old crashed full pass,
	// a manual idempotency key, or a historical close.
	err := db.Where(&model.AgencyReconciliationRun{Trigger: "scheduled", Status: "running"}).
		Where("run_key LIKE ? AND cutoff_at_ms = 0 AND finished_at_ms IS NULL", scheduledRunPrefix+"%").
		Order("id DESC").Limit(1).Find(&run).Error
	if err != nil {
		return run, p, err
	}
	if run.ID != 0 {
		if err = common.UnmarshalJsonStr(run.SummaryJSON, &p); err != nil {
			return run, p, errors.New("unreadable scheduled reconciliation checkpoint")
		}
		return run, p, nil
	}
	run = model.AgencyReconciliationRun{RunKey: scheduledRunPrefix + common.GetUUID(), Trigger: "scheduled", Status: "running", StartedAtMS: time.Now().UnixMilli()}
	p.Consistency = "current_state_per_page"
	p.Cursors = make(map[string]reconciliationCursor)
	if err = db.Model(&model.AgencyReconciliationIssue{}).Where("status = ?", "open").Count(&p.OpenIssuesBefore).Error; err != nil {
		return run, p, err
	}
	for _, source := range reconciliationSources(&p.ReconcileSummary) {
		boundary, err := a.reconciliationBoundary(ctx, source)
		if err != nil {
			return run, p, err
		}
		p.Cursors[source.objectType] = reconciliationCursor{Through: boundary}
	}
	return run, p, nil
}

// Only the scheduler goroutine owns these hints. They never replace a cursor:
// a restart or a different holder may safely try a full page again.
type reconciliationPageLimits map[string]int

type reconciliationPageTimeout struct {
	stage, source string
	after         int64
	limit, next   int
}

func (e *reconciliationPageTimeout) Error() string {
	// Log only scheduler-owned identifiers, never a driver error or evidence.
	return fmt.Sprintf("deadline stage=%s source=%s after=%d limit=%d next_limit=%d", e.stage, e.source, e.after, e.limit, e.next)
}

func (e *reconciliationPageTimeout) Unwrap() error { return context.DeadlineExceeded }

// One page per invocation. Findings, summary and the permission to take the
// next page commit together. Timeouts and process death retain the last fully
// committed cursor. The short lease expires naturally on a failed attempt.
func (a *App) scheduledReconciliationPage(ctx context.Context, limits reconciliationPageLimits) (bool, error) {
	started := time.Now()
	lease, ok, err := a.claimReconciliationPage(ctx)
	if err != nil || !ok {
		return false, err
	}
	run, progress, err := a.scheduledProgress(ctx)
	if err != nil {
		return false, err
	}
	source, err := progress.nextSource()
	if err != nil {
		return false, err
	}
	kind := source.objectType
	limit := limits[kind]
	if limit == 0 {
		limit = scheduledPageSize
	}
	cursor := progress.Cursors[kind]
	after := cursor.After
	failure := func(stage string, err error) error {
		// Driver-specific cancellation errors vary. Only the page's actual
		// deadline can reduce its size; drain and resource guards cancel it.
		if kind == "" || ctx.Err() != context.DeadlineExceeded || errors.Is(err, errReconciliationLeaseLost) {
			return err
		}
		limits[kind] = max(1, limit/2)
		return &reconciliationPageTimeout{stage: stage, source: kind, after: after, limit: limit, next: limits[kind]}
	}
	var page reconciliationPage
	if kind != "" {
		page, err = a.readReconciliationPage(ctx, source, after, cursor.Through, limit)
		if err != nil {
			return false, failure("read", err)
		}
		cursor.After = page.end
		progress.Cursors[kind] = cursor
		if source.checked != nil {
			*source.checked += page.count
		}
		progress.MissingDeliveries += page.missing
		progress.Pages++
	}
	complete := true
	for _, cursor := range progress.Cursors {
		if cursor.After < cursor.Through {
			complete = false
			break
		}
	}
	delay := time.Second
	if complete {
		delay = a.config.ReconcileInterval
	}
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := finishReconciliationLease(tx, lease, delay); err != nil {
			return err
		}
		for _, issue := range page.findings {
			if err := recordReconciliationIssue(tx, issue.ObjectType, issue.ObjectID, issue.Difference, &progress.IssuesCreated); err != nil {
				return err
			}
		}
		progress.UpdatedMS = time.Now().UnixMilli()
		if complete {
			if err := finishReconciliationCounts(tx, &progress.ReconcileSummary); err != nil {
				return err
			}
			run.Status = "completed"
			run.FinishedAtMS = &progress.UpdatedMS
		}
		data, err := common.Marshal(progress)
		if err != nil {
			return err
		}
		if run.ID == 0 {
			run.SummaryJSON = string(data)
			return tx.Create(&run).Error
		}
		updated := tx.Model(&model.AgencyReconciliationRun{}).
			Where("id = ? AND status = ? AND summary_json = ?", run.ID, "running", run.SummaryJSON).
			Updates(map[string]any{"summary_json": string(data), "status": run.Status, "finished_at_ms": run.FinishedAtMS})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return errReconciliationLeaseLost
		}
		return nil
	})
	if err != nil {
		return false, failure("publish", err)
	}
	// Only grow after a fast commit with ample room in the five-second budget.
	if kind != "" && limit < scheduledPageSize && time.Since(started) < time.Second {
		limits[kind] = min(scheduledPageSize, 2*limit)
	}
	return complete, nil
}

func (a *App) scheduleReconciliation(ctx context.Context) {
	paths := filepath.SplitList(os.Getenv("AGENCY_HUB_RECONCILE_MOUNTS"))
	limits := reconciliationPageLimits{}
	step := func(pageCtx context.Context) (bool, error) {
		return a.scheduledReconciliationPage(pageCtx, limits)
	}
	timer := time.NewTimer(a.config.ReconcileInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		complete, err := guardedReconciliationPage(ctx, paths, reconciliationLoad, step)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			message := "agency reconciliation page failed, retaining checkpoint"
			var timeout *reconciliationPageTimeout
			if errors.Is(err, errReconciliationLoad) {
				message = "agency reconciliation paused: CPU, disk or monitoring guard"
			} else if errors.As(err, &timeout) {
				message += ": " + timeout.Error()
			}
			common.SysError(message)
			timer.Reset(30 * time.Second)
		case complete:
			timer.Reset(a.config.ReconcileInterval)
		default:
			timer.Reset(time.Second)
		}
	}
}

var errReconciliationLoad = errors.New("insufficient reconciliation headroom")

// Bind only empty, read-only probe directories from the affected host mounts.
// The release preflight must verify mount identities and /proc/stat visibility.
func reconciliationLoad(ctx context.Context, paths []string) (float64, float64, error) {
	if len(paths) == 0 {
		return 0, 0, errReconciliationLoad
	}
	rates, err := cpu.PercentWithContext(ctx, 500*time.Millisecond, false)
	if err != nil || len(rates) != 1 {
		return 0, 0, errReconciliationLoad
	}
	var highest float64
	for _, path := range paths {
		if !filepath.IsAbs(path) || strings.TrimSpace(path) != path {
			return 0, 0, errReconciliationLoad
		}
		usage, err := disk.UsageWithContext(ctx, path)
		if err != nil || usage == nil || usage.Total == 0 || usage.Free == 0 || usage.UsedPercent < 0 {
			return 0, 0, errReconciliationLoad
		}
		highest = max(highest, usage.UsedPercent)
	}
	return rates[0], highest, nil
}

// Cancel only this optional page. Never cancel the application's parent
// context, an accepted delivery, or another worker's transaction.
func guardedReconciliationPage(parent context.Context, paths []string, sample func(context.Context, []string) (float64, float64, error), page func(context.Context) (bool, error)) (bool, error) {
	safe := func(ctx context.Context, limit float64) bool {
		host, used, err := sample(ctx, paths)
		return err == nil && !math.IsNaN(host) && !math.IsNaN(used) && host >= 0 && host < limit && used >= 0 && used < 90
	}
	if !safe(parent, 75) {
		return false, errReconciliationLoad
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	stopped := make(chan bool, 1)
	go func() {
		for ctx.Err() == nil {
			if !safe(ctx, 85) && ctx.Err() == nil {
				cancel()
				stopped <- true
				return
			}
		}
		stopped <- false
	}()
	complete, err := page(ctx)
	cancel()
	if <-stopped {
		return false, errReconciliationLoad
	}
	return complete, err
}
