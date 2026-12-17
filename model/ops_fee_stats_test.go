package model

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOpsFeeStatisticsAcrossDatabases(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			db := agencyDialectDB(t, engine)
			if db == nil {
				t.Skip("external local database not configured")
			}
			oldDB, oldLog, oldRuntime := DB, LOG_DB, opsFeeRuntime.Load()
			DB, LOG_DB = db, db
			oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
			if engine == "postgres" {
				common.SetDatabaseTypes(common.DatabaseTypePostgreSQL, common.DatabaseTypePostgreSQL)
			} else if engine == "mysql" {
				common.SetDatabaseTypes(common.DatabaseTypeMySQL, common.DatabaseTypeMySQL)
			} else {
				common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
			}
			initCol()
			t.Cleanup(func() { common.SetDatabaseTypes(oldMainType, oldLogType); initCol() })
			t.Cleanup(func() { DB, LOG_DB = oldDB, oldLog; opsFeeRuntime.Store(oldRuntime) })
			require.NoError(t, db.AutoMigrate(&Log{}, &OpsFee{}))
			require.NoError(t, db.Where("1=1").Delete(&Log{}).Error)
			require.NoError(t, db.Where("1=1").Delete(&OpsFee{}).Error)
			ConfigureOpsFees(&OpsFeeRuntime{Connection: "statistics-local"})
			at := time.Now().Unix() - 5
			zeroFee := "0.000000"
			for i, other := range []string{
				`{"task_id":"task_a","settlement_stage":"settle","actual_quota":56507,"pre_consumed_quota":56507}`,
				`{"task_id":"task_b","settlement_stage":"settle","actual_quota":20,"pre_consumed_quota":30}`,
				`{"task_id":"task_c","settlement_stage":"pre","actual_quota":14,"pre_consumed_quota":14}`,
				`not-json`,
			} {
				id := fmt.Sprintf("settle-%d", i)
				require.NoError(t, db.Create(&Log{UserId: 2, Type: LogTypeConsume, CreatedAt: at - 500, RequestId: id, ModelName: "video", Other: other}).Error)
				require.NoError(t, db.Create(&OpsFee{Connection: "statistics-local", RequestID: id, UserID: "2", Model: "video", Amount: &zeroFee, Currency: "CNY", Status: "available"}).Error)
			}
			settled, err := SumUsedQuota(2, at-501, at-499, "video", "", "", 0, "")
			require.NoError(t, err)
			require.Equal(t, 3, settled.OpsFee.NetPending)
			require.Zero(t, settled.OpsFee.NetConfirmed)
			require.Equal(t, "0.000000", settled.OpsFee.NetAmount)
			require.NoError(t, db.AutoMigrate(&Task{}))
			// The original receipt already contains the separately rounded delta.
			for _, id := range []string{"included", "wrong-user", "stale", "missing"} {
				require.NoError(t, db.Where("task_id = ?", id).Delete(&Task{}).Error)
				require.NoError(t, db.Create(&Task{TaskID: id, UserId: 2, ChannelId: 4, Status: TaskStatusSuccess, Quota: 222962, PrivateData: TaskPrivateData{Execution: &TaskExecutionSnapshot{RequestID: id}}}).Error)
				cost := "3.255245"
				if id == "stale" {
					cost = "3.229199"
				}
				user := "2"
				if id == "wrong-user" {
					user = "3"
				}
				charge := Log{UserId: 2, ChannelId: 4, TokenId: 6, Type: LogTypeConsume, ModelName: "video", CreatedAt: at - 400, RequestId: id, Quota: 221178, Other: `{"task_id":"` + id + `","settlement_stage":"preconsume"}`}
				if id != "missing" {
					require.NoError(t, db.Create(&charge).Error)
					require.NoError(t, db.Create(&OpsFee{Connection: "statistics-local", RequestID: id, UserID: user, Model: "video", StationAmount: &cost, Amount: &cost, Currency: "CNY", Status: "available"}).Error)
				}
				charge.Id, charge.Quota, charge.CreatedAt, charge.RequestId = 0, 1784, at-350, id+"-settle"
				charge.Other = `{"task_id":"` + id + `","settlement_stage":"settle","pre_consumed_quota":221178,"actual_quota":222962,"cny_per_usd":7.3,"quota_per_unit":500000}`
				require.NoError(t, db.Create(&charge).Error)
				require.NoError(t, db.Create(&OpsFee{Connection: "statistics-local", RequestID: charge.RequestId, UserID: "2", Model: "video", Amount: &zeroFee, Currency: "CNY", Status: "available"}).Error)
			}
			settled, err = SumUsedQuota(2, at-351, at-349, "video", "", "", 0, "")
			require.NoError(t, err)
			require.Equal(t, 3, settled.OpsFee.NetPending)
			require.Equal(t, "0.000000", settled.OpsFee.NetAmount, "a settlement-only filter must not import a debit outside the filter")
			require.Equal(t, 4*1784, settled.Quota)
			logs := []Log{
				{UserId: 2, Username: "acceptance", TokenName: "test-key", ModelName: "qwen", Group: "test", ChannelId: 2, Type: 2, CreatedAt: at, Quota: 3, PromptTokens: 49, CompletionTokens: 1, RequestId: "stat-a"},
				{UserId: 2, Username: "acceptance", TokenName: "test-key", ModelName: "qwen", Group: "test", ChannelId: 2, Type: 2, CreatedAt: at, Quota: 3, PromptTokens: 49, CompletionTokens: 1, RequestId: "stat-b"},
				{UserId: 2, Username: "acceptance", TokenName: "test-key", ModelName: "qwen", Group: "test", ChannelId: 2, Type: 2, CreatedAt: at, RequestId: "stat-pending"},
				{UserId: 3, Username: "other", ModelName: "qwen", Type: 2, CreatedAt: at, Quota: 900, RequestId: "stat-other"},
			}
			require.NoError(t, db.Create(&logs).Error)
			amount := "0.000040"
			fees := []OpsFee{{Connection: "statistics-local", RequestID: "stat-a", UserID: "2", Model: "qwen", Amount: &amount, Currency: "CNY", Status: "available"}, {Connection: "statistics-local", RequestID: "stat-b", UserID: "2", Model: "qwen", Amount: &amount, Currency: "CNY", Status: "available"}}
			require.NoError(t, db.Create(&fees).Error)
			stat, err := SumUsedQuota(2, at-1, at+1, "qwen", "acceptance", "test-key", 2, "test")
			require.NoError(t, err)
			require.Equal(t, "0.000080", stat.OpsFee.Amount)
			require.Equal(t, 2, stat.OpsFee.Confirmed)
			require.Equal(t, 1, stat.OpsFee.Pending)
			require.Equal(t, 6, stat.Quota)
			other, err := SumUsedQuota(2, at-1, at+1, "qwen", "other", "", 0, "")
			require.NoError(t, err)
			require.Equal(t, 0, other.OpsFee.Confirmed)
			require.Equal(t, 1, other.OpsFee.Pending)
			repeat, err := SumUsedQuota(2, at-1, at+1, "qwen", "acceptance", "test-key", 2, "test")
			require.NoError(t, err)
			require.Equal(t, "0.000080", repeat.OpsFee.Amount)
			rows, err := GetQuotaDataByUserId(2, at-1, at+1)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, 3, rows[0].Count)
			require.Equal(t, 2, rows[0].UserID)
			require.Equal(t, "acceptance", rows[0].Username)
			require.Equal(t, 100, rows[0].TokenUsed)
			require.Equal(t, "0.000080", rows[0].OpsFee.Amount)
			require.Equal(t, 1, rows[0].OpsFee.Pending)
			empty, err := GetAllQuotaDates(at+100, at+200, "acceptance")
			require.NoError(t, err)
			require.Empty(t, empty)
			// A single upstream reference must not report all calls on the same model.
			require.NoError(t, db.AutoMigrate(&UpstreamLogReference{}))
			require.NoError(t, db.Save(&UpstreamLogReference{Key: "fee-filter", ChannelID: 2, UserID: 2, RequestID: "stat-a", UpstreamRequestID: "provider-ref"}).Error)
			zero, refund, net := "0", "0.000080", "0.119997"
			require.NoError(t, db.Model(&OpsFee{}).Where("request_id = ?", "stat-a").Updates(map[string]any{"station_amount": zero, "refund_amount": refund}).Error)
			require.NoError(t, db.Create(&OpsFee{Connection: "statistics-local", RequestID: "stat-pending", UserID: "2", Model: "qwen", Currency: "CNY", Status: "unconfirmed", StationAmount: &net}).Error)
			ConfigureOpsFees(&OpsFeeRuntime{Connection: "statistics-local"})
			filtered, err := SumFilteredQuota(2, at-1, at+1, "qwen", "", "", 0, "", LogStatScope{UpstreamRequestID: "provider-ref"})
			require.NoError(t, err)
			require.Equal(t, 3, filtered.Quota)
			require.Equal(t, 1, filtered.Rpm)
			require.Equal(t, amount, filtered.OpsFee.Amount)
			require.Equal(t, "0.000000", filtered.OpsFee.NetAmount)
			require.Equal(t, 1, filtered.OpsFee.NetConfirmed)
			require.Zero(t, filtered.OpsFee.NetPending)
			own, err := SumFilteredQuota(2, at-1, at+1, "qwen", "", "", 0, "", LogStatScope{RequestID: "stat-pending", UserID: 2})
			require.NoError(t, err)
			require.Equal(t, net, own.OpsFee.NetAmount)
			require.Zero(t, own.OpsFee.Pending)
			require.Equal(t, 1, own.OpsFee.MissingBasis)
			require.Equal(t, 1, filtered.OpsFee.Refunded)
			otherUser, err := SumFilteredQuota(2, at-1, at+1, "qwen", "", "", 0, "", LogStatScope{RequestID: "stat-pending", UserID: 3})
			require.NoError(t, err)
			require.Zero(t, otherUser.OpsFee.NetConfirmed)
			separate, err := gorm.Open(sqlite.Open("file:fee-stats-separate-"+engine+"?mode=memory&cache=shared"), &gorm.Config{})
			require.NoError(t, err)
			require.NoError(t, separate.AutoMigrate(&Log{}))
			require.NoError(t, separate.Create(&logs).Error)
			LOG_DB = separate
			common.SetLogDatabaseType(common.DatabaseTypeSQLite)
			rows, err = GetQuotaDataByUserId(2, at-1, at+1)
			require.NoError(t, err)
			require.Equal(t, "0.000080", rows[0].OpsFee.Amount)
			// Reproduce the former hard failure without changing the authorized filters.
			large := make([]Log, 50001)
			for i := range large {
				large[i] = logs[0]
				large[i].Id = 0
				large[i].RequestId = fmt.Sprintf("large-%d", i)
				large[i].CreatedAt = at - 7200
			}
			large[0].RequestId = "stat-a"
			large[1].RequestId = "stat-b"
			large[2].RequestId = "stat-other"
			largeFees := []OpsFee{
				{Connection: "statistics-local", RequestID: "stat-other", UserID: "3", Model: "qwen", Amount: &amount, Currency: "CNY", Status: "available"},
				{Connection: "statistics-local", RequestID: "large-3", UserID: "2", Model: "wrong-model", Amount: &amount, Currency: "CNY", Status: "available"},
				{Connection: "another-environment", RequestID: "large-4", UserID: "2", Model: "qwen", Amount: &amount, Currency: "CNY", Status: "available"},
			}
			for i := 5; i < len(large); i++ {
				largeFees = append(largeFees, OpsFee{Connection: "statistics-local", RequestID: large[i].RequestId, UserID: "2", Model: "qwen", Amount: &amount, Currency: "CNY", Status: "available"})
			}
			require.NoError(t, db.CreateInBatches(&largeFees, 50).Error)
			for _, logDB := range []*gorm.DB{db, separate} {
				LOG_DB = logDB
				ConfigureOpsFees(&OpsFeeRuntime{Connection: "statistics-local"})
				require.NoError(t, logDB.CreateInBatches(&large, 100).Error)
				feeReads := 0
				require.NoError(t, db.Callback().Query().Before("gorm:query").Register("count_stat_fee_reads", func(tx *gorm.DB) {
					if tx.Statement.Table == "ops_fees" {
						feeReads++
					}
				}))
				stat, err = SumUsedQuota(2, at-7201, at-7199, "qwen", "acceptance", "test-key", 2, "test")
				require.NoError(t, db.Callback().Query().Remove("count_stat_fee_reads"))
				require.NoError(t, err)
				if logDB == db {
					assert.Zero(t, feeReads, "same-database statistics must not issue extra fee queries")
				} else {
					assert.LessOrEqual(t, feeReads, 101, "separate-database statistics must batch fee reads")
				}
				assert.Equal(t, "1.999920", stat.OpsFee.Amount)
				assert.Equal(t, 49998, stat.OpsFee.Confirmed)
				// Only explicitly matching shared scopes and validated receipts
				// may fill the gap before an OPS result has been persisted.
				gapLogs := []Log{
					{UserId: 2, Username: "acceptance", ModelName: "qwen", Type: LogTypeConsume, CreatedAt: at - 14400, RequestId: "gap-receipt"},
					{UserId: 2, Username: "acceptance", ModelName: "qwen", Type: LogTypeConsume, CreatedAt: at - 14400, RequestId: "gap-shared", Other: `{"billing_scope":"shared"}`},
					{UserId: 2, Username: "acceptance", ModelName: "qwen", Type: LogTypeConsume, CreatedAt: at - 14400, RequestId: "gap-denied", Other: `{"billing_scope":"wrong"}`},
				}
				require.NoError(t, logDB.Create(&gapLogs).Error)
				ConfigureOpsFees(&OpsFeeRuntime{Connection: "statistics-local", Scope: "own", SharedLogConnection: "statistics-shared", SharedLogScope: "shared", CachedReceipt: func(id string, userID int, name string, _ time.Time) *OpsFee {
					if id != "gap-receipt" {
						return nil
					}
					return &OpsFee{RequestID: id, UserID: "2", Model: name, Amount: &amount, Currency: "CNY", Status: "available"}
				}})
				AcceptSharedOpsFeeResults("statistics-shared", []OpsFee{
					{RequestID: "gap-shared", UserID: "2", Model: "qwen", Amount: &amount, Currency: "CNY", Status: "available"},
					{RequestID: "gap-denied", UserID: "2", Model: "qwen", Amount: &amount, Currency: "CNY", Status: "available"},
				}, false)
				rows, err = GetQuotaDataByUserId(2, at-14401, at-14399)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, "0.000080", rows[0].OpsFee.Amount)
				assert.Equal(t, 2, rows[0].OpsFee.Confirmed)
				assert.Equal(t, 1, rows[0].OpsFee.Historical)
				canceled, cancel := context.WithCancel(context.Background())
				cancel()
				err = scanOpsFeeLogs(canceled, LOG_DB.Model(&Log{}), func(*Log) error { return nil })
				assert.ErrorIs(t, err, context.Canceled)
				assert.Zero(t, stat.OpsFee.Pending)
				assert.Equal(t, 3, stat.OpsFee.Historical)
				assert.Equal(t, 150003, stat.Quota)
				rows, err = GetQuotaDataByUserId(2, at-7201, at-7199)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 50001, rows[0].Count)
				assert.Equal(t, "1.999920", rows[0].OpsFee.Amount)
				// A newer OPS refund/correction overrides the persisted snapshot.
				corrected := fees[0]
				zero := "0"
				corrected.Amount = &zero
				AcceptOpsFeeResults("statistics-local", []OpsFee{corrected}, true)
				stat, err = SumUsedQuota(2, at-7202, at-7199, "qwen", "acceptance", "test-key", 2, "test")
				require.NoError(t, err)
				assert.Equal(t, "1.999880", stat.OpsFee.Amount)
				assert.Equal(t, 49998, stat.OpsFee.Confirmed)
			}
		})
	}
}

func TestChannelRevisionRefreshesRemoteRouting(t *testing.T) {
	addr := os.Getenv("CHANNEL_REVISION_TEST_REDIS")
	if addr == "" {
		t.Skip("local real Redis not configured")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, DB: 14})
	defer client.Close()
	require.NoError(t, client.Ping(context.Background()).Err())
	oldDB, oldRedis, oldEnabled, oldMemory := DB, common.RDB, common.RedisEnabled, common.MemoryCacheEnabled
	db, err := gorm.Open(sqlite.Open("file:channel-revision-test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))
	DB, common.RDB, common.RedisEnabled, common.MemoryCacheEnabled = db, client, true, true
	t.Cleanup(func() {
		DB, common.RDB, common.RedisEnabled, common.MemoryCacheEnabled = oldDB, oldRedis, oldEnabled, oldMemory
		client.Del(context.Background(), channelRevisionKey)
	})
	priority := int64(10)
	channel := Channel{Type: 1, Status: 1, Name: "local-only", Group: "revision-test", Models: "qwen", Priority: &priority}
	require.NoError(t, db.Create(&channel).Error)
	InitChannelCache()
	_, err = CacheGetChannel(channel.Id)
	require.NoError(t, err)
	require.NoError(t, db.Delete(&channel).Error)
	require.NoError(t, client.Set(context.Background(), channelRevisionKey, "remote-delete", 0).Err())
	_, err = CacheGetChannel(channel.Id)
	require.Error(t, err)
	selected, err := GetRandomSatisfiedChannel("revision-test", "qwen", 0, nil)
	require.NoError(t, err)
	require.Nil(t, selected)
}

func TestReceiptStateRequiresEvidenceAndSurvivesCache(t *testing.T) {
	old := opsFeeRuntime.Load()
	t.Cleanup(func() { opsFeeRuntime.Store(old) })
	now := time.Now().Unix()
	ConfigureOpsFees(&OpsFeeRuntime{Connection: "receipts", Since: now - 120})
	l := &Log{Type: LogTypeConsume, UserId: 17, RequestId: "historical", ModelName: "m", CreatedAt: now - 121}
	RememberOpsFeePending(l)
	logs, err := LogFeeLogs(context.Background(), []string{l.RequestId}, 17)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.NoError(t, AttachOpsFees(context.Background(), logs))
	assert.Equal(t, "historical", logs[0].OpsFee.DisplayState)
	assert.Equal(t, "waiting", logs[0].OpsFee.Status)
	zero, positive := "0.000000", "0.3"
	row := OpsFee{Connection: "receipts", RequestID: l.RequestId, UserID: "17", Model: "m", Status: "unconfirmed", Currency: "CNY", StationAmount: &zero}
	assert.False(t, row.FullyRefunded())
	row.RefundAmount = &positive
	AcceptOpsFeeResults("receipts", []OpsFee{row}, true)
	require.NoError(t, AttachOpsFees(context.Background(), logs))
	var sum OpsFeeSummary
	sum.add(logs[0].OpsFee)
	assert.Equal(t, "refunded", logs[0].OpsFee.DisplayState)
	assert.Equal(t, 1, sum.Refunded)
	assert.Equal(t, "0.000000", sum.NetAmount)
	assert.Zero(t, sum.NetPending+sum.Pending+sum.MissingBasis+sum.Historical)
	row.StationAmount = &positive
	assert.False(t, row.FullyRefunded())
}

func TestOpsFeeUsageExcludesReversedQuoteButIncludesCorrection(t *testing.T) {
	var summary OpsFeeSummary
	for _, item := range [][2]string{{"840.797496", "refunded"}, {"341.420940", ""}, {"0.825", "refunded"}, {"1.425", ""}} {
		summary.add(&OpsFee{Status: "available", Currency: "CNY", Amount: &item[0], DisplayState: item[1]})
	}
	for range 2 {
		require.Equal(t, "342.845940", summary.Usage().Amount)
		require.Equal(t, "1184.468436", summary.Amount)
		require.Equal(t, 2, summary.Refunded)
	}
}
