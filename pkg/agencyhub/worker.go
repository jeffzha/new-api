package agencyhub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/service/agencyopspush"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const deliveryLeaseName = "agency-billing-consumer"

// StartBackground closes done only after every background role has returned.
func (a *App) StartBackground(ctx context.Context) <-chan struct{} {
	done, _ := a.startWorker(ctx, false, nil)
	return done
}

// StartWorker admits the complete worker or none of it. A configured sender
// that cannot start must not produce a seemingly successful worker handoff.
func (a *App) StartWorker(ctx context.Context) (<-chan struct{}, error) {
	return a.startWorker(ctx, true, nil)
}

func (a *App) startWorker(ctx context.Context, strict bool, admit func() error) (<-chan struct{}, error) {
	done := make(chan struct{})
	previous := ""
	if a.db == nil {
		close(done)
		return done, errors.New("agency worker requires a database")
	}
	if strict {
		previous = os.Getenv("AGENCY_HUB_PREVIOUS_COMMISSION_OWNER")
		if previous != "" && (!a.config.CommissionEnabled || previous == a.config.InstanceID || len(previous) > 191 || strings.ContainsAny(previous, " \t\r\n/")) {
			close(done)
			return done, errors.New("invalid previous commission worker")
		}
		if !a.canConsumeDomesticCommission() {
			close(done)
			return done, errors.New("domestic handoff requires an identified fact worker")
		}
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := model.ValidateDomesticCommissionClaims(a.db.WithContext(checkCtx))
		cancel()
		if err != nil {
			close(done)
			return done, err
		}
	}
	var workers sync.WaitGroup
	if err := agencyopspush.StartForHub(ctx, a.db, &workers, admit); err != nil {
		if strict {
			close(done)
			return done, err
		}
		common.SysError("distributor event sender not started: " + err.Error())
	}
	interval := 2 * time.Second
	if strict && os.Getenv("AGENCY_DOMESTIC_AUTO_DELIVER") == "1" {
		workers.Go(func() { a.automaticSender(ctx) })
	}
	// Keep scheduled evidence reads off the billing and provisioning loop.
	pagedReconciliation := os.Getenv("OPS_GATEWAY_ID") == "gateway-production"
	nextReconcile := time.Now().Add(a.config.ReconcileInterval)
	if pagedReconciliation && a.config.ReconcileInterval > 0 {
		workers.Go(func() { a.scheduleReconciliation(ctx) })
	}
	shanghai := time.FixedZone("Asia/Shanghai", 8*60*60)
	dailyRunDate := ""
	// Credit statements run in their own slow lane: SMTP delivery can block for
	// tens of seconds, and the daily generation pass must not delay billing.
	workers.Go(func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		creditRunDate := ""
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				localNow := time.Now().In(shanghai)
				if key := localNow.Format("2006-01-02"); key != creditRunDate {
					if _, err := a.ProcessCreditInvoices(ctx, localNow); err != nil {
						common.SysError("agency credit invoice worker failed: " + err.Error())
					}
					creditRunDate = key
				}
				if ctx.Err() != nil {
					return
				}
				if _, err := a.ProcessCreditOverdue(ctx, localNow); err != nil {
					common.SysError("agency credit overdue worker failed: " + err.Error())
				}
				if ctx.Err() != nil {
					return
				}
				if _, err := a.RetryCreditInvoiceEmails(ctx, 5); err != nil {
					common.SysError("agency credit invoice email worker failed: " + err.Error())
				}
			}
		}
	})
	// CSV generation can take much longer than a tick. Give exports their own
	// bounded worker so a large file never stops commissions or provisioning.
	if strings.TrimSpace(a.config.ExportDir) != "" {
		workers.Go(func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if ctx.Err() != nil {
						return
					}
					if _, err := a.processExportJobs(ctx, 2); err != nil {
						common.SysError("agency export worker failed: " + err.Error())
					}
					if ctx.Err() != nil {
						return
					}
					if _, err := a.CleanupExpiredExportJobs(20); err != nil {
						common.SysError("agency export cleanup failed: " + err.Error())
					}
				}
			}
		})
	}
	workers.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var recoveryAfter int64
		var recoveryRetry time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				dailyRunDate = a.runDailyIfDue(ctx, &workers, time.Now().In(shanghai), dailyRunDate, pagedReconciliation)
				if ctx.Err() != nil {
					return
				}
				if !pagedReconciliation && a.config.ReconcileInterval > 0 && !time.Now().Before(nextReconcile) {
					reconcileCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
					now := time.Now()
					key := "scheduled-" + now.In(time.FixedZone("Asia/Shanghai", 8*60*60)).Format("200601021504")
					if _, err := a.RunReconciliation(reconcileCtx, "scheduled", key, 0); err != nil && !errors.Is(err, errReconciliationRunExists) {
						common.SysError("agency reconciliation failed: " + err.Error())
					}
					cancel()
					nextReconcile = time.Now().Add(a.config.ReconcileInterval)
				}
				if ctx.Err() != nil {
					return
				}
				if err := a.CleanupExpiredDeliverySecrets(time.Now().Unix()); err != nil {
					common.SysError("agency delivery-secret cleanup failed: " + err.Error())
				}
				// Commission settlement depends on the same source-event receipt
				// and usage projection. If either capability is enabled, drain the
				// delivery queue; the per-event switch decides whether commission is
				// posted or left as a deferred job.
				if ctx.Err() != nil {
					return
				}
				if a.config.FactProjectionEnabled || a.config.CommissionEnabled {
					if err := a.drainConsumerBudget(ctx); err != nil && !errors.Is(err, context.Canceled) {
						common.SysError("agency billing consumer failed: " + err.Error())
					}
				}
				if ctx.Err() != nil {
					return
				}
				if a.config.CommissionEnabled {
					if err := a.drainCommissionJobs(ctx); err != nil {
						common.SysError("agency commission worker failed: " + err.Error())
					}
					if previous != "" && ctx.Err() == nil && !time.Now().Before(recoveryRetry) {
						var err error
						recoveryAfter, err = a.recoverPreviousCommission(ctx, previous, recoveryAfter)
						if recoveryAfter == 0 || err != nil {
							recoveryRetry = time.Now().Add(time.Minute)
						}
						if err != nil && ctx.Err() == nil {
							common.SysError("agency commission recovery blocked: " + err.Error())
						}
					}
				}
				if ctx.Err() != nil {
					return
				}
				if _, err := a.processProvisioningJobs(ctx, 20); err != nil {
					common.SysError("agency provisioning worker failed: " + err.Error())
				}
			}
		}
	})
	go func() {
		workers.Wait()
		close(done)
	}()
	return done, nil
}

// The billing loop alone advances lastDate. A domestic close belongs to the
// same drain barrier, but a slow audit write must not delay the next delivery.
func (a *App) runDailyIfDue(ctx context.Context, workers *sync.WaitGroup, localNow time.Time, lastDate string, domestic bool) string {
	key, cutoff, due := agencyDailyReconciliationSchedule(localNow, lastDate)
	if !due || ctx.Err() != nil {
		return lastDate
	}
	run := func() {
		dailyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		var err error
		if domestic {
			err = a.recordDomesticClose(dailyCtx, key, cutoff)
		} else {
			_, err = a.RunReconciliation(dailyCtx, "daily", key, cutoff)
		}
		if err != nil && !errors.Is(err, errReconciliationRunExists) {
			common.SysError("agency daily reconciliation failed: " + err.Error())
		}
	}
	if domestic {
		workers.Go(run)
	} else {
		run()
	}
	return localNow.Format("2006-01-02")
}

// agencyDailyReconciliationSchedule retains the previous natural-day cutoff
// even when the process restarts after the 02:30 Shanghai schedule. The run's
// durable key prevents the same day's close from being duplicated by a restart.
func agencyDailyReconciliationSchedule(now time.Time, lastDate string) (string, int64, bool) {
	shanghai := time.FixedZone("Asia/Shanghai", 8*60*60)
	local := now.In(shanghai)
	date := local.Format("2006-01-02")
	if date == lastDate || local.Hour()*60+local.Minute() < 2*60+30 {
		return "", 0, false
	}
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, shanghai)
	return "daily-" + local.Format("20060102"), midnight.Add(-time.Millisecond).UnixMilli(), true
}

// drainConsumerBudget processes bounded batches and yields between batches
// once its elapsed-time budget is spent. A started financial transaction is
// allowed to finish; completed deliveries are never replayed to fill a batch.
func (a *App) drainConsumerBudget(ctx context.Context) error {
	const maxBatchesPerTick = 20
	started := time.Now()
	for i := 0; i < maxBatchesPerTick; i++ {
		completed, err := a.runConsumerBatch(ctx, 100)
		if err != nil {
			return err
		}
		if completed == 0 || time.Since(started) >= 500*time.Millisecond {
			return nil
		}
	}
	return nil
}

// drainCommissionJobs handles only the commission projection. Facts are
// committed by the normal delivery consumer even when this worker is paused.
func (a *App) drainCommissionJobs(ctx context.Context) error {
	const limit = 200
	var jobs []model.AgencyCommissionJob
	now := time.Now().Unix()
	if err := a.db.WithContext(ctx).Where("status IN ? AND next_retry_at <= ?", []string{"pending", "deferred", "retry"}, now).
		Order("next_retry_at ASC, id ASC").Limit(limit).Find(&jobs).Error; err != nil {
		return err
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return nil
		}
		claimed, token, err := a.claimCommissionJob(job.ID, time.Now().Unix())
		if err != nil || !claimed {
			continue
		}
		processCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		err = a.processClaimedCommissionJob(processCtx, job.ID, token)
		cancel()
		if err != nil {
			common.SysError("agency commission job failed: " + err.Error())
			_ = a.db.Model(&model.AgencyCommissionJob{}).Where("id = ? AND status = ? AND lease_owner = ? AND lease_token = ?", job.ID, "claimed", a.config.InstanceID, token).Updates(map[string]any{
				"status": "retry", "attempts": job.Attempts + 1, "next_retry_at": time.Now().Unix() + retryDelay(job.Attempts+1), "lease_until": 0, "last_error": err.Error(),
			})
		}
	}
	return nil
}

func (a *App) claimCommissionJob(id int64, now int64) (bool, int64, error) {
	token := time.Now().UnixNano()
	result := a.db.Model(&model.AgencyCommissionJob{}).Where("id = ? AND status IN ? AND next_retry_at <= ?", id, []string{"pending", "deferred", "retry"}, now).
		Updates(map[string]any{"status": "claimed", "lease_owner": a.config.InstanceID, "lease_token": token, "lease_until": now + 60})
	return result.RowsAffected == 1, token, result.Error
}

func (a *App) processClaimedCommissionJob(ctx context.Context, id, token int64) error {
	return model.AgencyOpsTransaction(a.db.WithContext(ctx), func(tx *gorm.DB) error {
		var job model.AgencyCommissionJob
		if err := model.AgencyLockForUpdate(tx).Where("id = ? AND status = ? AND lease_owner = ? AND lease_token = ?", id, "claimed", a.config.InstanceID, token).First(&job).Error; err != nil {
			return err
		}
		var event agencycontract.BillingEvent
		if err := common.Unmarshal([]byte(job.Payload), &event); err != nil {
			return err
		}
		hash := billingPayloadHash(job.Payload)
		return a.processCommissionJobTx(tx, &job, event, hash, time.Now().UnixMilli())
	})
}

// RunConsumerOnce claims a bounded batch through event_deliveries. The
// delivery row is the progress source; outbox IDs are only ordering hints and
// can never hide a late low-ID transaction.
func (a *App) RunConsumerOnce(ctx context.Context, limit int) error {
	_, err := a.runConsumerBatch(ctx, limit)
	return err
}

type billingDeliveryCandidate struct {
	model.AgencyEventDelivery
	UserID     int64
	MoneySeq   int64
	EventIndex int
	EventKind  string
}

func (a *App) runConsumerBatch(ctx context.Context, limit int) (int, error) {
	return a.runBillingDeliveryBatch(ctx, limit, false)
}

func (a *App) runBillingDeliveryBatch(ctx context.Context, limit int, selectedOnly bool) (int, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	now := time.Now().Unix()
	var statuses []string
	if a.canConsumeDomesticCommission() && !a.config.KeepSelectedConsumer {
		if err := a.db.WithContext(ctx).Model(&model.AgencyEventDelivery{}).Where("status = ? AND lease_until < ?", model.DomesticCommissionDeliveryClaimed, now).
			Updates(map[string]any{"status": model.DomesticCommissionDeliveryRetry, "next_retry_at": now}).Error; err != nil {
			return 0, err
		}
		statuses = append(statuses, model.DomesticCommissionDeliveryPending, model.DomesticCommissionDeliveryRetry)
	} else if selectedOnly {
		return 0, errors.New("selected deliveries require the domestic gateway worker")
	}
	if !selectedOnly {
		statuses = append(statuses, "pending", "retry")
		if err := a.db.WithContext(ctx).Model(&model.AgencyEventDelivery{}).Where("status = ? AND lease_until < ?", "claimed", now).
			Updates(map[string]any{"status": "retry", "next_retry_at": now}).Error; err != nil {
			return 0, err
		}
	}
	// A future retry, live claim or poison is a barrier only for its own user.
	// Filter successors before LIMIT so a blocked account cannot crowd other
	// customers out of the batch. Missing delivery/source evidence is still
	// rejected by the transaction's authoritative money-sequence check.
	deliveryTable := (model.AgencyEventDelivery{}).TableName()
	outboxTable := (model.AgencyBillingOutbox{}).TableName()
	blocking := []string{"claimed", model.DomesticCommissionDeliveryClaimed, "poison"}
	if a.config.KeepSelectedConsumer {
		// A ready selected row is runnable only by the other consumer. Don't
		// spend ordinary attempts on later money sequences while it catches up.
		blocking = append(blocking, model.DomesticCommissionDeliveryPending, model.DomesticCommissionDeliveryRetry)
	} else if selectedOnly {
		// The selected lane cannot advance a ready ordinary reservation. Wait
		// for its receipt before claiming this user's later settlement/refund.
		blocking = append(blocking, "pending", "retry")
	}
	barriers := a.db.WithContext(ctx).Table(deliveryTable+" AS waiting").
		Select("prior.user_id, MIN(prior.money_seq) AS money_seq").
		Joins("JOIN "+outboxTable+" AS prior ON prior.event_id = waiting.event_id").
		Where("prior.money_seq > 0").
		Where("waiting.status IN ? OR (waiting.status IN ? AND waiting.next_retry_at > ?)",
			blocking, []string{"pending", "retry", model.DomesticCommissionDeliveryPending, model.DomesticCommissionDeliveryRetry}, now).
		Group("prior.user_id")
	var deliveries []billingDeliveryCandidate
	if err := a.db.WithContext(ctx).Table(deliveryTable+" AS delivery").
		Select("delivery.*, COALESCE(outbox.user_id, 0) AS user_id, COALESCE(outbox.money_seq, 0) AS money_seq, COALESCE(outbox.event_index, 0) AS event_index, COALESCE(outbox.event_kind, '') AS event_kind").
		Joins("LEFT JOIN "+outboxTable+" AS outbox ON outbox.event_id = delivery.event_id").
		Joins("LEFT JOIN (?) AS barrier ON barrier.user_id = outbox.user_id", barriers).
		Where("delivery.status IN ? AND delivery.next_retry_at <= ?", statuses, now).
		Where("barrier.money_seq IS NULL OR outbox.money_seq = 0 OR outbox.money_seq < barrier.money_seq").
		Order("COALESCE(outbox.money_seq, 0) ASC, delivery.next_retry_at ASC, delivery.id ASC").
		Limit(limit).Scan(&deliveries).Error; err != nil {
		return 0, err
	}
	sort.SliceStable(deliveries, func(i, j int) bool {
		left, right := deliveries[i], deliveries[j]
		if left.UserID != right.UserID {
			return left.UserID < right.UserID
		}
		if left.MoneySeq != right.MoneySeq {
			return left.MoneySeq < right.MoneySeq
		}
		if (left.EventKind == "agency.billing_reversed") != (right.EventKind == "agency.billing_reversed") {
			return left.EventKind != "agency.billing_reversed"
		}
		if left.EventIndex != right.EventIndex {
			return left.EventIndex < right.EventIndex
		}
		return left.ID < right.ID
	})
	blockedUsers := make(map[int64]bool)
	completed := 0
	for _, candidate := range deliveries {
		if err := ctx.Err(); err != nil {
			return completed, err
		}
		if candidate.MoneySeq > 0 && blockedUsers[candidate.UserID] {
			continue
		}
		delivery := candidate.AgencyEventDelivery
		selected := delivery.Status == model.DomesticCommissionDeliveryPending || delivery.Status == model.DomesticCommissionDeliveryRetry
		// A stop can race either kind of claim. Finish this admitted CAS
		// and its transaction, but never take the next row on shutdown.
		claimCtx, claimCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		claimed, leaseToken, err := a.claimDeliveryContext(claimCtx, delivery)
		claimCancel()
		if err != nil {
			return completed, err
		}
		if !claimed {
			blockedUsers[candidate.UserID] = true
			continue
		}
		if selected {
			delivery.Status = model.DomesticCommissionDeliveryClaimed
		} else {
			delivery.Status = "claimed"
		}
		delivery.LeaseOwner = a.config.InstanceID
		delivery.LeaseToken = leaseToken
		processCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		err = a.processDelivery(processCtx, delivery)
		cancel()
		if err != nil {
			blockedUsers[candidate.UserID] = true
			common.SysError("agency event delivery failed: " + err.Error())
			continue
		}
		completed++
	}
	return completed, nil
}

func (a *App) claimDelivery(delivery model.AgencyEventDelivery) (bool, int64, error) {
	return a.claimDeliveryContext(context.Background(), delivery)
}

func (a *App) claimDeliveryContext(ctx context.Context, delivery model.AgencyEventDelivery) (bool, int64, error) {
	if a.config.KeepSelectedConsumer && delivery.Status != "pending" && delivery.Status != "retry" {
		return false, 0, errors.New("ordinary standby cannot claim selected deliveries")
	}
	now := time.Now().Unix()
	token := time.Now().UnixNano()
	claimed := "claimed"
	if delivery.Status == model.DomesticCommissionDeliveryPending || delivery.Status == model.DomesticCommissionDeliveryRetry {
		claimed = model.DomesticCommissionDeliveryClaimed
	}
	result := a.db.WithContext(ctx).Model(&model.AgencyEventDelivery{}).Where("id = ? AND status = ? AND next_retry_at <= ?", delivery.ID, delivery.Status, now).Updates(map[string]any{"status": claimed, "lease_owner": a.config.InstanceID, "lease_token": token, "lease_until": now + 60})
	return result.RowsAffected == 1, token, result.Error
}

func (a *App) processDelivery(ctx context.Context, delivery model.AgencyEventDelivery) error {
	markCtx := context.Background()
	if delivery.Status == model.DomesticCommissionDeliveryClaimed {
		markCtx = ctx
	}
	var outbox model.AgencyBillingOutbox
	if err := a.db.WithContext(ctx).Where("event_id = ?", delivery.EventID).First(&outbox).Error; err != nil {
		_ = a.markDeliveryContext(markCtx, delivery, "retry", err)
		return err
	}
	var event agencycontract.BillingEvent
	if err := common.Unmarshal([]byte(outbox.Payload), &event); err != nil {
		_ = a.markDeliveryContext(markCtx, delivery, "poison", err)
		return err
	}
	if event.EventID != outbox.EventID {
		err := errors.New("billing event id does not match outbox")
		_ = a.markDeliveryContext(markCtx, delivery, "poison", err)
		return err
	}
	if event.SchemaVersion != agencycontract.SchemaVersion && event.SchemaVersion != agencycontract.ComponentSchemaVersion {
		err := errors.New("unknown agency billing event schema version")
		_ = a.markDeliveryContext(markCtx, delivery, "poison", err)
		return err
	}
	if err := validateBillingEvent(event); err != nil {
		_ = a.markDeliveryContext(markCtx, delivery, "poison", err)
		return err
	}
	if event.SchemaVersion == agencycontract.ComponentSchemaVersion &&
		(outbox.OperationID != event.OperationID || outbox.SchemaVersion != event.SchemaVersion || outbox.EventKind != event.EventType ||
			outbox.UserID != event.UserID || outbox.MoneySeq != event.MoneySeq || outbox.EventIndex != event.EventIndex || outbox.EventCount != event.EventCount) {
		err := errors.New("billing event metadata does not match outbox")
		_ = a.markDeliveryContext(markCtx, delivery, "poison", err)
		return err
	}
	payloadHash := billingPayloadHash(outbox.Payload)
	if !strings.EqualFold(strings.TrimSpace(outbox.PayloadHash), payloadHash) {
		err := errors.New("billing event outbox payload hash mismatch")
		_ = a.markDeliveryContext(markCtx, delivery, "poison", err)
		return err
	}
	if delivery.Status == model.DomesticCommissionDeliveryClaimed {
		assigned, err := model.DomesticCommissionAssigned(a.db.WithContext(ctx), event)
		if err == nil && !assigned {
			err = errors.New("selected commission delivery has no original ownership claim")
		}
		if err != nil {
			_ = a.markDeliveryContext(markCtx, delivery, "retry", err)
			return err
		}
	}
	if err := a.processBillingPayloadWithLease(ctx, event, outbox.Payload, payloadHash, delivery); err != nil {
		if strings.Contains(err.Error(), "payload hash conflict") {
			_ = a.markDeliveryContext(markCtx, delivery, "poison", err)
			return err
		}
		_ = a.markDeliveryContext(markCtx, delivery, "retry", err)
		return err
	}
	return nil
}

func (a *App) markDelivery(delivery model.AgencyEventDelivery, status string, deliveryErr error) error {
	return a.markDeliveryContext(context.Background(), delivery, status, deliveryErr)
}

func (a *App) markDeliveryContext(ctx context.Context, delivery model.AgencyEventDelivery, status string, deliveryErr error) error {
	return a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := a.markDeliveryTx(tx, delivery, status, deliveryErr); err != nil {
			return err
		}
		if status == "poison" {
			return recordPoisonIssueTx(tx, delivery.EventID, deliveryErr)
		}
		return nil
	})
}

func recordPoisonIssueTx(tx *gorm.DB, eventID string, deliveryErr error) error {
	if tx == nil || strings.TrimSpace(eventID) == "" {
		return nil
	}
	difference := "billing event delivery moved to poison"
	if deliveryErr != nil && strings.TrimSpace(deliveryErr.Error()) != "" {
		difference += ": " + deliveryErr.Error()
	}
	digest := sha256.Sum256([]byte(difference))
	activeKey := model.AgencyReconciliationActiveKey("billing_event", eventID)
	now := time.Now().UnixMilli()
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "active_key"}}, DoNothing: true}).Create(&model.AgencyReconciliationIssue{
		ObjectType:   "billing_event",
		ObjectID:     eventID,
		Difference:   difference,
		EvidenceHash: hex.EncodeToString(digest[:]),
		Status:       "open",
		ActiveKey:    &activeKey,
		CreatedAtMS:  now,
	}).Error
}

func (a *App) markDeliveryTx(tx *gorm.DB, delivery model.AgencyEventDelivery, status string, deliveryErr error) error {
	now := time.Now().Unix()
	if status == "retry" && delivery.Status == model.DomesticCommissionDeliveryClaimed {
		status = model.DomesticCommissionDeliveryRetry
	}
	updates := map[string]any{"status": status, "processed_at": nil, "last_error": "", "attempts": delivery.Attempts + 1, "lease_until": 0}
	if status == "done" {
		updates["processed_at"] = now
		updates["next_retry_at"] = 0
	} else {
		updates["next_retry_at"] = now + retryDelay(delivery.Attempts+1)
		if errors.Is(deliveryErr, errConsumerPrefixWarming) {
			updates["next_retry_at"] = now + 1
		}
		if deliveryErr != nil {
			updates["last_error"] = deliveryErr.Error()
		}
	}
	if status == "poison" {
		updates["next_retry_at"] = now + 3600
	}
	result := tx.Model(&model.AgencyEventDelivery{}).Where("id = ? AND status = ? AND lease_owner = ? AND lease_token = ?", delivery.ID, delivery.Status, delivery.LeaseOwner, delivery.LeaseToken).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("agency event delivery lease lost")
	}
	return nil
}

func retryDelay(attempt int) int64 {
	if attempt < 1 {
		return 1
	}
	delay := int64(1) << min(attempt-1, 5)
	if delay > 60 {
		return 60
	}
	return delay
}
func min(left, right int) int {
	if left < right {
		return left
	}
	return right
}

// RebuildDelivery creates a missing delivery row only for an existing
// immutable outbox event. It never fabricates a financial event from a log.
func (a *App) RebuildDelivery(eventID string) error {
	if eventID == "" {
		return errors.New("event id is required")
	}
	var outbox model.AgencyBillingOutbox
	if err := a.db.Where("event_id = ?", eventID).First(&outbox).Error; err != nil {
		return err
	}
	var delivery model.AgencyEventDelivery
	if err := a.db.Where("event_id = ?", eventID).First(&delivery).Error; err == nil {
		return nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	now := time.Now().Unix()
	var event agencycontract.BillingEvent
	if err := common.Unmarshal([]byte(outbox.Payload), &event); err != nil {
		return err
	}
	status, err := model.DomesticCommissionDeliveryStatus(a.db, event)
	if err != nil {
		return err
	}
	return a.db.Create(&model.AgencyEventDelivery{EventID: eventID, Status: status, NextRetryAt: now, CreatedAt: now}).Error
}
