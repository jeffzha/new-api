package agencyhub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/opsbridge"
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
	if os.Getenv("AGENCY_DOMESTIC_AUTO_DELIVER") == "1" {
		delivery, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); a.automaticSender(delivery) }()
		defer func() { stop(); <-done }()
	}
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

// Delivery is independent of the local projection queue: an empty/done queue
// does not imply that the OPS receipt has arrived. The original one-shot tool
// and every Hub slot contend on the same persistent bridge lock.
func (a *App) deliverAutomaticCommission(ctx context.Context, p model.DomesticAutoPolicy, bridge *opsbridge.Bridge) error {
	rows, err := p.Delivery(ctx, a.db)
	if err != nil || len(rows) == 0 {
		return err
	}
	raw := make([]string, len(rows))
	for i, row := range rows {
		raw[i] = row.Payload
	}
	return bridge.ConfirmAutomaticDelivery(ctx, opsbridge.DomesticReceiptScope{Tenant: p.Tenant, Gateway: "gateway-production", Distributor: p.Distributor, Agency: strconv.FormatInt(p.Agency, 10), User: strconv.FormatInt(p.User, 10)}, p.Digest, raw)
}

func (a *App) automaticSender(ctx context.Context) {
	p, err := model.DomesticAutoScope()
	dir := os.Getenv("AGENCY_COMMISSION_DELIVERY_DIR")
	st, statErr := os.Lstat(dir)
	canonical, pathErr := filepath.EvalSymlinks(dir)
	if err != nil || !a.canConsumeDomesticCommission() || !filepath.IsAbs(dir) || pathErr != nil || canonical != dir || statErr != nil || !st.IsDir() || st.Mode().Perm() != 0700 || os.Getenv("OPS_BRIDGE_ENABLED") == "true" || os.Getenv("AGENCY_DOMESTIC_AUTO_ADMIT") == "1" {
		common.SysError("domestic automatic sender disabled: invalid scope or state directory")
		return
	}
	cfg := opsbridge.Config{URL: os.Getenv("OPS_BRIDGE_URL"), Key: os.Getenv("OPS_GATEWAY_KEY"), GatewayID: "gateway-production", StateDir: filepath.Join(dir, "selected-commission-v1")}
	if existing, err := os.Lstat(cfg.StateDir); err == nil && (!existing.IsDir() || existing.Mode().Perm() != 0700) || err != nil && !os.IsNotExist(err) {
		common.SysError("domestic automatic sender disabled: unsafe receipt directory")
		return
	}
	a.pollAutomaticDelivery(ctx, p, cfg)
}

func (a *App) pollAutomaticDelivery(ctx context.Context, p model.DomesticAutoPolicy, cfg opsbridge.Config) {
	var sent int64
	var nextProbe time.Time
	retry := time.NewTimer(0)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
		}
		delay := 3 * time.Second
		tick, stop := context.WithTimeout(ctx, 8*time.Second)
		var account model.AgencyFundingAccount
		err := a.db.WithContext(tick).Select("money_seq").Where("user_id=?", p.User).Take(&account).Error
		opening := p.FundingSequence()
		changed := account.MoneySeq >= opening+2 && sent != account.MoneySeq
		now := time.Now()
		probe := (account.MoneySeq == opening || account.MoneySeq >= opening+2 && account.MoneySeq <= 61) && now.UnixMilli() < p.Until && now.UnixMilli() >= p.From-30000 && (changed || !now.Before(nextProbe))
		if err == nil && (changed || probe) {
			var b *opsbridge.Bridge
			b, err = opsbridge.Open(cfg)
			if err == nil {
				if changed {
					err = a.deliverAutomaticCommission(tick, p, b)
				}
				if err == nil && probe {
					scope := opsbridge.DomesticReceiptScope{Tenant: p.Tenant, Gateway: "gateway-production", Distributor: p.Distributor, Agency: strconv.FormatInt(p.Agency, 10), User: strconv.FormatInt(p.User, 10), FirstHash: p.FirstHash}
					if b.ProbeAutomaticOpening(tick, scope, p.Digest, account.MoneySeq, opening) != nil {
						common.SysError("automatic admission paused: OPS writer readiness unconfirmed")
					}
					nextProbe = now.Add(12 * time.Second)
				}
				if closeErr := b.Close(); err == nil {
					err = closeErr
				}
				if err == nil {
					sent = account.MoneySeq
				}
			}
		}
		stop()
		if err != nil && ctx.Err() == nil {
			common.SysError("domestic automatic delivery unconfirmed; retaining original attempt")
			delay = 15 * time.Second
		}
		retry.Reset(delay)
	}
}
