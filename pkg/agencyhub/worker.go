package agencyhub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/service/agencyopspush"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const deliveryLeaseName = "agency-billing-consumer"

// StartBackground returns the drain signal for the existing delivery loop.
// No second poller is required for settlements assigned to OPS.
func (a *App) StartBackground(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if a.db == nil {
		close(done)
		return done
	}
	if err := agencyopspush.StartConfigured(ctx, a.db); err != nil {
		common.SysError("distributor event sender not started: " + err.Error())
	}
	interval := 2 * time.Second
	nextReconcile := time.Now().Add(a.config.ReconcileInterval)
	shanghai := time.FixedZone("Asia/Shanghai", 8*60*60)
	dailyRunDate := ""
	// Credit statements run in their own slow lane: SMTP delivery can block for
	// tens of seconds, and the daily generation pass must not delay billing.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		creditRunDate := ""
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				localNow := time.Now().In(shanghai)
				if key := localNow.Format("2006-01-02"); key != creditRunDate {
					if _, err := a.ProcessCreditInvoices(ctx, localNow); err != nil {
						common.SysError("agency credit invoice worker failed: " + err.Error())
					}
					creditRunDate = key
				}
				if _, err := a.ProcessCreditOverdue(ctx, localNow); err != nil {
					common.SysError("agency credit overdue worker failed: " + err.Error())
				}
				if _, err := a.RetryCreditInvoiceEmails(ctx, 5); err != nil {
					common.SysError("agency credit invoice email worker failed: " + err.Error())
				}
			}
		}
	}()
	// CSV generation can take much longer than a tick. Give exports their own
	// bounded worker so a large file never stops commissions or provisioning.
	if strings.TrimSpace(a.config.ExportDir) != "" {
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, err := a.ProcessExportJobs(2); err != nil {
						common.SysError("agency export worker failed: " + err.Error())
					}
					if _, err := a.CleanupExpiredExportJobs(20); err != nil {
						common.SysError("agency export cleanup failed: " + err.Error())
					}
				}
			}
		}()
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				localNow := time.Now().In(shanghai)
				if dailyKey, cutoff, due := agencyDailyReconciliationSchedule(localNow, dailyRunDate); due {
					dailyCtx, dailyCancel := context.WithTimeout(ctx, 2*time.Minute)
					_, err := a.RunReconciliation(dailyCtx, "daily", dailyKey, cutoff)
					dailyCancel()
					if err != nil && !errors.Is(err, errReconciliationRunExists) {
						common.SysError("agency daily reconciliation failed: " + err.Error())
					}
					dailyRunDate = localNow.Format("2006-01-02")
				}
				if a.config.ReconcileInterval > 0 && !time.Now().Before(nextReconcile) {
					reconcileCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
					now := time.Now()
					key := "scheduled-" + now.In(time.FixedZone("Asia/Shanghai", 8*60*60)).Format("200601021504")
					if _, err := a.RunReconciliation(reconcileCtx, "scheduled", key, 0); err != nil && !errors.Is(err, errReconciliationRunExists) {
						common.SysError("agency reconciliation failed: " + err.Error())
					}
					cancel()
					nextReconcile = time.Now().Add(a.config.ReconcileInterval)
				}
				if err := a.CleanupExpiredDeliverySecrets(time.Now().Unix()); err != nil {
					common.SysError("agency delivery-secret cleanup failed: " + err.Error())
				}
				// Commission settlement depends on the same source-event receipt
				// and usage projection. If either capability is enabled, drain the
				// delivery queue; the per-event switch decides whether commission is
				// posted or left as a deferred job.
				if a.config.FactProjectionEnabled || a.config.CommissionEnabled {
					if err := a.drainConsumerBudget(ctx); err != nil {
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
				}
				if _, err := a.ProcessProvisioningJobs(20); err != nil {
					common.SysError("agency provisioning worker failed: " + err.Error())
				}
			}
		}
	}()
	return done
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
		claimed, err := a.claimCommissionJob(job.ID, now)
		if err != nil || !claimed {
			continue
		}
		if err := a.processClaimedCommissionJob(ctx, job.ID); err != nil {
			common.SysError("agency commission job failed: " + err.Error())
			_ = a.db.Model(&model.AgencyCommissionJob{}).Where("id = ? AND status = ?", job.ID, "claimed").Updates(map[string]any{
				"status": "retry", "attempts": job.Attempts + 1, "next_retry_at": time.Now().Unix() + retryDelay(job.Attempts+1), "lease_until": 0, "last_error": err.Error(),
			})
		}
	}
	return nil
}

func (a *App) claimCommissionJob(id int64, now int64) (bool, error) {
	token := time.Now().UnixNano()
	result := a.db.Model(&model.AgencyCommissionJob{}).Where("id = ? AND status IN ? AND next_retry_at <= ?", id, []string{"pending", "deferred", "retry"}, now).
		Updates(map[string]any{"status": "claimed", "lease_owner": a.config.InstanceID, "lease_token": token, "lease_until": now + 60})
	return result.RowsAffected == 1, result.Error
}

func (a *App) processClaimedCommissionJob(ctx context.Context, id int64) error {
	return model.AgencyOpsTransaction(a.db.WithContext(ctx), func(tx *gorm.DB) error {
		var job model.AgencyCommissionJob
		if err := model.AgencyLockForUpdate(tx).Where("id = ? AND status = ? AND lease_owner = ?", id, "claimed", a.config.InstanceID).First(&job).Error; err != nil {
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
	if a.canConsumeDomesticCommission() {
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
	barriers := a.db.WithContext(ctx).Table(deliveryTable+" AS waiting").
		Select("prior.user_id, MIN(prior.money_seq) AS money_seq").
		Joins("JOIN "+outboxTable+" AS prior ON prior.event_id = waiting.event_id").
		Where("prior.money_seq > 0").
		Where("waiting.status IN ? OR (waiting.status IN ? AND waiting.next_retry_at > ?)",
			[]string{"claimed", model.DomesticCommissionDeliveryClaimed, "poison"}, []string{"pending", "retry", model.DomesticCommissionDeliveryPending, model.DomesticCommissionDeliveryRetry}, now).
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
		claimCtx := context.Background()
		claimCancel := func() {}
		if selected {
			// A stop can race the database commit. Finish this in-flight CAS
			// with a short timeout, then stop before claiming any successor.
			claimCtx, claimCancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		}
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
		processCtx := ctx
		cancel := func() {}
		if selected {
			// Stop before the next claim, but finish the already claimed delivery
			// synchronously within its 60-second lease, also in the full Hub.
			processCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		}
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
