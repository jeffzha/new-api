package model

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// Scan only unresolved submissions. No supplier polling by approximate time,
// no generation retries, and no release on timeout or an empty error bill.
type AgencySubmissionCheck struct {
	AttemptID   int64 `json:"attempt_id"`
	JournalID   int64 `json:"journal_id"`
	CreatedAtMS int64 `json:"created_at_ms"`
	HasReceipt  bool  `json:"has_receipt"`
	HasConflict bool  `json:"has_conflict"`
}

func submissionCheckQuery(tx *gorm.DB) *gorm.DB {
	return tx.Table((AgencyBillingJournal{}).TableName()+" AS j").
		Joins("JOIN "+(AgencyTaskSubmissionAttempt{}).TableName()+" AS a ON j.charge_id=a.charge_id").
		Where("j.segment_no=0 AND ((j.status=? AND a.status=?) OR (j.status=? AND a.status=?))", "reconcile_required", "reconcile_required", "reserved", "submitting").
		Select(`a.id AS attempt_id, j.id AS journal_id, a.created_at_ms,
 (COALESCE(a.provider_task_id,'') <> '' OR j.task_id IS NOT NULL
 OR EXISTS (SELECT 1 FROM tasks t WHERE t.task_id=a.public_task_id)
 OR EXISTS (SELECT 1 FROM upstream_log_references r WHERE r.request_id=j.charge_id)
 OR EXISTS (SELECT 1 FROM upstream_event_outboxes e WHERE e.request_id=j.charge_id AND e.upstream_task_id <> '')) AS has_receipt,
 (j.status='reserved' OR j.charged_total_quota<>0 OR j.reversed_quota<>0 OR j.commission_quota<>0 OR j.business_status<>'pending' OR j.reserve_quota<=0) AS has_conflict`)
}

func CheckPendingAgencySubmissions(tx *gorm.DB, after, beforeMS int64) ([]AgencySubmissionCheck, error) {
	var rows []AgencySubmissionCheck
	err := submissionCheckQuery(tx).Where("j.id > ? AND a.created_at_ms <= ?", after, beforeMS).Order("j.id").Limit(200).Scan(&rows).Error
	return rows, err
}

// A reviewer must bind both supplier findings to one exact attempt. A second
// command signs off the preview hash, including its revision and funding mix.
type AgencySubmissionDecision struct {
	AttemptID           int64  `json:"attempt_id"`
	UserID              int64  `json:"user_id"`
	ChargeID            string `json:"charge_id"`
	ReserveQuota        int64  `json:"reserve_quota"`
	EvidenceSHA256      string `json:"evidence_sha256"`
	Reviewer            string `json:"reviewer"`
	AssumeRiskJournalID int64  `json:"assume_risk_journal_id,omitempty"`
	NotGenerated        bool   `json:"not_generated"`
	NotCharged          bool   `json:"not_charged"`
}

var submissionReviewer = regexp.MustCompile(`^[a-zA-Z0-9_.@-]{1,80}$`)

// ReviewAgencySubmissionTx runs inside an operator transaction. Empty approval
// is read-only. A stale preview or second cancellation fails closed.
func ReviewAgencySubmissionTx(tx *gorm.DB, d AgencySubmissionDecision, approval string) (string, string, error) {
	// A platform write-off is not a supplier confirmation. Never turn
	// uncertain evidence into a claim that the provider did not generate.
	absorb := d.AssumeRiskJournalID > 0 && !d.NotGenerated && !d.NotCharged
	confirmed := d.AssumeRiskJournalID == 0 && d.NotGenerated && d.NotCharged
	evidence, err := hex.DecodeString(d.EvidenceSHA256)
	if err != nil || len(evidence) != sha256.Size || (!absorb && !confirmed) || !submissionReviewer.MatchString(d.Reviewer) || d.AttemptID <= 0 || d.UserID <= 0 || d.ChargeID == "" || d.ReserveQuota <= 0 {
		return "", "", ErrAgencyChargeConflict
	}
	lock := func() *gorm.DB {
		if approval != "" {
			return AgencyLockForUpdate(tx)
		}
		return tx
	}
	var u User
	if err := lock().Select("id,billing_mode").First(&u, d.UserID).Error; err != nil {
		return "", "", err
	}
	var account AgencyFundingAccount
	if err := lock().Where("user_id=?", d.UserID).Take(&account).Error; err != nil {
		return "", "", err
	}
	var j AgencyBillingJournal
	if err := lock().Where("charge_id=? AND segment_no=0", d.ChargeID).Take(&j).Error; err != nil {
		return "", "", err
	}
	var a AgencyTaskSubmissionAttempt
	if err := lock().Where("charge_id=? AND id=?", d.ChargeID, d.AttemptID).Take(&a).Error; err != nil {
		return "", "", err
	}
	if u.BillingMode != AgencyDurableBillingMode || account.ReconcileBlocked || j.UserID != d.UserID || j.CurrencyCode != "CNY" || j.ReserveQuota != d.ReserveQuota || j.Status != "reconcile_required" || j.TokenID == nil || j.LastError != "" || a.SubmitNo != 1 || a.PublicTaskID == "" || a.RequestHash == "" || (a.EvidenceTrace != "transport_error" && a.EvidenceTrace != "upstream_status_unknown") {
		return "", "", ErrAgencyChargeConflict
	}
	var checks []AgencySubmissionCheck
	if err := submissionCheckQuery(tx).Where("j.id=?", j.ID).Limit(2).Scan(&checks).Error; err != nil {
		return "", "", err
	}
	if len(checks) != 1 || checks[0].AttemptID != a.ID || checks[0].HasConflict || checks[0].HasReceipt {
		return "", "", ErrAgencyChargeConflict
	}
	var token Token
	if err := lock().Where("id=? AND user_id=?", *j.TokenID, d.UserID).Take(&token).Error; err != nil {
		return "", "", err
	}
	basis, err := agencyChargeFrozenTaskBasis(j.BillingBasis)
	if err != nil || basis.Version != AgencyTaskChargeBasisVersion {
		return "", "", ErrAgencyChargeConflict
	}
	var price agencycontract.PricingSnapshot
	if common.UnmarshalJsonStr(j.PricingSnapshot, &price) != nil || price.CurrencyCode != j.CurrencyCode || price.OriginModelName == "" {
		return "", "", ErrAgencyChargeConflict
	}
	parts, err := agencyChargeAllocationTotalsTx(tx, d.UserID, d.ChargeID)
	if err != nil || parts[0]+parts[1]+parts[2] != d.ReserveQuota {
		return "", "", ErrAgencyChargeConflict
	}
	var fundingProof any
	reason := "submission_not_generated_or_charged"
	if absorb {
		credit := parts == [3]int64{0, 0, d.ReserveQuota}
		bonus := parts == [3]int64{0, d.ReserveQuota, 0}
		if d.AssumeRiskJournalID != j.ID || (!credit && !bonus) || a.EvidenceTrace != "upstream_status_unknown" || (credit && account.DebtQuota < d.ReserveQuota) {
			return "", "", ErrAgencyChargeConflict
		}
		var events []OpsRequestEvent
		if err := lock().Where("request_id=?", d.ChargeID).Limit(2).Find(&events).Error; err != nil {
			return "", "", err
		}
		if len(events) != 1 {
			return "", "", ErrAgencyChargeConflict
		}
		e := events[0]
		if int64(e.UserID) != j.UserID || int64(e.TokenID) != *j.TokenID || e.ModelName != price.OriginModelName || e.TaskID != a.PublicTaskID || e.ChannelID <= 0 || e.Success || e.StatusCode != 500 || e.ErrorCode != "fail_to_fetch_task" || e.RetryCount != 0 || e.SwitchCount != 0 {
			return "", "", ErrAgencyChargeConflict
		}
		var allocations []AgencyFundingAllocation
		if err := lock().Where("charge_id=?", j.ChargeID).Limit(2).Find(&allocations).Error; err != nil {
			return "", "", err
		}
		if len(allocations) != 1 || allocations[0].UserID != j.UserID || allocations[0].Released != 0 || allocations[0].Reversed != 0 {
			return "", "", ErrAgencyChargeConflict
		}
		var debts []AgencyFundingDebt
		if err := lock().Where("allocation_id=?", allocations[0].ID).Limit(2).Find(&debts).Error; err != nil {
			return "", "", err
		}
		row := allocations[0]
		if row.SegmentNo != 0 || row.Consumed != 0 || row.Reserved != 0 || row.RevokedReservedDebt != 0 || row.RevokedNonpaid != 0 || row.NonpaidConsumed != parts[1] || row.DebtConsumed != parts[2] {
			return "", "", ErrAgencyChargeConflict
		}
		if bonus {
			// Restore only an intact grant to its original non-expiring lot. Bind
			// the source, not the running balance shared by other reservations.
			if len(debts) != 0 || row.LotID <= 0 {
				return "", "", ErrAgencyChargeConflict
			}
			var lot AgencyFundingLot
			if err := lock().Where("id=? AND user_id=?", row.LotID, d.UserID).Take(&lot).Error; err != nil {
				return "", "", err
			}
			if agencyFundingLotIsLegacyUnknown(lot) || lot.ExpiresAt != 0 || lot.BonusExpired != 0 || lot.BonusRevoked != 0 || lot.BonusConsumed < d.ReserveQuota || lot.BonusAvailable < 0 || lot.BonusInitial > common.MaxWalletQuota || lot.BonusInitial-lot.BonusConsumed < lot.BonusAvailable {
				return "", "", ErrAgencyChargeConflict
			}
			fundingProof = []any{row, lot.SourceKind, lot.SourceID, lot.BonusInitial}
		} else if len(debts) != 1 || debts[0].UserID != j.UserID || debts[0].DebtKind != "model_charge" || debts[0].OriginalQuota != d.ReserveQuota || debts[0].OutstandingQuota != d.ReserveQuota || debts[0].ReversedQuota != 0 {
			return "", "", ErrAgencyChargeConflict
		}
		reason = "platform_absorbed_submission"
	}
	facts := []any{d, j, a, parts}
	if fundingProof != nil {
		facts = append(facts, fundingProof)
	}
	raw, err := common.Marshal(facts)
	if err != nil {
		return "", "", err
	}
	hash := sha256.Sum256(raw)
	preview := hex.EncodeToString(hash[:])
	if approval == "" {
		return preview, "", nil
	}
	if approval != preview {
		return "", "", ErrAgencyChargeConflict
	}
	audit, err := common.Marshal(map[string]any{"frozen_task_basis": basis, "submission_review": d, "preview_sha256": preview, "reviewed_at_ms": time.Now().UnixMilli()})
	if err != nil {
		return "", "", err
	}
	result, err := AgencyCommitWalletChargeTx(tx, agencycontract.BillingEvent{FinancialChargeID: d.ChargeID, UserID: d.UserID, BusinessStatus: "cancelled", BillingBasis: string(audit), CommissionSkipReason: reason}, token.Key)
	if err != nil {
		return "", "", err
	}
	if !result.FinancialFinal || result.BillingStatus != "cancelled" || result.PaidAllocatedQuota != 0 || result.NonpaidAllocatedQuota != 0 || result.DebtAllocatedQuota != 0 {
		return "", "", ErrAgencyChargeConflict
	}
	update := tx.Model(&AgencyTaskSubmissionAttempt{}).Where("id=? AND status=?", a.ID, "reconcile_required").Update("status", "cancelled")
	if update.Error != nil || update.RowsAffected != 1 {
		return "", "", ErrAgencyChargeConflict
	}
	return preview, token.Key, nil
}
