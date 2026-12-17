package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

// Display totals use confirmed OPS results, never the old quota/USD estimate.
// Reads stream narrow rows with a deadline and the existing fee primary key.
// Separate log databases retain the indexed batch lookup instead of a join.
type OpsFeeSummary struct {
	refundedQuotes decimal.Decimal
	Amount         string `json:"amount"`
	NetAmount      string `json:"net_amount,omitempty"`
	NetConfirmed   int    `json:"net_confirmed,omitempty"`
	NetPending     int    `json:"net_pending,omitempty"`
	NetHistorical  int    `json:"net_historical,omitempty"`
	Currency       string `json:"currency"`
	Confirmed      int    `json:"confirmed"`
	Pending        int    `json:"pending"`
	Historical     int    `json:"historical"`
	MissingBasis   int    `json:"missing_basis"`
	Refunded       int    `json:"refunded"`
}

// Usage returns a detached view. A fully reversed quote is not usage;
// a subsequent correction has its own independent OPS receipt.
func (s *OpsFeeSummary) Usage() *OpsFeeSummary {
	if s == nil {
		return nil
	}
	usage := *s
	total, _ := decimal.NewFromString(s.Amount)
	usage.Amount = total.Sub(s.refundedQuotes).StringFixed(6)
	usage.NetAmount, usage.NetConfirmed, usage.NetPending, usage.NetHistorical = "", 0, 0, 0
	usage.refundedQuotes = decimal.Zero
	return &usage
}

func (s *OpsFeeSummary) add(fee *OpsFee) { s.addAt(fee, false) }

func (s *OpsFeeSummary) addAt(fee *OpsFee, historical bool) {
	// station_amount is already net of refunds. A quote can be missing even
	// when the station has confirmed the debit (including a full refund).
	if fee != nil && fee.Currency == "CNY" && fee.StationAmount != nil && (fee.Status == "available" || fee.Status == "unconfirmed") {
		if net, err := decimal.NewFromString(*fee.StationAmount); err == nil && !net.IsNegative() {
			total, _ := decimal.NewFromString(s.NetAmount)
			s.NetAmount = total.Add(net).StringFixed(6)
			s.NetConfirmed++
		} else {
			s.NetPending++
		}
	} else if historical {
		s.NetHistorical++
	} else {
		s.NetPending++
	}
	if fee != nil && fee.DisplayState == "refunded" {
		s.Refunded++
	}
	if fee == nil || fee.Status != "available" || fee.Amount == nil || fee.Currency != "CNY" {
		switch {
		case fee == nil || fee.DisplayState == "calculating":
			s.Pending++
		case fee.DisplayState == "historical":
			s.Historical++
		case fee.DisplayState != "refunded":
			s.MissingBasis++
		}
		return
	}
	amount, err := decimal.NewFromString(*fee.Amount)
	if err != nil {
		s.MissingBasis++
		return
	}
	if fee.DisplayState == "refunded" {
		s.refundedQuotes = s.refundedQuotes.Add(amount)
	}
	total, _ := decimal.NewFromString(s.Amount)
	s.Amount = total.Add(amount).StringFixed(6)
	s.Confirmed++
}

// A successful zero-delta task settlement only closes the original debit.
// Never infer this from a missing station receipt or zero quota alone.
func isZeroDeltaSettlement(log *Log) bool {
	f := log.OpsFee
	if log.Quota != 0 || log.Type != LogTypeConsume || f == nil || f.Status != "available" || f.Currency != "CNY" || f.StationAmount != nil || f.Amount == nil {
		return false
	}
	amount, err := decimal.NewFromString(*f.Amount)
	if err != nil || !amount.IsZero() {
		return false
	}
	var other struct {
		Task     string `json:"task_id"`
		Stage    string `json:"settlement_stage"`
		Actual   int64  `json:"actual_quota"`
		Reserved int64  `json:"pre_consumed_quota"`
	}
	return common.UnmarshalJsonStr(log.Other, &other) == nil && other.Stage == "settle" && other.Task != "" && other.Actual > 0 && other.Actual == other.Reserved
}

func scanOpsFeeLogs(ctx context.Context, query *gorm.DB, visit func(*Log) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	config := opsFeeRuntime.Load()
	columns := "id,user_id,username,created_at,type,model_name,quota,prompt_tokens,completion_tokens,request_id,channel_id,token_id"
	if config != nil && config.SharedLogConnection != "" {
		columns += ",other"
	} else {
		columns += ",CASE WHEN quota=0 OR (prompt_tokens=0 AND completion_tokens=0) THEN other ELSE '' END AS other"
	}
	stream := query.WithContext(ctx).Select(columns)
	joined := DB == LOG_DB && config != nil
	if joined {
		// Keep the complete authorized filter inside the subquery to avoid
		// ambiguous columns; the composite fee primary key prevents fan-out.
		fields := []string{"fee_logs.*"}
		for name := range strings.SplitSeq("connection,request_id,user_id,model,amount,station_amount,refund_amount,difference,currency,charged_at,fetched_at,status", ",") {
			fields = append(fields, "fee_results."+name+" AS fee_"+name)
		}
		stream = LOG_DB.WithContext(ctx).Table("(?) AS fee_logs", stream).
			Select(strings.Join(fields, ",")).
			Joins("LEFT JOIN ops_fees AS fee_results ON fee_results.connection = ? AND fee_results.request_id = fee_logs.request_id", config.Connection)
	}
	rows, err := stream.Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	logs := make([]*Log, 0, 500)
	fees := make([]OpsFee, 0, 500)
	for rows.Next() {
		var row struct {
			Log `gorm:"embedded"`
			Fee OpsFee `gorm:"embedded;embeddedPrefix:fee_"`
		}
		if err := stream.ScanRows(rows, &row); err != nil {
			return err
		}
		logs = append(logs, &row.Log)
		if row.Fee.RequestID != "" {
			fees = append(fees, row.Fee)
		}
		if len(logs) == cap(logs) {
			if err := resolveOpsFees(ctx, logs, fees, joined, false); err != nil {
				return err
			}
			for _, log := range logs {
				if err := visit(log); err != nil {
					return err
				}
			}
			clear(logs)
			logs, fees = logs[:0], fees[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := resolveOpsFees(ctx, logs, fees, joined, false); err != nil {
		return err
	}
	for _, log := range logs {
		if err := visit(log); err != nil {
			return err
		}
	}
	return ctx.Err()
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
var opsFeeStatsSlots = make(chan struct{}, 2)

// Coalesce identical authorized filters and reuse only a two-second snapshot.
// This bounds dashboard polling work without querying OPS.
func aggregateOpsFeeLogs(query *gorm.DB, includeRows bool) (*opsFeeAggregation, error) {
	dry := query.Session(&gorm.Session{DryRun: true}).Select("id").Find(&[]Log{})
	vars, err := common.Marshal(dry.Statement.Vars)
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%p/%p/%p/%t/%s/%s", DB, LOG_DB, opsFeeRuntime.Load(), includeRows, dry.Statement.SQL.String(), vars)
	value, err, _ := opsFeeStatsFlight.Do(key, func() (any, error) {
		opsFeeStatsCache.Lock()
		cached := opsFeeStatsCache.entries[key]
		if cached != nil && time.Now().Before(cached.expires) {
			opsFeeStatsCache.Unlock()
			return cached, nil
		}
		opsFeeStatsCache.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		select {
		case opsFeeStatsSlots <- struct{}{}:
			defer func() { <-opsFeeStatsSlots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		result := &opsFeeAggregation{summary: OpsFeeSummary{Amount: "0.000000", NetAmount: "0.000000", Currency: "CNY"}, rows: []*QuotaData{}}
		type bucket struct {
			model  string
			at     int64
			userID int
		}
		buckets := map[bucket]*QuotaData{}
		cutoff := time.Now().Unix() - 15*60
		var deltas []feeSettlement
		visit := func(log *Log, included bool) error {
			historical := log.CreatedAt > 0 && log.CreatedAt <= cutoff
			if !included {
				result.summary.addAt(log.OpsFee, historical)
			}
			if !includeRows {
				return nil
			}
			key := bucket{log.ModelName, log.CreatedAt / 3600 * 3600, log.UserId}
			row := buckets[key]
			if row == nil {
				if len(buckets) >= 50000 {
					return errors.New("too many statistics groups; narrow the time range")
				}
				row = &QuotaData{UserID: log.UserId, Username: log.Username, ModelName: key.model, CreatedAt: key.at, OpsFee: &OpsFeeSummary{Amount: "0.000000", NetAmount: "0.000000", Currency: "CNY"}}
				buckets[key] = row
				result.rows = append(result.rows, row)
			}
			row.Count++
			row.TokenUsed += log.PromptTokens + log.CompletionTokens
			row.Quota += log.Quota
			if !included {
				row.OpsFee.addAt(log.OpsFee, historical)
			}
			return nil
		}
		err := scanOpsFeeLogs(ctx, query, func(log *Log) error {
			if delta, ok := positiveSettlement(log); ok && len(deltas) < 4096 {
				deltas = append(deltas, delta)
				return nil
			}
			return visit(log, isZeroDeltaSettlement(log))
		})
		if err != nil {
			return nil, err
		}
		// Resolve sparse adjustment rows only after closing the streaming cursor.
		for len(deltas) > 0 {
			n := min(200, len(deltas))
			if err := visitFeeSettlements(ctx, deltas[:n], visit); err != nil {
				return nil, err
			}
			deltas = deltas[n:]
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
	result, err := aggregateOpsFeeLogs(query, true)
	if err != nil {
		return nil, err
	}
	return result.rows, nil
}
