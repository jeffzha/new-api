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

	"github.com/QuantumNous/new-api/model"
)

var ErrStandbyPreflight = errors.New("standby preflight refused")

// StartStandbyWorker performs the last read-only veto after potentially slow
// configuration and schema checks, before even the sender starts polling.
func (a *App) StartStandbyWorker(ctx context.Context, granted func() bool) (<-chan struct{}, error) {
	// Never admit a full consumer under an ordinary-only grant, even if the
	// serving App was built before the command selected the standby scope.
	scope, explicit := os.LookupEnv("AGENCY_HUB_STANDBY_SCOPE")
	if explicit != a.config.KeepSelectedConsumer || explicit && (scope != "ordinary-only" || !a.config.CommissionEnabled) {
		return nil, fmt.Errorf("%w: standby scope mismatch", ErrStandbyPreflight)
	}
	// A disabled sender is valid for other Hub modes. This first domestic
	// handoff must keep both the outbox hooks and their sender: subsequent
	// delivery of an already posted fact cannot recreate a missing event.
	if os.Getenv("OPS_DISTRIBUTOR_EVENTS_ENABLED") != "true" {
		return nil, fmt.Errorf("%w: standby requires OPS_DISTRIBUTOR_EVENTS_ENABLED=true", ErrStandbyPreflight)
	}
	return a.startWorker(ctx, true, func() error {
		if err := a.CheckIdleSuccessor(ctx); err != nil {
			return fmt.Errorf("%w: %w", ErrStandbyPreflight, err)
		}
		if granted == nil || !granted() || ctx.Err() != nil {
			return fmt.Errorf("%w: authorization withdrawn", ErrStandbyPreflight)
		}
		return nil
	})
}

// CheckIdleSuccessor is a read-only veto, not evidence that an old process
// has exited. The release operator must fence it before issuing a grant.
// This first-migration path never recovers a disputed lease or retries mail.
func (a *App) CheckIdleSuccessor(ctx context.Context) error {
	if !a.canConsumeDomesticCommission() || os.Getenv("AGENCY_HUB_PREVIOUS_COMMISSION_OWNER") != "" {
		return errors.New("standby requires a domestic worker without recovery")
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	host, disk, err := reconciliationLoad(ctx, filepath.SplitList(os.Getenv("AGENCY_HUB_RECONCILE_MOUNTS")))
	if err != nil || math.IsNaN(host) || math.IsNaN(disk) || host < 0 || host >= 75 || disk < 0 || disk >= 90 {
		return errReconciliationLoad
	}
	return a.checkIdleQueues(ctx)
}

func (a *App) checkIdleQueues(ctx context.Context) error {
	// SMTP completion isn't atomic with the invoice receipt. This narrow
	// migration is only for a site with no credit contracts or invoices.
	checks := []struct {
		table     any
		condition string
		args      []any
	}{
		{&model.AgencyCreditTerms{}, "1=1", nil},
		{&model.AgencyCreditInvoice{}, "1=1", nil},
		{&model.AgencyEventDelivery{}, "status IN ?", []any{[]string{"claimed", model.DomesticCommissionDeliveryClaimed}}},
		{&model.AgencyCommissionJob{}, "status = ?", []any{"claimed"}},
		{&model.AgencyProvisioningJob{}, "status = ?", []any{provisioningProcessing}},
		{&model.AgencyExportJob{}, "status = ?", []any{"processing"}},
		{&model.AgencyOpsEvent{}, "status = ?", []any{"leased"}},
		{&model.AgencyCommand{}, "status NOT IN ?", []any{[]string{"completed", "failed", "succeeded"}}},
		{&model.AgencyWorkerLease{}, "name = ? AND holder_id <> ? AND expires_at > ?", []any{reconciliationLeaseName, "", time.Now().UnixMilli()}},
	}
	for _, check := range checks {
		var found []int
		if err := a.db.WithContext(ctx).Model(check.table).Where(check.condition, check.args...).Limit(1).Pluck("1 AS present", &found).Error; err != nil {
			return fmt.Errorf("standby check %T: %w", check.table, err)
		}
		if len(found) != 0 {
			return fmt.Errorf("standby requires review of %T", check.table)
		}
	}
	return a.checkLegacyRuns(ctx, os.Getenv("AGENCY_HUB_REVIEWED_LEGACY_RUNS"))
}

// Only an exact, independently reviewed set of abandoned full scans may be
// carried over. No age threshold, latest-ID cutoff or wildcard. Never exempt
// a daily close. Paged checkpoints are resumable under their separate lease.
func (a *App) checkLegacyRuns(ctx context.Context, reviewed string) error {
	const maxReviewed = 32
	var runs []model.AgencyReconciliationRun
	db := a.db.WithContext(ctx)
	daily := db.Where(&model.AgencyReconciliationRun{Trigger: "daily"})
	full := db.Where(&model.AgencyReconciliationRun{Trigger: "scheduled"}).Where("run_key NOT LIKE ?", scheduledRunPrefix+"%")
	if err := db.Select("id", "trigger", "run_key", "started_at_ms", "finished_at_ms", "cutoff_at_ms").Where("status = ?", "running").Where(daily.Or(full)).
		Order("id ASC").Limit(maxReviewed + 1).Find(&runs).Error; err != nil {
		return fmt.Errorf("standby reconciliation check: %w", err)
	}
	keys := make([]string, 0, len(runs))
	for _, run := range runs {
		_, keyErr := time.Parse("scheduled-200601021504", run.RunKey)
		if run.Trigger != "scheduled" || keyErr != nil || run.CutoffAtMS != 0 || run.StartedAtMS <= 0 || run.FinishedAtMS != nil {
			return errors.New("standby requires review of unfinished reconciliation")
		}
		keys = append(keys, fmt.Sprintf("%d:%d:%s", run.ID, run.StartedAtMS, run.RunKey))
	}
	if len(runs) > maxReviewed || strings.Join(keys, ",") != reviewed {
		return errors.New("standby legacy reconciliation set differs from review")
	}
	return ctx.Err()
}
