package model

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// CacheCreditReview identifies a reviewed historical order, never a free-form
// credit. Both the previous and corrected totals must be independently provable.
type CacheCreditReview struct {
	Journal, Token, Log, Expected, Actual, Standard, Cost int64
	ChargeHash                                            string `json:"charge_hash"`
	Backup                                                string
}

func creditSHA(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func cacheCreditMatches(d CacheCreditReview, p agencycontract.PricingSnapshot, l Log, fee OpsFee) bool {
	var x struct {
		Ratio      float64 `json:"model_ratio"`
		Group      float64 `json:"group_ratio"`
		Cache      float64 `json:"cache_ratio"`
		Output     float64 `json:"completion_ratio"`
		ImageRatio float64 `json:"image_ratio"`
		WriteRatio float64 `json:"cache_creation_ratio"`
		Cached     int     `json:"cache_tokens"`
		Write      int     `json:"cache_creation_tokens"`
		Image      int     `json:"image_output"`
		Expr       string  `json:"expr_b64"`
	}
	if common.UnmarshalJsonStr(l.Other, &x) != nil || x.Expr != "" || x.Group != float64(p.SalesBPS)/10000 || p.SalesBPS <= 0 || p.SalesBPS > 10000 || p.SettlementBPS <= 0 || p.SettlementBPS > p.SalesBPS || l.PromptTokens <= 0 || l.PromptTokens > common.MaxQuota || l.CompletionTokens < 0 || l.CompletionTokens > common.MaxQuota || x.Cached < 0 || x.Cached > l.PromptTokens || x.Write < 0 || x.Write > l.PromptTokens-x.Cached || x.Image < 0 || x.Image > l.PromptTokens {
		return false
	}
	var extra decimal.Decimal
	switch l.ModelName {
	case "kimi-k3":
		if x.Ratio != 1.369863013699 || x.Cache != 0.1 || x.Output != 5 || x.WriteRatio != 1.25 || x.Write <= 0 || x.Image != 0 {
			return false
		}
		extra = decimal.NewFromInt(int64(x.Write)).Div(decimal.NewFromInt(4))
	case "qwen3.8-max":
		if x.Ratio != 0.8219178082 || x.Output != 3 || x.Cache != 1 || x.ImageRatio != 1 || x.Write != 0 || x.Image <= l.PromptTokens-x.Cached {
			return false
		}
		extra = decimal.NewFromInt(int64(x.Image - (l.PromptTokens - x.Cached)))
	default:
		return false
	}
	total := decimal.NewFromInt(int64(l.PromptTokens - x.Cached)).Add(decimal.NewFromInt(int64(x.Cached)).Mul(decimal.NewFromFloat(x.Cache))).Add(decimal.NewFromInt(int64(l.CompletionTokens)).Mul(decimal.NewFromFloat(x.Output)))
	quota := func(q decimal.Decimal, bps int) int64 {
		return q.Mul(decimal.NewFromFloat(x.Ratio)).Mul(decimal.New(int64(bps), -4)).Round(0).IntPart()
	}
	if fee.Currency != "CNY" || fee.Status != "available" || fee.Amount == nil || fee.StationAmount == nil || fee.RefundAmount != nil {
		return false
	}
	ops, err := decimal.NewFromString(*fee.Amount)
	station, err2 := decimal.NewFromString(*fee.StationAmount)
	return err == nil && err2 == nil && station.Sub(decimal.New(d.Expected*146, -7)).Abs().LessThan(decimal.New(1, -6)) && ops.Sub(decimal.New(d.Actual*146, -7)).Abs().LessThan(decimal.New(8, -6)) && quota(total.Add(extra), p.SalesBPS) == d.Expected && quota(total, p.SalesBPS) == d.Actual && quota(total, 10000) == d.Standard && quota(total, p.SettlementBPS) == d.Cost
}

// ReviewCacheCreditTx runs in the operator's transaction. An empty approval
// is a read-only preview. Each order requires its own reviewed evidence hash.
func ReviewCacheCreditTx(tx *gorm.DB, userID int64, connection string, d CacheCreditReview, approval string) (string, string, error) {
	fail := ErrAgencyChargeConflict
	backup, err := hex.DecodeString(d.Backup)
	if tx == nil || err != nil || len(backup) != 32 || userID <= 0 || d.Token <= 0 || d.Journal <= 0 || d.Log <= 0 || d.Actual <= 0 || d.Expected <= d.Actual || d.Expected > common.MaxQuota || d.Cost < 0 || d.Cost > d.Actual || d.Standard < d.Actual || d.Standard > common.MaxQuota {
		return "", "", fail
	}
	lock := func() *gorm.DB {
		if approval != "" {
			return AgencyLockForUpdate(tx)
		}
		return tx
	}
	var u User
	var a AgencyFundingAccount
	var j AgencyBillingJournal
	var t Token
	if lock().Select("id,quota,used_quota,billing_mode").First(&u, userID).Error != nil || lock().Where("user_id=?", userID).Take(&a).Error != nil || lock().First(&j, d.Journal).Error != nil || lock().Where("user_id=?", userID).First(&t, d.Token).Error != nil {
		return "", "", fail
	}
	delta := d.Expected - d.Actual
	if u.BillingMode != AgencyDurableBillingMode || a.ReconcileBlocked || a.DebtQuota != 0 || int64(u.Quota) != a.NonpaidAvailable+a.PaidAvailable || int64(u.UsedQuota) < delta || !t.UnlimitedQuota || int64(t.UsedQuota) < delta || j.Status != "finalized" || j.BusinessStatus != "success" || j.UserID != userID || j.TokenID == nil || *j.TokenID != d.Token || j.SegmentNo != 0 || j.TaskID != nil || j.CurrencyCode != "CNY" || j.ChargedTotalQuota != d.Expected || j.PaidAllocatedQuota != 0 || j.CommissionQuota != 0 || j.CommissionAmountMicros != 0 || j.ReversedQuota != 0 || j.Revision != 2 || creditSHA([]byte(j.ChargeID)) != d.ChargeHash {
		return "", "", fail
	}
	var p agencycontract.PricingSnapshot
	if common.UnmarshalJsonStr(j.PricingSnapshot, &p) != nil || p.TokenID != d.Token || p.UserID != userID || p.FinancialChargeID != j.ChargeID || p.CurrencyCode != "CNY" || p.ExchangeRate != "7.3" || p.QuotaPerUnit != "500000" || !p.CommissionEligible || len(p.Hierarchy) > 1 {
		return "", "", fail
	}
	var rows []AgencyFundingAllocation
	if lock().Where("charge_id=?", j.ChargeID).Order("id").Limit(5).Find(&rows).Error != nil || len(rows) == 0 || len(rows) >= 5 {
		return "", "", fail
	}
	var sum int64
	for _, r := range rows {
		var lot AgencyFundingLot
		if r.UserID != userID || r.LotID <= 0 || r.NonpaidConsumed <= 0 || r.NonpaidConsumed > d.Expected || r.DebtConsumed != 0 || r.Consumed != 0 || r.Reserved != 0 || r.Reversed != 0 || r.RevokedNonpaid != 0 || lock().Where("user_id=?", userID).First(&lot, r.LotID).Error != nil || (lot.SourceKind != "provisioning_opening" && lot.SourceKind != "admin_adjustment") || lot.ExpiresAt != 0 || lot.BonusRevoked != 0 || lot.BonusConsumed < r.NonpaidConsumed {
			return "", "", fail
		}
		sum += r.NonpaidConsumed
	}
	if sum != d.Expected {
		return "", "", fail
	}
	var logs []Log
	var fees []OpsFee
	if lock().Where("request_id=? AND type IN ?", j.ChargeID, []int{LogTypeConsume, LogTypeRefund}).Limit(2).Find(&logs).Error != nil || len(logs) != 1 || lock().Where("connection=? AND request_id=?", connection, j.ChargeID).Limit(2).Find(&fees).Error != nil || len(fees) != 1 {
		return "", "", fail
	}
	l, f := logs[0], fees[0]
	if int64(l.Id) != d.Log || l.Type != LogTypeConsume || l.UserId != u.Id || l.TokenId != t.Id || l.ChannelId <= 0 || l.ModelName != p.OriginModelName || int64(l.Quota) != d.Expected || f.Model != l.ModelName || f.UserID != strconv.FormatInt(userID, 10) || !cacheCreditMatches(d, p, l, f) {
		return "", "", fail
	}
	raw, err := common.Marshal([]any{connection, d, j, rows, l.Id, l.Other, f.Amount, f.StationAmount})
	if err != nil {
		return "", "", err
	}
	hash := creditSHA(raw)
	if approval == "" {
		return hash, "", nil
	}
	if hash != approval {
		return "", "", fail
	}
	if err = AdjustAgencyChargeTx(tx, u.Id, -int(delta), j.ChargeID, 0); err != nil {
		return "", "", err
	}
	if err = agencyAdjustAcceptedTokenTx(tx, d.Token, t.Key, -delta); err != nil {
		return "", "", err
	}
	var after AgencyFundingAccount
	if tx.Where("user_id=?", userID).Take(&after).Error != nil || after.NonpaidAvailable != a.NonpaidAvailable+delta || after.PaidAvailable != a.PaidAvailable || after.DebtQuota != 0 || after.MoneySeq != a.MoneySeq+1 {
		return "", "", fail
	}
	plan, err := agencyChargeCorrectionPlanTx(tx, &j, d.Actual)
	if err != nil {
		return "", "", err
	}
	ev := plan.Event
	if plan.Previous.NonpaidAllocatedQuota != d.Expected || plan.Previous.ChargedTotalQuota != d.Expected || ev.NonpaidAllocatedQuota != d.Actual || ev.CommissionAmountMicros != 0 || ev.CommissionQuota != 0 || !ev.CommissionEligible {
		return "", "", fail
	}
	ev.StandardQuota = d.Standard
	ev.SettlementCostQuota = d.Cost
	ev.TheoreticalCommissionQuota = d.Actual - d.Cost
	j.ChargedTotalQuota = d.Actual
	j.CommissionableQuota = ev.CommissionableQuota
	j.SettlementCostQuota = d.Cost
	j.TheoreticalCommissionQuota = ev.TheoreticalCommissionQuota
	inputHash, err := agencyOperationInputHash(ev)
	if err != nil {
		return "", "", err
	}
	// The release already wrote its own money movement. The subsequent
	// correction is a projection revision with zero additional money delta.
	if err = writeAgencyJournalEventTx(tx, &j, &ev, "correct", inputHash, after); err != nil {
		return "", "", err
	}
	now := time.Now()
	reason := "text_cache_credit_v1:" + hash + ":" + d.Backup
	if err = tx.Create(&AgencyBillingCorrection{ChargeID: j.ChargeID, CorrectedChargedTotalQuota: d.Actual, UserID: userID, OriginalEventID: plan.Previous.EventID, PreviousChargedTotalQuota: d.Expected, JournalRevision: ev.JournalRevision, EventID: ev.EventID, OperationID: ev.OperationID, Reason: reason, CreatedAtMS: now.UnixMilli()}).Error; err != nil {
		return "", "", err
	}
	for _, row := range []struct {
		m  any
		id int
	}{{&User{}, u.Id}, {&Channel{}, l.ChannelId}} {
		z := tx.Model(row.m).Where("id=? AND used_quota>=?", row.id, delta).UpdateColumn("used_quota", gorm.Expr("used_quota-?", delta))
		if z.Error != nil || z.RowsAffected != 1 {
			return "", "", fail
		}
	}
	other, err := common.Marshal(map[string]any{"reason": "text_cache_price_correction", "request_id": j.ChargeID, "quota_per_unit": 500000, "cny_per_usd": 7.3, "quota_direction": LogQuotaCredit})
	if err != nil {
		return "", "", err
	}
	refund := Log{UserId: u.Id, Username: l.Username, Type: LogTypeRefund, CreatedAt: now.Unix(), Content: "文本计费差额原路退回", RequestId: j.ChargeID, ChannelId: l.ChannelId, ModelName: l.ModelName, TokenId: l.TokenId, TokenName: l.TokenName, Group: l.Group, Quota: int(delta), Other: string(other)}
	if err = tx.Create(&refund).Error; err != nil {
		return "", "", err
	}
	return hash, t.Key, nil
}
