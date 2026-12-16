package opsfees

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/service/opsclient"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RecoverMissing fills absent recent receipts without rewinding the incremental
// feed. Its persisted lease shares recovery across blue/green slots.
func (w *Worker) RecoverMissing(ctx context.Context) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	at := w.Now()
	hash := sha256.Sum256([]byte("missing-fees\n" + w.Config.Connection))
	connection := hex.EncodeToString(hash[:])
	state, err := model.ClaimOpsFeeSync(ctx, w.DB, connection, w.Owner, at.Unix())
	if err != nil || state == nil {
		return err
	}
	defer func() {
		finish, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		code := ""
		wait := 30 * time.Second
		if err != nil {
			code = "recovery_unavailable"
			wait = max(wait, feeRecoveryDelay(err, 1, w.Config.MinRequestGap))
		}
		_ = model.FinishOpsFeeSync(finish, w.DB, connection, w.Owner, at.Add(wait).Unix(), code, 0)
	}()
	var cursor struct {
		At int64
		ID int
	}
	if state.Cursor != "" {
		_ = common.UnmarshalJsonStr(state.Cursor, &cursor)
	}
	var logs []*model.Log
	query := w.LogDB.WithContext(ctx).Model(&model.Log{}).Select("logs.id,logs.created_at,logs.user_id,logs.model_name,logs.request_id,logs.quota,logs.other").
		Where("logs.created_at >= ? AND logs.created_at < ? AND (logs.created_at > ? OR (logs.created_at = ? AND logs.id > ?)) AND logs.type = ? AND logs.request_id <> ''", max(w.Config.Since, at.Add(-7*24*time.Hour).Unix()), at.Add(-30*time.Second).Unix(), cursor.At, cursor.At, cursor.ID, model.LogTypeConsume)
	// Bound database work too: never scan all unresolved history in one query.
	if err = query.Order("logs.created_at,logs.id").Limit(500).Find(&logs).Error; err != nil {
		return err
	}
	ids := make([]string, 0, len(logs))
	for _, log := range logs {
		ids = append(ids, log.RequestId)
	}
	existing := []model.OpsFee{}
	if len(ids) > 0 {
		if err = w.DB.WithContext(ctx).Where("connection = ? AND request_id IN ?", w.Config.Connection, ids).Find(&existing).Error; err != nil {
			return err
		}
	}
	found := make(map[string]model.OpsFee, len(existing))
	for _, fee := range existing {
		found[fee.RequestID] = fee
	}
	for _, log := range logs {
		cursor.At, cursor.ID = log.CreatedAt, log.Id
		var meta struct {
			Scope string `json:"billing_scope"`
			Stage string `json:"settlement_stage"`
		}
		old, exists := found[log.RequestId]
		if exists && (old.Status != "unconfirmed" || old.Amount != nil || old.Currency != "CNY" || old.FullyRefunded() || old.FetchedAt > at.Add(-5*time.Minute).Unix() || old.Model != log.ModelName || old.UserID != strconv.Itoa(log.UserId)) {
			continue
		}
		if log.Other != "" && common.UnmarshalJsonStr(log.Other, &meta) != nil || meta.Scope != w.Config.Scope {
			continue
		}
		if !exists && meta.Stage == "preconsume" {
			if err = w.recoverTaskSettlement(ctx, log); err != nil {
				return err
			}
		}
		var row *model.OpsFee
		row, err = RecoverReceipt(ctx, w.recoveryClient, w.Config.Connection, log.RequestId, strconv.Itoa(log.UserId), log.ModelName, at)
		var response *opsclient.ReadError
		if errors.As(err, &response) && response.Status == http.StatusNotFound {
			err = nil // Keep the gap unknown and revisit it on the next sweep.
		}
		if err != nil {
			return err
		}
		if row != nil {
			// A concurrent feed correction or refund wins over this older read.
			db := w.DB.WithContext(ctx)
			var result *gorm.DB
			if exists {
				result = refreshUnconfirmed(db, old, row)
			} else {
				result = db.Clauses(clause.OnConflict{DoNothing: true}).Create(row)
			}
			if err = result.Error; err != nil {
				return err
			}
			if result.RowsAffected > 0 {
				model.AcceptOpsFeeResults(w.Config.Connection, []model.OpsFee{*row}, true)
			}
		}
		encoded, _ := common.Marshal(cursor)
		return model.SaveOpsFeePage(ctx, w.DB, connection, w.Owner, string(encoded), nil, at.Unix())
	}
	if len(logs) < 500 {
		cursor.At, cursor.ID = 0, 0
	}
	encoded, _ := common.Marshal(cursor)
	return model.SaveOpsFeePage(ctx, w.DB, connection, w.Owner, string(encoded), nil, at.Unix())
}

// The original charged_at often stays unchanged when OPS finishes pricing.
// Compare the entire previous receipt, including nullable refund fields: a
// concurrent incremental page must win even in the same fetched_at second.
func refreshUnconfirmed(db *gorm.DB, old model.OpsFee, row *model.OpsFee) *gorm.DB {
	previous, err := time.Parse(time.RFC3339Nano, old.ChargedAt)
	current, parseErr := time.Parse(time.RFC3339Nano, row.ChargedAt)
	if err != nil || parseErr != nil || current.Before(previous) || row.FetchedAt < old.FetchedAt || row.Amount == nil || row.Status != "available" || old.StationAmount != nil && row.StationAmount == nil {
		return db.Session(&gorm.Session{})
	}
	if old.RefundAmount != nil {
		if row.RefundAmount == nil {
			return db.Session(&gorm.Session{})
		}
		before, e1 := decimal.NewFromString(*old.RefundAmount)
		after, e2 := decimal.NewFromString(*row.RefundAmount)
		if e1 != nil || e2 != nil || after.LessThan(before) {
			return db.Session(&gorm.Session{})
		}
	}
	return db.Model(&model.OpsFee{}).Where(map[string]any{
		"connection": old.Connection, "request_id": old.RequestID, "user_id": old.UserID, "model": old.Model,
		"currency": old.Currency, "status": "unconfirmed", "amount": nil, "station_amount": old.StationAmount,
		"refund_amount": old.RefundAmount, "difference": old.Difference, "charged_at": old.ChargedAt, "fetched_at": old.FetchedAt,
	}).Updates(map[string]any{"amount": row.Amount, "status": row.Status, "charged_at": row.ChargedAt, "fetched_at": row.FetchedAt,
		"station_amount": row.StationAmount, "refund_amount": row.RefundAmount, "difference": row.Difference})
}

// recoverTaskSettlement repairs the HappyWan zero-delta gap using saved native
// usage and the frozen expression. It never applies another wallet adjustment.
func (w *Worker) recoverTaskSettlement(ctx context.Context, log *model.Log) error {
	var meta map[string]any
	if common.UnmarshalJsonStr(log.Other, &meta) != nil {
		return nil
	}
	taskID, _ := meta["task_id"].(string)
	if taskID == "" {
		return nil
	}
	var task model.Task
	if err := w.DB.WithContext(ctx).Where("task_id = ? AND user_id = ?", taskID, log.UserId).First(&task).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	bc, execution := task.PrivateData.BillingContext, task.PrivateData.Execution
	if task.Status != model.TaskStatusSuccess || task.CNBillingKey != "" || task.PrivateData.OPSReservationGateway != "" || task.Quota != log.Quota || task.Quota <= 0 || bc == nil || bc.TieredSnapshot == nil || execution == nil || execution.RequestID != log.RequestId || execution.TaskPlugin == nil || execution.TaskPlugin.Key != "alibaba-happywan" {
		return nil
	}
	var result struct {
		Usage map[string]any `json:"usage"`
	}
	if common.Unmarshal(task.Data, &result) != nil {
		return nil
	}
	input, ok := result.Usage["input_video_duration"].(float64)
	if !ok {
		var state struct {
			HasInputVideo *bool `json:"hasInputVideo"`
		}
		if common.Unmarshal(task.PrivateData.PluginState, &state) != nil || state.HasInputVideo == nil || *state.HasInputVideo {
			return nil
		}
		input = 0
	}
	output, ok := result.Usage["output_video_duration"].(float64)
	total, hasTotal := result.Usage["duration"].(float64)
	if !ok {
		if !hasTotal {
			return nil
		}
		output = total - input
	}
	if input < 0 || input > 45 || output < 0 || output > 45 || hasTotal && math.Abs(total-input-output) > 0.01 {
		return nil
	}
	snapshot := *bc.TieredSnapshot
	snapshot.UsageFacts = maps.Clone(snapshot.UsageFacts)
	if snapshot.UsageFacts == nil {
		snapshot.UsageFacts = map[string]any{}
	}
	snapshot.UsageFacts["input_seconds"], snapshot.UsageFacts["output_seconds"] = input, output
	if resolution, exists := result.Usage["SR"]; exists {
		value := strings.ToUpper(fmt.Sprint(resolution))
		if !strings.HasSuffix(value, "P") {
			value += "P"
		}
		if value != "480P" && value != "720P" && value != "1080P" {
			return nil
		}
		snapshot.UsageFacts["resolution"] = value
	}
	calculated, err := billingexpr.ComputeTieredQuotaWithRequest(&snapshot, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: snapshot.UsageFacts})
	if err != nil || calculated.Clamp != nil || calculated.ActualQuotaAfterGroup != task.Quota {
		return nil
	}
	bc.TieredSnapshot = &snapshot
	other := model.NewLogOther()
	for _, key := range []string{"task_id", "billing_scope", "request_path", "model_price", "model_ratio", "group_ratio", "billing_mode", "expr_b64"} {
		if value, exists := meta[key]; exists {
			other.SetPublic(key, value)
		}
	}
	for key, value := range task.BillingLogFacts() {
		other.SetPublic(key, value)
	}
	other.SetPublic("settlement_stage", "settle")
	other.SetPublic("pre_consumed_quota", task.Quota)
	other.SetPublic("actual_quota", task.Quota)
	return model.RecordTaskSettlementEvidence(ctx, &task, other)
}

// feeRecoveryDelay handles brief outages without turning one failed read into
// minutes of stale fees. The existing shared lease and request gap still limit
// all blue/green instances to one reader per connection. It never retries a
// model invocation, moves a cursor, or overrides an OPS Retry-After response.
func feeRecoveryDelay(err error, failures int, requestGap time.Duration) time.Duration {
	if wait, deferred := opsclient.ReadDeferred(err); deferred {
		return max(wait, requestGap)
	}
	wait := min(3*time.Second*time.Duration(1<<min(max(failures-1, 0), 7)), 5*time.Minute)
	var response *opsclient.ReadError
	if errors.As(err, &response) {
		switch response.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			wait = max(wait, 5*time.Minute)
		case http.StatusTooManyRequests:
			wait = max(wait, time.Minute)
		default:
			if response.Status < 500 && response.Status != http.StatusRequestTimeout {
				wait = max(wait, 5*time.Minute)
			}
		}
		wait = max(wait, response.RetryAfter)
	}
	return max(wait, requestGap)
}
