/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/

package model

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const LogExportMaxRows = 100000
const logExportFundingBatchSize = 500

var ErrLogExportTooManyRows = errors.New("PDF/Word 账单超过 10 万条，请选择 Excel/CSV 格式或缩小时间范围")

// LogExportFunding contains the durable source split for one consume log.
// It is empty when the request predates source allocation tracking or was not
// billed through the agency wallet ledger.
type LogExportFunding struct {
	PaidQuota    int64
	NonpaidQuota int64
	DebtQuota    int64
}

type LogExportFundingKey struct {
	UserID    int64
	RequestID string
}

// LogExportAgencyPricing is the frozen customer-facing price for one charge.
// SettlementBPS is deliberately excluded because it is an agency cost, not a
// customer discount.
type LogExportAgencyPricing struct {
	StandardQuota     int64
	ChargedTotalQuota int64
	SalesBPS          int
	QuotaPerUnit      string
	ExchangeRate      string
}

type logExportSourceSnapshot struct {
	SourceKind string `json:"source_kind"`
}

type LogExportParams struct {
	LogType           int
	UserID            int
	IsAdmin           bool
	StartTimestamp    int64
	EndTimestamp      int64
	ModelName         string
	Username          string
	TokenName         string
	Channel           int
	Group             string
	RequestID         string
	UpstreamRequestID string
}

func buildConsumeLogQuery(params LogExportParams) (*gorm.DB, error) {
	logType := params.LogType
	if logType == 0 {
		logType = LogTypeConsume
	}
	switch logType {
	case LogTypeConsume, LogTypeTopup, LogTypeQuotaAdjustment, LogTypeSystem, LogTypeError, LogTypeRefund:
	default:
		return nil, errors.New("不支持的账单类型")
	}
	tx := applyLogTypeFilter(LOG_DB.Model(&Log{}), logType)
	if !params.IsAdmin {
		tx = tx.Where("logs.user_id = ?", params.UserID)
	} else if params.Username != "" {
		var err error
		tx, err = applyExplicitLogTextFilter(tx, "logs.username", params.Username)
		if err != nil {
			return nil, err
		}
	}
	if params.ModelName != "" {
		var err error
		tx, err = applyExplicitLogTextFilter(tx, "logs.model_name", params.ModelName)
		if err != nil {
			return nil, err
		}
	}
	if params.TokenName != "" {
		tx = tx.Where("logs.token_name = ?", params.TokenName)
	}
	if params.Channel != 0 {
		tx = tx.Where("logs.channel_id = ?", params.Channel)
	}
	if params.Group != "" {
		tx = tx.Where("logs."+logGroupCol+" = ?", params.Group)
	}
	if params.RequestID != "" {
		tx = tx.Where("logs.request_id = ?", params.RequestID)
	}
	var err error
	if tx, err = applyUpstreamLogFilter(tx, params.UpstreamRequestID); err != nil {
		return nil, err
	}
	if params.StartTimestamp != 0 {
		tx = tx.Where("logs.created_at >= ?", params.StartTimestamp)
	}
	if params.EndTimestamp != 0 {
		tx = tx.Where("logs.created_at <= ?", params.EndTimestamp)
	}
	return tx, nil
}

func GetConsumeLogsForExport(params LogExportParams) ([]*Log, map[LogExportFundingKey]LogExportFunding, map[LogExportFundingKey]LogExportAgencyPricing, error) {
	if LOG_DB == nil {
		return nil, nil, nil, errors.New("log database is not initialized")
	}
	tx, err := buildConsumeLogQuery(params)
	if err != nil {
		return nil, nil, nil, err
	}
	var total int64
	if err := tx.Model(&Log{}).Count(&total).Error; err != nil {
		return nil, nil, nil, err
	}
	if total > LogExportMaxRows {
		return nil, nil, nil, ErrLogExportTooManyRows
	}
	order := "logs.created_at asc, logs.id asc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = "logs.created_at asc, logs.request_id asc"
	}
	var logs []*Log
	if err := tx.Order(order).Limit(LogExportMaxRows).Find(&logs).Error; err != nil {
		return nil, nil, nil, err
	}
	if params.LogType != 0 && params.LogType != LogTypeConsume {
		return logs, nil, nil, nil
	}
	funding, agencyPricing, err := loadLogExportPricing(context.Background(), logs)
	return logs, funding, agencyPricing, err
}

// WalkConsumeLogsForExport bounds both log and settlement snapshots in memory.
// SQL uses keyset batches so a shared single-connection pool cannot deadlock.
func WalkConsumeLogsForExport(ctx context.Context, params LogExportParams, visit func([]*Log, map[LogExportFundingKey]LogExportFunding, map[LogExportFundingKey]LogExportAgencyPricing) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if LOG_DB == nil {
		return errors.New("log database is not initialized")
	}
	tx, err := buildConsumeLogQuery(params)
	if err != nil {
		return err
	}
	visitBatch := func(logs []*Log) error {
		if params.LogType != 0 && params.LogType != LogTypeConsume {
			return visit(logs, nil, nil)
		}
		funds, prices, err := loadLogExportPricing(ctx, logs)
		if err != nil {
			return err
		}
		return visit(logs, funds, prices)
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		// ClickHouse has no unique numeric log ID. A cursor retains all split charges.
		rows, err := tx.WithContext(ctx).Model(&Log{}).Order("logs.created_at asc, logs.request_id asc").Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		batch := make([]*Log, 0, logExportFundingBatchSize)
		for rows.Next() {
			log := new(Log)
			if err := LOG_DB.ScanRows(rows, log); err != nil {
				return err
			}
			batch = append(batch, log)
			if len(batch) == logExportFundingBatchSize {
				if err := visitBatch(batch); err != nil {
					return err
				}
				batch = make([]*Log, 0, logExportFundingBatchSize)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(batch) != 0 {
			return visitBatch(batch)
		}
		return ctx.Err()
	}
	var boundary Log
	err = LOG_DB.WithContext(ctx).Select("id").Order("id desc").First(&boundary).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var last *Log
	for {
		query := tx.WithContext(ctx).Where("logs.id <= ?", boundary.Id)
		if last != nil {
			query = query.Where("logs.created_at >= ?", last.CreatedAt).
				Where("(logs.created_at > ? OR (logs.created_at = ? AND logs.id > ?))", last.CreatedAt, last.CreatedAt, last.Id)
		}
		var batch []*Log
		if err := query.Order("logs.created_at asc, logs.id asc").Limit(logExportFundingBatchSize).Find(&batch).Error; err != nil {
			return err
		}
		if len(batch) == 0 {
			return ctx.Err()
		}
		if err := visitBatch(batch); err != nil {
			return err
		}
		last = batch[len(batch)-1]
	}
}

// Resolve references before user-log formatting removes receipt metadata and
// replaces database IDs with display positions. This does not modify stored logs.
func attachTopupLogReferences(logs []*Log) error {
	var legacy []*Log
	for _, log := range logs {
		if _, _, ok := legacyTopupReceipt(log); ok {
			legacy = append(legacy, log)
		}
	}
	if len(legacy) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	topups, err := LoadLogExportTopups(ctx, legacy)
	if err != nil {
		return err
	}
	for log, topup := range topups {
		var other map[string]any
		if err := common.UnmarshalJsonStr(log.Other, &other); err != nil {
			return err
		}
		other["trade_no"] = topup.TradeNo
		encoded, err := common.Marshal(other)
		if err != nil {
			return err
		}
		log.Other = string(encoded)
	}
	return nil
}

// LoadLogExportTopups resolves explicit references and unique historical receipts
// without writing inferred references back to financial data.
func LoadLogExportTopups(ctx context.Context, logs []*Log) (map[*Log]TopUp, error) {
	result := make(map[*Log]TopUp)
	if DB == nil || len(logs) == 0 {
		return result, ctx.Err()
	}
	db := DB.WithContext(ctx)
	if !db.Migrator().HasTable(&TopUp{}) {
		return result, ctx.Err()
	}
	trades := make([]string, 0, len(logs))
	for _, log := range logs {
		var other struct {
			TradeNo string `json:"trade_no"`
		}
		if common.UnmarshalJsonStr(log.Other, &other) == nil && other.TradeNo != "" {
			trades = append(trades, other.TradeNo)
		}
	}
	byTrade := make(map[LogExportFundingKey]TopUp)
	for start := 0; start < len(trades); start += logExportFundingBatchSize {
		var batch []TopUp
		if err := db.Select("user_id", "trade_no", "funding_source", "payment_provider", "payment_method", "payment_snapshot", "complete_time", "status").
			Where("trade_no IN ?", trades[start:min(start+logExportFundingBatchSize, len(trades))]).Find(&batch).Error; err != nil {
			return nil, err
		}
		for _, topup := range batch {
			byTrade[LogExportFundingKey{UserID: int64(topup.UserId), RequestID: topup.TradeNo}] = topup
		}
	}
	legacy := make([]*Log, 0)
	for _, log := range logs {
		var other struct {
			TradeNo string `json:"trade_no"`
		}
		if common.UnmarshalJsonStr(log.Other, &other) == nil && other.TradeNo != "" {
			if topup, ok := byTrade[LogExportFundingKey{UserID: int64(log.UserId), RequestID: other.TradeNo}]; ok {
				result[log] = topup
			}
			continue
		}
		if _, _, ok := legacyTopupReceipt(log); ok {
			legacy = append(legacy, log)
		}
	}
	// Bounded owner/time queries; ambiguous windows remain unresolved across pages.
	for start := 0; start < len(legacy); start += 50 {
		batch := legacy[start:min(start+50, len(legacy))]
		orders, peers := db.Where("1 = 0"), LOG_DB.WithContext(ctx).Where("1 = 0")
		for _, log := range batch {
			orders = orders.Or("user_id = ? AND complete_time >= ? AND complete_time <= ?", log.UserId, log.CreatedAt-2, log.CreatedAt)
			peers = peers.Or("user_id = ? AND type = ? AND created_at >= ? AND created_at <= ?", log.UserId, LogTypeTopup, log.CreatedAt-2, log.CreatedAt+2)
		}
		var candidates []TopUp
		if err := orders.Select("id,user_id,trade_no,funding_source,payment_provider,payment_method,payment_snapshot,complete_time,status").Limit(1001).Find(&candidates).Error; err != nil {
			return nil, err
		}
		var nearby []*Log
		if err := peers.Select("id,user_id,type,created_at,content,other").Limit(1001).Find(&nearby).Error; err != nil {
			return nil, err
		}
		if len(candidates) > 1000 || len(nearby) > 1000 {
			continue
		}
		for _, log := range batch {
			var matches []TopUp
			for _, topup := range candidates {
				if legacyTopupMatches(log, &topup) {
					matches = append(matches, topup)
				}
			}
			if len(matches) != 1 {
				continue
			}
			count := 0
			for _, peer := range nearby {
				var reference struct {
					TradeNo string `json:"trade_no"`
				}
				if peer.UserId == log.UserId && common.UnmarshalJsonStr(peer.Other, &reference) == nil && reference.TradeNo == matches[0].TradeNo {
					count++
					continue
				}
				if legacyTopupMatches(peer, &matches[0]) {
					count++
				}
			}
			if count == 1 {
				result[log] = matches[0]
			}
		}
	}
	return result, ctx.Err()
}

// Old Epay callbacks wrote amount/method but no trade_no. Match only a verified
// CNY receipt within the two-second callback boundary, never amount alone.
func legacyTopupReceipt(log *Log) (string, decimal.Decimal, bool) {
	var other struct {
		TradeNo string `json:"trade_no"`
		Source  string `json:"quota_source"`
		Admin   struct {
			Method string `json:"payment_method"`
		} `json:"admin_info"`
	}
	if log.Type != LogTypeTopup || log.UserId <= 0 || log.CreatedAt <= 2 || !strings.HasPrefix(log.Content, "使用在线充值成功，") || common.UnmarshalJsonStr(log.Other, &other) != nil || other.TradeNo != "" || other.Source != "" || (other.Admin.Method != "wxpay" && other.Admin.Method != "alipay") {
		return "", decimal.Zero, false
	}
	_, raw, found := strings.Cut(log.Content, "支付金额：")
	amount, err := decimal.NewFromString(strings.TrimSpace(raw))
	return other.Admin.Method, amount, found && err == nil && amount.IsPositive()
}

func legacyTopupMatches(log *Log, topup *TopUp) bool {
	method, amount, ok := legacyTopupReceipt(log)
	if !ok || topup.UserId != log.UserId || topup.Status != common.TopUpStatusSuccess || topup.PaymentProvider != PaymentProviderEpay || topup.PaymentMethod != method || topup.CompleteTime < log.CreatedAt-2 || topup.CompleteTime > log.CreatedAt {
		return false
	}
	trace := NewTopupPaymentTrace(topup)
	return trace.PaymentReference != "" && trace.Currency == "CNY" && trace.PaidCents != nil && amount.Equal(decimal.NewFromInt(*trace.PaidCents).Div(decimal.NewFromInt(100)))
}

func loadLogExportPricing(ctx context.Context, logs []*Log) (map[LogExportFundingKey]LogExportFunding, map[LogExportFundingKey]LogExportAgencyPricing, error) {
	funding := make(map[LogExportFundingKey]LogExportFunding)
	agencyPricing := make(map[LogExportFundingKey]LogExportAgencyPricing)
	if DB == nil || len(logs) == 0 {
		return funding, agencyPricing, ctx.Err()
	}
	chargeIDs := make([]string, 0, len(logs))
	seen := make(map[string]struct{}, len(logs))
	for _, log := range logs {
		if strings.TrimSpace(log.RequestId) == "" {
			continue
		}
		if _, exists := seen[log.RequestId]; exists {
			continue
		}
		seen[log.RequestId] = struct{}{}
		chargeIDs = append(chargeIDs, log.RequestId)
	}
	if len(chargeIDs) == 0 {
		return funding, agencyPricing, ctx.Err()
	}
	db := DB.WithContext(ctx)
	if db.Migrator().HasTable(&AgencyFundingAllocation{}) {
		allocations := make([]AgencyFundingAllocation, 0)
		for start := 0; start < len(chargeIDs); start += logExportFundingBatchSize {
			end := min(start+logExportFundingBatchSize, len(chargeIDs))
			var batch []AgencyFundingAllocation
			if err := db.Where("charge_id IN ?", chargeIDs[start:end]).Find(&batch).Error; err != nil {
				return nil, nil, err
			}
			allocations = append(allocations, batch...)
		}
		for _, allocation := range allocations {
			paid, nonpaid, debt, err := agencyFundingAllocationActiveParts(allocation)
			if err != nil {
				continue
			}
			if paid <= 0 && nonpaid <= 0 && debt <= 0 {
				continue
			}
			key := LogExportFundingKey{UserID: allocation.UserID, RequestID: allocation.ChargeID}
			current := funding[key]
			current.PaidQuota += paid
			var source logExportSourceSnapshot
			if common.UnmarshalJsonStr(allocation.SourceSnapshotJSON, &source) == nil && isRedemptionSource(source.SourceKind) {
				current.NonpaidQuota += nonpaid
			}
			current.DebtQuota += debt
			funding[key] = current
		}
	}

	if db.Migrator().HasTable(&AgencyBillingOperation{}) {
		invalidPricing := make(map[LogExportFundingKey]struct{})
		for start := 0; start < len(chargeIDs); start += logExportFundingBatchSize {
			end := min(start+logExportFundingBatchSize, len(chargeIDs))
			var operations []AgencyBillingOperation
			if err := db.Where("charge_id IN ? AND operation = ?", chargeIDs[start:end], "finalize").Find(&operations).Error; err != nil {
				return nil, nil, err
			}
			for _, operation := range operations {
				var event agencycontract.BillingEvent
				if common.UnmarshalJsonStr(operation.CommittedResult, &event) != nil || event.UserID <= 0 ||
					event.FinancialChargeID != operation.ChargeID || event.StandardQuota < 0 ||
					event.ChargedTotalQuota < 0 || event.SalesBPS < 0 || event.SalesBPS > agencycontract.MaxCoefficientBPS {
					continue
				}
				key := LogExportFundingKey{UserID: event.UserID, RequestID: operation.ChargeID}
				if _, invalid := invalidPricing[key]; invalid {
					continue
				}
				current, exists := agencyPricing[key]
				if exists && (current.SalesBPS != event.SalesBPS || current.QuotaPerUnit != event.QuotaPerUnit || current.ExchangeRate != event.ExchangeRate) {
					delete(agencyPricing, key)
					invalidPricing[key] = struct{}{}
					continue
				}
				if event.StandardQuota > math.MaxInt64-current.StandardQuota ||
					event.ChargedTotalQuota > math.MaxInt64-current.ChargedTotalQuota {
					delete(agencyPricing, key)
					invalidPricing[key] = struct{}{}
					continue
				}
				current.StandardQuota += event.StandardQuota
				current.ChargedTotalQuota += event.ChargedTotalQuota
				current.SalesBPS = event.SalesBPS
				current.QuotaPerUnit = event.QuotaPerUnit
				current.ExchangeRate = event.ExchangeRate
				agencyPricing[key] = current
			}
		}
	}
	return funding, agencyPricing, ctx.Err()
}
