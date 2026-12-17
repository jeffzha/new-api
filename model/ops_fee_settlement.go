package model

import (
	"context"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/shopspring/decimal"
)

type feeSettlement struct {
	log      *Log
	Task     string  `json:"task_id"`
	Stage    string  `json:"settlement_stage"`
	Scope    string  `json:"billing_scope"`
	Reserved int     `json:"pre_consumed_quota"`
	Actual   int     `json:"actual_quota"`
	Rate     float64 `json:"cny_per_usd"`
	Unit     float64 `json:"quota_per_unit"`
}

func positiveSettlement(l *Log) (feeSettlement, bool) {
	var d feeSettlement
	f := l.OpsFee
	if l.Type != LogTypeConsume || l.Quota <= 0 || l.RequestId == "" || f == nil || f.Status != "available" || f.Currency != "CNY" || f.StationAmount != nil || f.Amount == nil || f.RefundAmount != nil || !strings.Contains(l.Other, "settlement_stage") {
		return d, false
	}
	a, e := decimal.NewFromString(*f.Amount)
	if e != nil || !a.IsZero() || common.UnmarshalJsonStr(l.Other, &d) != nil || d.Task == "" || d.Stage != "settle" || d.Reserved <= 0 || d.Actual <= d.Reserved || d.Actual-d.Reserved != l.Quota {
		return d, false
	}
	d.log = l
	return d, true
}

// A positive adjustment has its own request ID but OPS posts the net amount
// to the original request. Never suppress an unpaired adjustment, import the
// original into a different time range, or synthesize a debit from a quote.
func (d feeSettlement) included(t *Task, original *Log) bool {
	l := d.log
	if t == nil || original == nil || t.Status != TaskStatusSuccess || t.BillingReconciliationPending || t.OpsUsagePending || t.Quota != d.Actual || t.UserId != l.UserId || t.ChannelId != l.ChannelId || original.UserId != l.UserId || original.ChannelId != l.ChannelId || original.TokenId != l.TokenId || original.ModelName != l.ModelName || original.CreatedAt > l.CreatedAt || original.Quota != d.Reserved || original.RequestId == l.RequestId {
		return false
	}
	var pre feeSettlement
	if common.UnmarshalJsonStr(original.Other, &pre) != nil || pre.Stage != "preconsume" || pre.Scope != d.Scope || pre.Task != d.Task {
		return false
	}
	f := original.OpsFee
	if f == nil || (f.Status != "available" && f.Status != "unconfirmed") || f.Currency != "CNY" || f.StationAmount == nil || f.RefundAmount != nil {
		return false
	}
	net, err := decimal.NewFromString(*f.StationAmount)
	if err != nil || !net.IsPositive() {
		return false
	}
	// Old snapshots may omit conversion fields. A fallback is used strictly as
	// a consistency check against the signed receipt, never to fill its value.
	if d.Unit == 0 {
		d.Unit = common.QuotaPerUnit
	}
	if d.Rate == 0 {
		d.Rate = operation_setting.USDExchangeRate
	}
	if d.Unit <= 0 || d.Rate <= 0 {
		return false
	}
	toCNY := func(q int) decimal.Decimal {
		return decimal.NewFromInt(int64(q)).Mul(decimal.NewFromFloat(d.Rate)).DivRound(decimal.NewFromFloat(d.Unit), 6)
	}
	return net.Equal(toCNY(d.Reserved).Add(toCNY(l.Quota))) && net.GreaterThan(toCNY(d.Reserved))
}

func visitFeeSettlements(ctx context.Context, ds []feeSettlement, visit func(*Log, bool) error) error {
	ids := make([]string, 0, len(ds))
	for _, d := range ds {
		ids = append(ids, d.Task)
	}
	var tasks []*Task
	if err := DB.WithContext(ctx).Select("task_id,user_id,channel_id,quota,status,billing_reconciliation_pending,ops_usage_pending,private_data").Where("task_id IN ?", ids).Find(&tasks).Error; err != nil {
		return err
	}
	byTask := map[string]*Task{}
	requests := []string{}
	for _, t := range tasks {
		if _, ok := byTask[t.TaskID]; ok {
			byTask[t.TaskID] = nil
			continue
		}
		byTask[t.TaskID] = t
		if e := t.PrivateData.Execution; e != nil && e.RequestID != "" {
			requests = append(requests, e.RequestID)
		}
	}
	byRequest := map[string]*Log{}
	if len(requests) > 0 {
		var originals []*Log
		if err := LOG_DB.WithContext(ctx).Select("id,type,user_id,created_at,channel_id,token_id,model_name,quota,request_id,other").Where("type=? AND request_id IN ?", LogTypeConsume, requests).Find(&originals).Error; err != nil {
			return err
		}
		if err := AttachOpsFees(ctx, originals); err != nil {
			return err
		}
		for _, l := range originals {
			if _, ok := byRequest[l.RequestId]; ok {
				byRequest[l.RequestId] = nil
				continue
			}
			byRequest[l.RequestId] = l
		}
	}
	for _, d := range ds {
		t := byTask[d.Task]
		var original *Log
		if t != nil && t.PrivateData.Execution != nil {
			original = byRequest[t.PrivateData.Execution.RequestID]
		}
		if err := visit(d.log, d.included(t, original)); err != nil {
			return err
		}
	}
	return nil
}
