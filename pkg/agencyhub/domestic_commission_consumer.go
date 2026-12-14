package agencyhub

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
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

// StartDomesticCommissionProjection is for a serving Hub with the full
// background disabled. No mail, export, provisioning, sender or daily jobs.
// A transient poll failure must not tear down the serving HTTP process.
func (a *App) StartDomesticCommissionProjection(ctx context.Context, granted func() bool) (<-chan struct{}, error) {
	if err := a.validateDomesticCommissionConsumer(); err != nil {
		return nil, err
	}
	// The serving slot creates the usage fact and daily statistic. Their
	// outbox hooks run in this process; the separate sender cannot recreate
	// missing events from a delivery already marked done.
	if os.Getenv("OPS_DISTRIBUTOR_EVENTS_ENABLED") != "true" {
		common.SysError("agency selected-only requires OPS_DISTRIBUTOR_EVENTS_ENABLED=true")
		return nil, ErrStandbyPreflight
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := model.ValidateDomesticCommissionClaims(a.db.WithContext(check)); err != nil {
		return nil, err
	}
	// The first poll can reclaim expired deliveries. Never start it while
	// another selected claim needs review, even if its lease has elapsed.
	var held []int64
	if err := a.db.WithContext(check).Model(&model.AgencyEventDelivery{}).
		Where("status = ?", model.DomesticCommissionDeliveryClaimed).Limit(1).Pluck("id", &held).Error; err != nil {
		return nil, err
	}
	if len(held) != 0 || granted == nil || !granted() || check.Err() != nil {
		return nil, ErrStandbyPreflight
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.pollDomesticCommission(ctx, true)
	}()
	return done, nil
}

// The compatibility command remains synchronous and exits on a poll error.
func (a *App) RunDomesticCommissionConsumer(ctx context.Context) error {
	if err := a.validateDomesticCommissionConsumer(); err != nil {
		return err
	}
	if err := model.ValidateDomesticCommissionClaims(a.db.WithContext(ctx)); err != nil {
		return err
	}
	return a.pollDomesticCommission(ctx, false)
}

func (a *App) pollDomesticCommission(ctx context.Context, embedded bool) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if _, err := a.RunDomesticCommissionConsumerOnce(ctx, 20); err != nil {
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return nil
			}
			if !embedded {
				return err
			}
			common.SysError("agency selected-only projection poll failed; retaining existing delivery state")
			ticker.Reset(10 * time.Second)
		} else if embedded {
			ticker.Reset(2 * time.Second)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}
