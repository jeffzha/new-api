package opsfees

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/service/opsclient"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFeeBudgetDeferralPreservesCursorAndFailureHistory(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	oldRedis, enabled, oldType := common.RDB, common.RedisEnabled, common.MainDatabaseType()
	common.RDB, common.RedisEnabled = client, true
	t.Cleanup(func() {
		client.Close()
		common.RDB, common.RedisEnabled = oldRedis, enabled
		common.SetMainDatabaseType(oldType)
	})
	t.Setenv("OPS_READ_BUDGET_PER_MINUTE", "3")
	t.Setenv("OPS_BACKGROUND_READ_BUDGET_PER_MINUTE", "2")
	db := testDB(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	require.NoError(t, model.MigrateOpsFees(db))
	calls := 0
	ops := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.Write([]byte("{}")) }))
	defer ops.Close()
	cfg := Config{BaseURL: ops.URL, KeyID: "budget-state", Secret: "test-only", Connection: "budget-state", ActiveInterval: 5 * time.Second, IdleInterval: 5 * time.Minute, Timeout: time.Second, RoundBudget: time.Second, MinRequestGap: 3 * time.Second, MaxPages: 1}
	w := New(db, db, cfg)
	require.NoError(t, w.Client.EnableReadBudget())
	ctx := context.Background()
	for range 2 {
		_, err := w.Client.Get(ctx, "/api/v1/catalog/v1/prices", time.Now())
		require.NoError(t, err)
	}
	require.NoError(t, db.Create(&model.OpsFeeSync{Connection: cfg.Connection, Cursor: "keep-cursor", Failures: 2, LastError: "http_500"}).Error)
	wait, err := w.Step(ctx)
	require.NoError(t, err)
	require.Greater(t, wait, 55*time.Second)
	require.Equal(t, 2, calls)
	var state model.OpsFeeSync
	require.NoError(t, db.First(&state, "connection = ?", cfg.Connection).Error)
	require.Equal(t, "keep-cursor", state.Cursor)
	require.EqualValues(t, 2, state.Failures)
	require.Equal(t, "request_deferred", state.LastError)
	require.Empty(t, state.Owner)
}

func TestFeeRecoveryDelayBoundsAndServerLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		failures int
		want     time.Duration
	}{
		{"brief server failure", &opsclient.ReadError{Status: 500}, 1, 3 * time.Second},
		{"second failure", &opsclient.ReadError{Status: 503}, 2, 6 * time.Second},
		{"network outage", errors.New("unavailable"), 3, 12 * time.Second},
		{"continued outage", errors.New("unavailable"), 1000, 5 * time.Minute},
		{"rate limited", &opsclient.ReadError{Status: 429}, 1, time.Minute},
		{"server retry hint", &opsclient.ReadError{Status: 503, RetryAfter: 90 * time.Second}, 1, 90 * time.Second},
		{"permission failure", &opsclient.ReadError{Status: 403}, 1, 5 * time.Minute},
		{"invalid credential", &opsclient.ReadError{Status: 401}, 1, 5 * time.Minute},
		{"bad request", &opsclient.ReadError{Status: 400}, 1, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, feeRecoveryDelay(tc.err, tc.failures, 3*time.Second)) })
	}
	assert.Equal(t, 10*time.Second, feeRecoveryDelay(errors.New("unavailable"), 1, 10*time.Second))
}

func TestFeeRecoverySharesScheduleAndResumesSameCursor(t *testing.T) {
	oldType := common.MainDatabaseType()
	t.Cleanup(func() { common.SetMainDatabaseType(oldType); model.ConfigureOpsFees(nil) })
	dialect := os.Getenv("OPS_FEE_RECOVERY_TEST_DIALECT")
	if dialect == "" {
		dialect = "sqlite"
	}
	db := testDB(t, dialect)
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	require.NoError(t, model.MigrateOpsFees(db))
	now := time.Unix(1793692800, 0)
	require.NoError(t, db.Create(&model.Log{Type: 2, CreatedAt: now.Unix()}).Error)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, "previous", r.URL.Query().Get("since"))
		if calls == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write(feePage(t, "0.001746", "recovered", false))
	}))
	defer server.Close()
	cfg := Config{BaseURL: server.URL, KeyID: "gw", Secret: "fixture-secret-for-recovery", Connection: "recovery", ActiveInterval: 5 * time.Second, IdleInterval: 5 * time.Minute, Timeout: time.Second, RoundBudget: time.Second, MinRequestGap: 3 * time.Second, MaxPages: 1}
	require.NoError(t, db.Create(&model.OpsFeeSync{Connection: cfg.Connection, Cursor: "previous"}).Error)
	blue, green := New(db, db, cfg), New(db, db, cfg)
	blue.Now = func() time.Time { return now }
	green.Now = blue.Now
	wait, err := blue.Step(context.Background())
	require.Error(t, err)
	assert.Equal(t, 3*time.Second, wait)
	var state model.OpsFeeSync
	require.NoError(t, db.First(&state, "connection = ?", cfg.Connection).Error)
	assert.Equal(t, "previous", state.Cursor)
	assert.Empty(t, state.Owner)
	now = now.Add(2 * time.Second)
	_, err = green.Step(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "another slot must not bypass recovery schedule")
	now = now.Add(time.Second)
	_, err = green.Step(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	require.NoError(t, db.First(&state, "connection = ?", cfg.Connection).Error)
	assert.Equal(t, "recovered", state.Cursor)
	assert.Empty(t, state.LastError)
	assert.Zero(t, state.Failures)
	var fee model.OpsFee
	require.NoError(t, db.First(&fee, "connection = ?", cfg.Connection).Error)
	require.NotNil(t, fee.Amount)
	assert.Equal(t, "0.001746", *fee.Amount)
}

func TestMissingReceiptRecoveryAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			oldDB, oldLogDB, oldType := model.DB, model.LOG_DB, common.MainDatabaseType()
			t.Cleanup(func() {
				model.DB, model.LOG_DB = oldDB, oldLogDB
				common.SetMainDatabaseType(oldType)
				model.ConfigureOpsFees(nil)
			})
			db := testDB(t, dialect)
			model.DB, model.LOG_DB = db, db
			require.NoError(t, db.AutoMigrate(&model.Log{}, &model.Task{}, &model.User{}, &model.Token{}))
			require.NoError(t, model.MigrateOpsFees(db))
			// These are local isolated database fixtures, never service identities.
			require.NoError(t, db.Where("task_id = ?", "fee-recovery-task").Delete(&model.Task{}).Error)
			now := time.Unix(1796702400, 0)
			expression := `tier("base", u("output_seconds") * 0.003)`
			snapshot := &billingexpr.BillingSnapshot{ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500000, ExprVersion: 1, TaskUsageBilling: true, UsageFacts: map[string]any{"input_seconds": 0, "output_seconds": 2, "resolution": "480P"}}
			task := model.Task{TaskID: "fee-recovery-task", UserId: 15, Quota: 3000, Status: model.TaskStatusSuccess, Properties: model.Properties{OriginModelName: "happywan"}, Data: []byte(`{"usage":{"input_video_duration":0,"output_video_duration":2,"duration":2}}`), PrivateData: model.TaskPrivateData{Execution: &model.TaskExecutionSnapshot{RequestID: "pending-video", TaskPlugin: &model.TaskPluginSnapshot{Key: "alibaba-happywan"}}, BillingContext: &model.TaskBillingContext{TieredSnapshot: snapshot}}}
			require.NoError(t, db.Create(&task).Error)
			logs := []model.Log{
				{CreatedAt: now.Unix() - 200, Type: 2, UserId: 15, ModelName: "sample", RequestId: "other-scope", Other: `{"billing_scope":"project-other"}`},
				{CreatedAt: now.Unix() - 190, Type: 2, UserId: 15, ModelName: "happywan", RequestId: "pending-video", Quota: 3000, Other: `{"task_id":"fee-recovery-task","settlement_stage":"preconsume"}`},
				{CreatedAt: now.Unix() - 180, Type: 2, UserId: 15, ModelName: "sample", RequestId: "refund"},
				{CreatedAt: now.Unix() - 170, Type: 2, UserId: 15, ModelName: "sample", RequestId: "unknown"},
				{CreatedAt: now.Unix() - 160, Type: 2, UserId: 15, ModelName: "sample", RequestId: "racing"},
			}
			require.NoError(t, db.Create(&logs).Error)
			require.NoError(t, db.Create(&model.OpsFeeSync{Connection: "missing", Cursor: "normal-feed-unchanged"}).Error)
			calls := []string{}
			ops := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.URL.Path, "/api/v1/catalog/v1/charges/")
				calls = append(calls, id)
				switch id {
				case "partial-cache":
					w.Write([]byte(`{"data":{"requestId":"partial-cache","userId":"15","status":"charged","logFee":{"requestId":"partial-cache","userId":"15","model":"sample","opsAmount":"1.00","stationAmount":"1","refundAmount":"0.25","difference":"0","chargedAt":"2026-12-07T23:00:00Z"}}}`))
					return
				case "pending-video":
					w.Write([]byte(`{"data":{"status":"pending"}}`))
					return
				case "unknown":
					w.WriteHeader(404)
					return
				case "late-race":
					require.NoError(t, db.Model(&model.OpsFee{}).Where("connection = ? AND request_id = ?", "missing", id).Updates(map[string]any{"station_amount": "0.75", "refund_amount": "0.50"}).Error)
				case "racing":
					amount := "9.99"
					require.NoError(t, db.Create(&model.OpsFee{Connection: "missing", RequestID: id, UserID: "15", Model: "sample", Amount: &amount, Status: "available", Currency: "CNY", ChargedAt: now.UTC().Format(time.RFC3339)}).Error)
				}
				var price any = "1.25"
				if id == "unpriced-failed" {
					price = nil
				}
				raw, err := common.Marshal(map[string]any{"data": map[string]any{"requestId": id, "userId": "15", "status": "charged", "logFee": map[string]any{"requestId": id, "userId": "15", "model": "sample", "opsAmount": price, "stationAmount": "0", "refundAmount": "1.25", "difference": "-1.25", "chargedAt": now.Add(-time.Minute).UTC().Format(time.RFC3339)}}})
				require.NoError(t, err)
				w.Write(raw)
			}))
			defer ops.Close()
			cfg := Config{BaseURL: ops.URL, KeyID: "test", Secret: "local-fixture-only", Connection: "missing", Timeout: time.Second, MinRequestGap: 3 * time.Second}
			blue, green := New(db, db, cfg), New(db, db, cfg)
			blue.Now = func() time.Time { return now }
			green.Now = blue.Now
			require.NoError(t, blue.RecoverMissing(context.Background()))
			assert.Equal(t, []string{"pending-video"}, calls)
			require.NoError(t, green.RecoverMissing(context.Background()))
			assert.Len(t, calls, 1, "another slot cannot bypass the shared recovery schedule")
			var evidence []model.Log
			require.NoError(t, db.Where("request_id NOT IN ?", []string{"other-scope", "pending-video", "refund", "unknown", "racing"}).Find(&evidence).Error)
			require.Len(t, evidence, 1)
			assert.Zero(t, evidence[0].Quota)
			var facts map[string]any
			require.NoError(t, common.UnmarshalJsonStr(evidence[0].Other, &facts))
			assert.Equal(t, "settle", facts["settlement_stage"])
			assert.Equal(t, float64(2), facts["usage_facts"].(map[string]any)["seconds"])
			assert.Equal(t, "480P", facts["usage_facts"].(map[string]any)["resolution"])
			require.NoError(t, green.recoverTaskSettlement(context.Background(), &logs[1]))
			var count int64
			require.NoError(t, db.Model(&model.Log{}).Where("request_id = ?", evidence[0].RequestId).Count(&count).Error)
			assert.EqualValues(t, 1, count, "retry must not create another settlement")
			// Never certify an estimated charge when actual native usage disagrees.
			task.Data = []byte(`{"usage":{"input_video_duration":0,"output_video_duration":3,"duration":3,"SR":480}}`)
			require.NoError(t, db.Model(&task).Update("data", task.Data).Error)
			require.NoError(t, green.recoverTaskSettlement(context.Background(), &logs[1]))
			require.NoError(t, db.Model(&model.Log{}).Count(&count).Error)
			assert.EqualValues(t, len(logs)+1, count)
			task.Data = []byte(`{"usage":{"input_video_duration":0,"output_video_duration":2,"duration":2,"SR":480}}`)
			require.NoError(t, db.Model(&task).Update("data", task.Data).Error)

			for range 3 {
				now = now.Add(30 * time.Second)
				require.NoError(t, green.RecoverMissing(context.Background()))
			}
			assert.Equal(t, []string{"pending-video", "refund", "unknown", "racing"}, calls)
			var fee model.OpsFee
			require.NoError(t, db.First(&fee, "connection = ? AND request_id = ?", "missing", "refund").Error)
			require.NotNil(t, fee.Amount)
			assert.Equal(t, "1.25", *fee.Amount)
			require.NotNil(t, fee.RefundAmount)
			assert.Equal(t, "1.25", *fee.RefundAmount)
			fee = model.OpsFee{}
			require.NoError(t, db.First(&fee, "connection = ? AND request_id = ?", "missing", "racing").Error)
			assert.Equal(t, "9.99", *fee.Amount, "later feed result wins")
			require.NoError(t, db.Model(&model.OpsFee{}).Where("request_id = ?", "unknown").Count(&count).Error)
			assert.Zero(t, count, "unknown cost must not become zero")
			// A price may be resolved after the incremental cursor has passed it.
			// Only re-read the receipt: do not replay a task or a wallet write.
			zero, refund, net := "0.000000", "1.25", "1.25"
			for j, id := range []string{"paid-back", "late-price", "late-race"} {
				row := model.OpsFee{Connection: "missing", RequestID: id, UserID: "15", Model: "sample", Currency: "CNY", Status: "unconfirmed", StationAmount: &net, ChargedAt: now.Add(-time.Hour).UTC().Format(time.RFC3339), FetchedAt: now.Unix() - 900}
				if j == 0 {
					row.StationAmount, row.RefundAmount = &zero, &refund
				}
				require.NoError(t, db.Create(&row).Error)
				require.NoError(t, db.Create(&model.Log{CreatedAt: now.Unix() - 130 + int64(j), Type: 2, UserId: 15, ModelName: "sample", RequestId: id}).Error)
			}
			for range 2 {
				now = now.Add(30 * time.Second)
				require.NoError(t, blue.RecoverMissing(context.Background()))
			}
			assert.Equal(t, []string{"pending-video", "refund", "unknown", "racing", "late-price", "late-race"}, calls)
			fee = model.OpsFee{}
			require.NoError(t, db.First(&fee, "connection = ? AND request_id = ?", "missing", "late-price").Error)
			assert.Equal(t, "available", fee.Status)
			require.NotNil(t, fee.Amount)
			assert.Equal(t, "1.25", *fee.Amount)
			assert.True(t, fee.FullyRefunded())
			fee = model.OpsFee{}
			require.NoError(t, db.First(&fee, "connection = ? AND request_id = ?", "missing", "late-race").Error)
			assert.Equal(t, "unconfirmed", fee.Status)
			require.NotNil(t, fee.RefundAmount)
			assert.Equal(t, "0.50", *fee.RefundAmount, "concurrent partial refund must win even with same timestamp")

			// Same priced receipt and same timestamp, but the final failure
			// now has a full refund. Other priced videos must not be polled.
			for i, id := range []string{"priced-ok", "priced-failed"} {
				require.NoError(t, db.Where("task_id = ?", id).Delete(&model.Task{}).Error)
				var status model.TaskStatus = model.TaskStatusSuccess
				if i == 1 {
					status = model.TaskStatusFailure
				}
				require.NoError(t, db.Create(&model.Task{TaskID: id, UserId: 15, Status: status, PrivateData: model.TaskPrivateData{Execution: &model.TaskExecutionSnapshot{RequestID: id}}}).Error)
				require.NoError(t, db.Create(&model.Log{CreatedAt: now.Unix() - 80 + int64(i), Type: 2, UserId: 15, ModelName: "sample", RequestId: id, Other: `{"task_id":"` + id + `","settlement_stage":"preconsume"}`}).Error)
				require.NoError(t, db.Create(&model.OpsFee{Connection: "missing", RequestID: id, UserID: "15", Model: "sample", Amount: &net, StationAmount: &net, Currency: "CNY", Status: "available", ChargedAt: now.Add(-30 * time.Second).UTC().Format(time.RFC3339), FetchedAt: now.Unix() - 900}).Error)
			}
			now = now.Add(30 * time.Second)
			require.NoError(t, green.RecoverMissing(context.Background()))
			assert.Equal(t, "priced-failed", calls[len(calls)-1])
			assert.NotContains(t, calls, "priced-ok")
			fee = model.OpsFee{}
			require.NoError(t, db.First(&fee, "connection = ? AND request_id = ?", "missing", "priced-failed").Error)
			require.True(t, fee.FullyRefunded())
			require.NotNil(t, fee.Amount)
			assert.Equal(t, "1.25", *fee.Amount)
			// A separate refund request must resolve to the original submission,
			// even behind the scan cursor. No quote must stay nil, not become 0.
			const original = "unpriced-failed"
			require.NoError(t, db.Where("task_id = ?", "late-refund").Delete(&model.Task{}).Error)
			require.NoError(t, db.Create(&model.Task{TaskID: "late-refund", UserId: 15, Status: model.TaskStatusFailure, PrivateData: model.TaskPrivateData{Execution: &model.TaskExecutionSnapshot{RequestID: original}}}).Error)
			require.NoError(t, db.Create(&model.OpsFee{Connection: "missing", RequestID: original, UserID: "15", Model: "sample", Currency: "CNY", Status: "unconfirmed", StationAmount: &net, ChargedAt: now.Add(-time.Hour).UTC().Format(time.RFC3339), FetchedAt: now.Unix()}).Error)
			require.NoError(t, db.Create(&model.Log{Type: model.LogTypeConsume, UserId: 15, ModelName: "sample", RequestId: original, CreatedAt: now.Add(-time.Hour).Unix(), Other: `{"task_id":"late-refund","settlement_stage":"preconsume"}`}).Error)
			require.NoError(t, db.Create(&model.Log{Type: model.LogTypeRefund, UserId: 15, ModelName: "sample", RequestId: "refund-other-id", CreatedAt: now.Unix(), Other: `{"task_id":"late-refund","settlement_stage":"settle"}`}).Error)
			now = now.Add(90 * time.Second)
			n := len(calls)
			require.NoError(t, blue.RecoverMissing(context.Background()))
			require.NoError(t, green.RecoverMissing(context.Background()))
			require.Equal(t, []string{original}, calls[n:])
			fee = model.OpsFee{}
			require.NoError(t, db.First(&fee, "connection = ? AND request_id = ?", "missing", original).Error)
			require.True(t, fee.FullyRefunded())
			require.Nil(t, fee.Amount)
			// A refund for an older original can be behind both cursors.
			const id = "partial-cache"
			price := "1"
			old := model.OpsFee{Connection: "missing", RequestID: id, UserID: "15", Model: "sample", Currency: "CNY", Status: "available", Amount: &price, StationAmount: &net, ChargedAt: "2026-12-07T23:00:00Z", FetchedAt: now.Unix() - 400}
			require.NoError(t, db.Create(&old).Error)
			require.NoError(t, db.Create(&model.Log{Type: model.LogTypeConsume, UserId: 15, ModelName: "sample", RequestId: id, CreatedAt: now.Add(-10 * 24 * time.Hour).Unix(), Other: `{}`}).Error)
			require.NoError(t, db.Create(&model.Log{Type: model.LogTypeRefund, UserId: 15, ModelName: "sample", RequestId: id, Quota: 17123, CreatedAt: now.Unix(), Other: `{"reason":"text_cache_price_correction","quota_direction":"credit","request_id":"partial-cache"}`}).Error)
			now = now.Add(90 * time.Second)
			n = len(calls)
			require.NoError(t, blue.RecoverMissing(context.Background()))
			require.NoError(t, green.RecoverMissing(context.Background()))
			require.Equal(t, []string{id}, calls[n:])
			fee = model.OpsFee{}
			require.NoError(t, db.First(&fee, "connection=? AND request_id=?", "missing", id).Error)
			require.NotNil(t, fee.RefundAmount)
			require.Equal(t, "0.25", *fee.RefundAmount)
			require.Equal(t, "1", *fee.StationAmount)
			require.False(t, fee.FullyRefunded())
			wrong := "1.1"
			bad := fee
			bad.Amount = &wrong
			require.False(t, advancesPartialRefund(old, bad))
			bad = fee
			bad.StationAmount = &wrong
			require.False(t, advancesPartialRefund(old, bad))
			require.Zero(t, refreshRecoveredReceipt(db, old, &fee).RowsAffected, "stale receipt cannot win a race")
			// A provider reversal can also arrive after the incremental feed passed
			// the original. Wrongly linked credits must not select another receipt.
			for _, rid := range []string{"bad-link", "provider-credit"} {
				linked := "provider-credit"
				review := strings.Repeat("a1", 32)
				meta := `{"reason":"provider_statement_v1","quota_direction":"credit","request_id":"` + rid + `","original_request_id":"` + linked + `","review_sha256":"` + review + `"}`
				require.NoError(t, db.Create(&model.OpsFee{Connection: "missing", RequestID: rid, UserID: "15", Model: "sample", Currency: "CNY", Status: "available", Amount: &net, StationAmount: &net, ChargedAt: now.Add(-time.Hour).UTC().Format(time.RFC3339), FetchedAt: now.Unix() - 400}).Error)
				require.NoError(t, db.Create(&model.Log{Type: model.LogTypeConsume, UserId: 15, ModelName: "sample", RequestId: rid, CreatedAt: now.Add(-10 * 24 * time.Hour).Unix(), Other: `{}`}).Error)
				require.NoError(t, db.Create(&model.Log{Type: model.LogTypeRefund, UserId: 15, ModelName: "sample", RequestId: rid, Quota: 85616, CreatedAt: now.Unix(), Other: meta}).Error)
			}
			n = len(calls)
			now = now.Add(90 * time.Second)
			require.NoError(t, blue.RecoverMissing(context.Background()))
			require.NoError(t, green.RecoverMissing(context.Background()))
			require.Equal(t, []string{"provider-credit"}, calls[n:])
			fee = model.OpsFee{}
			require.NoError(t, db.First(&fee, "connection=? AND request_id=?", "missing", "provider-credit").Error)
			require.True(t, fee.FullyRefunded())
			var state model.OpsFeeSync
			require.NoError(t, db.First(&state, "connection = ?", "missing").Error)
			assert.Equal(t, "normal-feed-unchanged", state.Cursor)
			var stored model.Task
			require.NoError(t, db.First(&stored, task.ID).Error)
			assert.Equal(t, 3000, stored.Quota)
		})
	}
}
