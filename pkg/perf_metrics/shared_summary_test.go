package perfmetrics

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"os"
	"testing"
)

func TestSharedSummaryIncludesAnotherProcessWithoutDoubleCounting(t *testing.T) {
	addr := os.Getenv("CHANNEL_REVISION_TEST_REDIS")
	if addr == "" {
		t.Skip("local real Redis not configured")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, DB: 13})
	defer client.Close()
	require.NoError(t, client.Ping(context.Background()).Err())
	oldDB, oldRedis, oldEnabled := model.DB, common.RDB, common.RedisEnabled
	db, err := gorm.Open(sqlite.Open("file:perf-summary-test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.PerfMetric{}))
	model.DB, common.RDB, common.RedisEnabled = db, client, true
	t.Cleanup(func() {
		model.DB, common.RDB, common.RedisEnabled = oldDB, oldRedis, oldEnabled
		client.FlushDB(context.Background())
		hotBuckets.Clear()
	})
	require.NoError(t, client.FlushDB(context.Background()).Err())
	hotBuckets.Clear()
	Record(Sample{Model: "acceptance:qwen", Group: "test", Success: true, LatencyMs: 1000, OutputTokens: 1, GenerationMs: 1000})
	result, err := QuerySummaryAll(24, nil)
	require.NoError(t, err)
	require.Len(t, result.Models, 1)
	require.EqualValues(t, 1, result.Models[0].RequestCount)
	hotBuckets.Clear() // a separate process has no local relay sample
	result, err = QuerySummaryAll(24, nil)
	require.NoError(t, err)
	require.Len(t, result.Models, 1)
	require.EqualValues(t, 1, result.Models[0].RequestCount)
	require.EqualValues(t, 1000, result.Models[0].AvgLatencyMs)
	require.Empty(t, sharedActiveSummary(map[string]struct{}{"other": {}}))
}
