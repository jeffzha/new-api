package controller

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/shopspring/decimal"
	"github.com/xuri/excelize/v2"
)

const comprehensiveBillType = 100

var comprehensiveSummaryHeaders = []string{"用户名", "用户ID", "期间充值金额（元）", "期间消耗金额（元）", "期间已开票金额（元）", "当前已消费未开票金额（元）", "当前用户余额（元）", "当前开票占用金额（元）", "期间支付凭据缺失笔数"}
var comprehensiveTopupHeaders = []string{"用户名", "用户ID", "充值时间", "充值金额（元）", "聚合平台充值单号", "Epay订单号", "Epay商户订单号", "微信订单号", "微信商户订单号", "微信商户号", "本次充值累计消耗（元）", "本次充值当前剩余（元）", "本次充值累计已开票（元）", "本次充值已消费未开票（元）", "本次充值开票占用（元）", "本次充值可申请开票（元）", "支付核验状态", "分摊依据"}

const comprehensiveNotice = "充值、消耗、已开票按所选时间段统计；消耗为逐笔扣费减期间任务退款，跨期退款可能使本期净消耗为负。优先使用冻结换算凭据，旧日志无换算快照时按导出时额度单位与汇率折算。未开票、开票占用、余额及每笔充值分摊为导出时状态，不是期末历史快照。未开票仅含已消费部分，包含审核占用；可申请金额另扣审核占用。未偿还欠款不计可开票，已偿还模型欠款仅计一次。缺失凭据显示未记录，外币不混入人民币合计。旧钱包分摊为历史重建。"

var errComprehensiveSettlement = errors.New("存在缺少有效结算换算凭据的记录，无法生成准确汇总，请联系管理员核对")

// Logs contain individual charge/refund deltas. A request-level finalized total
// must not be counted once for each segment or replace the original precharge.
func comprehensiveLogMoney(log *model.Log, pricing model.LogExportAgencyPricing, hasPricing bool) (decimal.Decimal, bool, error) {
	var facts struct {
		QuotaPerUnit *decimal.Decimal `json:"quota_per_unit"`
		ExchangeRate *decimal.Decimal `json:"exchange_rate"`
		CNYPerUSD    *decimal.Decimal `json:"cny_per_usd"`
		Currency     string           `json:"settlement_currency"`
		TaskID       string           `json:"task_id"`
	}
	if common.UnmarshalJsonStr(log.Other, &facts) != nil || log.Quota < 0 {
		return decimal.Zero, false, errComprehensiveSettlement
	}
	if log.Type == model.LogTypeRefund && facts.TaskID == "" {
		return decimal.Zero, false, nil // Cash refunds are not model consumption.
	}
	if math.IsNaN(operation_setting.USDExchangeRate) || math.IsInf(operation_setting.USDExchangeRate, 0) || math.IsNaN(common.QuotaPerUnit) || math.IsInf(common.QuotaPerUnit, 0) {
		return decimal.Zero, false, errComprehensiveSettlement
	}
	unit := decimal.NewFromFloat(common.QuotaPerUnit)
	if facts.QuotaPerUnit != nil {
		unit = *facts.QuotaPerUnit
	}
	rate := decimal.NewFromFloat(operation_setting.USDExchangeRate)
	if facts.Currency != "" && facts.Currency != "CNY" && facts.Currency != "USD" {
		return decimal.Zero, false, errComprehensiveSettlement
	}
	if facts.CNYPerUSD != nil {
		rate = *facts.CNYPerUSD
	}
	if facts.ExchangeRate != nil {
		rate = *facts.ExchangeRate
	}
	if hasPricing {
		var err error
		unit, err = decimal.NewFromString(pricing.QuotaPerUnit)
		if err != nil {
			return decimal.Zero, false, errComprehensiveSettlement
		}
		rate, err = decimal.NewFromString(pricing.ExchangeRate)
		if err != nil {
			return decimal.Zero, false, errComprehensiveSettlement
		}
	}
	if log.Quota == 0 {
		return decimal.Zero, true, nil
	}
	if unit.LessThanOrEqual(decimal.Zero) || rate.LessThanOrEqual(decimal.Zero) {
		return decimal.Zero, false, errComprehensiveSettlement
	}
	amount := decimal.NewFromInt(int64(log.Quota)).Div(unit).Mul(rate)
	if log.Type == model.LogTypeRefund {
		amount = amount.Neg()
	}
	return amount, true, nil
}

func traceCents(value *int64) string {
	if value == nil {
		return "未记录"
	}
	return model.FormatInvoiceCents(*value)
}

// One user at a time, bounded top-up projections and keyset log batches. The
// existing disk-backed writer caps output size and prevents partial downloads.
func walkComprehensiveBill(ctx context.Context, params model.LogExportParams, summary func([]string) error, detail func([]string) error) error {
	if params.StartTimestamp < 0 || params.EndTimestamp < 0 || (params.EndTimestamp > 0 && params.StartTimestamp > params.EndTimestamp) {
		return errors.New("账单时间范围无效")
	}
	var lastID int
	lookupContext, cancelLookups := context.WithTimeout(ctx, 15*time.Second)
	defer cancelLookups()
	for {
		q := model.DB.WithContext(ctx).Select("id, username, quota").Where("id > ?", lastID).Order("id asc").Limit(50)
		if !params.IsAdmin {
			q = q.Where("id = ?", params.UserID)
		} else if params.Username != "" {
			q = q.Where("username = ?", params.Username)
		}
		var users []model.User
		if err := q.Find(&users).Error; err != nil {
			return err
		}
		if len(users) == 0 {
			return nil
		}
		for _, user := range users {
			if err := ctx.Err(); err != nil {
				return err
			}
			traces, err := model.GetTopupTraces(ctx, user.Id)
			if err != nil {
				return err
			}
			paid, uninvoiced, reserved := decimal.Zero, decimal.Zero, decimal.Zero
			missing := 0
			unknownAllocation := false
			pending := make([]*model.TopupTrace, 0, len(traces))
			for i := range traces {
				trace := &traces[i]
				if (params.StartTimestamp == 0 || trace.PaidAt >= params.StartTimestamp) && (params.EndTimestamp == 0 || trace.PaidAt <= params.EndTimestamp) {
					pending = append(pending, trace)
				}
			}
			enrichEpayTraces(lookupContext, pending)
			for _, trace := range traces {
				if trace.UninvoicedCents == nil {
					unknownAllocation = true
				}
				if trace.UninvoicedCents != nil {
					uninvoiced = uninvoiced.Add(decimal.NewFromInt(*trace.UninvoicedCents))
				}
				reserved = reserved.Add(decimal.NewFromInt(trace.ReservedCents))
				if (params.StartTimestamp > 0 && trace.PaidAt < params.StartTimestamp) || (params.EndTimestamp > 0 && trace.PaidAt > params.EndTimestamp) {
					continue
				}
				if trace.PaidCents == nil {
					missing++
				} else {
					paid = paid.Add(decimal.NewFromInt(*trace.PaidCents))
				}
				values := []string{user.Username, strconv.Itoa(user.Id), time.Unix(trace.PaidAt, 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04:05"), traceCents(trace.PaidCents), trace.TradeNo, trace.PaymentReference, "", trace.WechatTransactionID, trace.WechatMerchantOrder, trace.WechatMerchantID, traceCents(trace.ConsumedCents), traceCents(trace.RemainingCents), model.FormatInvoiceCents(trace.IssuedCents), traceCents(trace.UninvoicedCents), model.FormatInvoiceCents(trace.ReservedCents), traceCents(trace.AvailableCents), trace.EvidenceStatus, trace.AllocationBasis}
				if trace.Provider == model.PaymentProviderEpay {
					values[6] = trace.TradeNo
				}
				for i := range values {
					values[i] = logExportCSVSafe(values[i])
				}
				if err := detail(values); err != nil {
					return err
				}
			}
			consume := decimal.Zero
			logParams := model.LogExportParams{LogType: model.LogTypeConsume, UserID: user.Id, StartTimestamp: params.StartTimestamp, EndTimestamp: params.EndTimestamp}
			for _, logType := range []int{model.LogTypeConsume, model.LogTypeRefund} {
				logParams.LogType = logType
				err = model.WalkConsumeLogsForExport(ctx, logParams, func(logs []*model.Log, _ map[model.LogExportFundingKey]model.LogExportFunding, prices map[model.LogExportFundingKey]model.LogExportAgencyPricing) error {
					for _, log := range logs {
						pricing, found := prices[model.LogExportFundingKey{UserID: int64(user.Id), RequestID: log.RequestId}]
						amount, include, err := comprehensiveLogMoney(log, pricing, found)
						if err != nil {
							return err
						}
						if include {
							consume = consume.Add(amount)
						}
					}
					return nil
				})
				if err != nil {
					return err
				}
			}
			invoices := model.DB.WithContext(ctx).Model(&model.InvoiceApplication{}).Where("user_id = ? AND status IN ?", user.Id, []string{model.InvoiceStatusIssued, model.InvoiceStatusVoidPending})
			if params.StartTimestamp > 0 {
				invoices = invoices.Where("issued_at >= ?", params.StartTimestamp)
			}
			if params.EndTimestamp > 0 {
				invoices = invoices.Where("issued_at <= ?", params.EndTimestamp)
			}
			var issued int64
			if err := invoices.Select("COALESCE(SUM(total_cents), 0)").Scan(&issued).Error; err != nil {
				return err
			}
			balance := decimal.NewFromInt(int64(user.Quota)).Div(decimal.NewFromFloat(common.QuotaPerUnit)).Mul(decimal.NewFromFloat(operation_setting.USDExchangeRate))
			values := []string{logExportCSVSafe(user.Username), strconv.Itoa(user.Id), paid.Div(decimal.NewFromInt(100)).StringFixed(2), consume.StringFixed(8), model.FormatInvoiceCents(issued), uninvoiced.Div(decimal.NewFromInt(100)).StringFixed(2), balance.StringFixed(8), reserved.Div(decimal.NewFromInt(100)).StringFixed(2), strconv.Itoa(missing)}
			if missing > 0 {
				values[2] = "凭据不全，无法完整核算"
			}
			if unknownAllocation {
				values[5] = "凭据不全，无法完整核算"
			}
			if err := summary(values); err != nil {
				return err
			}
			lastID = user.Id
		}
	}
}

func comprehensivePeriod(params model.LogExportParams) string {
	zone := time.FixedZone("CST", 8*3600)
	start, end := "不限", "不限"
	if params.StartTimestamp > 0 {
		start = time.Unix(params.StartTimestamp, 0).In(zone).Format("2006-01-02 15:04:05")
	}
	if params.EndTimestamp > 0 {
		end = time.Unix(params.EndTimestamp, 0).In(zone).Format("2006-01-02 15:04:05")
	}
	return fmt.Sprintf("选择时间段（北京时间）：%s 至 %s；生成时间：%s", start, end, time.Now().In(zone).Format("2006-01-02 15:04:05"))
}

func streamComprehensiveCSV(ctx context.Context, params model.LogExportParams, w io.Writer) error {
	if _, err := io.WriteString(w, "\xEF\xBB\xBF"); err != nil {
		return err
	}
	cw := csv.NewWriter(w)
	width := 1 + len(comprehensiveSummaryHeaders) + len(comprehensiveTopupHeaders)
	for _, value := range []string{"综合汇总", comprehensiveNotice, comprehensivePeriod(params)} {
		row := make([]string, width)
		row[0] = value
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	headers := append([]string{"记录类型"}, comprehensiveSummaryHeaders...)
	headers = append(headers, comprehensiveTopupHeaders...)
	if err := cw.Write(headers); err != nil {
		return err
	}
	err := walkComprehensiveBill(ctx, params, func(v []string) error {
		row := make([]string, width)
		row[0] = "用户汇总"
		copy(row[1:], v)
		return cw.Write(row)
	}, func(v []string) error {
		row := make([]string, width)
		row[0] = "充值明细"
		copy(row[1+len(comprehensiveSummaryHeaders):], v)
		return cw.Write(row)
	})
	if err != nil {
		return err
	}
	cw.Flush()
	return cw.Error()
}

func streamComprehensiveXLSX(ctx context.Context, params model.LogExportParams, w io.Writer, directory string) error {
	f := excelize.NewFile(excelize.Options{TmpDir: directory})
	defer f.Close()
	if err := f.SetSheetName("Sheet1", "用户汇总"); err != nil {
		return err
	}
	if _, err := f.NewSheet("充值明细"); err != nil {
		return err
	}
	header, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}, Fill: excelize.Fill{Type: "pattern", Color: []string{"E7EFED"}, Pattern: 1}})
	if err != nil {
		return err
	}
	writers := make([]*excelize.StreamWriter, 2)
	indexes := []int{5, 5}
	for i, name := range []string{"用户汇总", "充值明细"} {
		sw, err := f.NewStreamWriter(name)
		if err != nil {
			return err
		}
		writers[i] = sw
		headers := comprehensiveSummaryHeaders
		if i == 1 {
			headers = comprehensiveTopupHeaders
		}
		if err := sw.SetColWidth(1, len(headers), 26); err != nil {
			return err
		}
		lastColumn, _ := excelize.ColumnNumberToName(len(headers))
		for _, row := range []string{"1", "2", "3"} {
			if err := sw.MergeCell("A"+row, lastColumn+row); err != nil {
				return err
			}
		}
		if err := f.SetPanes(name, &excelize.Panes{Freeze: true, YSplit: 4, TopLeftCell: "A5", ActivePane: "bottomLeft"}); err != nil {
			return err
		}
		if err := sw.SetRow("A1", []any{"综合汇总"}); err != nil {
			return err
		}
		if err := sw.SetRow("A2", []any{comprehensiveNotice}); err != nil {
			return err
		}
		if err := sw.SetRow("A3", []any{comprehensivePeriod(params)}); err != nil {
			return err
		}
		cells := make([]any, len(headers))
		for j, v := range headers {
			cells[j] = excelize.Cell{Value: v, StyleID: header}
		}
		if err := sw.SetRow("A4", cells); err != nil {
			return err
		}
	}
	write := func(index int, values []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if indexes[index] > excelize.TotalRows {
			return errLogExportExcelRows
		}
		if indexes[index]%500 == 0 {
			entries, err := os.ReadDir(directory)
			if err != nil {
				return err
			}
			var size int64
			for _, entry := range entries {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				size += info.Size()
			}
			if size > 1<<30 {
				return errLogExportTempSize
			}
		}
		cells := make([]any, len(values))
		for i, v := range values {
			if len([]rune(v)) > excelize.TotalCellChars {
				return errLogExportExcelCell
			}
			cells[i] = v
		}
		cell, _ := excelize.CoordinatesToCellName(1, indexes[index])
		indexes[index]++
		return writers[index].SetRow(cell, cells)
	}
	if err := walkComprehensiveBill(ctx, params, func(v []string) error { return write(0, v) }, func(v []string) error { return write(1, v) }); err != nil {
		return err
	}
	for _, sw := range writers {
		if err := sw.Flush(); err != nil {
			return err
		}
	}
	return f.Write(w)
}
