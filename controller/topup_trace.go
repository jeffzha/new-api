package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

var epayTraceClient = &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var epayTraceCache sync.Map

type epayTraceCacheEntry struct {
	trace   model.TopupTrace
	expires time.Time
}

// At most four external lookups, with a single deadline for a detail/report.
func enrichEpayTraces(ctx context.Context, traces []*model.TopupTrace) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	jobs := make(chan *model.TopupTrace)
	var workers sync.WaitGroup
	for range min(4, len(traces)) {
		workers.Go(func() {
			for trace := range jobs {
				if ctx.Err() != nil {
					trace.EvidenceStatus = "unavailable"
					continue
				}
				enrichEpayTrace(ctx, trace)
			}
		})
	}
	for _, trace := range traces {
		jobs <- trace
	}
	close(jobs)
	workers.Wait()
}

// Query only after local ownership and paid receipt verification. Gateway keys
// stay server-side; never return or log the credential-bearing query URL.
func enrichEpayTrace(ctx context.Context, trace *model.TopupTrace) {
	if trace.Provider != model.PaymentProviderEpay || (trace.Method != "wxpay" && trace.Method != "alipay") {
		return
	}
	trace.PaymentTransactionID, trace.PaymentMerchantOrder, trace.PaymentMerchantID = "", "", ""
	trace.WechatTransactionID, trace.WechatMerchantID = "", ""
	if trace.PaidCents == nil {
		trace.EvidenceStatus = "not_recorded"
		return
	}
	base, key, pid := operation_setting.PayAddress, operation_setting.EpayKey, operation_setting.EpayId
	if base == "" || key == "" || pid == "" {
		trace.EvidenceStatus = "not_configured"
		return
	}
	amountKey := "unknown"
	if trace.PaidCents != nil {
		amountKey = fmt.Sprint(*trace.PaidCents)
	}
	cacheKey := fmt.Sprintf("%s|%s|%x|%s|%s|%s|%s", base, pid, sha256.Sum256([]byte(key)), trace.Method, trace.TradeNo, trace.PaymentReference, amountKey)
	if value, ok := epayTraceCache.Load(cacheKey); ok {
		entry := value.(epayTraceCacheEntry)
		if time.Now().Before(entry.expires) {
			trace.PaymentTransactionID, trace.PaymentMerchantOrder, trace.PaymentMerchantID = entry.trace.PaymentTransactionID, entry.trace.PaymentMerchantOrder, entry.trace.PaymentMerchantID
			trace.WechatTransactionID, trace.WechatMerchantID = entry.trace.WechatTransactionID, entry.trace.WechatMerchantID
			trace.WechatMerchantOrder, trace.PaymentReference = entry.trace.WechatMerchantOrder, entry.trace.PaymentReference
			trace.EvidenceStatus = entry.trace.EvidenceStatus
			return
		}
		epayTraceCache.Delete(cacheKey)
	}
	trace.EvidenceStatus = "unavailable"
	defer func() {
		ttl := 30 * time.Second
		if trace.EvidenceStatus == "verified" || trace.EvidenceStatus == "partial" {
			ttl = 5 * time.Minute
		}
		count := 0
		epayTraceCache.Range(func(k, v any) bool {
			count++
			if count >= 2048 {
				epayTraceCache.Delete(k)
			}
			return true
		})
		epayTraceCache.Store(cacheKey, epayTraceCacheEntry{trace: *trace, expires: time.Now().Add(ttl)})
	}()
	u, err := url.Parse(strings.TrimRight(base, "/") + "/api.php")
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return
	}
	q := u.Query()
	q.Set("act", "order")
	q.Set("pid", pid)
	q.Set("key", key)
	q.Set("out_trade_no", trace.TradeNo)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return
	}
	response, err := epayTraceClient.Do(req)
	if err != nil {
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 64*1024+1))
	if err != nil || len(data) > 64*1024 {
		return
	}
	var order struct {
		Code       int    `json:"code"`
		TradeNo    string `json:"trade_no"`
		OutTradeNo string `json:"out_trade_no"`
		APITradeNo string `json:"api_trade_no"`
		MerchantID string `json:"mch_id"`
		Money      string `json:"money"`
		Type       string `json:"type"`
		Status     int    `json:"status"`
	}
	if common.Unmarshal(data, &order) != nil || order.Code != 1 {
		return
	}
	if order.OutTradeNo != trace.TradeNo || order.TradeNo == "" || order.Status != 1 || order.Type != trace.Method ||
		(trace.PaymentReference != "" && order.TradeNo != trace.PaymentReference) {
		trace.EvidenceStatus = "mismatch"
		return
	}
	if trace.PaidCents != nil {
		amount, err := decimal.NewFromString(order.Money)
		if err != nil || !amount.Equal(decimal.NewFromInt(*trace.PaidCents).Div(decimal.NewFromInt(100))) {
			trace.EvidenceStatus = "mismatch"
			return
		}
	}
	for _, value := range []string{order.TradeNo, order.APITradeNo, order.MerchantID} {
		if len(value) > 255 || strings.ContainsAny(value, "\r\n\t") {
			trace.EvidenceStatus = "mismatch"
			return
		}
	}
	trace.PaymentReference, trace.PaymentMerchantOrder = order.TradeNo, order.TradeNo
	trace.PaymentTransactionID, trace.PaymentMerchantID = order.APITradeNo, order.MerchantID
	if trace.Method == "wxpay" {
		trace.WechatMerchantOrder = order.TradeNo
		trace.WechatTransactionID, trace.WechatMerchantID = order.APITradeNo, order.MerchantID
	}
	trace.EvidenceStatus = "verified"
	if order.APITradeNo == "" {
		trace.EvidenceStatus = "partial"
	}
}

// Shared by both bill schemas; unrelated payment methods never get WeChat IDs.
func paymentTraceExportValues(trace *model.TopupTrace) []string {
	if trace == nil {
		return []string{"未记录", "未记录", "未记录", "未记录", "未记录", "未记录"}
	}
	method := trace.Method
	switch method {
	case "wxpay":
		method = "微信支付"
	case "alipay":
		method = "支付宝"
	case "":
		method = "未记录"
	}
	merchant, epayOrder := "", ""
	if trace.Provider == model.PaymentProviderEpay {
		merchant = trace.TradeNo
		epayOrder = trace.PaymentReference
	}
	values := []string{method, epayOrder, merchant, trace.PaymentTransactionID, trace.PaymentMerchantOrder, trace.PaymentMerchantID}
	for i := range values {
		if values[i] == "" {
			values[i] = "未记录"
		}
	}
	return values
}

func GetLogTopupTrace(c *gin.Context) {
	tradeNo := strings.TrimSpace(c.Query("trade_no"))
	if c.Query("log_id") != "" {
		if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
			common.ApiErrorMsg(c, "充值订单不存在")
			return
		}
		logID, err := strconv.Atoi(c.Query("log_id"))
		if err != nil || logID <= 0 {
			common.ApiErrorMsg(c, "充值订单不存在")
			return
		}
		query := model.LOG_DB.WithContext(c.Request.Context()).Where("id = ? AND type = ?", logID, model.LogTypeTopup)
		if c.GetInt("role") < common.RoleAdminUser {
			query = query.Where("user_id = ?", c.GetInt("id"))
		}
		var log model.Log
		if query.First(&log).Error != nil {
			common.ApiErrorMsg(c, "充值订单不存在")
			return
		}
		topups, err := model.LoadLogExportTopups(c.Request.Context(), []*model.Log{&log})
		if err != nil {
			common.ApiError(c, err)
			return
		}
		topup, ok := topups[&log]
		if !ok {
			common.ApiErrorMsg(c, "充值订单不存在")
			return
		}
		tradeNo = topup.TradeNo
	}
	if tradeNo == "" || len(tradeNo) > 255 {
		common.ApiErrorMsg(c, "充值订单不存在")
		return
	}
	// Resolve by order and authenticated owner, not a caller-supplied user ID.
	query := model.DB.WithContext(c.Request.Context()).Select("user_id, trade_no").Where("trade_no = ?", tradeNo)
	if c.GetInt("role") < common.RoleAdminUser {
		query = query.Where("user_id = ?", c.GetInt("id"))
	}
	var topup model.TopUp
	if err := query.First(&topup).Error; err != nil {
		common.ApiErrorMsg(c, "充值订单不存在")
		return
	}
	trace, err := model.GetTopupTrace(c.Request.Context(), topup.UserId, tradeNo)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	enrichEpayTrace(c.Request.Context(), trace)
	c.Header("Cache-Control", "no-store")
	common.ApiSuccess(c, trace)
}

func attachInvoiceTraces(c *gin.Context, application *model.InvoiceApplication, response *invoiceApplicationResponse) error {
	traces, err := model.GetTopupTraces(c.Request.Context(), application.UserID)
	if err != nil {
		return err
	}
	byID := make(map[int]model.TopupTrace, len(traces))
	for _, trace := range traces {
		byID[trace.TopUpID] = trace
	}
	pending := make([]*model.TopupTrace, 0, len(response.Lines))
	for i := range response.Lines {
		trace, ok := byID[response.Lines[i].TopUpID]
		if !ok || trace.TradeNo != response.Lines[i].SourceTradeNo {
			continue
		}
		response.Lines[i].Recharge = &trace
		pending = append(pending, &trace)
	}
	enrichEpayTraces(c.Request.Context(), pending)
	c.Header("Cache-Control", "no-store")
	return nil
}
