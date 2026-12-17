package main

import (
	"encoding/base64"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"strconv"
)

// paidReservation permits only a release from the original paid lots. This
// operator cannot add a charge, recreate a token, or settle an assigned order.
func paidReservation(lock func() *gorm.DB, u model.User, a model.AgencyFundingAccount, j model.AgencyBillingJournal, p agencycontract.PricingSnapshot, d item) ([]model.AgencyFundingAllocation, error) {
	fail := model.ErrAgencyChargeConflict
	if a.NonpaidAvailable != 0 || a.PaidAvailable != int64(u.Quota) || a.PaidAvailable < 0 || d.Expected != d.Actual || d.Actual <= 0 || d.Reserve < d.Actual || j.PaidAllocatedQuota != 0 || j.CommissionAmountMicros != 0 || len(p.Hierarchy) != 2 || p.SettlementBPS <= 0 || p.AgencyID <= 0 || p.BindingID <= 0 {
		return nil, fail
	}
	root, leaf := p.Hierarchy[0], p.Hierarchy[1]
	if root.Depth != 1 || root.ParentAgencyID != nil || root.AgencyID <= 0 || root.AgencyID == leaf.AgencyID || leaf.Depth != 2 || leaf.ParentAgencyID == nil || *leaf.ParentAgencyID != root.AgencyID || leaf.AgencyID != p.AgencyID || leaf.SalesBPS == nil || *leaf.SalesBPS != p.SalesBPS || leaf.CostBPS != p.SettlementBPS {
		return nil, fail
	}
	var n int64
	for _, table := range []any{&model.DomesticCommissionClaim{}, &model.DomesticCommissionPlan{}} {
		if z := lock().Select("charge_id").Where("charge_id=?", j.ChargeID).Limit(1).Find(table); z.Error != nil || z.RowsAffected != 0 {
			return nil, fail
		}
	}
	var ops []model.AgencyBillingOperation
	if lock().Where("charge_id=?", j.ChargeID).Limit(2).Find(&ops).Error != nil || len(ops) != 1 || ops[0].Operation != "reserve" || ops[0].Revision != 1 || ops[0].MoneySeq <= 0 {
		return nil, fail
	}
	var rows []model.AgencyFundingAllocation
	if lock().Where("charge_id=?", j.ChargeID).Order("id").Limit(3).Find(&rows).Error != nil || len(rows) == 0 || len(rows) > 2 {
		return nil, fail
	}
	for i, r := range rows {
		if r.UserID != j.UserID || r.SegmentNo != i || r.ComponentID != "default" || r.LotID <= 0 || r.Consumed <= 0 || r.Consumed > d.Reserve || r.Reserved != 0 || r.NonpaidConsumed != 0 || r.DebtConsumed != 0 || r.RevokedReservedDebt != 0 || r.RevokedNonpaid != 0 || r.Released != 0 || r.Reversed != 0 {
			return nil, fail
		}
		var lot model.AgencyFundingLot
		if lock().Where("user_id=?", j.UserID).First(&lot, r.LotID).Error != nil || lot.SourceKind != "payment_self" || lot.SourceSnapshotJSON == "" || lot.SourceSnapshotJSON != r.SourceSnapshotJSON || lot.PaidConsumed < r.Consumed || lot.PaidRevoked != 0 || lot.PaidReserved != 0 || lot.PaidDebtRepaid != 0 || lot.PaidConsumed+lot.PaidAvailable != lot.PaidInitial || lot.ExpiresAt != 0 {
			return nil, fail
		}
		var paid model.AgencyTopupFact
		if lock().Where("source_operation_id=? AND user_id=?", lot.SourceID, j.UserID).Take(&paid).Error != nil || paid.PaymentStatus != "success" || paid.FundingSource != "payment_self" || paid.CurrencyCode != "CNY" || paid.PaymentReference == "" || paid.PaidQuota != lot.PaidInitial || paid.RefundedQuota != 0 || paid.BonusQuota != 0 {
			return nil, fail
		}
		cash, err := decimal.NewFromString(paid.ActualMoney)
		if err != nil || !cash.Equal(decimal.New(paid.PaidQuota, -7).Mul(decimal.NewFromInt(146))) {
			return nil, fail
		}
		n += r.Consumed
	}
	if n != d.Reserve {
		return nil, fail
	}
	return rows, nil
}

// Replay only the selected linear tier, preserving the conversion and order
// of floating point operations used by billingexpr at request time.
func tierAmounts(d item, p agencycontract.PricingSnapshot, l model.Log, e model.OpsRequestEvent) bool {
	var x struct {
		Tier   string  `json:"matched_tier"`
		Expr   string  `json:"expr_b64"`
		Group  float64 `json:"group_ratio"`
		Cached int64   `json:"cache_tokens"`
		Image  int64   `json:"image_output"`
	}
	if common.UnmarshalJsonStr(l.Other, &x) != nil || x.Image != 0 || x.Cached != e.CacheReadTokens || x.Group != float64(p.SalesBPS)/10000 || e.Path != "/v1/chat/completions" || !(e.ModelName == "deepseek-v4-1-flash-1017" && x.Tier == "base" || e.ModelName == "deepseek-v4.1-flash" && (x.Tier == "peak" || x.Tier == "off_peak")) {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(x.Expr)
	if err != nil {
		return false
	}
	var result float64
	matches := 0
	for _, m := range linear.FindAllStringSubmatch(string(raw), -1) {
		if m[1] != x.Tier {
			continue
		}
		matches++
		for i, v := range []int64{e.InputTokens, e.CacheReadTokens, e.OutputTokens} {
			rate, err := strconv.ParseFloat(m[i+2], 64)
			if err != nil || rate <= 0 || v < 0 || v > common.MaxQuota {
				return false
			}
			result += float64(v) * rate
		}
	}
	before := result / 1_000_000 * 500000
	std, err1 := common.QuotaRoundStrict(before)
	actual, err2 := common.QuotaRoundStrict(before * x.Group)
	cost, err3 := common.QuotaRoundStrict(before * (float64(p.SettlementBPS) / 10000))
	return matches == 1 && err1 == nil && err2 == nil && err3 == nil && int64(std) == d.Standard && int64(actual) == d.Actual && int64(cost) == d.Cost
}
func verifyTier(tx *gorm.DB, a model.AgencyFundingAccount, t model.Token, d item, r agencycontract.BillingEvent) error {
	fail := model.ErrAgencyChargeConflict
	if !r.FinancialFinal || !r.CommissionEligible || r.PaidAllocatedQuota != d.Actual || r.ChargedTotalQuota != d.Actual || r.DebtAllocatedQuota != 0 || r.NonpaidAllocatedQuota != 0 || len(r.CommissionSplits) != 2 || r.CommissionQuota != r.TheoreticalCommissionQuota || r.CommissionQuota+r.SettlementCostQuota != d.Actual || agencycontract.ValidateCommissionSplits(r) != nil {
		return fail
	}
	var after model.AgencyFundingAccount
	var token model.Token
	var user model.User
	delta := d.Reserve - d.Actual
	if tx.Where("user_id=?", a.UserID).Take(&after).Error != nil || tx.Select("id,quota").First(&user, a.UserID).Error != nil || tx.First(&token, t.Id).Error != nil || after.PaidAvailable != a.PaidAvailable+delta || after.NonpaidAvailable != 0 || after.DebtQuota != 0 || after.MoneySeq != a.MoneySeq+1 || int64(user.Quota) != after.PaidAvailable || int64(token.RemainQuota-t.RemainQuota) != delta || int64(t.UsedQuota-token.UsedQuota) != delta {
		return fail
	}
	return nil
}
