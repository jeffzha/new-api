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
	return r.validateScope(DomesticCommissionPlanningEnabled() && r.Plan.CutoverVersion < autoVersionBase)
}

func (r FirstChatReview) validateScope(allowed bool) error {
	p := r.Plan
	now := time.Now().UnixMilli()
	if !allowed || DomesticCommissionChatScope() != fmt.Sprintf("%d:%d:%d", p.AgencyID, p.UserID, r.TokenID) ||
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
	return r.checkChat(ctx, db, charge, nil, 1, "")
}

// CheckNextChat locks the same source account as the first reservation. The
// prior commitments and the last OPS-confirmed prefix must be reviewed again
// explicitly; a later refund or another reservation invalidates the approval.
func (r FirstChatReview) CheckNextChat(ctx context.Context, db *gorm.DB, charge string, prior []DomesticCommissionClaim, through int64, prefix string) error {
	if len(prior) == 0 || len(prior) > 30 || through < 3 || through > 61 || !validCommissionDigest(prefix) {
		return errors.New("exact previous domestic chat approvals and receipt required")
	}
	return r.checkChat(ctx, db, charge, prior, through, prefix)
}

func (r FirstChatReview) checkChat(ctx context.Context, db *gorm.DB, charge string, prior []DomesticCommissionClaim, through int64, prefix string) error {
	if err := r.Validate(); err != nil {
		return err
	}
	return r.checkScopedChat(ctx, db, charge, prior, through, prefix, nil)
}

func (r FirstChatReview) checkScopedChat(ctx context.Context, db *gorm.DB, charge string, prior []DomesticCommissionClaim, through int64, prefix string, auto *DomesticAutoPolicy) error {
	if err := r.validateScope(auto != nil || DomesticCommissionPlanningEnabled()); err != nil {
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
		want := through
		if charge != "" {
			want++
		}
		if account.ReconcileBlocked || account.MoneySeq != want || account.DebtQuota != 0 || account.NonpaidAvailable != 0 || account.PaidAvailable < 0 {
			return errors.New("first chat requires an unmixed paid account")
		}
		var rows []AgencyBillingOutbox
		if err := tx.Where("user_id = ?", p.UserID).Order("money_seq, event_index").Limit(int(want) + 1).Find(&rows).Error; err != nil {
			return err
		}
		var historicalUsed int64
		offset := 0
		if auto != nil {
			var err error
			historicalUsed, err = auto.trialUsage(tx, rows)
			if err != nil {
				return err
			}
			offset = int(auto.FundingSequence() - 1)
		}
		if int64(len(rows)) != want || len(rows) <= offset || rows[offset].PayloadHash != r.FundingHash || rows[offset].EventKind != "agency.topup_completed" {
			return errors.New("first chat funding prefix mismatch")
		}
		var binding AgencyActiveUserBinding
		if err := tx.Where("user_id = ?", p.UserID).Take(&binding).Error; err != nil || binding.AgencyID != p.AgencyID || binding.BindingID != r.BindingID {
			return errors.New("first chat binding mismatch")
		}
		var fact AgencyTopupFact
		if err := tx.Where("source_operation_id = ?", rows[offset].OperationID).Take(&fact).Error; err != nil || fact.BonusQuota != 0 || fact.PaidQuota <= 0 || fact.PaidQuota != fact.CreditedQuota {
			return errors.New("first chat requires verified paid funding")
		}
		var charges []reviewedCharge
		var used int64
		if auto != nil && through == int64(offset+1) && prefix != "" {
			return errors.New("unexpected first paid receipt")
		}
		if auto != nil && through > int64(offset+1) {
			var err error
			prior, err = auto.claims(tx, rows[:through])
			if err != nil || len(prior) == 0 {
				return errors.New("previous automatic settlement missing")
			}
		}
		if len(prior) > 0 {
			var err error
			charges, err = reviewedCharges(tx, prior, p.UserID, p.AgencyID, r.TokenID)
			if err != nil {
				return err
			}
			used, err = r.checkPreviousPaidChats(tx, charges, rows[:through], prefix, binding, fact, offset)
			if err != nil {
				return err
			}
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
				snapshot.OriginModelName != r.Model || snapshot.SettlementBPS != r.SettlementBPS || snapshot.SalesBPS != r.SalesBPS || rows[through].EventKind != "agency.billing_reserved" ||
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
				tx.Where("operation_id = ? AND entry_no = 0 AND lot_id = ?", rows[offset].OperationID, a.LotID).Take(&entry).Error != nil {
				return errors.New("first chat funding lot mismatch")
			}
		}
		var token Token
		if err := tx.Select("id", "status", "expired_time", "remain_quota", "used_quota", "unlimited_quota", "model_limits_enabled", "model_limits", "group", "cross_group_retry").
			Where("id = ? AND user_id = ?", r.TokenID, p.UserID).Take(&token).Error; err != nil || token.Status != common.TokenStatusEnabled ||
			token.ExpiredTime != -1 && token.ExpiredTime <= time.Now().Unix() || token.UnlimitedQuota || token.RemainQuota < 0 || journal.ReserveQuota > fact.PaidQuota-used || int64(token.UsedQuota) < historicalUsed || int64(token.UsedQuota)-historicalUsed != used+journal.ReserveQuota ||
			charge == "" && token.RemainQuota == 0 || !token.ModelLimitsEnabled || token.ModelLimits != r.Model || token.Group != "default" || token.CrossGroupRetry {
			return errors.New("first chat requires an active dedicated limited token")
		}
		if fact.PaidQuota-account.PaidAvailable != used+journal.ReserveQuota {
			return errors.New("first chat funding amount mismatch")
		}
		p.ChargeID = charge
		charges = append(charges, reviewedCharge{claim: DomesticCommissionClaim{UserID: p.UserID, ChargeID: charge}, plan: p, journal: journal, snapshot: snapshot})
		if err := checkReviewedTimeline(tx, charges, rows, true, offset); err != nil {
			return err
		}
		if charge == "" {
			return nil
		}
		if err := r.validateScope(auto != nil || DomesticCommissionPlanningEnabled()); err != nil {
			return err
		}
		return enrollDomesticPlanTx(tx, p, true)
	})
}

// Only one paid lot is admissible. Reconcile the prior net usage against
// frozen journals, actual source allocations, and the same scoped token.
func (r FirstChatReview) checkPreviousPaidChats(tx *gorm.DB, prior []reviewedCharge, rows []AgencyBillingOutbox, prefix string, binding AgencyActiveUserBinding, fact AgencyTopupFact, offset int) (int64, error) {
	// Leave room for the reservation, settlement and at least one late
	// reversal at the maximum per-event size. This is an admission limit,
	// never a reason to discard a refund or truncate the delivery prefix.
	if len(rows)+2+len(prior)+1 > 64 {
		return 0, errors.New("additional chat would exhaust reversal event budget")
	}
	remaining := 64 << 10
	var hashes strings.Builder
	for i, row := range rows {
		if len(row.Payload) > remaining {
			return 0, errors.New("additional chat would exhaust reversal byte budget")
		}
		remaining -= len(row.Payload)
		if i > offset && row.EventKind == "agency.topup_completed" {
			return 0, errors.New("additional funding requires a separate review")
		}
		hashes.WriteString(row.PayloadHash)
	}
	if AgencyComponentKey(hashes.String()) != prefix {
		return 0, errors.New("previous chat receipt changed")
	}
	var entry AgencyFundingLedger
	if err := tx.Where("operation_id = ? AND entry_no = 0", rows[offset].OperationID).Take(&entry).Error; err != nil || entry.LotID == nil || *entry.LotID <= 0 {
		return 0, errors.New("previous chat funding missing")
	}
	var used int64
	for _, c := range prior {
		j, q := c.journal, c.snapshot
		if c.claim.EvidenceHash == r.Plan.EvidenceHash || c.claim.CutoverVersion >= r.Plan.CutoverVersion ||
			j.TaskID != nil || j.ChargedTotalQuota <= 0 || j.ChargedTotalQuota != j.PaidAllocatedQuota || j.ReversedQuota < 0 || j.ReversedQuota > j.ChargedTotalQuota ||
			q.BindingRevision != binding.Revision || q.BindingID != r.BindingID || q.OriginModelName != r.Model || len(q.Hierarchy) != 1 ||
			q.Hierarchy[0].Depth != 1 || q.Hierarchy[0].ParentAgencyID != nil || q.Hierarchy[0].AgencyID != r.Plan.AgencyID {
			return 0, errors.New("previous chat requires distinct review and original paid source")
		}
		net := j.ChargedTotalQuota - j.ReversedQuota
		var parts []AgencyFundingAllocation
		if err := tx.Where("charge_id = ?", j.ChargeID).Limit(2).Find(&parts).Error; err != nil || len(parts) != 1 {
			return 0, errors.New("previous chat funding allocation missing")
		}
		a := parts[0]
		if net > fact.PaidQuota-used || a.ChargeID != j.ChargeID || a.UserID != j.UserID || a.SegmentNo != 0 || a.ComponentID != "default" ||
			a.LotID != *entry.LotID || a.Consumed != net || a.Released < j.ReversedQuota || a.Reserved != 0 || a.Reversed != 0 ||
			a.RevokedReservedDebt != 0 || a.RevokedNonpaid != 0 || a.NonpaidConsumed != 0 || a.DebtConsumed != 0 {
			return 0, errors.New("previous chat funding allocation mismatch")
		}
		used += net
	}
	return used, nil
}
