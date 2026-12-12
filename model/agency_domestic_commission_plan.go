package model

import (
	"context"
	"errors"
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
		plan.UserID <= 0 || plan.AgencyID <= 0 || !validCommissionDigest(plan.EvidenceHash) || plan.CutoverVersion <= 0 ||
		plan.EffectiveAtMS <= 0 || plan.ExpiresAtMS <= plan.EffectiveAtMS || plan.ExpiresAtMS-plan.EffectiveAtMS > (24*time.Hour).Milliseconds() {
		return errors.New("invalid domestic commission plan")
	}
	if err := ValidateDomesticCommissionClaims(db.WithContext(ctx)); err != nil {
		return err
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
	})
}

// Enrollment is opt-in. Once committed, a plan's original settlement and
// refunds keep their owner even across disabled configuration or old binaries.
func DomesticCommissionPlanningEnabled() bool {
	return os.Getenv("OPS_GATEWAY_ID") == "gateway-production" && os.Getenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED") == "true"
}
