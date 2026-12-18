package model

import (
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// ProviderStatement describes one independently reviewed provider receipt.
// No HTTP handler, background scheduler or generic reservation recovery can
// select this path. Never infer a charge or refund from an HTTP status alone.
type ProviderStatement struct {
	Journal, Token, Log, Channel, Lot, Reserve, Expected, Actual int64
	Input, Output, ProviderQuota, PostedAt                       int64
	Provider, ChargeHash, RequestHash, Backup, Evidence          string
}

const observedFlashTier = `tier("base", p * 0.273972602739726 + cr * 0.00547945205479452 + c * 1.095890410958904)`

func (d ProviderStatement) flashQuota(bps int) int64 {
	// Frozen CNY 2/8 per million, no cache. One quota unit is 14.6 micro-CNY.
	return ((2*d.Input+8*d.Output)*int64(bps) + 73000) / 146000
}

// The upstream receipt is in provider units. Check the two observed weekday
// bands independently of the fixed customer quote. Reject boundary seconds.
func (d ProviderStatement) expectedProviderQuota() int64 {
	t := time.Unix(d.PostedAt, 0).In(time.FixedZone("CST", 8*3600))
	hour := t.Hour()
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday || t.Minute() < 2 {
		return -1
	}
	rate := int64(42)
	if hour >= 18 || hour < 9 || hour >= 12 && hour < 14 {
		rate = 21
	}
	return ((d.Input+4*d.Output)*rate + 50) / 100
}

// Flash statements with a confirmed zero total can include completed calls.
// Bind the receipt to both usage counters on completed calls. A disconnected
// stream can have more tokens at the provider than arrived at the gateway.
func (d ProviderStatement) flashCredit(l Log, status, end string) bool {
	if d.Provider != "uzoom" || l.ModelName != "deepseek-v4.1-flash" || d.ProviderQuota != 0 || d.Actual != 0 || d.Expected <= 0 || l.Type != LogTypeConsume || d.Input <= 0 || d.Output < 0 {
		return false
	}
	if l.IsStream && status == "error" && (end == "client_gone" || end == "timeout") {
		return d.Output > 0
	}
	complete := l.IsStream && status == "ok" && end == "done" || !l.IsStream && status == "" && end == ""
	return complete && d.Input == int64(l.PromptTokens) && d.Output == int64(l.CompletionTokens)
}

// ReviewProviderStatementTx must be called within the operator transaction.
// The approval binds both provider evidence and mutable order state. The
// current wallet balance may change independently between preview and apply.
func ReviewProviderStatementTx(tx *gorm.DB, uid int64, conn string, d ProviderStatement, approval string) (string, string, error) {
	fail := ErrAgencyChargeConflict
	for _, s := range []string{d.Backup, d.Evidence, d.RequestHash, d.ChargeHash} {
		if v, e := hex.DecodeString(s); e != nil || len(v) != 32 {
			return "", "", fail
		}
	}
	if d.Lot == 0 && (d.Journal != 0 || d.Provider != "uzoom") {
		return "", "", fail
	}
	if tx == nil || uid <= 0 || d.Journal < 0 || d.Token <= 0 || d.Log <= 0 || d.Channel <= 0 || d.Lot < 0 || d.Reserve < 0 || d.Reserve > common.MaxQuota || d.Input <= 0 || d.Input > 1000000 || d.Output < 0 || (d.Output == 0 && (d.Provider != "uzoom" || d.Journal == 0)) || d.Output > 1000000 || d.PostedAt <= 0 {
		return "", "", fail
	}
	lock := func() *gorm.DB {
		if approval != "" {
			return lockForUpdate(tx)
		}
		return tx
	}
	if d.Journal == 0 {
		return refundPreBindingTx(tx, lock, uid, conn, d, approval)
	}
	if d.Reserve == 0 || d.Lot == 0 {
		return "", "", fail
	}
	var u User
	var a AgencyFundingAccount
	var j AgencyBillingJournal
	var t Token
	if lock().Select("id,quota,used_quota,billing_mode").First(&u, uid).Error != nil || lock().Where("user_id=?", uid).Take(&a).Error != nil || lock().First(&j, d.Journal).Error != nil || lock().Where("user_id=?", uid).First(&t, d.Token).Error != nil {
		return "", "", fail
	}
	if u.BillingMode != AgencyDurableBillingMode || a.DebtQuota != 0 || a.ReconcileBlocked || int64(u.Quota) != a.NonpaidAvailable+a.PaidAvailable || !t.UnlimitedQuota || j.UserID != uid || j.TokenID == nil || *j.TokenID != d.Token || j.SegmentNo != 0 || j.TaskID != nil || j.CurrencyCode != "CNY" || j.ReversedQuota != 0 || j.CommissionQuota != 0 || j.CommissionAmountMicros != 0 || j.PaidAllocatedQuota != 0 || j.ReserveQuota != d.Reserve || j.LastError != "" || creditSHA([]byte(j.ChargeID)) != d.ChargeHash {
		return "", "", fail
	}
	var p agencycontract.PricingSnapshot
	if common.UnmarshalJsonStr(j.PricingSnapshot, &p) != nil || p.UserID != uid || p.TokenID != d.Token || p.FinancialChargeID != j.ChargeID || p.CurrencyCode != "CNY" || p.ExchangeRate != "7.3" || p.QuotaPerUnit != "500000" || !p.CommissionEligible || p.AgencyID <= 0 || p.BindingID <= 0 {
		return "", "", fail
	}
	var rows []AgencyFundingAllocation
	var lot AgencyFundingLot
	var op AgencyBillingOperation
	var prior agencycontract.BillingEvent
	if lock().Where("charge_id=?", j.ChargeID).Limit(2).Find(&rows).Error != nil || len(rows) != 1 || lock().Where("user_id=?", uid).First(&lot, d.Lot).Error != nil || lock().Where("charge_id=? AND segment_no=0 AND revision=?", j.ChargeID, j.Revision).Take(&op).Error != nil || common.UnmarshalJsonStr(op.CommittedResult, &prior) != nil {
		return "", "", fail
	}
	r := rows[0]
	if r.UserID != uid || r.LotID != d.Lot || r.RevokedNonpaid != 0 || r.RevokedReservedDebt != 0 || r.DebtConsumed != 0 || r.Reserved != 0 || r.Reversed != 0 || lot.ExpiresAt != 0 || lot.BonusRevoked != 0 || lot.PaidRevoked != 0 || prior.SchemaVersion != agencycontract.SchemaVersion || prior.UserID != uid || prior.FinancialChargeID != j.ChargeID || prior.EventID == "" || prior.JournalRevision != j.Revision || prior.ChargedTotalQuota != j.ChargedTotalQuota || prior.CommissionQuota != 0 || len(prior.CommissionSplits) != 0 {
		return "", "", fail
	}
	for _, m := range []any{&DomesticCommissionClaim{}, &DomesticCommissionPlan{}} {
		if z := lock().Select("charge_id").Where("charge_id=?", j.ChargeID).Limit(1).Find(m); z.Error != nil || z.RowsAffected != 0 {
			return "", "", fail
		}
	}
	var l Log
	var fees []OpsFee
	if lock().Where("request_id=? AND user_id=? AND token_id=? AND channel_id=?", j.ChargeID, uid, d.Token, d.Channel).First(&l, d.Log).Error != nil || l.UpstreamRequestId == "" || creditSHA([]byte(l.UpstreamRequestId)) != d.RequestHash || l.ModelName != p.OriginModelName || d.PostedAt < l.CreatedAt-90 || d.PostedAt > l.CreatedAt+90 || int64(l.Quota) != d.Expected || lock().Where("connection=? AND request_id=?", conn, j.ChargeID).Limit(2).Find(&fees).Error != nil {
		return "", "", fail
	}
	sid := "provider-" + d.ChargeHash[:48]
	for _, cond := range []struct {
		key string
		val any
	}{{"request_id", j.ChargeID}, {"upstream_request_id", l.UpstreamRequestId}, {"request_id", sid}} {
		var others []Log
		if lock().Select("id").Where(cond.key+"=? AND type IN ? AND id<>?", cond.val, []int{LogTypeConsume, LogTypeRefund}, d.Log).Limit(1).Find(&others).Error != nil || len(others) != 0 {
			return "", "", fail
		}
	}
	var x struct {
		Stream struct {
			Status string `json:"status"`
			End    string `json:"end_reason"`
		} `json:"stream_status"`
		Expr   string `json:"expr_b64"`
		Cached int    `json:"cache_tokens"`
	}
	if common.UnmarshalJsonStr(l.Other, &x) != nil {
		return "", "", fail
	}
	flash := d.flashCredit(l, x.Stream.Status, x.Stream.End)
	if !l.IsStream && !flash {
		return "", "", fail
	}
	cancel := j.Status == "cancelled"
	refund := d.Provider == "uzoom"
	if cancel {
		if refund || l.Type != LogTypeError || len(fees) != 0 || d.Expected != 0 || j.Revision != 2 || j.BusinessStatus != "cancelled" || prior.BusinessStatus != "cancelled" || op.Operation != "finalize" || r.Released != d.Reserve || r.NonpaidConsumed != 0 || j.ChargedTotalQuota != 0 || a.NonpaidAvailable < d.Actual {
			return "", "", fail
		}
	} else {
		if l.Type != LogTypeConsume || (!flash && (x.Stream.Status != "error" || x.Stream.End != "client_gone")) || len(fees) != 1 || d.Expected <= 0 || d.Expected > common.MaxQuota {
			return "", "", fail
		}
		f := fees[0]
		if f.Model != l.ModelName || f.UserID != strconv.FormatInt(uid, 10) || f.Currency != "CNY" || f.Status != "available" || f.StationAmount == nil || f.RefundAmount != nil {
			return "", "", fail
		}
		v, err := decimal.NewFromString(*f.StationAmount)
		if err != nil || v.Sub(decimal.New(d.Expected*146, -7)).Abs().GreaterThan(decimal.New(1, -6)) {
			return "", "", fail
		}
	}
	if !refund && !cancel {
		var purchase AgencyTopupFact
		if lock().Where("source_operation_id=? AND user_id=?", lot.SourceID, uid).Take(&purchase).Error != nil || purchase.PaymentStatus != "success" || purchase.FundingSource != "payment_self" || purchase.PaidQuota != lot.PaidInitial || lot.PaidInitial != lot.PaidConsumed+lot.PaidAvailable {
			return "", "", fail
		}
	}
	if refund || cancel {
		if refund && lot.SourceKind == "admin_adjustment" {
			var fact AgencyTopupFact
			if lot.PaidInitial != 0 || lot.CompletionSource != "quota_adjustment" || lot.BonusInitial != lot.BonusAvailable+lot.BonusConsumed+lot.BonusReserved || lot.BonusExpired != 0 || lot.BonusDebtRepaid != 0 || lot.ActorUserID <= 0 || lock().Where("source_operation_id=? AND user_id=?", lot.SourceID, uid).Take(&fact).Error != nil || fact.FundingSource != lot.SourceKind || fact.SourceID != lot.SourceID || fact.PaymentStatus != "success" || fact.InitiatedByUserID != lot.ActorUserID || fact.BonusQuota != lot.BonusInitial || fact.CreditedQuota != lot.BonusInitial || fact.PaidQuota != 0 || fact.RefundedQuota != 0 || fact.ExpiredQuota != 0 {
				return "", "", fail
			}
		} else if lot.SourceKind != "provisioning_opening" {
			return "", "", fail
		}
		if flash {
			if p.SettlementBPS != 5000 || (p.SalesBPS != 5000 && p.SalesBPS != 7000) || lot.PaidInitial != 0 || r.NonpaidConsumed != d.Expected {
				return "", "", fail
			}
		} else if a.PaidAvailable != 0 || p.SalesBPS != 7000 {
			return "", "", fail
		}
		if lot.BonusConsumed < r.NonpaidConsumed || r.Consumed != 0 || len(p.Hierarchy) > 1 {
			return "", "", fail
		}
	}
	if refund {
		if d.ProviderQuota != 0 || d.Actual != 0 || (!flash && (l.ModelName != "deepseek-v4-pro" || d.Output <= 0)) || j.Status != "finalized" || j.BusinessStatus != "success" || j.Revision != 2 || op.Operation != "finalize" || j.ChargedTotalQuota != d.Expected || prior.NonpaidAllocatedQuota != d.Expected || r.NonpaidConsumed != d.Expected || r.Released != d.Reserve-d.Expected || int64(t.UsedQuota) < d.Expected || int64(u.UsedQuota) < d.Expected {
			return "", "", fail
		}
	} else {
		if d.Provider != "locopal" || l.ModelName != "deepseek-v4-1-flash-1017" || d.ProviderQuota != d.expectedProviderQuota() || d.ProviderQuota <= 0 || d.Actual != d.flashQuota(p.SalesBPS) || d.Actual <= d.Expected || p.SettlementBPS <= 0 || p.SettlementBPS > p.SalesBPS {
			return "", "", fail
		}
		if cancel {
			if p.SettlementBPS != 4700 || lot.BonusAvailable < d.Actual {
				return "", "", fail
			}
		} else if j.Status != "reserved" || j.BusinessStatus != "pending" || j.Revision != 1 || op.Operation != "reserve" || j.ChargedTotalQuota != 0 || d.Actual >= d.Reserve || r.Consumed != d.Reserve || r.Released != 0 || r.NonpaidConsumed != 0 || a.NonpaidAvailable != 0 || lot.SourceKind != "payment_self" || lot.PaidConsumed < d.Reserve || lot.SourceSnapshotJSON == "" || lot.SourceSnapshotJSON != r.SourceSnapshotJSON || len(p.Hierarchy) != 2 || p.SalesBPS != 5200 || p.SettlementBPS != 5200 || p.Hierarchy[0].CostBPS != 4700 || x.Cached != 0 || x.Expr != base64.StdEncoding.EncodeToString([]byte(observedFlashTier)) || d.Input < int64(l.PromptTokens) || d.Output < int64(l.CompletionTokens) {
			return "", "", fail
		}
	}
	raw, err := common.Marshal([]any{"provider-statement-v1", conn, d, j, r, op, l, fees})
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
	audit, err := common.Marshal(map[string]any{"version": "provider-statement-v1", "preview_sha256": hash, "receipt": d, "original_event": prior.EventID})
	if err != nil {
		return "", "", err
	}
	return applyProviderTx(tx, d, hash, sid, string(audit), u, a, t, j, p, l, prior)
}

func applyProviderTx(tx *gorm.DB, d ProviderStatement, hash, sid, audit string, u User, a AgencyFundingAccount, t Token, j AgencyBillingJournal, p agencycontract.PricingSnapshot, l Log, prior agencycontract.BillingEvent) (string, string, error) {
	fail := ErrAgencyChargeConflict
	delta := d.Actual - d.Expected
	now := time.Now()
	kind := LogTypeConsume
	direction := LogQuotaDebit
	text := "文本计费补正：按上游同号用量及原销售价结算"
	in, out := d.Input, d.Output
	other := map[string]any{"reason": "provider_statement_v1", "request_id": sid, "original_request_id": j.ChargeID, "review_sha256": hash, "quota_per_unit": 500000, "cny_per_usd": 7.3}
	if d.Provider == "uzoom" {
		if err := AdjustAgencyChargeTx(tx, u.Id, int(delta), j.ChargeID, 0); err != nil {
			return "", "", err
		}
		if err := agencyAdjustAcceptedTokenTx(tx, d.Token, t.Key, delta); err != nil {
			return "", "", err
		}
		var after AgencyFundingAccount
		if tx.Where("user_id=?", j.UserID).Take(&after).Error != nil || after.MoneySeq != a.MoneySeq+1 || after.NonpaidAvailable != a.NonpaidAvailable-delta || after.PaidAvailable != a.PaidAvailable || after.DebtQuota != 0 {
			return "", "", fail
		}
		// The release has its own ledger entry. Supersede the v1 invoice with
		// a zero-money reversal event, never a second wallet movement.
		ev := prior
		ev.OriginalEventID = prior.EventID
		ev.EventID = ""
		ev.OperationID = ""
		ev.OccurredAtMS = now.UnixMilli()
		ev.BillingBasis = audit
		ev.EventType = "agency.billing_reversed"
		ev.BillingStatus = "reversed"
		ev.BusinessStatus = "refunded"
		ev.StandardQuota = 0
		ev.SettlementCostQuota = 0
		ev.TheoreticalCommissionQuota = 0
		j.Status = "reversed"
		j.ReversedQuota = d.Expected
		if err := writeAgencyJournalEventTx(tx, &j, &ev, "reverse", hash, after); err != nil {
			return "", "", err
		}
		other["request_id"] = j.ChargeID
		kind = LogTypeRefund
		direction = LogQuotaCredit
		sid = j.ChargeID
		in, out = 0, 0
		text = "上游账单确认零扣费，原路全额退回"
	} else {
		target := j.ChargeID
		if j.Status == "cancelled" {
			// The cancellation and the original error remain immutable. Use a
			// deterministic linked journal; retries must never create another one.
			target = sid
			var n int64
			if tx.Model(&AgencyBillingJournal{}).Where("charge_id=?", target).Count(&n).Error != nil || n != 0 {
				return "", "", fail
			}
			linked, err := acceptAgencyJournalTx(tx, u.Id, t.Id, target, &p)
			if err != nil {
				return "", "", err
			}
			if err = recordAgencyReservationTx(tx, linked, &p, 0, a); err != nil {
				return "", "", err
			}
		} else {
			in -= int64(l.PromptTokens)
			out -= int64(l.CompletionTokens)
		}
		cost := d.flashQuota(p.SettlementBPS)
		ev := agencycontract.BillingEvent{FinancialChargeID: target, UserID: j.UserID, BusinessStatus: "success", BillingBasis: audit, StandardQuota: d.flashQuota(10000), SettlementCostQuota: cost, TheoreticalCommissionQuota: d.Actual - cost, ChargedTotalQuota: d.Actual, CommissionableQuota: d.Actual, InputTokens: d.Input, OutputTokens: d.Output}
		res, err := AgencyCommitWalletChargeTx(tx, ev, t.Key)
		if err != nil {
			return "", "", err
		}
		if !res.FinancialFinal || res.ChargedTotalQuota != d.Actual || res.DebtAllocatedQuota != 0 {
			return "", "", fail
		}
		if j.Status == "cancelled" {
			if res.NonpaidAllocatedQuota != d.Actual || res.CommissionQuota != 0 {
				return "", "", fail
			}
		} else if res.PaidAllocatedQuota != d.Actual || len(res.CommissionSplits) != 2 || agencycontract.ValidateCommissionSplits(res) != nil {
			return "", "", fail
		}
		other["group_ratio"] = float64(p.SalesBPS) / 10000
		other["billing_mode"] = "tiered_expr"
		other["matched_tier"] = "base"
		other["expr_b64"] = base64.StdEncoding.EncodeToString([]byte(observedFlashTier))
		other["agency_sales_bps"] = p.SalesBPS
		other["agency_settlement_bps"] = p.SettlementBPS
	}
	var after AgencyFundingAccount
	var wallet User
	var token Token
	var alloc []AgencyFundingAllocation
	paid, bonus := int64(0), -delta
	target := j.ChargeID
	if j.Status == "reserved" {
		paid, bonus = d.Reserve-d.Actual, 0
	}
	if j.Status == "cancelled" {
		target = sid
	}
	if tx.Where("user_id=?", j.UserID).Take(&after).Error != nil || tx.Select("id,quota").First(&wallet, u.Id).Error != nil || tx.First(&token, t.Id).Error != nil || after.PaidAvailable != a.PaidAvailable+paid || after.NonpaidAvailable != a.NonpaidAvailable+bonus || after.DebtQuota != 0 || int64(wallet.Quota-u.Quota) != paid+bonus || int64(t.UsedQuota-token.UsedQuota) != paid+bonus || int64(token.RemainQuota-t.RemainQuota) != paid+bonus || tx.Where("charge_id=?", target).Limit(2).Find(&alloc).Error != nil || len(alloc) != 1 || alloc[0].LotID != d.Lot || alloc[0].Consumed+alloc[0].NonpaidConsumed != d.Actual {
		return "", "", fail
	}
	for _, row := range []struct {
		m  any
		id int
	}{{&User{}, u.Id}, {&Channel{}, l.ChannelId}} {
		z := tx.Model(row.m).Where("id=? AND used_quota>=?", row.id, -delta).UpdateColumn("used_quota", gorm.Expr("used_quota+?", delta))
		if z.Error != nil || z.RowsAffected != 1 {
			return "", "", fail
		}
	}
	other["quota_direction"] = direction
	encoded, err := common.Marshal(other)
	if err != nil {
		return "", "", err
	}
	if delta < 0 {
		delta = -delta
	}
	entry := Log{UserId: u.Id, Username: l.Username, Type: kind, CreatedAt: now.Unix(), Content: text, RequestId: sid, UpstreamRequestId: l.UpstreamRequestId, ChannelId: l.ChannelId, ModelName: l.ModelName, TokenId: l.TokenId, TokenName: l.TokenName, Group: l.Group, Quota: int(delta), PromptTokens: int(in), CompletionTokens: int(out), Other: string(encoded)}
	if err = tx.Create(&entry).Error; err != nil {
		return "", "", err
	}
	return hash, t.Key, nil
}
