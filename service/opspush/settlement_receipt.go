package opspush

import (
	"bytes"
	"context"
	"errors"
	"github.com/QuantumNous/new-api/service/opsclient"
	"io"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/service/opsfees"
)

// Only the leased usage scanner delivers these receipts. A failure neither
// rewinds its ordinary cursor nor changes an in-flight usage batch.
func (p *Pusher) deliverSettlementReceipt(cursor int64) error {
	var task model.SystemTask
	rows := p.DB.Where("type = ? AND status = ?", model.AgencySettlementReceiptTask, model.SystemTaskStatusPending).Order("updated_at, id").Limit(1).Find(&task)
	if rows.Error != nil || rows.RowsAffected == 0 {
		return rows.Error
	}
	if err := p.sendSettlementReceipt(task, cursor); err != nil {
		return errors.Join(err, p.DB.Model(&task).Where("status = ?", model.SystemTaskStatusPending).Updates(map[string]any{"error": "settlement acknowledgement pending", "updated_at": p.Now().Unix()}).Error)
	}
	return p.DB.Model(&task).Where("status = ?", model.SystemTaskStatusPending).Updates(map[string]any{"status": model.SystemTaskStatusSucceeded, "error": "", "updated_at": p.Now().Unix()}).Error
}

func (p *Pusher) sendSettlementReceipt(task model.SystemTask, cursor int64) error {
	var op model.AgencyBillingOperation
	if err := p.DB.Where("charge_id = ? AND operation_id = ? AND operation = ? AND segment_no = 0", task.Payload, "agency-op-"+task.TaskID, "finalize").Take(&op).Error; err != nil {
		return err
	}
	var final agencycontract.BillingEvent
	if common.UnmarshalJsonStr(op.CommittedResult, &final) != nil || final.OperationID != op.OperationID || final.FinancialChargeID != task.Payload || final.JournalRevision != op.Revision || final.CurrencyCode != "CNY" || !final.FinancialFinal || final.BillingStatus != "finalized" || final.BusinessStatus != "success" || final.TokenID == nil || final.Endpoint != "/v1/chat/completions" {
		return model.ErrAgencyChargeConflict
	}
	var logs []model.Log
	if err := p.LogDB.Where("request_id = ? AND type = ?", task.Payload, model.LogTypeConsume).Limit(2).Find(&logs).Error; err != nil {
		return err
	}
	if len(logs) != 1 || int64(logs[0].Id) > cursor {
		return errors.New("original usage not yet delivered")
	}
	l := &logs[0]
	if !p.ownsLog(l) || l.RequestId != task.Payload || int64(l.TokenId) != *final.TokenID || int64(l.UserId) != final.UserID || l.ModelName != final.OriginModelName || int64(l.Quota) != final.ChargedTotalQuota || int64(l.CompletionTokens) != final.OutputTokens {
		return model.ErrAgencyChargeConflict
	}
	event := Event(l, "")
	other := object([]byte(l.Other))
	input := int64(l.PromptTokens)
	if total := count(other["input_tokens_total"]); total > 0 {
		input = total
	}
	if event == nil || event["gatewayQuota"] != nil || string(other[model.GatewaySettlementPending]) != "true" || input != final.InputTokens || final.CacheReadTokens != count(other["cache_tokens"]) || final.ChargedTotalQuota < 0 || final.ChargedTotalQuota > int64(common.MaxQuota) {
		return model.ErrAgencyChargeConflict
	}
	// Exclude mutable channel names, conversion settings and unrelated log metadata.
	// Only the original usage event supplies the conversion and billing dimensions.
	extra := map[string]any{"finalOperationId": op.OperationID, "finalRevision": op.Revision}
	if input > int64(l.PromptTokens) {
		extra["input_tokens_total"] = input
	}
	event["extra"] = extra
	event["gatewayQuota"] = final.ChargedTotalQuota
	body, err := common.Marshal(map[string]any{"schemaVersion": "1", "settlementReceipt": op.OperationID, "batchId": "gw-settle-" + task.TaskID, "events": []map[string]any{event}})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := WaitUsageBudget(ctx, p.Config.URL, p.Config.KeyID); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Config.URL+pushPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = Sign(p.Config.KeyID, opsclient.StationSecret(p.Config.URL, p.Config.KeyID, p.Config.Secret), http.MethodPost, pushPath, body, p.Now())
	req.Header.Set("Content-Type", "application/json")
	res, err := p.Client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	var ack struct {
		Data struct {
			Receipt  string `json:"settlementReceipt"`
			Rejected []any  `json:"rejected"`
		} `json:"data"`
	}
	if err != nil || res.StatusCode != http.StatusOK || len(raw) > maxBody || common.Unmarshal(raw, &ack) != nil || ack.Data.Receipt != op.OperationID || len(ack.Data.Rejected) != 0 {
		return errors.New("OPS did not confirm the settlement operation")
	}
	opsfees.AcceptPushReceipts(p.Config.URL, p.Config.KeyID, p.Config.Secret, body, raw, p.Now())
	return nil
}
