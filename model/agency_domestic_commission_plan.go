package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// DomesticCommissionPlan gives one already reserved source charge an immutable
// review before it can settle. The review hash binds the OPS tenant and recipient.
type DomesticCommissionPlan struct {
	ChargeID       string `gorm:"size:128;primaryKey" json:"charge_id"`
	UserID         int64  `gorm:"not null" json:"user_id"`
	AgencyID       int64  `gorm:"not null" json:"agency_id"`
	EvidenceHash   string `gorm:"size:64;not null" json:"evidence_hash"`
	CutoverVersion int64  `gorm:"not null" json:"review_version"`
	EffectiveAtMS  int64  `gorm:"not null" json:"effective_at_ms"`
	ExpiresAtMS    int64  `gorm:"not null" json:"expires_at_ms"`
}

func (DomesticCommissionPlan) TableName() string {
	return AgencyTablePrefix + "domestic_commission_plans"
}

func EnrollDomesticCommissionPlan(ctx context.Context, db *gorm.DB, plan DomesticCommissionPlan, apply bool) error {
	if db == nil || !DomesticCommissionPlanningEnabled() {
		return errors.New("domestic commission planning is disabled")
	}
	if plan.ChargeID == "" || len(plan.ChargeID) > 128 || strings.TrimSpace(plan.ChargeID) != plan.ChargeID ||
		plan.UserID <= 0 || plan.AgencyID <= 0 || !validCommissionDigest(plan.EvidenceHash) || plan.CutoverVersion <= 0 || plan.CutoverVersion >= autoVersionBase ||
		plan.EffectiveAtMS <= 0 || plan.ExpiresAtMS <= plan.EffectiveAtMS || plan.ExpiresAtMS-plan.EffectiveAtMS > (24*time.Hour).Milliseconds() {
		return errors.New("invalid domestic commission plan")
	}
	if err := ValidateDomesticCommissionClaims(db.WithContext(ctx)); err != nil {
		return err
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return enrollDomesticPlanTx(tx, plan, apply)
	})
}

func enrollDomesticPlanTx(tx *gorm.DB, plan DomesticCommissionPlan, apply bool) error {
	// The finalizer holds this same row from the eligibility check through
	// delivery creation. An enrollment that loses the lock cannot take over.
	var journal AgencyBillingJournal
	if err := AgencyLockForUpdate(tx).Where("charge_id = ? AND segment_no = 0", plan.ChargeID).Take(&journal).Error; err != nil {
		return err
	}
	if journal.ChargeID != plan.ChargeID || journal.UserID != plan.UserID {
		return errors.New("domestic commission plan does not match the exact source charge")
	}
	var previous DomesticCommissionPlan
	err := AgencyLockForUpdate(tx).Where("charge_id = ?", plan.ChargeID).Take(&previous).Error
	if err == nil {
		if previous != plan {
			return errors.New("domestic commission plan conflicts with committed review")
		}
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if journal.UserID != plan.UserID || journal.CurrencyCode != "CNY" || time.Now().UnixMilli() >= plan.ExpiresAtMS ||
		(journal.Status != "reserved" && journal.Status != "submitted") {
		return errors.New("domestic charge must be reserved, unsettled and eligible for planning")
	}
	var snapshot agencycontract.PricingSnapshot
	if err := common.UnmarshalJsonStr(journal.PricingSnapshot, &snapshot); err != nil {
		return err
	}
	if snapshot.AgencyID != plan.AgencyID || snapshot.UserID != plan.UserID || snapshot.FinancialChargeID != plan.ChargeID ||
		snapshot.CurrencyCode != "CNY" || !snapshot.CommissionEligible || len(snapshot.Hierarchy) > 1 {
		return errors.New("domestic commission plan does not match the frozen single-level pricing")
	}
	if apply {
		return tx.Create(&plan).Error
	}
	return nil
}

// Enrollment is opt-in. Once committed, a plan's original settlement and
// refunds keep their owner even across disabled configuration or old binaries.
func DomesticCommissionPlanningEnabled() bool {
	return os.Getenv("OPS_GATEWAY_ID") == "gateway-production" && os.Getenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED") == "true"
}

// Closing the operator's enrollment switch must not abandon an already
// reviewed in-flight request. The chat producer has a separate, exact scope.
func DomesticCommissionChatScope() string {
	if os.Getenv("OPS_GATEWAY_ID") != "gateway-production" {
		return ""
	}
	return os.Getenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE")
}

// The caller already holds the same segment-zero journal lock as enrollment.
// Use a current read (including under MySQL REPEATABLE READ). This only selects
// the representation of a frozen quote; the outbox trigger decides ownership.
func domesticCommissionChatComponentsTx(tx *gorm.DB, journal *AgencyBillingJournal, snapshot agencycontract.PricingSnapshot, input agencycontract.BillingEvent) (bool, error) {
	scope := DomesticCommissionChatScope()
	if scope == "" || input.HadEndpointQuery || input.Endpoint != "/v1/chat/completions" || input.EventType != "agency.billing_finalized" ||
		input.BusinessStatus != "success" || input.ChargedTotalQuota <= 0 || input.CommissionableQuota != input.ChargedTotalQuota ||
		input.NoncommissionableQuota != 0 || input.TheoreticalCommissionQuota <= 0 || len(input.CommissionSplits) != 0 ||
		journal.Status != "reserved" || journal.CurrencyCode != "CNY" || journal.ChargeID != input.FinancialChargeID ||
		snapshot.FinancialChargeID != journal.ChargeID || snapshot.UserID != journal.UserID || snapshot.CurrencyCode != "CNY" ||
		!snapshot.CommissionEligible || len(snapshot.Hierarchy) > 1 || snapshot.AgencyID <= 0 || snapshot.TokenID <= 0 ||
		journal.TokenID == nil || *journal.TokenID != snapshot.TokenID || input.TokenID == nil || *input.TokenID != snapshot.TokenID ||
		scope != fmt.Sprintf("%d:%d:%d", snapshot.AgencyID, snapshot.UserID, snapshot.TokenID) {
		return false, nil
	}
	var basis struct {
		Version string    `json:"version"`
		Task    *struct{} `json:"frozen_task_basis"`
	}
	if common.UnmarshalJsonStr(input.BillingBasis, &basis) != nil || basis.Version != "gateway-basis-v1" || basis.Task != nil {
		return false, nil
	}
	var plan DomesticCommissionPlan
	err := AgencyLockForUpdate(tx).Where("charge_id = ?", journal.ChargeID).Take(&plan).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if plan.CutoverVersion >= autoVersionBase {
		p, err := DomesticAutoScope()
		if err != nil {
			return false, nil
		}
		if ok, err := p.paidSettlement(tx, plan, journal, snapshot, input); err != nil || !ok {
			return false, err
		}
	}
	now := time.Now().UnixMilli()
	return plan.ChargeID == journal.ChargeID && plan.UserID == journal.UserID && plan.AgencyID == snapshot.AgencyID &&
		now >= plan.EffectiveAtMS && now < plan.ExpiresAtMS &&
		(input.OccurredAtMS == 0 || input.OccurredAtMS >= plan.EffectiveAtMS && input.OccurredAtMS < plan.ExpiresAtMS), nil
}
