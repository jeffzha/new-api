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
var comprehensiveInvoiceHeaders = []string{"行类型", "开票登记时间", "票面开票日期", "用户名", "用户ID", "开票申请单号", "发票号码", "发票代码", "发票抬头", "发票状态", "币种", "发票金额（元，仅汇总行）", "充值时间", "充值金额（元）", "聚合平台充值单号", "支付方式", "Epay订单号", "Epay商户订单号", "支付平台交易号（微信/支付宝）", "支付平台商户订单号", "支付平台商户号", "本次开票分摊金额（元）", "支付核验状态", "关联核对说明"}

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
	{"开票记录时间与状态", "按平台开票登记时间筛选，与用户汇总的期间已开票口径一致，不按申请时间或充值时间筛选；票面日期单列。已作废发票也保留记录，但不计入期间已开票；作废待审核仍计入。未开票的申请不在本表。"},
	{"一张发票关联多笔充值", "每张发票先列一行发票汇总，再列充值分摊。例如50元发票来自两次充值的20元和30元：发票金额列只出现一次50元，分摊金额列分别为20元、30元。两列不要相加；充值金额不是本次开票金额，同一充值也可能用于多张发票。"},
	{"本次开票分摊与支付凭据", "分摊金额取申请时保存的逐笔充值关联，不按当前余额猜算；即使充值发生在所选日期之前也列出。已开票的分摊不再是待审核占用，不会额外扣款。缺少历史关联、金额不符或支付查询失败会单列说明，不伪造交易号或把未知金额填成0。"},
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
func walkComprehensiveBill(ctx context.Context, params model.LogExportParams, summary func([]string) error, detail func([]string) error, invoice func([]string) error) error {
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
			if err := walkComprehensiveInvoices(ctx, lookupContext, params, user, traces, invoice); err != nil {
				return err
			}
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

// Keep invoice and allocation batches bounded independently of the user's
// history. Only exact saved source identities may disclose payment evidence.
func walkComprehensiveInvoices(ctx, lookupContext context.Context, params model.LogExportParams, user model.User, traces []model.TopupTrace, emit func([]string) error) error {
	byID := make(map[int]*model.TopupTrace, len(traces))
	for i := range traces {
		byID[traces[i].TopUpID] = &traces[i]
	}
	lastID := 0
	for {
		query := model.DB.WithContext(ctx).Select("id, application_no, user_id, status, currency_code, total_cents, purchaser_name, invoice_number, invoice_code, invoice_date, issued_at").
			Where("user_id = ? AND id > ? AND issued_at > 0 AND status IN ?", user.Id, lastID, []string{model.InvoiceStatusIssued, model.InvoiceStatusVoidPending, model.InvoiceStatusVoided})
		if params.StartTimestamp > 0 {
			query = query.Where("issued_at >= ?", params.StartTimestamp)
		}
		if params.EndTimestamp > 0 {
			query = query.Where("issued_at <= ?", params.EndTimestamp)
		}
		var applications []model.InvoiceApplication
		if err := query.Order("id asc").Limit(50).Find(&applications).Error; err != nil {
			return err
		}
		if len(applications) == 0 {
			return nil
		}
		ids := make([]int, len(applications))
		for i := range applications {
			ids[i] = applications[i].ID
		}
		var lines []model.InvoiceApplicationLine
		if err := model.DB.WithContext(ctx).Where("application_id IN ?", ids).Order("id asc").Limit(5001).Find(&lines).Error; err != nil {
			return err
		}
		if len(lines) > 5000 {
			return errors.New("开票充值关联超过单批安全上限，未生成不完整账单")
		}
		byApplication := make(map[int][]model.InvoiceApplicationLine, len(applications))
		pending := make(map[int]*model.TopupTrace)
		for _, line := range lines {
			byApplication[line.ApplicationID] = append(byApplication[line.ApplicationID], line)
			trace, found := byID[line.TopUpID]
			if found && trace.TradeNo == line.SourceTradeNo && trace.PaidCents != nil && *trace.PaidCents == line.PaidCents && trace.PaymentReference == line.PaymentReference && line.PaymentReference != "" && trace.EvidenceStatus == "not_recorded" {
				pending[trace.TopUpID] = trace
			}
		}
		lookups := make([]*model.TopupTrace, 0, len(pending))
		for _, trace := range pending {
			lookups = append(lookups, trace)
		}
		enrichEpayTraces(lookupContext, lookups)
		for _, application := range applications {
			if err := ctx.Err(); err != nil {
				return err
			}
			status := "已开票"
			switch application.Status {
			case model.InvoiceStatusVoidPending:
				status = "作废待审核"
			case model.InvoiceStatusVoided:
				status = "已作废（不计期间已开票）"
			}
			date := "未记录"
			if application.InvoiceDate > 0 {
				date = time.Unix(application.InvoiceDate, 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
			}
			base := make([]string, len(comprehensiveInvoiceHeaders))
			copy(base, []string{"发票汇总", time.Unix(application.IssuedAt, 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04:05"), date, user.Username, strconv.Itoa(user.Id), application.ApplicationNo, application.InvoiceNumber, application.InvoiceCode, application.PurchaserName, status, application.CurrencyCode, model.FormatInvoiceCents(application.TotalCents)})
			allocated := decimal.Zero
			sources := byApplication[application.ID]
			for _, line := range sources {
				allocated = allocated.Add(decimal.NewFromInt(line.AllocatedCents))
			}
			if len(sources) == 0 {
				base[23] = "缺少历史开票充值关联，无法列出来源充值及分摊金额"
			} else if !allocated.Equal(decimal.NewFromInt(application.TotalCents)) {
				base[23] = "充值分摊合计与发票金额不一致，请核对原开票申请"
			}
			for i := range base {
				base[i] = logExportCSVSafe(base[i])
			}
			if err := emit(base); err != nil {
				return err
			}
			for _, line := range sources {
				values := append([]string(nil), base...)
				values[0], values[11] = "充值分摊", ""
				values[12], values[13], values[14] = "未记录", model.FormatInvoiceCents(line.PaidCents), line.SourceTradeNo
				values[21] = model.FormatInvoiceCents(line.AllocatedCents)
				trace, found := byID[line.TopUpID]
				issue := ""
				switch {
				case line.AllocatedCents <= 0 || line.PaidCents <= 0 || line.AllocatedCents > line.PaidCents || line.CurrencyCode != "CNY" || application.CurrencyCode != "CNY":
					issue = "开票充值分摊金额或币种异常，请核对原申请"
				case !found:
					issue = "未找到属于该用户的成功充值记录，仅保留开票时的关联快照"
				case trace.TradeNo != line.SourceTradeNo || trace.PaidCents == nil || *trace.PaidCents != line.PaidCents || trace.PaymentReference != line.PaymentReference || line.PaymentReference == "":
					issue = "开票快照与充值支付凭据不一致或不完整，未展示未经核实的支付流水"
				default:
					if trace.PaidAt > 0 {
						values[12] = time.Unix(trace.PaidAt, 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04:05")
					}
				}
				if issue != "" {
					trace = nil
					values[22] = "待核对"
					values[23] = strings.Trim(strings.Join([]string{values[23], issue}, "；"), "；")
				} else {
					values[22] = topupEvidenceLabel(trace.EvidenceStatus)
					if trace.EvidenceStatus != "verified" {
						values[23] = strings.Trim(values[23]+"；支付流水"+values[22]+"，缺失字段未记录", "；")
					}
				}
				copy(values[15:21], paymentTraceExportValues(trace))
				for i := range values {
					values[i] = logExportCSVSafe(values[i])
				}
				if err := emit(values); err != nil {
					return err
				}
			}
			lastID = application.ID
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
	width := 1 + len(comprehensiveSummaryHeaders) + len(comprehensiveTopupHeaders) + len(comprehensiveInvoiceHeaders)
	for _, value := range []string{"综合汇总", comprehensiveNotice, comprehensivePeriod(params)} {
		row := make([]string, width)
		row[0] = value
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	headers := append([]string{"记录类型"}, comprehensiveSummaryHeaders...)
	headers = append(headers, comprehensiveTopupHeaders...)
	headers = append(headers, comprehensiveInvoiceHeaders...)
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
	}, func(v []string) error {
		row := make([]string, width)
		row[0] = "开票记录"
		copy(row[1+len(comprehensiveSummaryHeaders)+len(comprehensiveTopupHeaders):], v)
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
	if _, err := f.NewSheet("开票记录"); err != nil {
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
	invoiceHeader, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}, Fill: excelize.Fill{Type: "pattern", Color: []string{"E7EFED"}, Pattern: 1}, Alignment: &excelize.Alignment{WrapText: true, Vertical: "center"}})
	if err != nil {
		return err
	}
	invoiceSummary, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}, Fill: excelize.Fill{Type: "pattern", Color: []string{"F3F4F6"}, Pattern: 1}})
	if err != nil {
		return err
	}
	writers := make([]*excelize.StreamWriter, 3)
	indexes := []int{5, 5, 5}
	for i, name := range []string{"用户汇总", "充值明细", "开票记录"} {
		sw, err := f.NewStreamWriter(name)
		if err != nil {
			return err
		}
		writers[i] = sw
		headers := comprehensiveSummaryHeaders
		if i == 1 {
			headers = comprehensiveTopupHeaders
		} else if i == 2 {
			headers = comprehensiveInvoiceHeaders
		}
		if err := sw.SetColWidth(1, len(headers), 26); err != nil {
			return err
		}
		if i == 2 {
			for _, span := range [][2]int{{6, 8}, {15, 21}} {
				if err := sw.SetColWidth(span[0], span[1], 34); err != nil {
					return err
				}
			}
			if err := sw.SetColWidth(24, 24, 65); err != nil {
				return err
			}
		}
		lastColumn, _ := excelize.ColumnNumberToName(len(headers))
		for _, row := range []string{"1", "2", "3"} {
			if err := sw.MergeCell("A"+row, lastColumn+row); err != nil {
				return err
			}
		}
		panes := &excelize.Panes{Freeze: true, YSplit: 4, TopLeftCell: "A5", ActivePane: "bottomLeft"}
		if i == 2 {
			panes.XSplit, panes.TopLeftCell, panes.ActivePane = 5, "F5", "bottomRight"
		}
		if err := f.SetPanes(name, panes); err != nil {
			return err
		}
		title, notice, headerStyle := "综合汇总", comprehensiveNotice, header
		if i == 2 {
			title, notice, headerStyle = "综合汇总 - 开票记录", "按开票登记时间筛选。浅灰行为发票汇总，随后为来源充值分摊；发票金额只列一次。分摊金额不是额外扣款，来源充值可早于所选时间。已作废记录不计期间已开票。", invoiceHeader
		}
		if err := sw.SetRow("A1", []any{title}); err != nil {
			return err
		}
		if err := sw.SetRow("A2", []any{notice}); err != nil {
			return err
		}
		if err := sw.SetRow("A3", []any{comprehensivePeriod(params)}); err != nil {
			return err
		}
		cells := make([]any, len(headers))
		for j, v := range headers {
			cells[j] = excelize.Cell{Value: v, StyleID: headerStyle}
		}
		opts := excelize.RowOpts{}
		if i == 2 {
			opts.Height = 44
		}
		if err := sw.SetRow("A4", cells, opts); err != nil {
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
			if index == 2 && values[0] == "发票汇总" {
				cells[i] = excelize.Cell{Value: v, StyleID: invoiceSummary}
			}
		}
		cell, _ := excelize.CoordinatesToCellName(1, indexes[index])
		indexes[index]++
		return writers[index].SetRow(cell, cells)
	}
	if err := walkComprehensiveBill(ctx, params, func(v []string) error { return write(0, v) }, func(v []string) error { return write(1, v) }, func(v []string) error { return write(2, v) }); err != nil {
		return err
	}
	for _, sw := range writers {
		if err := sw.Flush(); err != nil {
			return err
		}
	}
	return f.Write(w)
}
