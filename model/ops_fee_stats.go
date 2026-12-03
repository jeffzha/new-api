package model

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
	"time"
)

// Display totals use confirmed OPS results, never the old quota/USD estimate.
// Reads are bounded and use the existing indexed fee batch lookup. This also
// supports a separate log database without a cross-database SQL join.
type OpsFeeSummary struct {
	Amount    string `json:"amount"`
	Currency  string `json:"currency"`
	Confirmed int    `json:"confirmed"`
	Pending   int    `json:"pending"`
}

func (s *OpsFeeSummary) add(fee *OpsFee) {
	if fee == nil || fee.Status != "available" || fee.Amount == nil || fee.Currency != "CNY" {
		s.Pending++
		return
	}
	amount, err := decimal.NewFromString(*fee.Amount)
	if err != nil {
		s.Pending++
		return
	}
	total, _ := decimal.NewFromString(s.Amount)
	s.Amount = total.Add(amount).StringFixed(6)
	s.Confirmed++
}

func scanOpsFeeLogs(ctx context.Context, query *gorm.DB, visit func(*Log)) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var lastID int
	count := 0
	for {
		var logs []*Log
		if err := query.WithContext(ctx).Select("id,user_id,username,created_at,type,model_name,quota,prompt_tokens,completion_tokens,request_id,other").Where("id > ?", lastID).Order("id ASC").Limit(500).Find(&logs).Error; err != nil {
			return err
		}
		if len(logs) == 0 {
			return nil
		}
		count += len(logs)
		if count > 50000 {
			return errors.New("fee statistics range exceeds 50000 calls; narrow the time range")
		}
		if err := AttachOpsFees(ctx, logs); err != nil {
			return err
		}
		for _, log := range logs {
			visit(log)
		}
		lastID = logs[len(logs)-1].Id
	}
}

type opsFeeAggregation struct {
	summary OpsFeeSummary
	rows    []*QuotaData
	expires time.Time
}

var opsFeeStatsCache = struct {
	sync.Mutex
	entries map[string]*opsFeeAggregation
}{entries: make(map[string]*opsFeeAggregation)}
var opsFeeStatsFlight singleflight.Group

// Coalesce identical authorized filters and reuse only a two-second snapshot.
// This bounds dashboard polling work without querying OPS.
func aggregateOpsFeeLogs(query *gorm.DB) (*opsFeeAggregation, error) {
	dry := query.Session(&gorm.Session{DryRun: true}).Select("id").Find(&[]Log{})
	vars, err := common.Marshal(dry.Statement.Vars)
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%p/%p/%p/%s/%s", DB, LOG_DB, opsFeeRuntime.Load(), dry.Statement.SQL.String(), vars)
	value, err, _ := opsFeeStatsFlight.Do(key, func() (any, error) {
		opsFeeStatsCache.Lock()
		cached := opsFeeStatsCache.entries[key]
		if cached != nil && time.Now().Before(cached.expires) {
			opsFeeStatsCache.Unlock()
			return cached, nil
		}
		opsFeeStatsCache.Unlock()
		result := &opsFeeAggregation{summary: OpsFeeSummary{Amount: "0.000000", Currency: "CNY"}, rows: []*QuotaData{}}
		type bucket struct {
			model  string
			at     int64
			userID int
		}
		buckets := map[bucket]*QuotaData{}
		err := scanOpsFeeLogs(context.Background(), query, func(log *Log) {
			result.summary.add(log.OpsFee)
			key := bucket{log.ModelName, log.CreatedAt / 3600 * 3600, log.UserId}
			row := buckets[key]
			if row == nil {
				row = &QuotaData{UserID: log.UserId, Username: log.Username, ModelName: key.model, CreatedAt: key.at, OpsFee: &OpsFeeSummary{Amount: "0.000000", Currency: "CNY"}}
				buckets[key] = row
				result.rows = append(result.rows, row)
			}
			row.Count++
			row.TokenUsed += log.PromptTokens + log.CompletionTokens
			row.Quota += log.Quota
			row.OpsFee.add(log.OpsFee)
		})
		if err != nil {
			return nil, err
		}
		result.expires = time.Now().Add(2 * time.Second)
		opsFeeStatsCache.Lock()
		for k, v := range opsFeeStatsCache.entries {
			if time.Now().After(v.expires) {
				delete(opsFeeStatsCache.entries, k)
			}
		}
		if len(opsFeeStatsCache.entries) >= 32 {
			clear(opsFeeStatsCache.entries)
		}
		opsFeeStatsCache.entries[key] = result
		opsFeeStatsCache.Unlock()
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	return value.(*opsFeeAggregation), nil
}

func opsQuotaDates(start, end int64, userID int, username string) ([]*QuotaData, error) {
	query := LOG_DB.Model(&Log{}).Where("type = ? AND created_at >= ? AND created_at <= ?", LogTypeConsume, start, end)
	if userID > 0 {
		query = query.Where("user_id = ?", userID)
	}
	if username != "" {
		query = query.Where("username = ?", username)
	}
	result, err := aggregateOpsFeeLogs(query)
	if err != nil {
		return nil, err
	}
	return result.rows, nil
}
