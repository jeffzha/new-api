package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"regexp"
	"strconv"
	"time"
)

// Values are independently recomputed offline using the original expression,
// matched tier, token counts and frozen BPS. Reject drift at the transaction.
type item struct {
	Receipt                                                        *model.ProviderStatement `json:"receipt,omitempty"`
	Journal, Token, Log, Reserve, Expected, Actual, Standard, Cost int64
	ChargeHash                                                     string `json:"charge_hash"`
	Backup                                                         string
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func review(tx *gorm.DB, userID int64, connection string, d item, approval string) (string, string, error) {
	return reviewMode(tx, userID, connection, d, approval, false)
}
func reviewMode(tx *gorm.DB, userID int64, connection string, d item, approval string, tier bool) (string, string, error) {
	conflict := model.ErrAgencyChargeConflict
	evidence, err := hex.DecodeString(d.Backup)
	if err != nil || len(evidence) != 32 || userID <= 0 || d.Journal <= 0 || d.Token <= 0 || d.Reserve <= 0 || d.Reserve > common.MaxQuota || d.Expected < 0 || d.Expected > common.MaxQuota || d.Actual < 0 || d.Actual > d.Expected || d.Cost < 0 || d.Cost > d.Actual || d.Standard < d.Actual || d.Standard > common.MaxQuota {
		return "", "", conflict
	}
	lock := func() *gorm.DB {
		if approval != "" {
			return model.AgencyLockForUpdate(tx)
		}
		return tx
	}
	var u model.User
	var a model.AgencyFundingAccount
	var j model.AgencyBillingJournal
	var t model.Token
	if lock().Select("id,quota,billing_mode").First(&u, userID).Error != nil || lock().Where("user_id=?", userID).Take(&a).Error != nil || lock().First(&j, d.Journal).Error != nil || lock().Where("user_id=?", userID).First(&t, d.Token).Error != nil {
		return "", "", conflict
	}
	if u.BillingMode != model.AgencyDurableBillingMode || a.DebtQuota != 0 || a.ReconcileBlocked || !t.UnlimitedQuota || j.Status != "reserved" || j.BusinessStatus != "pending" || j.UserID != userID || j.TokenID == nil || *j.TokenID != d.Token || j.SegmentNo != 0 || j.TaskID != nil || j.CurrencyCode != "CNY" || j.ChargedTotalQuota != 0 || j.CommissionQuota != 0 || j.ReversedQuota != 0 || j.ReserveQuota != d.Reserve || j.LastError != "" || j.Revision != 1 || digest([]byte(j.ChargeID)) != d.ChargeHash {
		return "", "", conflict
	}
	var price agencycontract.PricingSnapshot
	if common.UnmarshalJsonStr(j.PricingSnapshot, &price) != nil || price.UserID != userID || price.TokenID != d.Token || price.FinancialChargeID != j.ChargeID || price.CurrencyCode != "CNY" || price.ExchangeRate != "7.3" || price.QuotaPerUnit != "500000" || !price.CommissionEligible || price.SalesBPS <= 0 || price.SalesBPS > 10000 || price.SettlementBPS > price.SalesBPS {
		return "", "", conflict
	}
	var funding any
	version := "wallet-limit-recovery-v2"
	if tier {
		version = "tier-reservation-recovery-v2"
		var err error
		funding, err = paidReservation(lock, u, a, j, price, d)
		if err != nil {
			return "", "", err
		}
	} else {
		if int64(u.Quota) <= common.MaxQuota || a.NonpaidAvailable != int64(u.Quota) || a.PaidAvailable != 0 || len(price.Hierarchy) > 1 {
			return "", "", conflict
		}
		var rows []model.AgencyFundingAllocation
		if lock().Where("charge_id=?", j.ChargeID).Limit(2).Find(&rows).Error != nil || len(rows) != 1 {
			return "", "", conflict
		}
		r := rows[0]
		if r.UserID != userID || r.NonpaidConsumed != d.Reserve || r.LotID <= 0 || r.DebtConsumed != 0 || r.Released != 0 || r.Reversed != 0 || r.RevokedNonpaid != 0 || r.Consumed != 0 || r.Reserved != 0 {
			return "", "", conflict
		}
		var lot model.AgencyFundingLot
		if lock().Where("user_id=?", userID).First(&lot, r.LotID).Error != nil || lot.SourceKind != "provisioning_opening" || lot.BonusAvailable != a.NonpaidAvailable || lot.BonusConsumed < d.Reserve || lot.BonusRevoked != 0 || lot.ExpiresAt != 0 {
			return "", "", conflict
		}
		funding = r
	}
	var events []model.OpsRequestEvent
	if lock().Where("request_id=?", j.ChargeID).Limit(2).Find(&events).Error != nil || len(events) != 1 {
		return "", "", conflict
	}
	e := events[0]
	if int64(e.UserID) != userID || int64(e.TokenID) != d.Token || e.ModelName != price.OriginModelName || e.TaskID != "" || e.CompletedAtMs < j.CreatedAtMS || e.CompletedAtMs > time.Now().Add(-10*time.Minute).UnixMilli() || e.CacheCreationTokens != 0 || e.InputTokens < 0 || e.CacheReadTokens < 0 || e.OutputTokens < 0 || (e.Path != "/v1/chat/completions" && e.Path != "/v1/messages" && e.Path != "/v1/responses") {
		return "", "", conflict
	}
	// A terminal HTTP status does not account for earlier attempts or partial
	// streams. Only a complete, single-attempt charge can be repriced here.
	if !e.Success || e.StatusCode != 200 || e.ChannelID <= 0 || e.RetryCount != 0 || e.SwitchCount != 0 || e.ErrorCode != "" || e.ErrorType != "" || (e.UpstreamStatusCode != 0 && e.UpstreamStatusCode != 200) || d.Actual <= 0 {
		return "", "", conflict
	}
	var attempts []model.OpsUpstreamAttempt
	if lock().Where("request_id=?", j.ChargeID).Limit(2).Find(&attempts).Error != nil || len(attempts) != 1 {
		return "", "", conflict
	}
	attempt := attempts[0]
	if !attempt.Success || attempt.StatusCode != 200 || attempt.ErrorCode != "" || attempt.AttemptIndex != 0 || attempt.SwitchedChannel || attempt.ChannelID != e.ChannelID || attempt.ModelName != e.ModelName || attempt.StartedAtMs < j.CreatedAtMS || attempt.CompletedAtMs < attempt.StartedAtMs || attempt.CompletedAtMs > e.CompletedAtMs {
		return "", "", conflict
	}
	var logs []model.Log
	if lock().Select("id,user_id,token_id,channel_id,type,model_name,quota,prompt_tokens,completion_tokens,created_at,is_stream,other").Where("request_id=?", j.ChargeID).Limit(2).Find(&logs).Error != nil || len(logs) != 1 {
		return "", "", conflict
	}
	l := logs[0]
	if l.Type != 2 || int64(l.Id) != d.Log || l.UserId != u.Id || l.TokenId != t.Id || l.ChannelId != e.ChannelID || l.ModelName != e.ModelName || int64(l.Quota) != d.Expected || int64(l.PromptTokens) != e.InputTokens+e.CacheReadTokens || int64(l.CompletionTokens) != e.OutputTokens || l.IsStream != e.IsStream || !completeTextLog(l) {
		return "", "", conflict
	}
	var fees []model.OpsFee
	if lock().Where("connection=? AND request_id=?", connection, j.ChargeID).Limit(2).Find(&fees).Error != nil || len(fees) != 1 {
		return "", "", conflict
	}
	f := fees[0]
	if f.Status != "available" || f.StationAmount == nil || f.Model != e.ModelName || f.UserID != strconv.FormatInt(userID, 10) || f.Currency != "CNY" {
		return "", "", conflict
	}
	station, err := decimal.NewFromString(*f.StationAmount)
	if err != nil || !station.Sub(decimal.NewFromInt(d.Expected*146).Shift(-7)).Abs().LessThan(decimal.New(1, -6)) {
		return "", "", conflict
	}
	if f.RefundAmount != nil {
		v, err := decimal.NewFromString(*f.RefundAmount)
		if err != nil || !v.IsZero() {
			return "", "", conflict
		}
	}
	if tier && !tierAmounts(d, price, l, e) || !tier && !validAmounts(d, price, l, e) {
		return "", "", conflict
	}
	ev := agencycontract.BillingEvent{
		FinancialChargeID: j.ChargeID, UserID: userID, Endpoint: e.Path, BusinessStatus: "success", OccurredAtMS: e.CompletedAtMs,
		StandardQuota: d.Standard, ChargedTotalQuota: d.Actual, SettlementCostQuota: d.Cost,
		CommissionableQuota: d.Actual, TheoreticalCommissionQuota: d.Actual - d.Cost,
		InputTokens: int64(l.PromptTokens), OutputTokens: e.OutputTokens, CacheReadTokens: e.CacheReadTokens,
	}
	raw, err := common.Marshal([]any{version, d, j, funding, e.ID, e.CompletedAtMs, e.StatusCode, attempt, l, ev})
	if err != nil {
		return "", "", err
	}
	preview := digest(raw)
	if approval == "" {
		return preview, "", nil
	}
	if approval != preview {
		return "", "", conflict
	}
	audit, err := common.Marshal(map[string]any{"version": version, "reviewed_at_ms": time.Now().UnixMilli(), "preview_sha256": preview, "original": d, "request_event": e.ID})
	if err != nil {
		return "", "", err
	}
	ev.BillingBasis = string(audit)
	result, err := model.AgencyCommitWalletChargeTx(tx, ev, t.Key)
	if err != nil {
		return "", "", err
	}
	if tier {
		if err = verifyTier(tx, a, t, d, result); err != nil {
			return "", "", err
		}
	} else if !result.FinancialFinal || result.PaidAllocatedQuota != 0 || result.NonpaidAllocatedQuota != d.Actual || result.DebtAllocatedQuota != 0 || result.CommissionQuota != 0 {
		return "", "", conflict
	}
	return preview, t.Key, nil
}

func completeTextLog(l model.Log) bool {
	var info struct {
		Stream *struct {
			Status string   `json:"status"`
			End    string   `json:"end_reason"`
			Error  string   `json:"end_error"`
			Count  int      `json:"error_count"`
			Errors []string `json:"errors"`
		} `json:"stream_status"`
	}
	if common.UnmarshalJsonStr(l.Other, &info) != nil {
		return false
	}
	s := info.Stream
	if !l.IsStream {
		return s == nil
	}
	return s != nil && s.Status == "ok" && s.End == "done" && s.Error == "" && s.Count == 0 && len(s.Errors) == 0
}

// Only the linear p, cr, c expressions present in the signed-off inventory
// are eligible. Never evaluate a historical time-of-day condition at replay.
var linear = regexp.MustCompile(`tier\("([a-z_]+)", p \* ([0-9.]+) \+ cr \* ([0-9.]+) \+ c \* ([0-9.]+)\)`)

func validAmounts(d item, p agencycontract.PricingSnapshot, l model.Log, e model.OpsRequestEvent) bool {
	var x struct {
		Tier       string  `json:"matched_tier"`
		Expr       string  `json:"expr_b64"`
		Image      int64   `json:"image_output"`
		Ratio      float64 `json:"model_ratio"`
		Group      float64 `json:"group_ratio"`
		Cache      float64 `json:"cache_ratio"`
		Output     float64 `json:"completion_ratio"`
		ImageRatio float64 `json:"image_ratio"`
		Cached     int64   `json:"cache_tokens"`
	}
	if common.UnmarshalJsonStr(l.Other, &x) != nil || x.Cached != e.CacheReadTokens || x.Group != float64(p.SalesBPS)/10000 || x.Image < 0 || x.Image > int64(l.PromptTokens) || p.SettlementBPS <= 0 {
		return false
	}
	var old, actual decimal.Decimal
	switch e.ModelName {
	case "qwen3.8-max":
		if x.Ratio != 0.8219178082 || x.Output != 3 || x.Cache != 1 || x.ImageRatio != 1 || x.Expr != "" {
			return false
		}
		rate := decimal.NewFromFloat(x.Ratio)
		actual = decimal.NewFromInt(int64(l.PromptTokens) + 3*e.OutputTokens).Mul(rate)
		old = actual.Add(decimal.NewFromInt(max(x.Image-e.InputTokens, 0)).Mul(rate))
	case "deepseek-v4-1-flash-1017", "deepseek-v4-pro", "deepseek-v4.1-flash":
		raw, err := base64.StdEncoding.DecodeString(x.Expr)
		if err != nil || x.Tier == "" || x.Image != 0 {
			return false
		}
		matches := 0
		for _, m := range linear.FindAllStringSubmatch(string(raw), -1) {
			if m[1] != x.Tier {
				continue
			}
			matches++
			for i, v := range []int64{e.InputTokens, e.CacheReadTokens, e.OutputTokens} {
				rate, err := decimal.NewFromString(m[i+2])
				if err != nil || !rate.IsPositive() {
					return false
				}
				actual = actual.Add(rate.Mul(decimal.NewFromInt(v)))
			}
		}
		if matches != 1 {
			return false
		}
		actual = actual.Mul(decimal.New(5, -1))
		old = actual
	default:
		return false
	}
	quota := func(n decimal.Decimal, bps int) int64 { return n.Mul(decimal.New(int64(bps), -4)).Round(0).IntPart() }
	return quota(old, p.SalesBPS) == d.Expected && quota(actual, 10000) == d.Standard && quota(actual, p.SalesBPS) == d.Actual && quota(actual, p.SettlementBPS) == d.Cost
}
