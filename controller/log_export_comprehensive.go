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
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/shopspring/decimal"
	"github.com/xuri/excelize/v2"
)

const comprehensiveBillType = 100

var comprehensiveSummaryHeaders = []string{"用户名", "用户ID", "期间充值金额（元）", "期间消耗金额（元）", "期间已开票金额（元）", "当前已消费未开票金额（元）", "当前用户余额（元）", "当前待审核开票金额（元）", "期间支付凭据缺失笔数", "核算待核对原因"}
var comprehensiveTopupHeaders = []string{"用户名", "用户ID", "充值时间", "充值金额（元）", "聚合平台充值单号", "支付方式", "Epay订单号", "Epay商户订单号", "支付平台交易号（微信/支付宝）", "支付平台商户订单号", "支付平台商户号", "本次充值累计消耗（元）", "本次充值当前剩余（元）", "本次充值累计已开票（元）", "本次充值已消费未开票（元）", "本次充值待审核开票（元）", "本次充值可申请开票（元）", "支付核验状态", "分摊依据", "核算待核对原因"}

const comprehensiveNotice = "期间金额看所选日期；余额、未开票和充值分摊看导出此刻。待审核开票只锁定申请额度，不扣钱包。具体口径、例子及缺失原因见字段说明和核算待核对原因列。"

var comprehensiveDefinitions = [][2]string{
	{"期间充值、消耗、已开票", "只统计所选时间内到账的充值、发生的模型净扣费、开出的发票；不是用户全部历史合计。"},
	{"期间消耗", "模型扣费减本期任务退款。例如本月扣10元、退3元，净消耗7元；退的是上月任务时，本月可能为负。现金退款不是模型消费退款。"},
	{"当前已消费未开票金额", "已使用、但尚未开出发票的充值金额，包含待审核部分。例如已用80元、已开50元，未开票30元。"},
	{"当前待审核开票金额（原开票占用）", "已提交申请、尚未开票的金额，暂不能再次申请，不会再扣钱包。例如未开票30元、申请5元，则待审核5元、还能申请25元。开票后5元转入已开票；驳回或取消后解除占用。0表示当前没有占用。"},
	{"本次充值待审核开票", "上述待审核金额中，分配到这一笔充值的部分；不等于该笔充值已经开票的金额。"},
	{"当前金额与每笔充值分摊", "反映下载这一刻的余额和开票状态，不是所选结束日期的历史余额。未消耗的充值不能开票；未还欠款不计入，还清的模型欠款只计一次。"},
	{"支付核验状态", "已核验：支付网关订单与本地匹配；部分核验：匹配但交易号等字段不全；信息不一致：需核对原订单；暂无法核验：查询失败或超时；未配置核验：支付查询配置缺失；未记录：没有可用支付凭据。核验通过不代表已有完整的消费分摊记录。"},
	{"分摊依据", "资金账本：按逐笔充值资金记录核算；历史重建：旧钱包按已验证充值、当前余额和已结算用量还原；暂无法分摊：缺少核算所需记录，原因列会说明。"},
	{"待核对与币种", "未知金额不当作0或估算。原因列标注充值单号和缺失记录，时间段以外的旧充值也可能影响当前未开票总额。非人民币充值不混入人民币合计。"},
	{"额度折算", "优先按扣费时保存的额度单位和汇率换算；旧记录未保存时按导出时配置换算。"},
}

func topupAllocationIssueLabel(issue string) string {
	switch issue {
	case "payment_snapshot_missing":
		return "未保存充值支付快照（实付金额、币种、支付流水凭据）"
	case "payment_snapshot_invalid":
		return "充值支付快照格式无效"
	case "non_cny_payment":
		return "币种缺失或非人民币，未纳入人民币核算"
	case "payment_reference_missing":
		return "缺少原支付流水凭据"
	case "payment_amount_invalid":
		return "实付金额缺失或无效"
	case "credited_quota_missing":
		return "缺少有效的充值到账额度或额度换算快照，无法分摊消费"
	case "funding_record_missing":
		return "未找到对应充值的资金账本分摊记录"
	case "":
		return ""
	default:
		return "核算凭据不可用，请核对原充值记录"
	}
}

func topupEvidenceLabel(status string) string {
	switch status {
	case "verified":
		return "已核验"
	case "partial":
		return "部分核验（交易信息不全）"
	case "mismatch":
		return "信息不一致"
	case "unavailable":
		return "暂无法核验（查询失败或超时）"
	case "not_configured":
		return "未配置支付核验"
	default:
		return "未记录"
	}
}

func topupAllocationLabel(basis string) string {
	switch basis {
	case "funding_ledger":
		return "资金账本"
	case "legacy_reconstruction":
		return "历史重建"
	default:
		return "暂无法分摊"
	}
}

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
			var issueNotes []string
			issueCount := 0
			pending := make([]*model.TopupTrace, 0, len(traces))
			for i := range traces {
				trace := &traces[i]
				if (params.StartTimestamp == 0 || trace.PaidAt >= params.StartTimestamp) && (params.EndTimestamp == 0 || trace.PaidAt <= params.EndTimestamp) {
					pending = append(pending, trace)
				}
			}
			enrichEpayTraces(lookupContext, pending)
			for _, trace := range traces {
				issue := topupAllocationIssueLabel(trace.AllocationIssue)
				if issue != "" {
					issueCount++
					if len(issueNotes) < 20 {
						issueNotes = append(issueNotes, fmt.Sprintf("充值单%s（ID %d）：%s", trace.TradeNo, trace.TopUpID, issue))
					}
				}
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
				values := []string{user.Username, strconv.Itoa(user.Id), time.Unix(trace.PaidAt, 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04:05"), traceCents(trace.PaidCents), trace.TradeNo}
				values = append(values, paymentTraceExportValues(&trace)...)
				values = append(values, traceCents(trace.ConsumedCents), traceCents(trace.RemainingCents), model.FormatInvoiceCents(trace.IssuedCents), traceCents(trace.UninvoicedCents), model.FormatInvoiceCents(trace.ReservedCents), traceCents(trace.AvailableCents), topupEvidenceLabel(trace.EvidenceStatus), topupAllocationLabel(trace.AllocationBasis), issue)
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
			if issueCount > len(issueNotes) {
				issueNotes = append(issueNotes, fmt.Sprintf("另有%d笔待核对；请按充值单逐笔核对，期间内记录见充值明细", issueCount-len(issueNotes)))
			}
			values := []string{logExportCSVSafe(user.Username), strconv.Itoa(user.Id), paid.Div(decimal.NewFromInt(100)).StringFixed(2), consume.StringFixed(8), model.FormatInvoiceCents(issued), uninvoiced.Div(decimal.NewFromInt(100)).StringFixed(2), balance.StringFixed(8), reserved.Div(decimal.NewFromInt(100)).StringFixed(2), strconv.Itoa(missing), logExportCSVSafe(strings.Join(issueNotes, "；"))}
			if missing > 0 {
				values[2] = "待核对（见原因列）"
			}
			if unknownAllocation {
				values[5] = "待核对（见原因列）"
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
	for _, definition := range comprehensiveDefinitions {
		row := make([]string, width)
		row[0], row[1], row[2] = "字段说明", definition[0], definition[1]
		if err := cw.Write(row); err != nil {
			return err
		}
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
	if _, err := f.NewSheet("字段说明"); err != nil {
		return err
	}
	definitionStyle, err := f.NewStyle(&excelize.Style{Alignment: &excelize.Alignment{WrapText: true, Vertical: "center"}})
	if err != nil {
		return err
	}
	if err := f.SetColWidth("字段说明", "A", "A", 38); err != nil {
		return err
	}
	if err := f.SetColWidth("字段说明", "B", "B", 95); err != nil {
		return err
	}
	for i, definition := range append([][2]string{{"字段 / 口径", "含义与例子"}}, comprehensiveDefinitions...) {
		row := i + 1
		values := []string{definition[0], definition[1]}
		if err := f.SetSheetRow("字段说明", fmt.Sprintf("A%d", row), &values); err != nil {
			return err
		}
		if err := f.SetCellStyle("字段说明", fmt.Sprintf("A%d", row), fmt.Sprintf("B%d", row), definitionStyle); err != nil {
			return err
		}
		if err := f.SetRowHeight("字段说明", row, 68); err != nil {
			return err
		}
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
