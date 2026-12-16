//go:build video_recovery

package model

import (
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// VideoRecovery is an externally reconciled receipt, not a price override.
// Only the offline command builds this file. The ordinary correction API
// continues to be projection-only and has no path to the debit below.
type VideoRecovery struct {
	Task, UID, Log, Refund int
	Charge, Model, Up      string
	Tokens, Quota, Hold    int64
}

const RecoveryReason = "Dengjia: restore incorrectly released video usage at frozen 720p sale rate (20261216)"

// RecoverReleasedVideoTx runs inside the caller's bounded transaction. Never
// move a released bonus to a paid lot or create debt to fund a correction.
func RecoverReleasedVideoTx(tx *gorm.DB, p VideoRecovery, apply bool) (string, error) {
	fail := func(s string) (string, error) { return "", fmt.Errorf("task %d: %s", p.Task, s) }
	if p.Quota <= 0 || p.Tokens <= 0 || p.Hold <= 0 || p.Charge == "" || p.Log == p.Refund {
		return fail("bad receipt")
	}
	var t Task
	if err := lockForUpdate(tx).First(&t, p.Task).Error; err != nil {
		return "", err
	}
	if t.UserId != p.UID || t.Status != TaskStatusSuccess || t.ChannelId != 47 || t.Platform != "doubao" || t.CNBillingKey != "" || t.OpsUsagePending || t.BillingReconciliationPending || t.PrivateData.BillingSource != "wallet" || t.PrivateData.BillingContext == nil || t.PrivateData.BillingContext.AgencyChargeID != p.Charge {
		return fail("task identity")
	}
	var output struct {
		Status, Resolution string
		Usage              struct {
			Tokens int64 `json:"completion_tokens"`
		}
	}
	if err := common.Unmarshal(t.Data, &output); err != nil || output.Status != "succeeded" || output.Resolution != "720p" || output.Usage.Tokens != p.Tokens {
		return fail("provider receipt")
	}
	var u User
	if err := AgencyLockForUpdate(tx).Select("id,status,billing_mode,quota,used_quota").First(&u, p.UID).Error; err != nil {
		return "", err
	}
	if u.BillingMode != AgencyDurableBillingMode || u.Status != common.UserStatusEnabled {
		return fail("wallet mode")
	}
	var a AgencyFundingAccount
	if err := AgencyLockForUpdate(tx).Where("user_id=?", p.UID).First(&a).Error; err != nil {
		return "", err
	}
	var locked AgencyBillingJournal
	if err := AgencyLockForUpdate(tx).Where("charge_id=? AND segment_no=0", p.Charge).First(&locked).Error; err != nil {
		return "", err
	}
	j, b, s, err := agencyTaskFrozenBasis(tx, &t)
	if err != nil {
		return "", err
	}
	if j.TaskID == nil || *j.TaskID != int64(p.Task) || j.Status != "finalized" || j.BusinessStatus != "success" || j.ReversedQuota != 0 || j.ReserveQuota != p.Hold || j.CommissionQuota != 0 || j.CommissionAmountMicros != 0 || j.PaidAllocatedQuota != 0 || s.OriginModelName != p.Model || s.CurrencyCode != "CNY" || s.ExchangeRate != "7.3" || s.QuotaPerUnit != "500000" || len(s.Hierarchy) != 1 || !s.CommissionEligible || agencyFundingRuleVersion(&s) != agencycontract.FundingRuleVersionV2 || b.ProviderBilling != nil || b.ComponentBilling {
		return fail("journal or snapshot")
	}
	var bind AgencyActiveUserBinding
	if err = AgencyLockForUpdate(tx).Where("user_id=? AND agency_id=? AND binding_id=?", p.UID, s.AgencyID, s.BindingID).First(&bind).Error; err != nil {
		return "", err
	}
	var token Token
	if err = AgencyLockForUpdate(tx).Select("id,user_id,status,unlimited_quota,key").Where("id=? AND user_id=?", s.TokenID, p.UID).First(&token).Error; err != nil {
		return "", err
	}
	if !token.UnlimitedQuota || token.Status != common.TokenStatusEnabled {
		return fail("token state")
	}
	n := p.Tokens
	if err = resolveAgencyTaskExpression(&t, &b, s, &n, map[string]any{"tokens": n, "resolution": "720p"}); err != nil {
		return "", err
	}
	rebuilt, err := AgencyTaskFinalCharge(b, s, n, false)
	if err != nil {
		return "", err
	}
	if rebuilt.ChargedTotalQuota != p.Quota || b.Mode != "tiered_expr" || t.PrivateData.BillingContext.TieredSnapshot.UsageFacts["video_input"] != "none" {
		return fail("price mismatch")
	}
	var logs []Log
	if err = tx.Where("id IN ? AND user_id=? AND channel_id=47 AND token_id=? AND model_name=?", []int{p.Log, p.Refund}, p.UID, s.TokenID, p.Model).Order("id").Find(&logs).Error; err != nil {
		return "", err
	}
	if len(logs) != 2 || logs[0].Id != p.Log || logs[0].RequestId != p.Charge || logs[0].Type != LogTypeConsume || logs[1].Type != LogTypeRefund {
		return fail("log identity")
	}
	for i, l := range logs {
		var x struct {
			Task   string `json:"task_id"`
			Stage  string `json:"settlement_stage"`
			Actual *int64 `json:"actual_quota"`
			Pre    int64  `json:"pre_consumed_quota"`
		}
		if err = common.UnmarshalJsonStr(l.Other, &x); err != nil || int64(l.Quota) != p.Hold || x.Task != t.TaskID || (i == 0 && x.Stage != "preconsume") || (i == 1 && (x.Stage != "settle" || x.Actual == nil || *x.Actual != 0 || x.Pre != p.Hold)) {
			return fail("refund evidence")
		}
	}
	var count int64
	settleID := "video-recovery-" + p.Charge
	var settled []Log
	if err = tx.Where("request_id=?", settleID).Find(&settled).Error; err != nil {
		return "", err
	}
	if err = tx.Model(&AgencyBillingCorrection{}).Where("charge_id=?", p.Charge).Count(&count).Error; err != nil {
		return "", err
	}
	totals, err := agencyChargeAllocationTotalsTx(tx, j.UserID, p.Charge)
	if err != nil {
		return "", err
	}
	if count == 1 && j.Revision == 3 && j.ChargedTotalQuota == p.Quota && int64(t.Quota) == p.Quota && totals == [3]int64{0, p.Quota, 0} {
		if len(settled) != 1 || int64(settled[0].Quota) != p.Quota || settled[0].UserId != p.UID || settled[0].Type != LogTypeConsume {
			return fail("incomplete replay")
		}
		var prior AgencyBillingCorrection
		if err = tx.Where("charge_id=? AND corrected_charged_total_quota=? AND reason=? AND event_id=?", p.Charge, p.Quota, RecoveryReason, t.PrivateData.BillingContext.AgencyBillingEventID).First(&prior).Error; err != nil {
			return "", err
		}
		return "applied", nil
	}
	if len(settled) != 0 || count != 0 || totals != [3]int64{} || t.Quota != 0 || j.Revision != 2 || j.ChargedTotalQuota != 0 {
		return fail("already changed")
	}
	var orig []AgencyFundingAllocation
	if err = tx.Where("charge_id=?", p.Charge).Find(&orig).Error; err != nil {
		return "", err
	}
	if len(orig) != 1 || orig[0].Released != p.Hold || orig[0].UserID != j.UserID || orig[0].Reversed != 0 {
		return fail("allocation")
	}
	if a.ReconcileBlocked || a.DebtQuota != 0 || int64(u.Quota) != a.NonpaidAvailable+a.PaidAvailable || orig[0].LotID <= 0 {
		return "unreconciled", nil
	}
	if int64(u.Quota) < p.Quota || a.NonpaidAvailable < p.Quota || int64(u.UsedQuota)+p.Quota > int64(common.MaxQuota) {
		return fail("balance")
	}
	var lot AgencyFundingLot
	if err = AgencyLockForUpdate(tx).Where("id=? AND user_id=?", orig[0].LotID, j.UserID).First(&lot).Error; err != nil {
		return "", err
	}
	if lot.SourceKind != "admin_adjustment" || lot.BonusAvailable < p.Quota || lot.ExpiresAt != 0 {
		return fail("original grant unavailable")
	}
	var fact AgencyUsageFact
	if err = tx.Where("financial_charge_id=? AND user_id=?", p.Charge, p.UID).First(&fact).Error; err != nil {
		return "", err
	}
	if fact.EventID != t.PrivateData.BillingContext.AgencyBillingEventID || fact.ChargedQuota != 0 || fact.BusinessStatus != "success" {
		return fail("usage projection")
	}
	for _, test := range []struct {
		table, where string
		arg          any
	}{{"agency_hub_commission_ledger", "event_id=?", fact.EventID}, {"agency_hub_domestic_commission_claims", "charge_id=?", p.Charge}, {"task_billing_reconciliations", "task_id=?", p.Task}} {
		if err = tx.Table(test.table).Where(test.where, test.arg).Count(&count).Error; err != nil {
			return "", err
		}
		if count != 0 {
			return fail("dependent receipt")
		}
	}
	if !apply {
		return "ready", nil
	}
	if common.RDB != nil {
		if token.Key == "" {
			return fail("token cache identity")
		}
		if err = invalidateTokenCacheForMutation(token.Key); err != nil {
			return "", err
		}
	}
	if err = adjustAgencyChargeTxWithRule(tx, p.UID, int(p.Quota), p.Charge, p.Quota, agencyFundingRuleVersion(&s)); err != nil {
		return "", err
	}
	plan, err := agencyChargeCorrectionPlanTx(tx, &j, p.Quota)
	if err != nil {
		return "", err
	}
	e := plan.Event
	if e.NonpaidAllocatedQuota != p.Quota || e.PaidAllocatedQuota != 0 || e.DebtAllocatedQuota != 0 || e.CommissionAmountMicros != 0 || e.OriginalEventID != fact.EventID || plan.Previous.ChargedTotalQuota != 0 || !e.CommissionEligible {
		return fail("non-bonus source or changed receipt")
	}
	var after AgencyFundingAccount
	if err = tx.Where("user_id=?", p.UID).First(&after).Error; err != nil {
		return "", err
	}
	if after.PaidAvailable != a.PaidAvailable || after.NonpaidAvailable != a.NonpaidAvailable-p.Quota || after.DebtQuota != 0 || after.MoneySeq != a.MoneySeq+1 {
		return fail("funding delta")
	}
	if err = tx.Model(&AgencyFundingAllocation{}).Where("charge_id=? AND lot_id=? AND nonpaid_consumed=?", p.Charge, lot.ID, p.Quota).Count(&count).Error; err != nil || count != 1 {
		return fail("funding lot changed")
	}
	if err = agencyAdjustAcceptedTokenTx(tx, s.TokenID, token.Key, p.Quota); err != nil {
		return "", err
	}
	e.StandardQuota, e.SettlementCostQuota, e.TheoreticalCommissionQuota = rebuilt.StandardQuota, rebuilt.SettlementCostQuota, rebuilt.TheoreticalCommissionQuota
	e.BillingBasis, e.OutputTokens = rebuilt.BillingBasis, n
	j.BillingBasis, j.ChargedTotalQuota, j.CommissionableQuota = e.BillingBasis, e.ChargedTotalQuota, e.CommissionableQuota
	j.SettlementCostQuota, j.TheoreticalCommissionQuota = e.SettlementCostQuota, e.TheoreticalCommissionQuota
	digest, err := agencyOperationInputHash(e)
	if err != nil {
		return "", err
	}
	if err = writeAgencyJournalEventTx(tx, &j, &e, "correct", digest, a); err != nil {
		return "", err
	}
	audit := AgencyBillingCorrection{ChargeID: p.Charge, UserID: j.UserID, TaskID: j.TaskID, OriginalEventID: fact.EventID, CorrectedChargedTotalQuota: p.Quota, EventID: e.EventID, OperationID: e.OperationID, JournalRevision: e.JournalRevision, Reason: RecoveryReason, CreatedAtMS: time.Now().UnixMilli()}
	if err = tx.Create(&audit).Error; err != nil {
		return "", err
	}
	// Patch only settlement fields, preserving unknown plugin fields and all original receipts.
	usage, err := common.Marshal(t.PrivateData.BillingContext.TieredSnapshot.UsageFacts)
	if err != nil {
		return "", err
	}
	patch := gorm.Expr(`jsonb_set(jsonb_set(jsonb_set(jsonb_set(private_data::jsonb,'{settled_tokens}',to_jsonb(?::bigint)),'{billing_context,agency_standard_quota}',to_jsonb(?::bigint)),'{billing_context,agency_billing_event_id}',to_jsonb(?::text)),'{billing_context,tiered_snapshot,usage_facts}',?::jsonb)::json`, n, e.StandardQuota, e.EventID, string(usage))
	for _, res := range []*gorm.DB{tx.Model(&Task{}).Where("id=? and quota=0", p.Task).UpdateColumns(map[string]any{"quota": p.Quota, "private_data": patch}), tx.Model(&User{}).Where("id=? AND quota=?", p.UID, int64(u.Quota)-p.Quota).UpdateColumn("used_quota", gorm.Expr("used_quota+?", p.Quota)), tx.Model(&Channel{}).Where("id=?", t.ChannelId).UpdateColumn("used_quota", gorm.Expr("used_quota+?", p.Quota))} {
		if res.Error != nil {
			return "", res.Error
		}
		if res.RowsAffected != 1 {
			return "", errors.New("projection conflict")
		}
	}
	// A late supplement is a separate station settlement, never a rewrite
	// of the preconsume or its refund. The regular scanner delivers it once.
	snap := t.PrivateData.BillingContext.TieredSnapshot
	other := t.BillingLogFacts()
	other["billing_mode"], other["expr_b64"], other["matched_tier"] = "tiered_expr", base64.StdEncoding.EncodeToString([]byte(snap.ExprString)), snap.EstimatedTier
	other["task_id"], other["settlement_stage"], other["reason"] = t.TaskID, "settle", RecoveryReason
	other["pre_consumed_quota"], other["actual_quota"], other["group_ratio"] = 0, p.Quota, snap.GroupRatio
	other["agency_sales_bps"], other["agency_settlement_bps"] = s.SalesBPS, s.SettlementBPS
	other["agency_standard_quota"], other["agency_paid_allocated_quota"] = e.StandardQuota, 0
	encoded, err := common.Marshal(other)
	if err != nil {
		return "", err
	}
	log := Log{UserId: p.UID, Username: logs[0].Username, TokenId: logs[0].TokenId, TokenName: logs[0].TokenName, ChannelId: t.ChannelId, Group: logs[0].Group, Type: LogTypeConsume, Quota: int(p.Quota), CreatedAt: time.Now().Unix(), RequestId: settleID, UpstreamRequestId: p.Up, ModelName: p.Model, Content: "视频结算更正：按实际 720p 成片及原销售价补扣赠送额度", Other: string(encoded)}
	if err = tx.Create(&log).Error; err != nil {
		return "", err
	}
	return "corrected", nil
}
