package model

import (
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// refundPreBindingTx restores only verified legacy bonus consumption. There is
// no agency charge to reverse. Do not alter the opening lot, invent a paid
// recharge, or attribute that pre-binding sale to the current distributor.
func refundPreBindingTx(tx *gorm.DB, lock func() *gorm.DB, uid int64, conn string, d ProviderStatement, approval string) (string, string, error) {
	fail := ErrAgencyChargeConflict
	if d.Provider != "uzoom" || d.ProviderQuota != 0 || d.Actual != 0 || d.Reserve != 0 || d.Expected <= 0 || d.Expected > common.MaxQuota {
		return "", "", fail
	}
	var u User
	var a AgencyFundingAccount
	var t Token
	var lot AgencyFundingLot
	var l Log
	if lock().Select("id,quota,used_quota,billing_mode").First(&u, uid).Error != nil || lock().Where("user_id=?", uid).First(&t, d.Token).Error != nil || lock().Where("user_id=? AND token_id=? AND channel_id=?", uid, d.Token, d.Channel).First(&l, d.Log).Error != nil {
		return "", "", fail
	}
	legacy := u.BillingMode == "legacy" && d.Lot == 0
	if legacy {
		if !t.UnlimitedQuota || int64(u.UsedQuota) < d.Expected || int64(t.UsedQuota) < d.Expected || int64(u.Quota) < 0 || int64(u.Quota) > common.MaxWalletQuota-d.Expected || l.ModelName != "deepseek-v4.1-flash" {
			return "", "", fail
		}
		for _, record := range []any{&AgencyFundingAccount{}, &AgencyFundingLot{}, &CNWalletBinding{}, &CNWalletValueAccount{}, &CNDirectWallet{}, &CNWalletLifecycle{}} {
			var count int64
			if err := tx.Model(record).Where("user_id=?", uid).Count(&count).Error; err != nil || count != 0 {
				return "", "", fail
			}
		}
	} else {
		if d.Lot <= 0 || lock().Where("user_id=?", uid).Take(&a).Error != nil || lock().Where("user_id=?", uid).First(&lot, d.Lot).Error != nil {
			return "", "", fail
		}
		var ledger AgencyFundingLedger
		if lock().Where("user_id=? AND money_seq=1 AND lot_id=? AND source_kind=?", uid, d.Lot, "provisioning_opening").Take(&ledger).Error != nil || ledger.NonpaidDelta != lot.BonusInitial || ledger.NonpaidAfter != lot.BonusInitial || ledger.PaidAfter != 0 || ledger.DebtAfter != 0 {
			return "", "", fail
		}
		var opening struct {
			Basis                      string
			Quota, Paid, Nonpaid, Debt int64
			PaidConsumed               int64 `json:"paid_consumed"`
		}
		if u.BillingMode != AgencyDurableBillingMode || int64(u.Quota) != a.NonpaidAvailable || a.PaidAvailable != 0 || a.DebtQuota != 0 || a.ReconcileBlocked || !t.UnlimitedQuota || int64(u.UsedQuota) < d.Expected || int64(t.UsedQuota) < d.Expected || common.UnmarshalJsonStr(a.OpeningSnapshot, &opening) != nil || opening.Basis != "verified_topup_legacy_reconstruction_v1" || opening.Paid != 0 || opening.PaidConsumed != 0 || opening.Debt != 0 || opening.Quota != opening.Nonpaid || opening.Nonpaid <= 0 || lot.SourceKind != "provisioning_opening" || lot.MoneySeq != 1 || lot.BonusInitial != opening.Nonpaid || lot.BonusRevoked != 0 || lot.ExpiresAt != 0 || lot.CreatedAt <= l.CreatedAt {
			return "", "", fail
		}
	}
	var meta struct {
		Billing string `json:"billing_source"`
		Stream  struct {
			Status string
			End    string `json:"end_reason"`
		} `json:"stream_status"`
	}
	if l.RequestId == "" || l.UpstreamRequestId == "" || l.Type != LogTypeConsume || (l.ModelName != "deepseek-v4-pro" && l.ModelName != "deepseek-v4.1-flash") || !l.IsStream || int64(l.Quota) != d.Expected || creditSHA([]byte(l.RequestId)) != d.ChargeHash || creditSHA([]byte(l.UpstreamRequestId)) != d.RequestHash || d.PostedAt < l.CreatedAt-90 || d.PostedAt > l.CreatedAt+90 || common.UnmarshalJsonStr(l.Other, &meta) != nil || meta.Billing != "wallet" || meta.Stream.Status != "error" || meta.Stream.End != "client_gone" {
		return "", "", fail
	}
	source := "provider-" + d.ChargeHash
	for _, m := range []any{&AgencyBillingJournal{}, &AgencyFundingAllocation{}, &DomesticCommissionClaim{}, &DomesticCommissionPlan{}} {
		if z := lock().Select("charge_id").Where("charge_id=?", l.RequestId).Limit(1).Find(m); z.Error != nil || z.RowsAffected != 0 {
			return "", "", fail
		}
	}
	var n int64
	if tx.Model(&CNDirectWallet{}).Where("request_id=?", l.RequestId).Count(&n).Error != nil || n != 0 || tx.Model(&CNWalletLifecycle{}).Where("request_id=?", l.RequestId).Count(&n).Error != nil || n != 0 || tx.Model(&AgencyFundingLot{}).Where("user_id=? AND source_id=?", uid, source).Count(&n).Error != nil || n != 0 || tx.Model(&Log{}).Where("(request_id=? OR upstream_request_id=?) AND id<>? AND type IN ?", l.RequestId, l.UpstreamRequestId, l.Id, []int{LogTypeConsume, LogTypeRefund}).Count(&n).Error != nil || n != 0 {
		return "", "", fail
	}
	var f OpsFee
	if lock().Where("connection=? AND request_id=?", conn, l.RequestId).Take(&f).Error != nil || f.Currency != "CNY" || f.Model != l.ModelName || f.UserID != strconv.FormatInt(uid, 10) || f.Status != "available" || f.StationAmount == nil || f.RefundAmount != nil {
		return "", "", fail
	}
	v, err := decimal.NewFromString(*f.StationAmount)
	if err != nil || v.Sub(decimal.New(d.Expected*146, -7)).Abs().GreaterThan(decimal.New(1, -6)) {
		return "", "", fail
	}
	raw, err := common.Marshal([]any{"provider-prebinding-v1", conn, uid, d, l, f, a.OpeningSnapshot, lot.CreatedAt})
	if err != nil {
		return "", "", err
	}
	hash := creditSHA(raw)
	if approval == "" {
		return hash, "", nil
	}
	if approval != hash {
		return "", "", fail
	}
	if legacy {
		if err = AdjustAgencyChargeTx(tx, u.Id, -int(d.Expected), l.RequestId, 0); err != nil {
			return "", "", err
		}
	} else if err = ApplyAgencyQuotaDeltaWithSourceTx(tx, uid, d.Expected, "other_grant", source); err != nil {
		return "", "", err
	}
	if err = agencyAdjustAcceptedTokenTx(tx, d.Token, t.Key, -d.Expected); err != nil {
		return "", "", err
	}
	for _, x := range []struct {
		m  any
		id int
	}{{&User{}, u.Id}, {&Channel{}, l.ChannelId}} {
		if z := tx.Model(x.m).Where("id=? AND used_quota>=?", x.id, d.Expected).UpdateColumn("used_quota", gorm.Expr("used_quota-?", d.Expected)); z.Error != nil || z.RowsAffected != 1 {
			return "", "", fail
		}
	}
	var after AgencyFundingAccount
	var credit AgencyFundingLot
	var wallet User
	var token Token
	if legacy {
		if tx.Select("id,quota,used_quota").First(&wallet, u.Id).Error != nil || wallet.Quota-u.Quota != int(d.Expected) || u.UsedQuota-wallet.UsedQuota != int(d.Expected) || tx.First(&token, t.Id).Error != nil || int64(t.UsedQuota-token.UsedQuota) != d.Expected || int64(token.RemainQuota-t.RemainQuota) != d.Expected {
			return "", "", fail
		}
	} else if tx.Where("user_id=?", uid).Take(&after).Error != nil || after.MoneySeq != a.MoneySeq+1 || after.NonpaidAvailable != a.NonpaidAvailable+d.Expected || after.PaidAvailable != 0 || after.DebtQuota != 0 || tx.Where("user_id=? AND source_id=?", uid, source).Take(&credit).Error != nil || credit.BonusAvailable != d.Expected || credit.PaidInitial != 0 || tx.Select("id,quota,used_quota").First(&wallet, uid).Error != nil || int64(wallet.Quota) != after.NonpaidAvailable || int64(u.UsedQuota-wallet.UsedQuota) != d.Expected || tx.First(&token, d.Token).Error != nil || int64(t.UsedQuota-token.UsedQuota) != d.Expected || int64(token.RemainQuota-t.RemainQuota) != d.Expected {
		return "", "", fail
	}
	text := "上游账单确认零扣费，退回迁移前消费的赠送额度"
	fields := map[string]any{"reason": "provider_statement_v1", "request_id": l.RequestId, "original_request_id": l.RequestId, "review_sha256": hash, "quota_direction": LogQuotaCredit, "quota_per_unit": 500000, "cny_per_usd": 7.3, "evidence_sha256": d.Evidence, "credit_lot": credit.ID}
	if legacy {
		text = "上游账单确认零扣费，退回原钱包额度"
		delete(fields, "credit_lot")
		fields["original_wallet"] = "legacy"
	}
	other, err := common.Marshal(fields)
	if err != nil {
		return "", "", err
	}
	entry := Log{UserId: u.Id, Username: l.Username, Type: LogTypeRefund, CreatedAt: time.Now().Unix(), Content: text, RequestId: l.RequestId, UpstreamRequestId: l.UpstreamRequestId, ChannelId: l.ChannelId, ModelName: l.ModelName, TokenId: l.TokenId, TokenName: l.TokenName, Group: l.Group, Quota: int(d.Expected), Other: string(other)}
	if err = tx.Create(&entry).Error; err != nil {
		return "", "", err
	}
	return hash, t.Key, nil
}
