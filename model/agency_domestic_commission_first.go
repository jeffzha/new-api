package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// FirstChatReview is supplied by the protected one-shot operator, never by the
// relay client. A specific paid funding event and the immediately following
// first reservation are the single-use fence, shared across all producers.
type FirstChatReview struct {
	Plan                         DomesticCommissionPlan
	TokenID, BindingID           int64
	Model, FundingHash, BodyHash string
	SalesBPS, SettlementBPS      int
}

func (r FirstChatReview) Validate() error {
	p := r.Plan
	now := time.Now().UnixMilli()
	if !DomesticCommissionPlanningEnabled() || DomesticCommissionChatScope() != fmt.Sprintf("%d:%d:%d", p.AgencyID, p.UserID, r.TokenID) ||
		p.ChargeID != "" || p.AgencyID <= 0 || p.UserID <= 0 || r.TokenID <= 0 || r.BindingID <= 0 || r.Model == "" || len(r.Model) > 256 || strings.TrimSpace(r.Model) != r.Model ||
		r.SettlementBPS <= 0 || r.SalesBPS <= r.SettlementBPS || r.SalesBPS > agencycontract.MaxCoefficientBPS ||
		!validCommissionDigest(r.BodyHash) || !validCommissionDigest(r.FundingHash) || !validCommissionDigest(p.EvidenceHash) || p.CutoverVersion <= 0 ||
		p.EffectiveAtMS <= 0 || now < p.EffectiveAtMS || now >= p.ExpiresAtMS || p.ExpiresAtMS-p.EffectiveAtMS > (15*time.Minute).Milliseconds() {
		return errors.New("exact active domestic first chat review required")
	}
	return nil
}

// CheckFirstChat validates the source before arming (empty charge), then
// checks it again after the gateway reports its server-generated reservation.
// It never guesses a charge by customer/time, or holds locks while waiting.
func (r FirstChatReview) CheckFirstChat(ctx context.Context, db *gorm.DB, charge string) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if db == nil || len(charge) > 128 || strings.TrimSpace(charge) != charge {
		return errors.New("invalid first chat source")
	}
	if err := ValidateDomesticCommissionClaims(db.WithContext(ctx)); err != nil {
		return err
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		p := r.Plan
		var account AgencyFundingAccount
		accounts := tx
		if charge != "" {
			accounts = AgencyLockForUpdate(tx)
		}
		if err := accounts.Where("user_id = ?", p.UserID).Take(&account).Error; err != nil {
			return err
		}
		want := int64(1)
		if charge != "" {
			want = 2
		}
		if account.ReconcileBlocked || account.MoneySeq != want || account.DebtQuota != 0 || account.NonpaidAvailable != 0 || account.PaidAvailable < 0 {
			return errors.New("first chat requires an unmixed paid account")
		}
		var rows []AgencyBillingOutbox
		if err := tx.Where("user_id = ?", p.UserID).Order("money_seq, event_index").Limit(3).Find(&rows).Error; err != nil {
			return err
		}
		if int64(len(rows)) != want || rows[0].PayloadHash != r.FundingHash || rows[0].EventKind != "agency.topup_completed" {
			return errors.New("first chat funding prefix mismatch")
		}
		var binding AgencyActiveUserBinding
		if err := tx.Where("user_id = ?", p.UserID).Take(&binding).Error; err != nil || binding.AgencyID != p.AgencyID || binding.BindingID != r.BindingID {
			return errors.New("first chat binding mismatch")
		}
		var fact AgencyTopupFact
		if err := tx.Where("source_operation_id = ?", rows[0].OperationID).Take(&fact).Error; err != nil || fact.BonusQuota != 0 || fact.PaidQuota <= 0 || fact.PaidQuota != fact.CreditedQuota {
			return errors.New("first chat requires verified paid funding")
		}
		var journal AgencyBillingJournal
		snapshot := agencycontract.PricingSnapshot{BindingID: r.BindingID}
		if charge != "" {
			if err := AgencyLockForUpdate(tx).Where("charge_id = ? AND segment_no = 0", charge).Take(&journal).Error; err != nil {
				return err
			}
			if journal.ChargeID != charge || journal.Revision != 1 || journal.TaskID != nil || journal.Status != "reserved" || journal.UserID != p.UserID ||
				journal.TokenID == nil || *journal.TokenID != r.TokenID || journal.ReserveQuota <= 0 || journal.CreatedAtMS < p.EffectiveAtMS || journal.CreatedAtMS >= p.ExpiresAtMS ||
				common.UnmarshalJsonStr(journal.PricingSnapshot, &snapshot) != nil || snapshot.TokenID != r.TokenID || snapshot.BindingID != r.BindingID || snapshot.BindingRevision != binding.Revision ||
				snapshot.OriginModelName != r.Model || snapshot.SettlementBPS != r.SettlementBPS || snapshot.SalesBPS != r.SalesBPS || rows[1].EventKind != "agency.billing_reserved" ||
				len(snapshot.Hierarchy) != 1 || snapshot.Hierarchy[0].Depth != 1 || snapshot.Hierarchy[0].ParentAgencyID != nil || snapshot.Hierarchy[0].AgencyID != p.AgencyID {
				return errors.New("first chat frozen reservation mismatch")
			}
			var allocations []AgencyFundingAllocation
			if err := tx.Where("charge_id = ?", charge).Limit(2).Find(&allocations).Error; err != nil || len(allocations) != 1 {
				return errors.New("first chat requires one allocation")
			}
			a := allocations[0]
			var entry AgencyFundingLedger
			// The durable wallet debits the lot at reservation time, before finalization.
			if a.UserID != p.UserID || a.SegmentNo != 0 || a.ComponentID != "default" || a.Reserved != 0 || a.Consumed != journal.ReserveQuota || a.Released != 0 ||
				a.Reversed != 0 || a.RevokedReservedDebt != 0 || a.NonpaidConsumed != 0 || a.DebtConsumed != 0 || a.LotID <= 0 ||
				tx.Where("operation_id = ? AND entry_no = 0 AND lot_id = ?", rows[0].OperationID, a.LotID).Take(&entry).Error != nil {
				return errors.New("first chat funding lot mismatch")
			}
		}
		var token Token
		if err := tx.Select("id", "status", "expired_time", "remain_quota", "used_quota", "unlimited_quota", "model_limits_enabled", "model_limits", "group", "cross_group_retry").
			Where("id = ? AND user_id = ?", r.TokenID, p.UserID).Take(&token).Error; err != nil || token.Status != common.TokenStatusEnabled ||
			token.ExpiredTime != -1 && token.ExpiredTime <= time.Now().Unix() || token.UnlimitedQuota || token.RemainQuota < 0 || int64(token.UsedQuota) != journal.ReserveQuota ||
			charge == "" && token.RemainQuota == 0 || !token.ModelLimitsEnabled || token.ModelLimits != r.Model || token.Group != "default" || token.CrossGroupRetry {
			return errors.New("first chat requires an active dedicated limited token")
		}
		if fact.PaidQuota-account.PaidAvailable != journal.ReserveQuota {
			return errors.New("first chat funding amount mismatch")
		}
		p.ChargeID = charge
		if err := checkDomesticTimeline(tx, DomesticCommissionClaim{UserID: p.UserID, ChargeID: charge}, p, journal, snapshot, rows, true); err != nil {
			return err
		}
		if charge == "" {
			return nil
		}
		if err := r.Validate(); err != nil {
			return err
		}
		return enrollDomesticPlanTx(tx, p, true)
	})
}
