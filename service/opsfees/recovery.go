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
		At         int64
		ID         int
		RefundScan int64 `json:",omitempty"`
	}
	if state.Cursor != "" {
		_ = common.UnmarshalJsonStr(state.Cursor, &cursor)
	}
	// Spend at most one existing recovery slot per 90s on recent refunds.
	// The seven-day pass still covers older or bursty failures. Keep its cursor
	// unchanged on a priority read, including when the provider defers it.
	if at.Unix()-cursor.RefundScan >= 90 {
		cursor.RefundScan = at.Unix()
		refund, fee, e := w.recentRefund(ctx, at)
		if e != nil {
			return e
		}
		if refund != nil {
			encoded, _ := common.Marshal(cursor)
			if err = model.SaveOpsFeePage(ctx, w.DB, connection, w.Owner, string(encoded), nil, at.Unix()); err != nil {
				return err
			}
			return w.recoverOne(ctx, refund, *fee, true, at)
		}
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
	// A precharge can be priced before a video fails. The later refund can
	// retain the original charged_at, behind the incremental feed cursor.
	// Resolve failed tasks in one bounded indexed lookup per page, not one
	// supplier or database call per successfully priced request.
	var taskIDs []string
	byRequest := make(map[string]string)
	for _, log := range logs {
		old, exists := found[log.RequestId]
		if !exists || old.Status != "available" || old.FullyRefunded() || !strings.Contains(log.Other, "preconsume") {
			continue
		}
		var meta struct {
			TaskID string `json:"task_id"`
			Stage  string `json:"settlement_stage"`
			Scope  string `json:"billing_scope"`
		}
		if common.UnmarshalJsonStr(log.Other, &meta) == nil && meta.Stage == "preconsume" && meta.TaskID != "" && meta.Scope == w.Config.Scope {
			byRequest[log.RequestId] = meta.TaskID
			taskIDs = append(taskIDs, meta.TaskID)
		}
	}
	failed := make(map[string]model.Task)
	if len(taskIDs) > 0 {
		var tasks []model.Task
		err = w.DB.WithContext(ctx).Select("task_id,user_id,private_data").Where("task_id IN ? AND status = ? AND quota = 0", taskIDs, model.TaskStatusFailure).Find(&tasks).Error
		if err != nil {
			return err
		}
		for _, t := range tasks {
			failed[t.TaskID] = t
		}
	}
	for _, log := range logs {
		cursor.At, cursor.ID = log.CreatedAt, log.Id
		var meta struct {
			Scope string `json:"billing_scope"`
			Stage string `json:"settlement_stage"`
		}
		old, exists := found[log.RequestId]
		task := failed[byRequest[log.RequestId]]
		refundCheck := old.Status == "available" && old.Amount != nil && originalRequest(task, log)
		awaitingQuote := old.Status == "unconfirmed" && old.Amount == nil
		if exists && (!(refundCheck || awaitingQuote) || old.Currency != "CNY" || old.FullyRefunded() || old.FetchedAt > at.Add(-5*time.Minute).Unix() || old.Model != log.ModelName || old.UserID != strconv.Itoa(log.UserId)) {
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
		if err = w.recoverOne(ctx, log, old, exists, at); err != nil {
			return err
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

func originalRequest(t model.Task, log *model.Log) bool {
	return log.UserId > 0 && t.UserId == log.UserId && t.PrivateData.Execution != nil && t.PrivateData.Execution.RequestID != "" && t.PrivateData.Execution.RequestID == log.RequestId
}

// Refund logs have their own request ID. Resolve the original by task, then
// verify both log identities before reading OPS. No cross-database join.
func (w *Worker) recentRefund(ctx context.Context, at time.Time) (*model.Log, *model.OpsFee, error) {
	var refunds []model.Log
	logs := w.LogDB.WithContext(ctx)
	db := w.DB.WithContext(ctx)
	if err := logs.Select("request_id,user_id,model_name,other,quota").Where("type = ? AND created_at >= ? AND created_at < ?", model.LogTypeRefund, max(w.Config.Since, at.Add(-time.Hour).Unix()), at.Add(-30*time.Second).Unix()).Order("created_at DESC,id DESC").Limit(32).Find(&refunds).Error; err != nil {
		return nil, nil, err
	}
	type metadata struct {
		Scope     string `json:"billing_scope"`
		Task      string `json:"task_id"`
		Stage     string `json:"settlement_stage"`
		Reason    string `json:"reason"`
		Request   string `json:"request_id"`
		Original  string `json:"original_request_id"`
		Review    string `json:"review_sha256"`
		Direction string `json:"quota_direction"`
	}
	var credits []model.Log
	ids := []string{}
	byTask := map[string]model.Log{}
	for _, r := range refunds {
		var m metadata
		if common.UnmarshalJsonStr(r.Other, &m) != nil || m.Scope != w.Config.Scope {
			continue
		}
		credit := m.Reason == "text_cache_price_correction"
		if m.Reason == "provider_statement_v1" && m.Original == r.RequestId && len(m.Review) == 2*sha256.Size {
			_, err := hex.DecodeString(m.Review)
			credit = err == nil
		}
		if credit && m.Direction == model.LogQuotaCredit && r.Quota > 0 && r.RequestId != "" && r.RequestId == m.Request && r.UserId > 0 {
			credits = append(credits, r)
		}
		if m.Task != "" && m.Stage == "settle" {
			ids = append(ids, m.Task)
			byTask[m.Task] = r
		}
	}
	if len(ids) == 0 {
		return w.recentCredit(db, logs, credits)
	}
	var tasks []model.Task
	if err := db.Select("task_id,user_id,private_data").Where("task_id IN ? AND status = ? AND quota = 0", ids, model.TaskStatusFailure).Find(&tasks).Error; err != nil {
		return nil, nil, err
	}
	requests := []string{}
	failed := map[string]model.Task{}
	for _, t := range tasks {
		if e := t.PrivateData.Execution; e != nil && e.RequestID != "" && t.UserId == byTask[t.TaskID].UserId {
			requests = append(requests, e.RequestID)
			failed[e.RequestID] = t
		}
	}
	if len(requests) == 0 {
		return w.recentCredit(db, logs, credits)
	}
	var fees []model.OpsFee
	if err := db.Where("connection = ? AND request_id IN ?", w.Config.Connection, requests).Find(&fees).Error; err != nil {
		return nil, nil, err
	}
	for _, f := range fees {
		t := failed[f.RequestID]
		priced := f.Status == "available" && f.Amount != nil
		awaitingQuote := f.Status == "unconfirmed" && f.Amount == nil
		if !(priced || awaitingQuote) || f.FullyRefunded() || f.Currency != "CNY" || f.UserID != strconv.Itoa(t.UserId) || f.Model != byTask[t.TaskID].ModelName {
			continue
		}
		var log model.Log
		err := logs.Select("user_id,request_id,model_name,other").Where("request_id = ? AND type = ? AND created_at >= ?", f.RequestID, model.LogTypeConsume, w.Config.Since).Take(&log).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		var m metadata
		if originalRequest(t, &log) && log.ModelName == f.Model && common.UnmarshalJsonStr(log.Other, &m) == nil && m.Scope == w.Config.Scope && m.Task == t.TaskID && m.Stage == "preconsume" {
			return &log, &f, nil
		}
		break
	}
	return w.recentCredit(db, logs, credits)
}

// Cache and reviewed provider credits carry the original request ID. Use the existing shared
// recovery budget; the local log only selects which OPS receipt to re-read.
func (w *Worker) recentCredit(db, logs *gorm.DB, credits []model.Log) (*model.Log, *model.OpsFee, error) {
	if len(credits) == 0 {
		return nil, nil, nil
	}
	ids := make([]string, 0, len(credits))
	byID := make(map[string]model.Log, len(credits))
	for _, r := range credits {
		ids = append(ids, r.RequestId)
		byID[r.RequestId] = r
	}
	var fees []model.OpsFee
	if err := db.Where("connection=? AND request_id IN ? AND status=? AND refund_amount IS NULL", w.Config.Connection, ids, "available").Order("fetched_at,request_id").Find(&fees).Error; err != nil {
		return nil, nil, err
	}
	for _, f := range fees {
		r := byID[f.RequestID]
		if f.Amount == nil || f.StationAmount == nil || f.Currency != "CNY" || f.Model != r.ModelName || f.UserID != strconv.Itoa(r.UserId) {
			continue
		}
		var original []model.Log
		if err := logs.Select("user_id,model_name,request_id,other").Where("request_id=? AND type=? AND created_at>=?", f.RequestID, model.LogTypeConsume, w.Config.Since).Limit(2).Find(&original).Error; err != nil {
			return nil, nil, err
		}
		var m struct {
			Scope string `json:"billing_scope"`
		}
		if len(original) == 1 && original[0].UserId == r.UserId && original[0].ModelName == r.ModelName && common.UnmarshalJsonStr(original[0].Other, &m) == nil && m.Scope == w.Config.Scope {
			return &original[0], &f, nil
		}
		break
	}
	return nil, nil, nil
}

func (w *Worker) recoverOne(ctx context.Context, log *model.Log, old model.OpsFee, exists bool, at time.Time) error {
	w.recoveryIdle.beforeRead(w.recoveryClient, time.Now())
	row, err := readReceipt(ctx, w.recoveryClient, w.Config.Connection, log.RequestId, strconv.Itoa(log.UserId), log.ModelName, at, true)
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
			result = refreshRecoveredReceipt(db, old, row)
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
	return nil
}

// A late partial refund may change net consumption but never the quote.
// Require a matching increase in refunded money down to the last micro-yuan.
func advancesPartialRefund(old, row model.OpsFee) bool {
	if row.Status != "available" || row.Currency != "CNY" || row.Currency != old.Currency || old.Connection != row.Connection || old.RequestID != row.RequestID || old.Model != row.Model || old.UserID != row.UserID || row.RefundAmount == nil {
		return false
	}
	var v [6]decimal.Decimal
	for i, p := range []*string{old.Amount, row.Amount, old.StationAmount, row.StationAmount, old.RefundAmount, row.RefundAmount} {
		if p == nil {
			if i == 4 {
				continue
			}
			return false
		}
		n, err := decimal.NewFromString(*p)
		if err != nil || n.IsNegative() {
			return false
		}
		v[i] = n
	}
	return v[0].Equal(v[1]) && v[3].IsPositive() && v[2].GreaterThan(v[3]) && v[2].Sub(v[3]).Equal(v[5].Sub(v[4]))
}

// The original charged_at often stays unchanged when OPS finishes pricing.
// Compare the entire previous receipt, including nullable refund fields: a
// concurrent incremental page must win even in the same fetched_at second.
func refreshRecoveredReceipt(db *gorm.DB, old model.OpsFee, row *model.OpsFee) *gorm.DB {
	if old.FullyRefunded() || old.Status == "available" && !row.FullyRefunded() && !advancesPartialRefund(old, *row) {
		return db.Session(&gorm.Session{})
	}
	if row.Amount == nil && row.FullyRefunded() && old.Status == "available" {
		// An absent OPS quote is not a zero quote. Preserve the existing price.
		row.Amount, row.Status = old.Amount, old.Status
	}
	if !(row.Status == "available" && row.Amount != nil || row.Status == "unconfirmed" && row.FullyRefunded()) {
		return db.Session(&gorm.Session{})
	}
	previous, err := time.Parse(time.RFC3339Nano, old.ChargedAt)
	current, parseErr := time.Parse(time.RFC3339Nano, row.ChargedAt)
	if err != nil || parseErr != nil || current.Before(previous) || row.FetchedAt < old.FetchedAt || old.StationAmount != nil && row.StationAmount == nil {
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
		"currency": old.Currency, "status": old.Status, "amount": old.Amount, "station_amount": old.StationAmount,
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
