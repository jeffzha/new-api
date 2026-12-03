package model

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"sync"
	"time"
)

// A revision in the region's isolated Redis database makes a completed channel
// update visible on other blue/green processes without a full database poll.
const channelRevisionKey = "gateway:channel-cache:revision"

var channelReloadLock sync.Mutex
var channelRevision string

func publishChannelRevision() {
	if !common.RedisEnabled || common.RDB == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	revision := common.GetUUID()
	if common.RDB.Set(ctx, channelRevisionKey, revision, 0).Err() == nil {
		channelRevision = revision
	}
}

func ensureChannelRevision() {
	if !common.MemoryCacheEnabled || !common.RedisEnabled || common.RDB == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	revision, err := common.RDB.Get(ctx, channelRevisionKey).Result()
	if err != nil || revision == "" {
		return
	} // periodic database refresh remains available
	channelReloadLock.Lock()
	defer channelReloadLock.Unlock()
	if revision == channelRevision {
		return
	}
	if reloadChannelCache() {
		channelRevision = revision
	}
}
