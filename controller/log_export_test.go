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

package controller

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestComprehensiveLogMoneyRejectsInvalidEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, other      string
		quota, typ       int
		want             string
		include, invalid bool
	}{
		{"frozen numeric units", `{"quota_per_unit":100,"exchange_rate":2}`, 25, model.LogTypeConsume, "0.5", true, false},
		{"frozen string units and refund", `{"quota_per_unit":"100","exchange_rate":"2","task_id":"task"}`, 25, model.LogTypeRefund, "-0.5", true, false},
		{"cash refund excluded", `{"quota_source":"payment_refund"}`, 25, model.LogTypeRefund, "0", false, false},
		{"invalid unit", `{"quota_per_unit":0}`, 25, model.LogTypeConsume, "0", false, true},
		{"unknown currency", `{"quota_per_unit":100,"settlement_currency":"EUR"}`, 25, model.LogTypeConsume, "0", false, true},
		{"invalid receipt", `{"quota_per_unit":"bad"}`, 25, model.LogTypeConsume, "0", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			amount, include, err := comprehensiveLogMoney(&model.Log{Quota: tc.quota, Type: tc.typ, Other: tc.other}, model.LogExportAgencyPricing{}, false)
			if tc.invalid {
				require.ErrorIs(t, err, errComprehensiveSettlement)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, amount.String())
			assert.Equal(t, tc.include, include)
		})
	}
}

func TestPaymentTraceRejectsUnverifiedEvidence(t *testing.T) {
	oldAddress, oldKey, oldPID := operation_setting.PayAddress, operation_setting.EpayKey, operation_setting.EpayId
	t.Cleanup(func() {
		operation_setting.PayAddress, operation_setting.EpayKey, operation_setting.EpayId = oldAddress, oldKey, oldPID
		epayTraceCache.Clear()
	})
	for _, tc := range []struct {
		name, method, money, transaction, want string
		missingReceipt, canceled, unavailable  bool
	}{
		{name: "alipay without merchant ID", method: "alipay", money: "100.00", transaction: "alipay-transaction", want: "verified"},
		{name: "wrong method", method: "wxpay", money: "100.00", transaction: "wechat-transaction", want: "mismatch"},
		{name: "wrong amount", method: "alipay", money: "99.99", transaction: "alipay-transaction", want: "mismatch"},
		{name: "missing transaction", method: "alipay", money: "100.00", want: "partial"},
		{name: "missing receipt", missingReceipt: true, want: "not_recorded"},
		{name: "canceled export lookup", canceled: true, want: "unavailable"},
		{name: "payment service unavailable", unavailable: true, want: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			epayTraceCache.Clear()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.missingReceipt || tc.canceled {
					t.Error("unverified or canceled trace queried provider")
				}
				if tc.unavailable {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				payload, err := common.Marshal(map[string]any{"code": 1, "trade_no": "epay-order", "out_trade_no": "local-order", "api_trade_no": tc.transaction, "money": tc.money, "type": tc.method, "status": 1})
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = w.Write(payload)
			}))
			defer server.Close()
			operation_setting.PayAddress, operation_setting.EpayKey, operation_setting.EpayId = server.URL, "test-only-secret", "1"
			paid := int64(10000)
			trace := model.TopupTrace{Provider: model.PaymentProviderEpay, Method: "alipay", TradeNo: "local-order", PaymentReference: "epay-order", PaidCents: &paid}
			if tc.missingReceipt {
				trace.PaidCents = nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			enrichEpayTraces(ctx, []*model.TopupTrace{&trace})
			assert.Equal(t, tc.want, trace.EvidenceStatus)
			assert.Empty(t, trace.WechatTransactionID)
			if tc.want == "verified" {
				assert.Equal(t, tc.transaction, trace.PaymentTransactionID)
			} else {
				assert.Empty(t, trace.PaymentTransactionID)
			}
			if tc.want == "mismatch" && tc.method == "wxpay" {
				trace.Method = "wxpay"
				enrichEpayTrace(context.Background(), &trace)
				assert.Equal(t, "verified", trace.EvidenceStatus, "cache must not mix payment methods")
				assert.Equal(t, tc.transaction, trace.WechatTransactionID)
			}
		})
	}
}

func TestComprehensiveBillAndPaymentTrace(t *testing.T) {
	previousRate := operation_setting.USDExchangeRate
	operation_setting.USDExchangeRate = 7.3
	t.Cleanup(func() { operation_setting.USDExchangeRate = previousRate })
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var db *gorm.DB
			var err error
			switch dialect {
			case "mysql":
				if os.Getenv("TEST_MYSQL_DSN") == "" {
					t.Skip("isolated MySQL is not configured")
				}
				db, err = gorm.Open(mysql.Open(os.Getenv("TEST_MYSQL_DSN")), &gorm.Config{})
			case "postgres":
				if os.Getenv("TEST_POSTGRES_DSN") == "" {
					t.Skip("isolated PostgreSQL is not configured")
				}
				db, err = gorm.Open(postgres.Open(os.Getenv("TEST_POSTGRES_DSN")), &gorm.Config{})
			default:
				db, err = gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			}
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			versionQuery := "SELECT version()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("database version: %s", version)
			tables := []any{&model.InvoiceApplicationLine{}, &model.User{}, &model.TopUp{}, &model.Log{}, &model.InvoiceApplication{}, &model.AgencyFundingAllocation{}, &model.AgencyBillingOperation{}}
			require.NoError(t, db.Migrator().DropTable(tables...))
			t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(tables...)) })
			require.NoError(t, db.AutoMigrate(tables...))
			oldDB, oldLogDB := model.DB, model.LOG_DB
			oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
			model.DB, model.LOG_DB = db, db
			common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
			t.Cleanup(func() { model.DB, model.LOG_DB = oldDB, oldLogDB; common.SetDatabaseTypes(oldMain, oldLog) })
			oldAddress, oldKey, oldPID := operation_setting.PayAddress, operation_setting.EpayKey, operation_setting.EpayId
			operation_setting.PayAddress = ""
			t.Cleanup(func() {
				operation_setting.PayAddress, operation_setting.EpayKey, operation_setting.EpayId = oldAddress, oldKey, oldPID
				epayTraceCache.Clear()
			})
			owner := model.User{Username: "trace-owner", AffCode: "trace-owner-aff", Quota: 60, UsedQuota: 40}
			other := model.User{Username: "another-owner", AffCode: "another-owner-aff"}
			require.NoError(t, db.Create(&owner).Error)
			require.NoError(t, db.Create(&other).Error)
			topup := model.TopUp{UserId: owner.Id, TradeNo: "business-order", PaymentProvider: model.PaymentProviderEpay, PaymentMethod: "wxpay", Status: common.TopUpStatusSuccess, CompleteTime: 100,
				PaymentParams: "private-payment-secret", PaymentSnapshot: `{"actual_money":"100.00","currency_code":"CNY","payment_reference":"202612041234567890123456789"}`,
				QuotaConversionSnapshot: `{"schema_version":1,"calculation":"test","credited_quota":"100"}`, InvoiceIssuedCents: 1000, InvoiceReservedCents: 500}
			require.NoError(t, db.Create(&topup).Error)
			require.NoError(t, db.Create(&model.TopUp{UserId: other.Id, TradeNo: "other-order", Status: common.TopUpStatusSuccess, CompleteTime: 100}).Error)
			require.NoError(t, db.Create(&model.Log{UserId: owner.Id, Username: owner.Username, CreatedAt: 110, Type: model.LogTypeConsume, Quota: 10, Other: `{"quota_per_unit":100}`}).Error)
			for _, log := range []model.Log{
				{Type: model.LogTypeConsume, Quota: 60, RequestId: "segmented", Other: `{"quota_per_unit":"100","exchange_rate":"1","task_id":"task-1"}`},
				{Type: model.LogTypeConsume, Quota: 20, RequestId: "segmented", Other: `{"quota_per_unit":"100","exchange_rate":"1","task_id":"task-1"}`},
				{Type: model.LogTypeRefund, Quota: 30, Other: `{"quota_per_unit":"100","exchange_rate":"1","task_id":"task-1"}`},
				{Type: model.LogTypeRefund, Quota: 999, Other: `{"quota_source":"payment_refund"}`},
				{Type: model.LogTypeRefund, Quota: 999, CreatedAt: 200, Other: `{"quota_per_unit":100,"task_id":"outside-period"}`},
			} {
				log.UserId, log.Username = owner.Id, owner.Username
				if log.CreatedAt == 0 {
					log.CreatedAt = 111
				}
				require.NoError(t, db.Create(&log).Error)
			}
			event, err := common.Marshal(agencycontract.BillingEvent{UserID: int64(owner.Id), FinancialChargeID: "segmented", StandardQuota: 80, ChargedTotalQuota: 80, SalesBPS: 10000, QuotaPerUnit: "100", ExchangeRate: "1"})
			require.NoError(t, err)
			require.NoError(t, db.Create(&model.AgencyBillingOperation{ChargeID: "segmented", Operation: "finalize", OperationID: "segmented-finalize", CommittedResult: string(event)}).Error)
			require.NoError(t, db.Create(&model.InvoiceApplication{UserID: owner.Id, ApplicationNo: "issued-in-period", Status: model.InvoiceStatusIssued, TotalCents: 1000, IssuedAt: 120}).Error)
			params := model.LogExportParams{UserID: owner.Id, StartTimestamp: 90, EndTimestamp: 130}
			var summaries, details [][]string
			require.NoError(t, walkComprehensiveBill(context.Background(), params, func(v []string) error { summaries = append(summaries, v); return nil }, func(v []string) error { details = append(details, v); return nil }, func([]string) error { return nil }))
			require.Len(t, summaries, 1)
			require.Len(t, details, 1)
			assert.Equal(t, []string{"trace-owner", fmt.Sprint(owner.Id), "100.00"}, summaries[0][:3])
			assert.Equal(t, "10.00", summaries[0][4])
			assert.Equal(t, "1.23000000", summaries[0][3])
			assert.Equal(t, "30.00", summaries[0][5])
			assert.Equal(t, "40.00", details[0][11])
			assert.Equal(t, "60.00", details[0][12])
			assert.Equal(t, "25.00", details[0][16])
			assert.NotContains(t, fmt.Sprint(details), "private-payment-secret")
			// Summary is retained even when there is no recharge in the period.
			params.StartTimestamp = 101
			summaries, details = nil, nil
			require.NoError(t, walkComprehensiveBill(context.Background(), params, func(v []string) error { summaries = append(summaries, v); return nil }, func(v []string) error { details = append(details, v); return nil }, func([]string) error { return nil }))
			assert.Len(t, details, 0)
			assert.Equal(t, "0.00", summaries[0][2])
			params.StartTimestamp = 90
			var output bytes.Buffer
			require.NoError(t, streamComprehensiveXLSX(context.Background(), params, &output, t.TempDir()))
			book, err := excelize.OpenReader(bytes.NewReader(output.Bytes()))
			require.NoError(t, err)
			assert.Equal(t, []string{"用户汇总", "充值明细", "开票记录", "字段说明"}, book.GetSheetList())
			invoiceRows, err := book.GetRows("开票记录")
			require.NoError(t, err)
			assert.Contains(t, fmt.Sprint(invoiceRows), "缺少历史开票充值关联")
			assert.Contains(t, mustCellValue(t, book, "字段说明", "B5"), "不会再扣钱包")
			assert.Equal(t, "历史重建", mustCellValue(t, book, "充值明细", "S5"))
			assert.Equal(t, "202612041234567890123456789", mustCellValue(t, book, "充值明细", "G5"))
			require.NoError(t, book.Close())
			output.Reset()
			require.NoError(t, streamComprehensiveCSV(context.Background(), params, &output))
			reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(output.Bytes(), []byte{0xef, 0xbb, 0xbf})))
			_, err = reader.ReadAll()
			require.NoError(t, err) // all CSV rows have the same schema width
			for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest("GET", "/api/log/export?type=100&format=csv&username=another-owner&user_id=999", nil)
				c.Set("id", owner.Id)
				c.Set("role", role)
				writeLogExport(c, logExportQuery(c, role == common.RoleAdminUser))
				require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
				assert.NotContains(t, recorder.Body.String(), "another-owner")
			}
			for _, username := range []string{"", owner.Username, other.Username} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest("GET", "/api/log/export?type=100&format=csv&username="+username, nil)
				c.Set("id", owner.Id)
				c.Set("role", common.RoleRootUser)
				GetAllLogsExport(c)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(recorder.Body.String(), "\xEF\xBB\xBF")))
				rows, err := reader.ReadAll()
				require.NoError(t, err)
				var names []string
				for _, row := range rows {
					if row[0] == "用户汇总" {
						names = append(names, row[1])
					}
				}
				if username == "" {
					assert.Equal(t, []string{owner.Username, other.Username}, names)
				} else {
					assert.Equal(t, []string{username}, names)
				}
			}
			// Unauthorized order lookup must not query Epay or reveal another user.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("out_trade_no") == "alipay-order" {
					_, _ = io.WriteString(w, `{"code":1,"trade_no":"epay-alipay-order","out_trade_no":"alipay-order","api_trade_no":"2026091822001432851428272396","money":"100.00","type":"alipay","status":1}`)
					return
				}
				assert.Equal(t, "business-order", r.URL.Query().Get("out_trade_no"))
				_, _ = io.WriteString(w, `{"code":1,"trade_no":"202612041234567890123456789","out_trade_no":"business-order","api_trade_no":"450000012345678901234567890","money":"100.00","type":"wxpay","status":1}`)
			}))
			defer server.Close()
			operation_setting.PayAddress, operation_setting.EpayKey, operation_setting.EpayId = server.URL, "test-only-secret", "1"
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest("GET", "/api/log/topup-trace?trade_no=other-order", nil)
			c.Set("id", owner.Id)
			c.Set("role", common.RoleCommonUser)
			GetLogTopupTrace(c)
			assert.Contains(t, recorder.Body.String(), `"success":false`)
			trace, err := model.GetTopupTrace(context.Background(), owner.Id, topup.TradeNo)
			require.NoError(t, err)
			enrichEpayTrace(context.Background(), trace)
			assert.Equal(t, "450000012345678901234567890", trace.WechatTransactionID)
			assert.Equal(t, "verified", trace.EvidenceStatus)
			assert.Equal(t, trace.WechatTransactionID, trace.PaymentTransactionID)
			assert.Empty(t, trace.WechatMerchantID)
			application := model.InvoiceApplication{UserID: owner.Id}
			response := invoiceApplicationResponse{Lines: []invoiceLineResponse{{TopUpID: topup.Id, SourceTradeNo: topup.TradeNo}}}
			require.NoError(t, attachInvoiceTraces(c, &application, &response))
			require.NotNil(t, response.Lines[0].Recharge)
			assert.Equal(t, trace.WechatTransactionID, response.Lines[0].Recharge.WechatTransactionID)
			assert.Equal(t, trace.RemainingCents, response.Lines[0].Recharge.RemainingCents)
			trace.PaymentReference = "wrong-receipt"
			trace.WechatTransactionID = ""
			enrichEpayTrace(context.Background(), trace)
			assert.Equal(t, "mismatch", trace.EvidenceStatus)
			assert.Empty(t, trace.WechatTransactionID)
			assert.Empty(t, trace.PaymentTransactionID)
			alipay := model.TopUp{UserId: owner.Id, TradeNo: "alipay-order", PaymentProvider: model.PaymentProviderEpay, PaymentMethod: "alipay", Status: common.TopUpStatusSuccess, CompleteTime: 102,
				PaymentSnapshot: `{"actual_money":"100.00","currency_code":"CNY","payment_reference":"epay-alipay-order"}`, QuotaConversionSnapshot: topup.QuotaConversionSnapshot}
			require.NoError(t, db.Create(&alipay).Error)
			require.NoError(t, db.Create(&model.Log{UserId: owner.Id, Username: owner.Username, CreatedAt: 102, Type: model.LogTypeTopup, Other: `{"quota_source":"online_topup","trade_no":"alipay-order"}`}).Error)
			legacy := model.Log{UserId: owner.Id, Username: owner.Username, CreatedAt: 101, Type: model.LogTypeTopup, Content: "使用在线充值成功，充值金额: ¥100.000000 额度，支付金额：100.000000", Other: `{"admin_info":{"payment_method":"wxpay"}}`}
			require.NoError(t, db.Create(&legacy).Error)
			userLogs, _, err := model.GetUserLogs(owner.Id, model.LogTypeTopup, 101, 101, "", "", 0, 10, "", "", "")
			require.NoError(t, err)
			require.Len(t, userLogs, 1)
			assert.Equal(t, 1, userLogs[0].Id, "ordinary users receive display positions, not database IDs")
			var userOther map[string]any
			require.NoError(t, common.UnmarshalJsonStr(userLogs[0].Other, &userOther))
			assert.Equal(t, topup.TradeNo, userOther["trade_no"])
			assert.NotContains(t, userOther, "admin_info")
			var storedLegacy model.Log
			require.NoError(t, db.First(&storedLegacy, legacy.Id).Error)
			assert.Equal(t, legacy.Other, storedLegacy.Other, "historical linkage must be response-only")
			otherLogs, _, err := model.GetUserLogs(other.Id, model.LogTypeTopup, 101, 101, "", "", 0, 10, "", "", "")
			require.NoError(t, err)
			assert.Empty(t, otherLogs)
			for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest("GET", fmt.Sprintf("/api/log/topup-trace?log_id=%d", legacy.Id), nil)
				c.Set("id", owner.Id)
				c.Set("role", role)
				GetLogTopupTrace(c)
				assert.Contains(t, recorder.Body.String(), `"payment_transaction_id":"450000012345678901234567890"`)
			}
			document, err := loadLogExportDocument(context.Background(), model.LogExportParams{LogType: model.LogTypeTopup, UserID: owner.Id})
			require.NoError(t, err)
			assert.Contains(t, fmt.Sprint(logExportTableRows(document)), "450000012345678901234567890")
			duplicate := legacy
			duplicate.Id = 0
			require.NoError(t, db.Create(&duplicate).Error)
			document, err = loadLogExportDocument(context.Background(), model.LogExportParams{LogType: model.LogTypeTopup, UserID: owner.Id})
			require.NoError(t, err)
			assert.NotContains(t, fmt.Sprint(logExportTableRows(document)), "450000012345678901234567890", "ambiguous legacy logs must not share a receipt")
			require.NoError(t, db.Delete(&duplicate).Error)
			explicit := model.Log{UserId: owner.Id, Username: owner.Username, CreatedAt: 100, Type: model.LogTypeTopup, Other: `{"quota_source":"online_topup","trade_no":"business-order"}`}
			require.NoError(t, db.Create(&explicit).Error)
			claimed, err := model.LoadLogExportTopups(context.Background(), []*model.Log{&legacy})
			require.NoError(t, err)
			assert.Empty(t, claimed, "a referenced order must not also be assigned to a legacy log")
			require.NoError(t, db.Delete(&explicit).Error)
			for _, change := range []struct{ method, amount string }{{"alipay", "100.000000"}, {"wxpay", "99.000000"}} {
				wrong := legacy
				wrong.Content = "使用在线充值成功，充值金额: ¥100.000000 额度，支付金额：" + change.amount
				wrong.Other = fmt.Sprintf(`{"admin_info":{"payment_method":%q}}`, change.method)
				resolved, err := model.LoadLogExportTopups(context.Background(), []*model.Log{&wrong})
				require.NoError(t, err)
				assert.Empty(t, resolved)
			}
			otherReceipt := topup
			otherReceipt.Id, otherReceipt.TradeNo = 0, "ambiguous-receipt"
			require.NoError(t, db.Create(&otherReceipt).Error)
			resolved, err := model.LoadLogExportTopups(context.Background(), []*model.Log{&legacy})
			require.NoError(t, err)
			assert.Empty(t, resolved, "two matching paid receipts must not be guessed")
			require.NoError(t, db.Delete(&otherReceipt).Error)
			recorder = httptest.NewRecorder()
			c, _ = gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest("GET", fmt.Sprintf("/api/log/topup-trace?log_id=%d", legacy.Id), nil)
			c.Set("id", other.Id)
			c.Set("role", common.RoleCommonUser)
			GetLogTopupTrace(c)
			assert.Contains(t, recorder.Body.String(), `"success":false`)
			assert.NotContains(t, recorder.Body.String(), "450000012345678901234567890")
			response = invoiceApplicationResponse{Lines: []invoiceLineResponse{{TopUpID: topup.Id, SourceTradeNo: topup.TradeNo}, {TopUpID: alipay.Id, SourceTradeNo: alipay.TradeNo}}}
			require.NoError(t, attachInvoiceTraces(c, &application, &response))
			require.NotNil(t, response.Lines[1].Recharge)
			assert.Equal(t, "2026091822001432851428272396", response.Lines[1].Recharge.PaymentTransactionID)
			assert.Empty(t, response.Lines[1].Recharge.WechatTransactionID)
			assert.Empty(t, response.Lines[1].Recharge.WechatMerchantOrder)
			for _, typ := range []int{comprehensiveBillType, model.LogTypeTopup} {
				for _, format := range []string{"csv", "xlsx"} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest("GET", fmt.Sprintf("/api/log/self/export?type=%d&format=%s", typ, format), nil)
					c.Set("id", owner.Id)
					c.Set("role", common.RoleRootUser)
					GetUserLogsExport(c)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					content := recorder.Body.String()
					if format == "xlsx" {
						book, err := excelize.OpenReader(bytes.NewReader(recorder.Body.Bytes()))
						require.NoError(t, err)
						sheet := "账单明细"
						if typ == comprehensiveBillType {
							sheet = "充值明细"
						}
						rows, err := book.GetRows(sheet)
						require.NoError(t, err)
						content = fmt.Sprint(rows)
						require.NoError(t, book.Close())
					}
					assert.Contains(t, content, "支付平台交易号（微信/支付宝）")
					assert.Contains(t, content, "支付宝")
					assert.Contains(t, content, "2026091822001432851428272396")
					assert.NotContains(t, content, "test-only-secret")
				}
			}
			t.Run("invoice recharge worksheet", func(t *testing.T) {
				invoice := model.InvoiceApplication{UserID: owner.Id, ApplicationNo: "multi-source-invoice", Status: model.InvoiceStatusIssued, CurrencyCode: "CNY", TotalCents: 1000, IssuedAt: 120, InvoiceDate: 80, InvoiceNumber: "001234567890123456789012", PurchaserName: "=unsafe-title", ReceiverEmail: "private@example.invalid", TaxNumber: "private-tax-number"}
				require.NoError(t, db.Create(&invoice).Error)
				applications := []model.InvoiceApplication{
					{UserID: owner.Id, ApplicationNo: "void-pending-invoice", Status: model.InvoiceStatusVoidPending, CurrencyCode: "CNY", TotalCents: 200, IssuedAt: 130},
					{UserID: owner.Id, ApplicationNo: "voided-invoice", Status: model.InvoiceStatusVoided, CurrencyCode: "CNY", TotalCents: 100, IssuedAt: 105},
					{UserID: owner.Id, ApplicationNo: "outside-invoice", Status: model.InvoiceStatusIssued, IssuedAt: 131},
					{UserID: owner.Id, ApplicationNo: "not-issued-invoice", Status: model.InvoiceStatusApproved, CreatedAt: 120},
					{UserID: other.Id, ApplicationNo: "another-users-invoice", Status: model.InvoiceStatusIssued, IssuedAt: 120},
					{UserID: owner.Id, ApplicationNo: "missing-source-invoice", Status: model.InvoiceStatusIssued, CurrencyCode: "CNY", TotalCents: 300, IssuedAt: 120},
				}
				require.NoError(t, db.Create(&applications).Error)
				ids := []int{invoice.ID}
				for _, application := range applications {
					ids = append(ids, application.ID)
				}
				t.Cleanup(func() {
					require.NoError(t, db.Where("application_id IN ?", ids).Delete(&model.InvoiceApplicationLine{}).Error)
					require.NoError(t, db.Where("id IN ?", ids).Delete(&model.InvoiceApplication{}).Error)
				})
				lines := []model.InvoiceApplicationLine{
					{ApplicationID: invoice.ID, TopUpID: topup.Id, SourceTradeNo: topup.TradeNo, CurrencyCode: "CNY", PaidCents: 10000, AllocatedCents: 400, PaymentReference: "202612041234567890123456789"},
					{ApplicationID: invoice.ID, TopUpID: alipay.Id, SourceTradeNo: alipay.TradeNo, CurrencyCode: "CNY", PaidCents: 10000, AllocatedCents: 600, PaymentReference: "epay-alipay-order"},
					{ApplicationID: applications[0].ID, TopUpID: topup.Id, SourceTradeNo: topup.TradeNo, CurrencyCode: "CNY", PaidCents: 10000, AllocatedCents: 200, PaymentReference: "202612041234567890123456789"},
					{ApplicationID: applications[1].ID, TopUpID: topup.Id, SourceTradeNo: topup.TradeNo, CurrencyCode: "CNY", PaidCents: 10000, AllocatedCents: 100, PaymentReference: "202612041234567890123456789"},
					{ApplicationID: applications[5].ID, TopUpID: alipay.Id, SourceTradeNo: "mismatched-order", CurrencyCode: "CNY", PaidCents: 10000, AllocatedCents: 100, PaymentReference: "epay-alipay-order"},
					{ApplicationID: applications[5].ID, TopUpID: alipay.Id + 10000, SourceTradeNo: "missing-topup", CurrencyCode: "CNY", PaidCents: 10000, AllocatedCents: 100, PaymentReference: "missing-reference"},
					{ApplicationID: applications[5].ID, TopUpID: topup.Id + 1, SourceTradeNo: "other-order", CurrencyCode: "CNY", PaidCents: 10000, AllocatedCents: 50, PaymentReference: "another-users-reference"},
				}
				require.NoError(t, db.Create(&lines).Error)
				exportParams := model.LogExportParams{IsAdmin: true, Username: owner.Username, StartTimestamp: 105, EndTimestamp: 130}
				var output bytes.Buffer
				require.NoError(t, streamComprehensiveXLSX(context.Background(), exportParams, &output, t.TempDir()))
				book, err := excelize.OpenReader(bytes.NewReader(output.Bytes()))
				require.NoError(t, err)
				defer book.Close()
				rows, err := book.GetRows("开票记录")
				require.NoError(t, err)
				assert.Contains(t, rows[2][1], "1970-01-01 08:01:45 至 1970-01-01 08:02:10")
				assert.Equal(t, "25.00", mustCellValue(t, book, "用户汇总", "E5"), "voided invoices are excluded; pending voids still count")
				start := 0
				for i, row := range rows {
					if len(row) > 5 && row[5] == "申请单号："+invoice.ApplicationNo {
						start = i - 3
					}
				}
				require.Positive(t, start)
				for _, cell := range []struct {
					offset, column int
					value          string
				}{
					{0, 6, "10.00"}, {1, 1, "发票号码：001234567890123456789012"}, {3, 5, "申请单号：" + invoice.ApplicationNo},
					{3, 1, "抬头：'=unsafe-title"}, {5, 6, "用于本次开票"}, {6, 5, "100.00"}, {6, 6, "4.00"},
					{12, 6, "6.00"}, {16, 6, "10.00"},
				} {
					assert.Equal(t, cell.value, rows[start+cell.offset][cell.column])
				}
				assert.Contains(t, rows[start+6][2], "1970-01-01 08:01:40")
				for _, offset := range []int{4, 10} {
					assert.Empty(t, rows[start+offset], "blank rows separate invoice details and recharge source groups")
					cell, err := excelize.CoordinatesToCellName(2, start+offset+1)
					require.NoError(t, err)
					styleID, err := book.GetCellStyle("开票记录", cell)
					require.NoError(t, err)
					style, err := book.GetStyle(styleID)
					require.NoError(t, err)
					var edges []string
					for _, border := range style.Border {
						if border.Style > 0 {
							edges = append(edges, border.Type)
						}
					}
					assert.ElementsMatch(t, []string{"left", "right"}, edges, "blank rows preserve the continuous outer frame without internal rules")
					assert.Empty(t, style.Fill.Color)
					height, err := book.GetRowHeight("开票记录", start+offset+1)
					require.NoError(t, err)
					assert.Equal(t, 12.0, height)
				}
				for row := start + 1; row <= start+17; row++ {
					for column, edge := range map[int]string{2: "left", 9: "right"} {
						cell, err := excelize.CoordinatesToCellName(column, row)
						require.NoError(t, err)
						styleID, err := book.GetCellStyle("开票记录", cell)
						require.NoError(t, err)
						style, err := book.GetStyle(styleID)
						require.NoError(t, err)
						assert.Contains(t, style.Border, excelize.Border{Type: edge, Color: "CBD2D9", Style: 1}, cell+" retains the invoice outer frame")
					}
				}
				// Complete payment evidence stays directly beneath its recharge.
				invoiceIdentityCount := 0
				var contributions []string
				for _, row := range rows {
					assert.LessOrEqual(t, len(row), 9)
					for _, value := range row {
						if value == "申请单号："+invoice.ApplicationNo {
							invoiceIdentityCount++
						}
					}
					if len(row) > 6 && strings.HasSuffix(row[1], "-R02") {
						contributions = append(contributions, row[6])
					}
					if len(row) > 7 && row[1] == "来源合计（2笔充值）" {
						assert.Equal(t, "10.00", row[6])
						assert.Equal(t, "与发票金额一致", row[7])
					}
				}
				assert.Equal(t, 1, invoiceIdentityCount)
				assert.Contains(t, contributions, "6.00")
				assert.NotContains(t, book.GetSheetList(), "支付凭据")
				assert.Equal(t, "支付平台交易号", rows[start+7][1])
				assert.Equal(t, "450000012345678901234567890", rows[start+7][2])
				assert.Equal(t, "202612041234567890123456789", rows[start+7][6])
				assert.Equal(t, "business-order", rows[start+8][2])
				assert.NotContains(t, fmt.Sprint(rows), "another-users-reference")
				for _, offset := range []int{0, 5, 6, 7, 16} {
					cell, err := excelize.CoordinatesToCellName(2, start+offset+1)
					require.NoError(t, err)
					styleID, err := book.GetCellStyle("开票记录", cell)
					require.NoError(t, err)
					style, err := book.GetStyle(styleID)
					require.NoError(t, err)
					assert.Empty(t, style.Fill.Color, "invoice and recharge backgrounds stay unfilled")
					assert.Len(t, style.Border, 4, "invoice tables retain explicit borders")
				}
				amountCell, err := excelize.CoordinatesToCellName(7, start+7)
				require.NoError(t, err)
				require.NoError(t, book.SetCellFormula("开票记录", "Z1", "SUM("+amountCell+")"))
				summed, err := book.CalcCellValue("开票记录", "Z1")
				require.NoError(t, err)
				assert.Equal(t, "4", summed, "amounts remain summable while payment identifiers retain their text")
				assert.Contains(t, fmt.Sprint(rows), "来源金额待核对")
				assert.Contains(t, fmt.Sprint(rows), "已作废（不计期间已开票）")
				assert.NotContains(t, fmt.Sprint(rows), "outside-invoice")
				assert.NotContains(t, fmt.Sprint(rows), "not-issued-invoice")
				assert.NotContains(t, fmt.Sprint(rows), "another-users-invoice")
				assert.NotContains(t, fmt.Sprint(rows), "private-tax-number")
				assert.NotContains(t, fmt.Sprint(rows), "private@example.invalid")
				output.Reset()
				require.NoError(t, streamComprehensiveCSV(context.Background(), exportParams, &output))
				reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(output.Bytes(), []byte{0xef, 0xbb, 0xbf})))
				csvRows, err := reader.ReadAll()
				require.NoError(t, err)
				var invoiceRows [][]string
				for _, row := range csvRows {
					if row[0] == "开票记录" {
						invoiceRows = append(invoiceRows, row[31:])
					}
				}
				var sourceRows [][]string
				for _, row := range invoiceRows {
					assert.Equal(t, owner.Username, row[3])
					if row[5] == invoice.ApplicationNo {
						sourceRows = append(sourceRows, row)
					}
					if row[5] == "missing-source-invoice" {
						assert.Contains(t, row[23], "合计与发票金额不一致")
						if row[0] == "充值分摊" {
							assert.Equal(t, "未记录", row[18])
							assert.Contains(t, row[23], "充值")
						}
					}
				}
				require.Len(t, sourceRows, 3)
				assert.Equal(t, "10.00", sourceRows[0][11])
				assert.Empty(t, sourceRows[1][11])
				assert.Empty(t, sourceRows[2][11])
				assert.Equal(t, "001234567890123456789012", sourceRows[0][6])
				assert.Equal(t, "'=unsafe-title", sourceRows[0][8])
				assert.Equal(t, []string{"1970-01-01 08:01:40", "100.00", "business-order", "微信支付"}, sourceRows[1][12:16])
				assert.Equal(t, "450000012345678901234567890", sourceRows[1][18])
				assert.Equal(t, "202612041234567890123456789", sourceRows[1][19])
				assert.Equal(t, "4.00", sourceRows[1][21])
				assert.Equal(t, "支付宝", sourceRows[2][15])
				assert.Equal(t, "2026091822001432851428272396", sourceRows[2][18])
				assert.Equal(t, "6.00", sourceRows[2][21])
				assert.NotContains(t, fmt.Sprint(rows), "outside-invoice")
				assert.NotContains(t, fmt.Sprint(rows), "not-issued-invoice")
				assert.NotContains(t, fmt.Sprint(rows), "another-users-invoice")
				assert.NotContains(t, fmt.Sprint(rows), "private-tax-number")
				assert.NotContains(t, fmt.Sprint(rows), "private@example.invalid")
				require.Len(t, invoiceRows, 12)
				assert.Equal(t, sourceRows[1][18], invoiceRows[2][18])
				var unchanged model.TopUp
				require.NoError(t, db.First(&unchanged, topup.Id).Error)
				assert.Equal(t, topup, unchanged, "export must not alter balances or invoice counters")
				exportParams.Username = other.Username
				output.Reset()
				require.NoError(t, streamComprehensiveCSV(context.Background(), exportParams, &output))
				assert.NotContains(t, output.String(), invoice.InvoiceNumber)
				// Cross a keyset batch boundary without loading the entire history.
				more := make([]model.InvoiceApplication, 51)
				for i := range more {
					more[i] = model.InvoiceApplication{UserID: other.Id, ApplicationNo: fmt.Sprintf("invoice-page-%02d", i), Status: model.InvoiceStatusIssued, CurrencyCode: "CNY", TotalCents: 1, IssuedAt: 120}
				}
				require.NoError(t, db.Create(&more).Error)
				t.Cleanup(func() {
					for _, application := range more {
						require.NoError(t, db.Delete(&application).Error)
					}
				})
				var paged []string
				require.NoError(t, walkComprehensiveBill(context.Background(), exportParams, func([]string) error { return nil }, func([]string) error { return nil }, func(v []string) error { paged = append(paged, v[5]); return nil }))
				require.Len(t, paged, 52)
				assert.Equal(t, "invoice-page-50", paged[51])
				exportParams.EndTimestamp = 104
				exportParams.StartTimestamp = 0
				paged = nil
				require.NoError(t, walkComprehensiveBill(context.Background(), exportParams, func([]string) error { return nil }, func([]string) error { return nil }, func(v []string) error { paged = append(paged, v[5]); return nil }))
				assert.Empty(t, paged)
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				assert.ErrorIs(t, streamComprehensiveCSV(ctx, exportParams, io.Discard), context.Canceled)
			})
			// Missing receipts must never turn a partial subtotal into a full total.
			require.NoError(t, db.Create(&model.TopUp{UserId: owner.Id, TradeNo: "missing-receipt", Status: common.TopUpStatusSuccess, CompleteTime: 101}).Error)
			summaries = nil
			require.NoError(t, walkComprehensiveBill(context.Background(), params, func(v []string) error { summaries = append(summaries, v); return nil }, func([]string) error { return nil }, func([]string) error { return nil }))
			require.Len(t, summaries, 1)
			assert.Equal(t, "待核对（见原因列）", summaries[0][2])
			assert.Equal(t, "1", summaries[0][8])
			assert.Contains(t, summaries[0][9], "missing-receipt")
			assert.Contains(t, summaries[0][9], "未保存充值支付快照")
			for _, tc := range []struct{ snapshot, quota, issue string }{
				{"{", "", "payment_snapshot_invalid"},
				{`{"actual_money":"1","currency_code":"USD","payment_reference":"ref"}`, "", "non_cny_payment"},
				{`{"actual_money":"1","currency_code":"CNY"}`, "", "payment_reference_missing"},
				{`{"actual_money":"0","currency_code":"CNY","payment_reference":"ref"}`, "", "payment_amount_invalid"},
				{`{"actual_money":"1","currency_code":"CNY","payment_reference":"ref"}`, "", "credited_quota_missing"},
			} {
				receipt := model.TopUp{UserId: other.Id, TradeNo: common.GetUUID(), Status: common.TopUpStatusSuccess, PaymentSnapshot: tc.snapshot, QuotaConversionSnapshot: tc.quota}
				require.NoError(t, db.Create(&receipt).Error)
				projection, err := model.GetTopupTrace(context.Background(), other.Id, receipt.TradeNo)
				require.NoError(t, err)
				assert.Equal(t, tc.issue, projection.AllocationIssue)
			}
		})
	}
}

func TestLogExportQueryRestrictsUsernameToRoot(t *testing.T) {
	tests := []struct {
		name         string
		isAdmin      bool
		role         int
		userID       int
		wantUsername string
		wantUserID   int
	}{
		{name: "root can filter by username", isAdmin: true, role: common.RoleRootUser, wantUsername: "target-user"},
		{name: "admin username filter is ignored", isAdmin: true, role: common.RoleAdminUser},
		{name: "self export uses authenticated user", role: common.RoleCommonUser, userID: 42, wantUserID: 42},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest("GET", "/api/log/export?username=%20target-user%20", nil)
			ctx.Set("role", tt.role)
			ctx.Set("id", tt.userID)

			params := logExportQuery(ctx, tt.isAdmin)

			require.Equal(t, tt.wantUsername, params.Username)
			require.Equal(t, tt.wantUserID, params.UserID)
		})
	}
}

func TestInvoiceSheetEmptyAndExportLimits(t *testing.T) {
	book := excelize.NewFile()
	defer book.Close()
	require.NoError(t, book.SetSheetName("Sheet1", "开票记录"))
	sheet, err := newComprehensiveInvoiceSheet(book, context.Background(), model.LogExportParams{}, t.TempDir())
	require.NoError(t, err)
	require.NoError(t, sheet.finish())
	require.NoError(t, sheet.writeRow(26, invoiceSheetCell{1, 2, "92233720368547758.07", "amountMoney"}))
	require.NoError(t, sheet.stream.Flush())
	assert.Equal(t, "所选时间和用户没有已开出的发票记录", mustCellValue(t, book, "开票记录", "B5"))
	assert.Equal(t, "92233720368547758.07", mustCellValue(t, book, "开票记录", "A6"), "large historical amounts must not lose cents in Excel")
	sheet.row = excelize.TotalRows + 1
	assert.ErrorIs(t, sheet.writeRow(26), errLogExportExcelRows)
	sheet.row = 5
	assert.ErrorIs(t, sheet.writeRow(26, invoiceSheetCell{1, 8, strings.Repeat("长", excelize.TotalCellChars+1), "body"}), errLogExportExcelCell)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sheet.ctx = ctx
	assert.ErrorIs(t, sheet.writeRow(26), context.Canceled)
}

func TestWriteLogExportRowFollowsFixedTemplateColumns(t *testing.T) {
	log := &model.Log{Username: "alice", CreatedAt: 1_758_000_000, ModelName: "deepseek", PromptTokens: 10, CompletionTokens: 5, Quota: 100}
	modelRatio, completionRatio, cacheRatio, cacheCreationRatio, groupRatio := 1.0, 2.0, 0.5, 0.25, 1.5
	row := logExportRow{
		Log:      log,
		Other:    logExportOther{QuotaPerUnit: 100, ModelRatio: &modelRatio, CompletionRatio: &completionRatio, CacheRatio: &cacheRatio, CacheCreationRatio: &cacheCreationRatio, GroupRatio: &groupRatio},
		Funding:  model.LogExportFunding{PaidQuota: 100},
		HasFunds: true,
	}
	values := logExportRowValues(row)
	require.Len(t, values, 19)
	require.Equal(t, "21.90000000", values[7])
	require.Equal(t, "43.80000000", values[8])
	require.Equal(t, "0.00000000", values[13])
	require.Equal(t, "7.30000000", values[14])
	require.Equal(t, "0.00000000", values[15])
	require.Equal(t, "否", values[16])
	require.Empty(t, values[17])
	require.Empty(t, values[18])
}

func TestLogExportRowShowsCustomerAgencyDiscount(t *testing.T) {
	other := logExportOther{QuotaPerUnit: 100}
	tests := []struct {
		name           string
		pricing        model.LogExportAgencyPricing
		wantActual     string
		wantDiscounted string
		wantRatio      string
		wantDiscount   string
	}{
		{name: "discount", pricing: model.LogExportAgencyPricing{StandardQuota: 125, ChargedTotalQuota: 100, SalesBPS: 8000, QuotaPerUnit: "100", ExchangeRate: "7.3"}, wantActual: "7.30000000", wantDiscounted: "是", wantRatio: "0.8000", wantDiscount: "1.82500000"},
		{name: "markup is not a discount", pricing: model.LogExportAgencyPricing{StandardQuota: 100, ChargedTotalQuota: 120, SalesBPS: 12000, QuotaPerUnit: "100", ExchangeRate: "7.3"}, wantActual: "8.76000000", wantDiscounted: "否", wantRatio: "1.2000", wantDiscount: "0.00000000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := logExportRowValues(logExportRow{
				Log:   &model.Log{Username: "agency-customer", CreatedAt: 1_758_000_000, ModelName: "deepseek", Quota: 999},
				Other: other, AgencyPricing: tt.pricing, HasAgencyPricing: true,
			})
			require.Equal(t, tt.wantActual, values[12])
			require.Equal(t, tt.wantDiscounted, values[16])
			require.Equal(t, tt.wantRatio, values[17])
			require.Equal(t, tt.wantDiscount, values[18])
		})
	}
}

func TestBuildLogExportFormatsFollowTemplate(t *testing.T) {
	modelRatio, completionRatio := 1.0, 2.0
	document := logExportDocument{
		Rows: []logExportRow{{
			Log:   &model.Log{Username: "alice", CreatedAt: 1_758_000_000, ModelName: "deepseek-chat", PromptTokens: 10, CompletionTokens: 5, Quota: 100},
			Other: logExportOther{QuotaPerUnit: 100, ModelRatio: &modelRatio, CompletionRatio: &completionRatio},
		}},
		MonthTotal: map[string]float64{"2025-09": 7.3},
		Total:      7.3,
	}

	csvData, err := buildLogExportCSV(document)
	require.NoError(t, err)
	csvReader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(csvData, []byte("\xEF\xBB\xBF"))))
	csvReader.FieldsPerRecord = -1
	csvRows, err := csvReader.ReadAll()
	require.NoError(t, err)
	require.Equal(t, "按量消费明细", csvRows[0][0])
	require.Equal(t, logExportBillingNotice, csvRows[1][0])
	require.Equal(t, logExportHeaders, csvRows[2])
	require.Len(t, csvRows[3], 19)
	require.Equal(t, "2025-09 月度小计", csvRows[4][0])
	require.Equal(t, "本期消费金额", csvRows[5][0])

	xlsxData, err := buildLogExportXLSX(document)
	require.NoError(t, err)
	workbook, err := excelize.OpenReader(bytes.NewReader(xlsxData))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, workbook.Close()) })
	require.Equal(t, "按量消费明细", mustCellValue(t, workbook, "账单明细", "A1"))
	require.Equal(t, logExportBillingNotice, mustCellValue(t, workbook, "账单明细", "A2"))
	require.Equal(t, "代理商优惠金额（元）", mustCellValue(t, workbook, "账单明细", "S3"))
	require.Equal(t, "alice", mustCellValue(t, workbook, "账单明细", "A4"))
	require.Equal(t, "2025-09 月度小计", mustCellValue(t, workbook, "账单明细", "A5"))
	merged, err := workbook.GetMergeCells("账单明细")
	require.NoError(t, err)
	require.Equal(t, "A1:S1", merged[0].GetStartAxis()+":"+merged[0].GetEndAxis())
	require.Equal(t, "A2:S2", merged[1].GetStartAxis()+":"+merged[1].GetEndAxis())
	require.Equal(t, "A5:L5", merged[2].GetStartAxis()+":"+merged[2].GetEndAxis())

	docxData, err := buildLogExportDOCX(document)
	require.NoError(t, err)
	archive, err := zip.NewReader(bytes.NewReader(docxData), int64(len(docxData)))
	require.NoError(t, err)
	documentXML := readZipEntry(t, archive, "word/document.xml")
	require.Contains(t, documentXML, "按量消费明细")
	require.Contains(t, documentXML, xmlEscape(logExportBillingNotice))
	require.Contains(t, documentXML, "代理商优惠金额（元）")
	require.Contains(t, documentXML, `w:gridSpan w:val="12"`)
	require.Contains(t, documentXML, `w:gridSpan w:val="19"`)

	pdfData, err := buildLogExportPDF(document)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(pdfData, []byte("%PDF-1.4")))
	require.Contains(t, string(pdfData), "/BaseFont /STSong-Light")
	require.Contains(t, string(pdfData), pdfText("按量消费明细"))
	require.Contains(t, string(pdfData), pdfText(logExportBillingNotice))
}

func mustCellValue(t *testing.T, workbook *excelize.File, sheet, cell string) string {
	t.Helper()
	value, err := workbook.GetCellValue(sheet, cell)
	require.NoError(t, err)
	return value
}

func readZipEntry(t *testing.T, archive *zip.Reader, name string) string {
	t.Helper()
	for _, file := range archive.File {
		if file.Name != name {
			continue
		}
		reader, err := file.Open()
		require.NoError(t, err)
		defer reader.Close()
		data, err := io.ReadAll(reader)
		require.NoError(t, err)
		return string(data)
	}
	t.Fatalf("zip entry %q not found", name)
	return ""
}

func TestGetConsumeLogsForExportLoadsFundingAcrossQueryBatches(t *testing.T) {
	dsn := "file:log-export-batches-" + strings.ReplaceAll(t.Name(), "/", "-") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	testGetConsumeLogsForExportLoadsAgencyPricing(t, db, common.DatabaseTypeSQLite)
}

func TestGetConsumeLogsForExportExternalDatabaseCompatibility(t *testing.T) {
	tests := []struct {
		name     string
		dsn      string
		database common.DatabaseType
		open     func(string) gorm.Dialector
	}{
		{name: "mysql", dsn: strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN")), database: common.DatabaseTypeMySQL, open: func(dsn string) gorm.Dialector { return mysql.Open(dsn) }},
		{name: "postgres", dsn: strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN")), database: common.DatabaseTypePostgreSQL, open: func(dsn string) gorm.Dialector {
			return postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.dsn == "" {
				t.Skipf("TEST_%s_DSN is not configured", strings.ToUpper(tt.name))
			}
			db, err := gorm.Open(tt.open(tt.dsn), &gorm.Config{})
			require.NoError(t, err)
			testGetConsumeLogsForExportLoadsAgencyPricing(t, db, tt.database)
		})
	}
}

func testGetConsumeLogsForExportLoadsAgencyPricing(t *testing.T, db *gorm.DB, databaseType common.DatabaseType) {
	t.Helper()
	require.NoError(t, db.Migrator().DropTable(&model.Log{}, &model.AgencyFundingAllocation{}, &model.AgencyBillingOperation{}))
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AgencyFundingAllocation{}, &model.AgencyBillingOperation{}))
	t.Cleanup(func() {
		require.NoError(t, db.Migrator().DropTable(&model.Log{}, &model.AgencyFundingAllocation{}, &model.AgencyBillingOperation{}))
		sqlDB, err := db.DB()
		if err == nil {
			require.NoError(t, sqlDB.Close())
		}
	})

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(databaseType, databaseType)
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMainType, previousLogType)
	})

	logs := make([]model.Log, 502)
	allocations := make([]model.AgencyFundingAllocation, 502)
	for i := range logs {
		requestID := fmt.Sprintf("bill-request-%03d", i)
		userID := 1
		if i == 501 {
			requestID = "bill-request-000"
			userID = 2
		}
		logs[i] = model.Log{Type: model.LogTypeConsume, UserId: userID, RequestId: requestID, CreatedAt: int64(i + 1)}
		allocations[i] = model.AgencyFundingAllocation{
			ChargeID: requestID, ComponentID: "default", UserID: int64(userID), Consumed: 1, Version: 1,
		}
	}
	require.NoError(t, db.CreateInBatches(logs, 100).Error)
	require.NoError(t, db.CreateInBatches(allocations, 100).Error)
	event := agencycontract.BillingEvent{FinancialChargeID: "bill-request-500", UserID: 1, StandardQuota: 100, ChargedTotalQuota: 80, SalesBPS: 8000, QuotaPerUnit: "100", ExchangeRate: "7.3"}
	payload, err := common.Marshal(event)
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.AgencyBillingOperation{ChargeID: event.FinancialChargeID, SegmentNo: 0, Revision: 1, Operation: "finalize", InputHash: "billing-export-test", CommittedResult: string(payload), EventCount: 1, CreatedAtMS: 1}).Error)

	exported, funding, agencyPricing, err := model.GetConsumeLogsForExport(model.LogExportParams{IsAdmin: true})
	require.NoError(t, err)
	require.Len(t, exported, 502)
	require.Len(t, funding, 502)
	require.Equal(t, int64(1), funding[model.LogExportFundingKey{UserID: 1, RequestID: "bill-request-500"}].PaidQuota)
	require.Equal(t, int64(1), funding[model.LogExportFundingKey{UserID: 2, RequestID: "bill-request-000"}].PaidQuota)
	require.Equal(t, model.LogExportAgencyPricing{StandardQuota: 100, ChargedTotalQuota: 80, SalesBPS: 8000, QuotaPerUnit: "100", ExchangeRate: "7.3"}, agencyPricing[model.LogExportFundingKey{UserID: 1, RequestID: "bill-request-500"}])
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	for _, format := range []string{"csv", "xlsx"} {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest("GET", "/api/log/self/export?format="+format, nil)
		writeLogExport(ctx, model.LogExportParams{UserID: 1})
		require.Equal(t, 200, recorder.Code, recorder.Body.String())
		var rows [][]string
		if format == "csv" {
			reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(recorder.Body.Bytes(), []byte("\xEF\xBB\xBF"))))
			reader.FieldsPerRecord = -1
			rows, err = reader.ReadAll()
		} else {
			workbook, openErr := excelize.OpenReader(bytes.NewReader(recorder.Body.Bytes()))
			require.NoError(t, openErr)
			rows, err = workbook.GetRows("账单明细")
			require.NoError(t, workbook.Close())
		}
		require.NoError(t, err)
		require.Len(t, rows, 506, format) // title, notice, header, 501 charges, month subtotal, total
		require.Equal(t, "5.84000000", rows[503][12], format)
		require.Equal(t, "是", rows[503][16], format)
		require.Equal(t, "0.8000", rows[503][17], format)
	}
}

func TestLogExportMultiDayBillExceedsLegacyLimit(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:large-bill?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	model.DB, model.LOG_DB = nil, db
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		sqlDB, closeErr := db.DB()
		require.NoError(t, closeErr)
		require.NoError(t, sqlDB.Close())
	})
	start := int64(1790812800) // October 1 in both UTC and the production timezone.
	logs := make([]model.Log, model.LogExportMaxRows+1)
	for i := range logs {
		logs[i] = model.Log{Type: model.LogTypeConsume, UserId: 7, Username: "bill-user", CreatedAt: start + int64(i/40000)*86400 + int64(i%40000/301), PromptTokens: i, RequestId: fmt.Sprintf("bill-%d", i), Other: `{"quota_per_unit":100,"exchange_rate":1}`, Quota: 1}
	}
	require.NoError(t, db.CreateInBatches(logs, 100).Error)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest("GET", "/api/log/self/export?format=csv", nil)
	writeLogExport(ctx, model.LogExportParams{UserID: 7, StartTimestamp: start, EndTimestamp: start + 3*86400})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(recorder.Body.Bytes(), []byte("\xEF\xBB\xBF"))))
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	require.NoError(t, err)
	require.Equal(t, len(logs)+5, len(rows))
	for i := range logs {
		require.Equal(t, fmt.Sprint(i), rows[i+3][3])
	}
	require.Equal(t, "2026-10 月度小计", rows[len(rows)-2][0])
	require.Equal(t, rows[len(rows)-2][12], rows[len(rows)-1][12])

	xlsxFile, err := os.CreateTemp(t.TempDir(), "bill-*.xlsx")
	require.NoError(t, err)
	defer xlsxFile.Close()
	require.NoError(t, streamLogExportXLSX(context.Background(), model.LogExportParams{UserID: 7}, xlsxFile, t.TempDir()))
	info, err := xlsxFile.Stat()
	require.NoError(t, err)
	archive, err := zip.NewReader(xlsxFile, info.Size())
	require.NoError(t, err)
	var excelRows int
	for _, entry := range archive.File {
		if entry.Name != "xl/worksheets/sheet1.xml" {
			continue
		}
		input, err := entry.Open()
		require.NoError(t, err)
		defer input.Close()
		decoder := xml.NewDecoder(input)
		for {
			token, err := decoder.Token()
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			start, ok := token.(xml.StartElement)
			if !ok || start.Name.Local != "row" {
				continue
			}
			var row struct {
				Cells []struct {
					Ref   string `xml:"r,attr"`
					Value string `xml:"v"`
					Text  string `xml:"is>t"`
				} `xml:"c"`
			}
			require.NoError(t, decoder.DecodeElement(&row, &start))
			excelRows++
			for _, cell := range row.Cells {
				if cell.Ref == "D100004" {
					require.Equal(t, "100000", cell.Value)
				}
				if cell.Ref == "A100006" {
					require.Equal(t, "本期消费金额", cell.Text)
				}
			}
		}
	}
	require.Equal(t, len(logs)+5, excelRows)

	canceled, cancel := context.WithCancel(context.Background())
	visited := 0
	err = model.WalkConsumeLogsForExport(canceled, model.LogExportParams{UserID: 7}, func(batch []*model.Log, _ map[model.LogExportFundingKey]model.LogExportFunding, _ map[model.LogExportFundingKey]model.LogExportAgencyPricing) error {
		visited += len(batch)
		cancel()
		return canceled.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, visited, len(logs))
	visited = 0
	err = model.WalkConsumeLogsForExport(canceled, model.LogExportParams{UserID: 7}, func(batch []*model.Log, _ map[model.LogExportFundingKey]model.LogExportFunding, _ map[model.LogExportFundingKey]model.LogExportAgencyPricing) error {
		visited += len(batch)
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, visited)
}

func TestLogExportFailureDoesNotLeavePartialBill(t *testing.T) {
	temporary := t.TempDir()
	t.Setenv("TMPDIR", temporary)
	t.Setenv("TMP", temporary)
	t.Setenv("TEMP", temporary)
	oldDB := model.LOG_DB
	model.LOG_DB = nil
	t.Cleanup(func() { model.LOG_DB = oldDB })
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest("GET", "/api/log/self/export?format=xlsx", nil)
	writeLogExport(ctx, model.LogExportParams{UserID: 7})
	require.Equal(t, 500, recorder.Code)
	require.Empty(t, recorder.Header().Get("Content-Disposition"))
	entries, err := os.ReadDir(temporary)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.Empty(t, logExportSlot)
}

func TestTypedLogExportHistoryPermissionsAndFormats(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var db *gorm.DB
			var err error
			switch dialect {
			case "mysql":
				if os.Getenv("TEST_MYSQL_DSN") == "" {
					t.Skip("TEST_MYSQL_DSN not set")
				}
				db, err = gorm.Open(mysql.Open(os.Getenv("TEST_MYSQL_DSN")), &gorm.Config{})
			case "postgres":
				if os.Getenv("TEST_POSTGRES_DSN") == "" {
					t.Skip("TEST_POSTGRES_DSN not set")
				}
				db, err = gorm.Open(postgres.Open(os.Getenv("TEST_POSTGRES_DSN")), &gorm.Config{})
			default:
				db, err = gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			}
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			previousDB, previousLogDB := model.DB, model.LOG_DB
			previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
			model.DB, model.LOG_DB = db, db
			common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
			t.Cleanup(func() {
				model.DB, model.LOG_DB = previousDB, previousLogDB
				common.SetDatabaseTypes(previousMain, previousLog)
			})
			require.NoError(t, db.AutoMigrate(&model.Log{}, &model.TopUp{}))
			t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(&model.Log{}, &model.TopUp{})) })
			logs := []model.Log{
				{Type: 2, Content: "consume", RequestId: "consume", Quota: 1, Other: `{"quota_per_unit":100}`},
				{Type: 1, Content: "self-payment", RequestId: "topup", Quota: 500, Other: `{"quota_source":"online_topup","trade_no":"paid-order"}`},
				{Type: 1, Content: "使用在线充值成功，充值金额: ¥10", RequestId: "legacy-topup"},
				{Type: 1, Content: "manual", RequestId: "adjust", Quota: 30, Other: `{"quota_source":"admin_adjustment","quota_direction":"debit","op":{"action":"user.quota_override","params":{"from":40,"to":10}},"admin_info":{"secret":"admin-secret"},"root_info":{"secret":"root-secret"}}`},
				{Type: 1, Content: "通过兑换码充值 ¥10 额度", RequestId: "legacy-redemption"},
				{Type: 3, Content: "legacy-manual", RequestId: "legacy-manual", Other: `{"op":{"action":"user.quota_add"}}`},
				{Type: 4, Content: "system-event", RequestId: "system"},
				{Type: 5, Content: "=HYPERLINK(test)", RequestId: "error", Other: `{"status_code":429,"error_code":"rate_limit","error_type":"upstream_error","request_path":"/v1/videos","root_info":{"secret":"root-secret"}}`},
				{Type: 6, RequestId: "refund", Quota: 40, Other: `{"task_id":"task-1","reason":"task failed; quota returned"}`},
				{Type: 1, Content: "subscription-not-topup", Other: `{"quota_source":"subscription_purchase"}`},
				{Type: 1, Content: "foreign-trade-owner", RequestId: "foreign-trade", Quota: 1, Other: `{"quota_source":"online_topup","trade_no":"other-order"}`},
			}
			for i := range logs {
				logs[i].UserId = 7
				logs[i].Username = "owner"
				logs[i].CreatedAt = int64(1790000000 + i)
				logs[i].ModelName = "example"
			}
			for _, typ := range []int{2, 1, 8, 4, 5, 6} {
				stored, other := typ, "{}"
				if typ == 8 {
					stored = 1
					other = `{"quota_source":"admin_adjustment"}`
				}
				if typ == 1 {
					other = `{"quota_source":"online_topup"}`
				}
				logs = append(logs, model.Log{Type: stored, UserId: 8, Username: "other", CreatedAt: 1790000100, Content: "other-user", Other: other})
			}
			require.NoError(t, db.CreateInBatches(logs, 50).Error)
			require.NoError(t, db.Create(&model.TopUp{UserId: 7, TradeNo: "paid-order", FundingSource: "payment_assisted", PaymentMethod: "wxpay", PaymentSnapshot: `{"actual_money":"7.30","currency_code":"CNY","payment_reference":"payment-reference"}`, PaymentParams: "payment-secret"}).Error)
			require.NoError(t, db.Create(&model.TopUp{UserId: 8, TradeNo: "other-order", PaymentSnapshot: `{"actual_money":"999","currency_code":"USD"}`}).Error)
			for _, scenario := range []struct {
				typ, count int
				title      string
			}{
				{2, 1, "按量消费明细"}, {1, 3, "充值明细"}, {8, 3, "额度调整明细"}, {4, 1, "系统日志明细"}, {5, 1, "错误日志明细"}, {6, 1, "退款明细"},
			} {
				t.Run(fmt.Sprint(scenario.typ), func(t *testing.T) {
					for _, format := range []string{"csv", "xlsx", "docx", "pdf"} {
						recorder := httptest.NewRecorder()
						ctx, _ := gin.CreateTestContext(recorder)
						ctx.Request = httptest.NewRequest("GET", fmt.Sprintf("/api/log/self/export?type=%d&format=%s&username=other&user_id=8", scenario.typ, format), nil)
						ctx.Set("id", 7)
						ctx.Set("role", common.RoleCommonUser)
						GetUserLogsExport(ctx)
						require.Equal(t, 200, recorder.Code, recorder.Body.String())
						var rows [][]string
						switch format {
						case "csv":
							reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(recorder.Body.Bytes(), []byte{0xef, 0xbb, 0xbf})))
							reader.FieldsPerRecord = -1
							rows, err = reader.ReadAll()
							require.NoError(t, err)
						case "xlsx":
							book, openErr := excelize.OpenReader(bytes.NewReader(recorder.Body.Bytes()))
							require.NoError(t, openErr)
							rows, err = book.GetRows("账单明细")
							require.NoError(t, err)
							require.NoError(t, book.Close())
						case "docx":
							archive, openErr := zip.NewReader(bytes.NewReader(recorder.Body.Bytes()), int64(recorder.Body.Len()))
							require.NoError(t, openErr)
							xml := readZipEntry(t, archive, "word/document.xml")
							assert.Contains(t, xml, scenario.title)
							assert.NotContains(t, xml, "other-user")
							assert.NotContains(t, xml, "root-secret")
						case "pdf":
							assert.Contains(t, recorder.Body.String(), pdfText(scenario.title))
							assert.NotContains(t, recorder.Body.String(), "other-user")
						}
						if rows != nil {
							assert.Equal(t, scenario.title, rows[0][0])
							extra := 4
							if scenario.typ == 2 {
								extra++
							}
							require.Len(t, rows, scenario.count+extra)
							for _, row := range rows[3 : 3+scenario.count] {
								assert.Equal(t, "owner", row[0])
							}
							joined := fmt.Sprint(rows)
							for _, secret := range []string{"admin-secret", "root-secret", "payment-secret", "receipt-secret", "subscription-not-topup"} {
								assert.NotContains(t, joined, secret)
							}
							if scenario.typ == 1 {
								assert.Equal(t, "代充", rows[3][3])
								assert.Equal(t, "7.30", rows[3][6])
								assert.Equal(t, "CNY", rows[3][7])
								assert.Equal(t, "用户直充", rows[4][3])
								assert.Equal(t, "未记录", rows[5][6])
							}
							if scenario.typ == 8 {
								assert.Equal(t, "减少", rows[3][4])
								assert.Equal(t, "40", rows[3][6])
								assert.Equal(t, "10", rows[3][7])
							}
							if scenario.typ == 5 {
								assert.Equal(t, "429", rows[3][9])
								assert.Equal(t, "rate_limit", rows[3][10])
								assert.Equal(t, "'=HYPERLINK(test)", rows[3][13])
							}
							if scenario.typ == 6 {
								assert.Equal(t, "task failed; quota returned", rows[3][8])
							}
						}
					}
					for _, username := range []string{"", "owner", "other"} {
						found, _, _, findErr := model.GetConsumeLogsForExport(model.LogExportParams{IsAdmin: true, Username: username, LogType: scenario.typ})
						require.NoError(t, findErr)
						want := scenario.count
						if username == "" {
							want++
						} else if username == "other" {
							want = 1
						}
						assert.Len(t, found, want)
						recorder := httptest.NewRecorder()
						ctx, _ := gin.CreateTestContext(recorder)
						ctx.Request = httptest.NewRequest("GET", fmt.Sprintf("/api/log/export?type=%d&format=csv&username=%s", scenario.typ, username), nil)
						ctx.Set("role", common.RoleRootUser)
						GetAllLogsExport(ctx)
						require.Equal(t, 200, recorder.Code)
						reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(recorder.Body.String(), "\xEF\xBB\xBF")))
						reader.FieldsPerRecord = -1
						exported, err := reader.ReadAll()
						require.NoError(t, err)
						require.GreaterOrEqual(t, len(exported), 3+want)
						otherPresent := false
						for _, record := range exported[3 : 3+want] {
							if username != "" {
								assert.Equal(t, username, record[0])
							}
							otherPresent = otherPresent || record[0] == "other"
						}
						assert.Equal(t, username != "owner", otherPresent)
					}
				})
			}
		})
	}
}

func TestLogExportRejectsUnsupportedTypesBeforeReadingDatabase(t *testing.T) {
	for _, value := range []string{"0", "3", "7", "-1", "all", "99"} {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest("GET", "/api/log/self/export?type="+value, nil)
		GetUserLogsExport(ctx)
		assert.Equal(t, 400, recorder.Code)
		assert.Empty(t, recorder.Header().Get("Content-Disposition"))
	}
}

func TestTypedLogExportBatchingAndSizeLimits(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB, model.LOG_DB = nil, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
	})
	logs := make([]model.Log, 501)
	for i := range logs {
		logs[i] = model.Log{Type: model.LogTypeError, UserId: 7, CreatedAt: 1790000000, RequestId: fmt.Sprintf("error-%03d", i), Content: "upstream-error"}
	}
	require.NoError(t, db.CreateInBatches(logs, 100).Error)
	params := model.LogExportParams{UserID: 7, LogType: model.LogTypeError}
	for _, format := range []string{"csv", "xlsx"} {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest("GET", "/api/log/self/export?type=5&format="+format, nil)
		writeLogExport(ctx, params)
		require.Equal(t, 200, recorder.Code)
		var rows [][]string
		if format == "csv" {
			reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(recorder.Body.Bytes(), []byte{0xef, 0xbb, 0xbf})))
			reader.FieldsPerRecord = -1
			rows, err = reader.ReadAll()
		} else {
			book, openErr := excelize.OpenReader(bytes.NewReader(recorder.Body.Bytes()))
			require.NoError(t, openErr)
			rows, err = book.GetRows("账单明细")
			require.NoError(t, book.Close())
		}
		require.NoError(t, err)
		require.Len(t, rows, 505)
		for i := range logs {
			assert.Equal(t, fmt.Sprintf("error-%03d", i), rows[i+3][6])
		}
		assert.Equal(t, "本期记录数：501 条", rows[len(rows)-1][0])
	}
	canceled, cancel := context.WithCancel(context.Background())
	visited := 0
	err = model.WalkConsumeLogsForExport(canceled, params, func(batch []*model.Log, _ map[model.LogExportFundingKey]model.LogExportFunding, _ map[model.LogExportFundingKey]model.LogExportAgencyPricing) error {
		visited += len(batch)
		cancel()
		return canceled.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 500, visited)
	params.UserID = 99
	empty, err := loadLogExportDocument(context.Background(), params)
	require.NoError(t, err)
	assert.Empty(t, empty.Rows)
	assert.Zero(t, empty.Total)

	longDetail := strings.Repeat("错", excelize.TotalCellChars+1)
	require.NoError(t, db.Model(&model.Log{}).Where("id = ?", logs[0].Id).Update("content", longDetail).Error)
	for _, format := range []string{"csv", "xlsx"} {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest("GET", "/api/log/self/export?type=5&format="+format, nil)
		writeLogExport(ctx, model.LogExportParams{UserID: 7})
		if format == "csv" {
			assert.Equal(t, 200, recorder.Code)
			assert.Contains(t, recorder.Body.String(), longDetail)
		} else {
			assert.Equal(t, 400, recorder.Code)
			assert.Contains(t, recorder.Body.String(), errLogExportExcelCell.Error())
			assert.Empty(t, recorder.Header().Get("Content-Disposition"))
		}
	}

	for _, format := range []string{"pdf", "docx"} {
		require.NoError(t, db.Model(&model.Log{}).Where("id = ?", logs[0].Id).Update("content", strings.Repeat("x", 8<<20)).Error)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest("GET", "/api/log/self/export?type=5&format="+format, nil)
		writeLogExport(ctx, model.LogExportParams{UserID: 7})
		assert.Equal(t, 400, recorder.Code)
		assert.Contains(t, recorder.Body.String(), errLogExportDocumentSize.Error())
		assert.Empty(t, recorder.Header().Get("Content-Disposition"))
	}
}

func TestLogExportPDFPreservesLongEventDetails(t *testing.T) {
	document := logExportDocument{LogType: model.LogTypeError, Total: 1, Rows: []logExportRow{{Log: &model.Log{Content: strings.Repeat("详情", 100) + "END"}}}}
	rows, err := logExportPDFRows(document, logExportSchemaFor(document.LogType))
	require.NoError(t, err)
	require.Greater(t, len(rows), 1)
	var detail strings.Builder
	for _, row := range rows {
		detail.WriteString(row[len(row)-1])
	}
	assert.Equal(t, document.Rows[0].Log.Content, detail.String())
	document.Rows[0].Log.Content = strings.Repeat("错", 1<<20)
	_, err = buildLogExportPDF(document)
	require.ErrorIs(t, err, errLogExportDocumentSize)

	document.Rows[0].Log.Content = "upstream <error> & invalid\x00\x1b\xff chars"
	data, err := buildLogExportDOCX(document)
	require.NoError(t, err)
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	documentXML := readZipEntry(t, archive, "word/document.xml")
	decoder := xml.NewDecoder(strings.NewReader(documentXML))
	var text strings.Builder
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if chars, ok := token.(xml.CharData); ok {
			text.Write(chars)
		}
	}
	assert.Contains(t, text.String(), "upstream <error> & invalid")
	assert.Contains(t, text.String(), " chars")
}
