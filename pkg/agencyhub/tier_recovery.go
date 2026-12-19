package agencyhub

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// TierRecovery binds one operator-approved observation. It is not a batch
// cursor, a lease renewal or permission to take over the full worker.
type TierRecovery struct {
	Database   string `json:"database"`
	UserID     int64  `json:"userId"`
	DeliveryID int64  `json:"deliveryId"`
	MoneySeq   int64  `json:"moneySeq"`
	Evidence   string `json:"evidenceSha256"`
	ApprovedAt int64  `json:"approvedAt"`
	RetryAt    int64  `json:"retryAt,omitempty"`
}

type TierReceipt struct {
	DeliveryID       int64  `json:"deliveryId"`
	MoneySeq         int64  `json:"moneySeq"`
	Evidence         string `json:"evidenceSha256"`
	Attempts         int    `json:"attempts"`
	CommissionMicros int64  `json:"commissionMicros"`
}

const tierRecoveryOwner = "cn-tier-recovery-v1"

func (p TierRecovery) fresh(now int64) bool {
	return p.ApprovedAt > now-30 && p.ApprovedAt <= now
}

// RecoverTierDelivery uses the ordinary consumer, including its durable OPS
// hooks. The caller must verify the producer fleet under the release lock.
func RecoverTierDelivery(ctx context.Context, db *gorm.DB, p TierRecovery, stillCurrent func() bool) (TierReceipt, error) {
	return recoverTier(ctx, db, p, stillCurrent, false)
}

// RecoverTierReversal consumes the exact producer refund, never creates one.
func RecoverTierReversal(ctx context.Context, db *gorm.DB, p TierRecovery, stillCurrent func() bool) (TierReceipt, error) {
	return recoverTier(ctx, db, p, stillCurrent, true)
}

func recoverTier(ctx context.Context, db *gorm.DB, p TierRecovery, stillCurrent func() bool, reversal bool) (TierReceipt, error) {
	if stillCurrent == nil || !stillCurrent() || db == nil || db.Dialector.Name() != "postgres" ||
		p.Database == "" || p.DeliveryID <= 0 || p.UserID <= 0 || p.MoneySeq <= 0 || p.MoneySeq > 1200 ||
		len(p.Evidence) != 64 || !p.fresh(time.Now().Unix()) ||
		os.Getenv("OPS_GATEWAY_ID") != "gateway-production" || os.Getenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED") != "false" ||
		os.Getenv("OPS_DISTRIBUTOR_EVENTS_ENABLED") != "true" || os.Getenv("OPS_DISTRIBUTOR_STATS_COALESCE") != "true" || os.Getenv("OPS_DISTRIBUTOR_STATE_COALESCE") != "true" {
		return TierReceipt{}, errors.New("invalid domestic recovery scope or expired approval")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var result TierReceipt
	stage := "guards"
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, stmt := range []string{"SET LOCAL search_path=pg_catalog,public,pg_temp", "SET LOCAL statement_timeout='450ms'", "SET LOCAL lock_timeout='60ms'", "SET LOCAL max_parallel_workers_per_gather=0"} {
			if err := tx.Exec(stmt).Error; err != nil {
				return err
			}
		}
		var ready bool
		if tx.Raw(`SELECT current_database()=? AND NOT pg_is_in_recovery() AND current_setting('transaction_read_only')='off' AND current_setting('transaction_isolation')='serializable'`, p.Database).Scan(&ready).Error != nil || !ready ||
			model.ValidateDomesticCommissionClaims(tx) != nil || model.ValidateAgencyOpsStatIndex(tx) != nil || model.ValidateAgencyOpsStateIndex(tx) != nil {
			return errors.New("database or guard mismatch")
		}
		stage = "original"
		var o model.AgencyBillingOutbox
		var e agencycontract.BillingEvent
		var original model.AgencyEventDelivery
		if tx.Where("id=?", p.DeliveryID).Take(&original).Error != nil ||
			tx.Where("event_id=? AND user_id=? AND money_seq=? AND event_index=0", original.EventID, p.UserID, p.MoneySeq).Take(&o).Error != nil ||
			common.UnmarshalJsonStr(o.Payload, &e) != nil || e.EventID != o.EventID || e.FinancialChargeID == "" ||
			(!reversal && !ordinaryPaidPair(e)) || (reversal && e.EventType != "agency.billing_reversed") {
			return errors.New("missing original")
		}
		// Follow the refund producer's journal-first order. If it or the old worker
		// changed a row since our snapshot, PostgreSQL aborts; do not retry here.
		var j model.AgencyBillingJournal
		var d model.AgencyEventDelivery
		if model.AgencyLockForUpdate(tx).Where("charge_id=? AND segment_no=0 AND user_id=?", e.FinancialChargeID, p.UserID).Take(&j).Error != nil ||
			model.AgencyLockForUpdate(tx).Where("id=? AND event_id=? AND status='retry' AND lease_until=0 AND next_retry_at<=floor(extract(epoch from clock_timestamp()))", p.DeliveryID, o.EventID).Take(&d).Error != nil {
			return errors.New("not due or conflict")
		}
		stage = "evidence"
		var review TierReview
		var refund tierReversalState
		var err error
		if reversal {
			review, refund, err = reviewTierReversalSnapshot(tx, p.Database, p.DeliveryID, p.UserID, p.MoneySeq)
		} else {
			review, err = reviewTierSnapshot(tx, p.Database, p.DeliveryID, p.UserID, p.MoneySeq)
		}
		if err != nil || review.Evidence != p.Evidence || (p.RetryAt != 0 && p.RetryAt != review.RetryAt) || !p.fresh(time.Now().Unix()) {
			return errors.New("review changed")
		}
		stage = "claim"
		app := New(tx, nil, Config{InstanceID: tierRecoveryOwner, CommissionEnabled: true, FactProjectionEnabled: true, KeepSelectedConsumer: true})
		ok, token, err := app.claimDeliveryContext(ctx, d)
		if err != nil || !ok || token == d.LeaseToken {
			return errors.New("lost lease")
		}
		d.Status, d.LeaseOwner, d.LeaseToken = "claimed", tierRecoveryOwner, token
		stage = "projection"
		if err := app.processBillingPayloadWithLease(ctx, e, o.Payload, o.PayloadHash, d); err != nil {
			return err
		}
		stage = "receipt"
		amount := e.CommissionAmountMicros
		if reversal {
			if !refund.verify(tx, d, e, o) {
				return errors.New("refund receipt mismatch")
			}
			amount = -e.ReversedCommissionAmountMicros
		} else if !verifyTierReceipt(tx, d, d.Attempts+1, e, o) {
			return errors.New("income receipt mismatch")
		}
		if !stillCurrent() || !p.fresh(time.Now().Unix()) {
			return errors.New("receipt mismatch or expired")
		}
		result = TierReceipt{DeliveryID: d.ID, MoneySeq: e.MoneySeq, Evidence: p.Evidence, Attempts: d.Attempts + 1, CommissionMicros: amount}
		stage = "commit"
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return TierReceipt{}, errors.New("tier recovery unconfirmed at " + stage + "; reconcile original before any further action")
	}
	return result, nil
}

func verifyTierReceipt(tx *gorm.DB, d model.AgencyEventDelivery, attempts int, e agencycontract.BillingEvent, o model.AgencyBillingOutbox) bool {
	var done model.AgencyEventDelivery
	var source model.AgencySourceEvent
	var facts []model.AgencyUsageFact
	var rows []model.AgencyCommissionLedger
	if tx.Where("id=? AND event_id=? AND lease_owner=? AND lease_token=?", d.ID, e.EventID, d.LeaseOwner, d.LeaseToken).Take(&done).Error != nil ||
		done.Status != "done" || done.LeaseUntil != 0 || done.ProcessedAt == nil || done.Attempts != attempts || done.NextRetryAt != 0 || done.LastError != "" ||
		tx.Where("event_id=?", e.EventID).Take(&source).Error != nil ||
		source.ProcessingStatus != "done" || source.UserID != e.UserID || source.MoneySeq != e.MoneySeq ||
		source.Payload != o.Payload || source.PayloadHash != o.PayloadHash || source.SourceOperationID != e.OperationID ||
		tx.Where("event_id=?", e.EventID).Limit(2).Find(&facts).Error != nil || len(facts) != 1 ||
		facts[0].FinancialChargeID != e.FinancialChargeID || facts[0].UserID != e.UserID ||
		facts[0].ChargedQuota != e.ChargedTotalQuota || facts[0].PaidQuota != e.PaidAllocatedQuota ||
		tx.Where("event_id=?", e.EventID).Order("hierarchy_depth").Limit(3).Find(&rows).Error != nil || len(rows) != 2 {
		return false
	}
	for i, r := range rows {
		s := e.CommissionSplits[i]
		if r.UserID != e.UserID || r.AgencyID != s.AgencyID || r.HierarchyDepth != s.Depth ||
			valueOrZero(r.ParentAgencyID) != valueOrZero(s.ParentAgencyID) || r.BindingID != valueOrZero(e.BindingID) ||
			r.EntryType != "earned" || r.OriginalEntryID != nil || r.ComponentID != "default" ||
			r.ComponentKey != model.AgencyTierComponentKey("default", s.AgencyID) || r.CurrencyCode != "CNY" ||
			r.AmountMicros != s.CommissionAmountMicros || r.CommissionQuota != s.CommissionQuota {
			return false
		}
	}
	return true
}
