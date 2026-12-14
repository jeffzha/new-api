package agencyhub

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/QuantumNous/new-api/model"
)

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
	return ctx.Err()
}
