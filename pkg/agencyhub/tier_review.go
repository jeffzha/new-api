package agencyhub

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// TierReview identifies an observation, never an authorization to claim or post.
type TierReview struct {
	DeliveryID    int64  `json:"deliveryId"`
	MoneySeq      int64  `json:"moneySeq"`
	PriorReceipts int64  `json:"priorReceipts"`
	Attempts      int    `json:"attempts"`
	RetryAt       int64  `json:"retryAt"`
	Evidence      string `json:"evidenceSha256"`
	ReadOnly      bool   `json:"readOnly"`
}

// ReviewTierDelivery is deliberately restricted to the legacy domestic PG
// worker's first blocked ordinary v1 settlement. Never start a worker here.
func ReviewTierDelivery(ctx context.Context, db *gorm.DB, database string, deliveryID, userID, seq int64) (TierReview, error) {
	return reviewTier(ctx, db, database, deliveryID, userID, seq, false)
}

func ReviewTierReversal(ctx context.Context, db *gorm.DB, database string, deliveryID, userID, seq int64) (TierReview, error) {
	return reviewTier(ctx, db, database, deliveryID, userID, seq, true)
}

func reviewTier(ctx context.Context, db *gorm.DB, database string, deliveryID, userID, seq int64, reversal bool) (TierReview, error) {
	if db == nil || db.Dialector.Name() != "postgres" || os.Getenv("OPS_GATEWAY_ID") != "gateway-production" ||
		database == "" || deliveryID <= 0 || userID <= 0 || seq <= 0 || seq > 1200 {
		return TierReview{}, errors.New("tier review requires a bounded domestic PostgreSQL scope")
	}
	var report TierReview
	var refused error
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, stmt := range []string{"SET LOCAL search_path=pg_catalog,public", "SET LOCAL statement_timeout='650ms'", "SET LOCAL lock_timeout='60ms'", "SET LOCAL max_parallel_workers_per_gather=0"} {
			if err := tx.Exec(stmt).Error; err != nil {
				return err
			}
		}
		var ready bool
		if err := tx.Raw(`SELECT current_database()=? AND NOT pg_is_in_recovery() AND current_setting('transaction_read_only')='on' AND current_setting('transaction_isolation')='repeatable read'`, database).Scan(&ready).Error; err != nil || !ready {
			return errors.New("invalid review connection")
		}
		if err := model.ValidateDomesticCommissionClaims(tx); err != nil {
			return errors.New("unverified ownership guards")
		}
		if reversal {
			report, _, refused = reviewTierReversalSnapshot(tx, database, deliveryID, userID, seq)
		} else {
			report, refused = reviewTierSnapshot(tx, database, deliveryID, userID, seq)
		}
		return refused
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		if refused != nil {
			return TierReview{}, refused
		}
		return TierReview{}, errors.New("tier review database, timeout or ownership check failed")
	}
	return report, nil
}

func reviewTierSnapshot(tx *gorm.DB, database string, deliveryID, userID, seq int64) (TierReview, error) {
	var d model.AgencyEventDelivery
	if tx.Where("id = ?", deliveryID).Take(&d).Error != nil || d.Status != "retry" ||
		d.LeaseOwner != "cn-agency-d8ace7402-worker" || d.LeaseToken <= 0 || d.LeaseUntil != 0 ||
		d.Attempts <= 0 || d.NextRetryAt <= 0 || d.ProcessedAt != nil ||
		(!strings.Contains(d.LastError, `unique constraint "uidx_agency_commission_component_key"`) || !strings.Contains(d.LastError, "SQLSTATE 23505")) {
		return TierReview{}, errors.New("not the expected unleased legacy collision")
	}
	var o model.AgencyBillingOutbox
	var e agencycontract.BillingEvent
	if tx.Where("event_id = ?", d.EventID).Take(&o).Error != nil ||
		billingPayloadHash(o.Payload) != o.PayloadHash || common.UnmarshalJsonStr(o.Payload, &e) != nil ||
		!ordinaryPaidPair(e) ||
		o.EventID != e.EventID || o.OperationID != e.OperationID || o.SchemaVersion != e.SchemaVersion ||
		o.EventKind != e.EventType || o.UserID != userID || e.UserID != userID || o.MoneySeq != seq ||
		e.MoneySeq != seq || o.EventCount != 1 || o.EventIndex != 0 {
		return TierReview{}, errors.New("tier source or funding evidence mismatch")
	}
	var j model.AgencyBillingJournal
	if tx.Where("charge_id=? AND segment_no=0", e.FinancialChargeID).Take(&j).Error != nil ||
		j.UserID != userID || j.Status != "finalized" || j.CurrencyCode != "CNY" ||
		j.Revision != e.JournalRevision || j.Version <= 0 || j.ReversedQuota != 0 ||
		j.ReversedCommissionQuota != 0 || j.ChargedTotalQuota != e.ChargedTotalQuota ||
		j.PaidAllocatedQuota != e.PaidAllocatedQuota || j.CommissionQuota != e.CommissionQuota ||
		j.CommissionAmountMicros != e.CommissionAmountMicros || j.CommissionableQuota != e.CommissionableQuota ||
		j.SettlementCostQuota != e.SettlementCostQuota ||
		j.TheoreticalCommissionQuota != e.TheoreticalCommissionQuota {
		return TierReview{}, errors.New("original settlement changed or refunded")
	}
	var ops []model.AgencyBillingOperation
	if tx.Where("charge_id=? AND segment_no=0 AND revision=?", e.FinancialChargeID, e.JournalRevision).Limit(2).Find(&ops).Error != nil ||
		len(ops) != 1 || ops[0].Operation != "finalize" || ops[0].OperationID != o.OperationID ||
		ops[0].MoneySeq != seq || ops[0].EventCount != 1 || ops[0].CommittedResult != o.Payload {
		return TierReview{}, errors.New("expected exactly one matching original finalize operation")
	}
	for _, table := range []any{&model.DomesticCommissionPlan{}, &model.DomesticCommissionClaim{}, &model.AgencySourceEvent{}, &model.AgencyUsageFact{}, &model.AgencyCommissionLedger{}, &model.AgencyCommissionJob{}} {
		key, value := "event_id = ?", e.EventID
		switch table.(type) {
		case *model.DomesticCommissionPlan, *model.DomesticCommissionClaim:
			key, value = "charge_id = ?", e.FinancialChargeID
		}
		var n int64
		if tx.Model(table).Where(key, value).Count(&n).Error != nil || n != 0 {
			return TierReview{}, errors.New("existing ownership, receipt or projection cannot be excluded")
		}
	}
	// Require exactly one outbox row per money sequence, including the target.
	// An inner join would silently drop gaps and unmatched predecessors.
	var prefix struct{ Rows, DistinctSeq, Verified int64 }
	if tx.Table((model.AgencyBillingOutbox{}).TableName()+" AS o").
		Joins("LEFT JOIN "+(model.AgencyEventDelivery{}).TableName()+" AS d ON d.event_id=o.event_id").
		Joins("LEFT JOIN "+(model.AgencySourceEvent{}).TableName()+" AS s ON s.event_id=o.event_id").
		Select(`COUNT(*) AS rows, COUNT(DISTINCT o.money_seq) AS distinct_seq,
		 COUNT(*) FILTER (WHERE o.money_seq < ? AND d.status='done' AND d.lease_until=0 AND d.processed_at IS NOT NULL
		 AND s.user_id=o.user_id AND s.money_seq=o.money_seq AND s.processing_status IN ('done','skipped')
		 AND s.payload_hash=o.payload_hash AND s.payload=o.payload AND s.schema_version=o.schema_version
		 AND s.source_operation_id=o.operation_id AND o.event_count=1 AND o.event_index=0
		 AND encode(sha256(convert_to(o.payload,'UTF8')),'hex')=o.payload_hash) AS verified`, seq).
		Where("o.user_id=? AND o.money_seq BETWEEN 1 AND ?", userID, seq).Scan(&prefix).Error != nil ||
		prefix.Rows != seq || prefix.DistinctSeq != seq || prefix.Verified != seq-1 {
		return TierReview{}, errors.New("missing, ambiguous or unverified earlier delivery")
	}
	data, err := common.Marshal([]any{"tier-review/v1", database, userID, seq, d, o.ID, o.PayloadHash, j.ID, j.Version, j.Revision, ops[0].ID, ops[0].InputHash})
	if err != nil {
		return TierReview{}, errors.New("cannot fingerprint tier review")
	}
	return TierReview{DeliveryID: d.ID, MoneySeq: seq, PriorReceipts: prefix.Verified, Attempts: d.Attempts, RetryAt: d.NextRetryAt, Evidence: billingPayloadHash(string(data)), ReadOnly: true}, nil
}

func ordinaryPaidPair(e agencycontract.BillingEvent) bool {
	if validateBillingEvent(e) != nil || agencycontract.ValidateCommissionSplits(e) != nil ||
		e.SchemaVersion != agencycontract.SchemaVersion || len(e.Components) != 0 ||
		len(e.CommissionSplits) != 2 || e.EventType != "agency.billing_finalized" || !e.FinancialFinal ||
		e.BusinessStatus != "success" || e.BillingStatus != "finalized" || e.CurrencyCode != "CNY" ||
		e.EventIndex != 0 || e.EventCount != 1 || e.SegmentNo != 0 || e.JournalRevision <= 0 ||
		e.FinancialChargeID == "" || e.OperationID == "" || e.OriginalEventID != "" || e.OccurredAtMS <= 0 ||
		!e.CommissionEligible || e.CommissionSkipReason != "" || e.PaidAllocatedQuota <= 0 ||
		e.PaidAllocatedQuota != e.ChargedTotalQuota || e.NonpaidAllocatedQuota != 0 || e.DebtAllocatedQuota != 0 ||
		e.ReversedCommissionAmountMicros != 0 || valueOrZero(e.BindingID) <= 0 {
		return false
	}
	parent, leaf := e.CommissionSplits[0], e.CommissionSplits[1]
	return parent.Depth == 1 && leaf.Depth == 2 && valueOrZero(parent.ParentAgencyID) == 0 &&
		valueOrZero(leaf.ParentAgencyID) == parent.AgencyID && valueOrZero(e.AgencyID) == leaf.AgencyID &&
		parent.CommissionAmountMicros > 0 && leaf.CommissionAmountMicros > 0
}
