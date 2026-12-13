package agencyhub

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/model"
)

// RunDomesticCommissionConsumerOnce projects only deliveries whose immutable
// original settlement already selected OPS commission ownership. Ordinary Hub
// deliveries and expired ordinary leases remain the full worker's responsibility.
func (a *App) RunDomesticCommissionConsumerOnce(ctx context.Context, limit int) (int, error) {
	if err := a.validateDomesticCommissionConsumer(); err != nil {
		return 0, err
	}
	// Avoid constructing the cross-owner sequence barrier while this opt-in
	// queue is empty. The existing status/retry index bounds the idle poll;
	// a newly committed delivery is picked up on the next poll.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var queued []int64
	if err := a.db.WithContext(ctx).Model(&model.AgencyEventDelivery{}).
		Where("status IN ?", []string{model.DomesticCommissionDeliveryPending, model.DomesticCommissionDeliveryRetry, model.DomesticCommissionDeliveryClaimed}).
		Limit(1).Pluck("id", &queued).Error; err != nil {
		return 0, err
	}
	if len(queued) == 0 {
		return 0, nil
	}
	return a.runBillingDeliveryBatch(ctx, min(max(limit, 1), 20), true)
}

func (a *App) canConsumeDomesticCommission() bool {
	return os.Getenv("OPS_GATEWAY_ID") == "gateway-production" && a != nil && a.db != nil &&
		strings.TrimSpace(a.config.InstanceID) != "" && a.config.FactProjectionEnabled
}

func (a *App) validateDomesticCommissionConsumer() error {
	if os.Getenv("OPS_GATEWAY_ID") != "gateway-production" {
		return errors.New("domestic commission consumer requires the exact domestic gateway")
	}
	if !a.canConsumeDomesticCommission() || a.config.CommissionEnabled {
		return errors.New("domestic commission consumer requires an identified fact-only worker")
	}
	return nil
}

// RunDomesticCommissionConsumer is a synchronous lane, not StartBackground. A
// canceled context stops new claims and waits for the current bounded financial
// transaction; there are no mail, export, provisioning, sender or daily jobs.
func (a *App) RunDomesticCommissionConsumer(ctx context.Context) error {
	if err := a.validateDomesticCommissionConsumer(); err != nil {
		return err
	}
	if err := model.ValidateDomesticCommissionClaims(a.db.WithContext(ctx)); err != nil {
		return err
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if _, err := a.RunDomesticCommissionConsumerOnce(ctx, 20); err != nil {
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return nil
			}
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
