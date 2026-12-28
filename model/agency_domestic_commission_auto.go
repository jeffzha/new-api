package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// The reviewed policy is provisioned out of band, never taken from the request.
// Keep the original policy for delivery and later refunds when admission stops.
type DomesticAutoPolicy struct {
	Tenant, Distributor, Model, Funding, Digest string
	FirstHash, TrialHash                        string
	Agency, User, Token, Binding, From, Until   int64
	Sales, Settlement                           int
}

// A separate version range prevents an expired or misconfigured automatic
// policy from being interpreted as a manual review. Stay JSON-safe.
const autoVersionBase int64 = 1 << 48

func DomesticAutoScope() (DomesticAutoPolicy, error) {
	raw := os.Getenv("AGENCY_DOMESTIC_AUTO_POLICY")
	f := strings.Split(raw, "|")
	invalid := errors.New("invalid domestic commission policy")
	trial := len(f) == 17 && f[0] == "v2" && validCommissionDigest(f[15]) && validCommissionDigest(f[16])
	if !trial && (len(f) != 15 || f[0] != "v1") || f[1] != "gateway-production" || os.Getenv("OPS_GATEWAY_ID") != f[1] || f[2] != os.Getenv("AGENCY_COMMISSION_OPS_TENANT") || !validCommissionDigest(f[11]) || !validCommissionDigest(f[14]) {
		return DomesticAutoPolicy{}, invalid
	}
	for _, v := range f {
		if v == "" || len(v) > 128 || strings.ContainsAny(v, " \t\r\n\x00") {
			return DomesticAutoPolicy{}, invalid
		}
	}
	p := DomesticAutoPolicy{Tenant: f[2], Distributor: f[3], Model: f[8], Funding: f[11], Digest: AgencyComponentKey(raw)}
	p.FirstHash = p.Funding
	if trial {
		p.FirstHash, p.TrialHash = f[15], f[16]
	}
	var sales, settlement int64
	for i, n := range map[int]*int64{4: &p.Agency, 5: &p.User, 6: &p.Token, 7: &p.Binding, 9: &sales, 10: &settlement, 12: &p.From, 13: &p.Until} {
		v, err := strconv.ParseInt(f[i], 10, 64)
		if err != nil || v <= 0 || strconv.FormatInt(v, 10) != f[i] {
			return DomesticAutoPolicy{}, invalid
		}
		*n = v
	}
	if sales <= settlement || sales > agencycontract.MaxCoefficientBPS || p.Until <= p.From || p.Until-p.From > (15*time.Minute).Milliseconds() || DomesticCommissionChatScope() != strings.Join(f[4:7], ":") {
		return DomesticAutoPolicy{}, invalid
	}
	p.Sales, p.Settlement = int(sales), int(settlement)
	return p, nil
}

// Bind the policy to one business key and the original reservation sequence.
// OPS independently computes the same digest before the live source check.
func (p DomesticAutoPolicy) plan(charge string, seq int64) DomesticCommissionPlan {
	proof := AgencyComponentKey(fmt.Sprintf("agency-auto/v1\n%s\n%d\n%s", p.Digest, seq, charge))
	bound := AgencyComponentKey(fmt.Sprintf("agency-domestic-commission-review/v2\n%d:%s\n%d:%s\n%s", len(p.Tenant), p.Tenant, len(p.Distributor), p.Distributor, proof))
	return DomesticCommissionPlan{ChargeID: charge, AgencyID: p.Agency, UserID: p.User, EvidenceHash: bound, CutoverVersion: autoVersionBase + seq, EffectiveAtMS: p.From, ExpiresAtMS: p.Until}
}

// Read the small, dedicated pilot account through its indexed outbox. Never
// select the latest customer mapping, search by time, or assume an unassigned
// legacy settlement belongs to OPS.
func (p DomesticAutoPolicy) claims(tx *gorm.DB, rows []AgencyBillingOutbox) ([]DomesticCommissionClaim, error) {
	var claims []DomesticCommissionClaim
	offset := int(p.FundingSequence() - 1)
	if len(rows) <= offset || len(rows) > 64 || rows[offset].PayloadHash != p.Funding || rows[offset].EventKind != "agency.topup_completed" {
		return nil, errors.New("unapproved funding prefix")
	}
	for i, row := range rows {
		if i < offset {
			continue
		}
		if i > offset && row.EventKind == "agency.topup_completed" {
			return nil, errors.New("unapproved additional funding")
		}
		if row.EventKind != "agency.billing_finalized" {
			continue
		}
		var c DomesticCommissionClaim
		if err := tx.Where("event_id = ?", row.EventID).Take(&c).Error; err != nil {
			return nil, err
		}
		if i < offset+2 || rows[i-1].EventKind != "agency.billing_reserved" || c.CutoverVersion != autoVersionBase+int64(i) || c.EffectiveAtMS != p.From || c.EvidenceHash != p.plan(c.ChargeID, int64(i)).EvidenceHash || c.UserID != p.User {
			return nil, errors.New("commission policy assignment mismatch")
		}
		claims = append(claims, c)
	}
	return claims, nil
}

// Only the producer may admit a new charge. Repayment, job recovery and
// delivery never call this entry point. A missed window leaves no assignment.
func AutoEnrollDomesticChat(ctx context.Context, db *gorm.DB, charge string, seq int64, bodyHash string, confirmed int64, prefix string) error {
	p, err := DomesticAutoScope()
	if err != nil || os.Getenv("AGENCY_DOMESTIC_AUTO_ADMIT") != "1" || DomesticCommissionPlanningEnabled() || os.Getenv("AGENCY_DOMESTIC_FIRST_CHAT_DIR") != "" || common.GetEnvOrDefaultBool("AGENCY_COMPONENT_BILLING_ENABLED", false) || charge == "" || seq <= p.FundingSequence() || seq > 62 || seq == p.FundingSequence()+2 || confirmed != seq-1 || (seq > p.FundingSequence()+1 && !validCommissionDigest(prefix)) {
		return errors.New("automatic commission admission unavailable")
	}
	plan := p.plan(charge, seq)
	plan.ChargeID = ""
	review := FirstChatReview{Plan: plan, TokenID: p.Token, BindingID: p.Binding, Model: p.Model, SalesBPS: p.Sales, SettlementBPS: p.Settlement, BodyHash: bodyHash, FundingHash: p.Funding}
	return review.checkScopedChat(ctx, db, charge, nil, seq-1, prefix, &p)
}

// Admission alone is insufficient: the final allocation may differ from
// the reservation. Called under the existing user, funding and journal locks.
func (p DomesticAutoPolicy) paidSettlement(tx *gorm.DB, plan DomesticCommissionPlan, j *AgencyBillingJournal, q agencycontract.PricingSnapshot, e agencycontract.BillingEvent) (bool, error) {
	seq := plan.CutoverVersion - autoVersionBase
	if seq < 2 || seq > 62 || plan != p.plan(j.ChargeID, seq) || j.Revision != 1 || j.TaskID != nil || q.BindingID != p.Binding || q.OriginModelName != p.Model || q.SettlementBPS != p.Settlement || q.SalesBPS != p.Sales || len(q.Hierarchy) != 1 || q.Hierarchy[0].ParentAgencyID != nil || q.Hierarchy[0].AgencyID != p.Agency || q.Hierarchy[0].Depth != 1 {
		return false, nil
	}
	var rows []AgencyFundingAllocation
	if err := tx.Where("user_id=? AND charge_id=?", p.User, j.ChargeID).Limit(2).Find(&rows).Error; err != nil {
		return false, err
	}
	if len(rows) != 1 || rows[0].ComponentID != "default" || rows[0].LotID <= 0 || rows[0].SegmentNo != 0 {
		return false, nil
	}
	paid, gift, debt, err := agencyFundingAllocationActiveParts(rows[0])
	if err != nil || paid != e.ChargedTotalQuota || gift != 0 || debt != 0 {
		return false, err
	}
	var first AgencyBillingOutbox
	if err := tx.Where("user_id=? AND money_seq=? AND event_index=0", p.User, p.FundingSequence()).Take(&first).Error; err != nil {
		return false, err
	}
	if first.PayloadHash != p.Funding || first.PayloadHash != AgencyComponentKey(first.Payload) {
		return false, nil
	}
	var n int64
	if err := tx.Model(&AgencyFundingLedger{}).Where("operation_id=? AND entry_no=0 AND lot_id=? AND user_id=?", first.OperationID, rows[0].LotID, p.User).Count(&n).Error; err != nil || n != 1 {
		return false, err
	}
	var account AgencyFundingAccount
	if err := tx.Where("user_id=?", p.User).Take(&account).Error; err != nil {
		return false, err
	}
	if account.ReconcileBlocked || account.NonpaidAvailable != 0 || account.DebtQuota != 0 || account.MoneySeq < seq || account.MoneySeq > seq+1 {
		return false, nil
	}
	// A concurrent reservation or refund invalidates the approved prefix.
	if err := tx.Model(&AgencyBillingOutbox{}).Where("user_id=? AND money_seq>?", p.User, seq).Count(&n).Error; err != nil {
		return false, err
	}
	return n == 0, nil
}

// Automatic delivery is restricted to a complete, validated series. It cannot
// enroll or reassign an order, even if admission has since been turned off.
func (p DomesticAutoPolicy) Delivery(ctx context.Context, db *gorm.DB) ([]AgencyBillingOutbox, error) {
	configured, err := DomesticAutoScope()
	if err != nil || configured != p {
		return nil, errors.New("automatic policy mismatch")
	}
	var rows []AgencyBillingOutbox
	tx := db.WithContext(ctx)
	if err := tx.Where("user_id=?", p.User).Order("money_seq,event_index").Limit(65).Find(&rows).Error; err != nil {
		return nil, err
	}
	if int64(len(rows)) < p.FundingSequence()+2 {
		return nil, nil
	}
	claims, err := p.claims(tx, rows)
	if err != nil || len(claims) == 0 || len(claims) > 31 {
		return nil, errors.New("automatic commission series requires review")
	}
	return domesticBatchWithPolicy(ctx, db, claims, p.Agency, p.Token, &p)
}
