package model

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"os"
	"testing"
	"time"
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
			// The exact same contract works when log rows live in a separate database.
			separate, err := gorm.Open(sqlite.Open("file:fee-stats-separate-"+engine+"?mode=memory&cache=shared"), &gorm.Config{})
			require.NoError(t, err)
			require.NoError(t, separate.AutoMigrate(&Log{}))
			require.NoError(t, separate.Create(&logs).Error)
			LOG_DB = separate
			rows, err = GetQuotaDataByUserId(2, at-1, at+1)
			require.NoError(t, err)
			require.Equal(t, "0.000080", rows[0].OpsFee.Amount)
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
