package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
)

func breakerRedis(t *testing.T) {
	t.Helper()
	previous, enabled := common.RDB, common.RedisEnabled
	addr := os.Getenv("ROUTE_TEST_REDIS")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	client := redis.NewClient(&redis.Options{Addr: addr})
	common.RDB, common.RedisEnabled = client, true
	t.Cleanup(func() { common.RDB, common.RedisEnabled = previous, enabled; _ = client.Close() })
	require.NoError(t, client.Ping(context.Background()).Err())
}

func breakerRequest() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	return c
}

func TestRouteBreakerIsolationAndRecovery(t *testing.T) {
	breakerRedis(t)
	modelName := "ds-" + common.GetUUID()
	primary := &model.Channel{Id: 42, Key: "one\ntwo", Priority: common.GetPointer(int64(5)), ChannelInfo: model.ChannelInfo{IsMultiKey: true}}
	backup := &model.Channel{Id: 43, Key: "one"}
	channels := []*model.Channel{primary, backup}
	choose := func(c *gin.Context, name string, now int64) *model.Channel {
		ch, err := selectRoute(c, channels, name, 0, 42, now, true)
		require.NoError(t, err)
		return ch
	}
	now := time.Now().Unix()
	c := breakerRequest()
	require.Same(t, primary, choose(c, modelName, now))
	key := currentRoute(c).key
	upstream := types.WithOpenAIError(types.OpenAIError{Code: "rate_limit"}, 429)
	RecordRouteResponse(c, &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"12"}}})
	until := currentRoute(c).retryAfter
	require.GreaterOrEqual(t, until, now+12)
	FinishRoute(c, upstream)
	require.Same(t, primary, choose(c, modelName, now))
	require.Equal(t, 1, currentRoute(c).index)
	FinishRoute(c, upstream)
	other := breakerRequest()
	require.Same(t, primary, choose(other, "different-model", now))
	require.Zero(t, currentRoute(other).index)
	green := breakerRequest()
	require.Same(t, backup, choose(green, modelName, now))
	_, err := selectRoute(green, []*model.Channel{primary}, modelName, 0, 0, now, false)
	require.Error(t, err)
	probe := breakerRequest()
	require.Same(t, primary, choose(probe, modelName, until))
	require.Equal(t, key, currentRoute(probe).key)
	require.NotEmpty(t, currentRoute(probe).owner)
	finishRouteAt(probe, nil, until)
	require.Same(t, primary, choose(green, modelName, until))
	require.Empty(t, currentRoute(green).owner)
}

func TestRouteBreakerLastRouteSingleFlight(t *testing.T) {
	breakerRedis(t)
	name := "video-" + common.GetUUID()
	ch := &model.Channel{Id: 12, Key: "test"}
	channels := []*model.Channel{ch}
	now := time.Now().Unix()
	first := breakerRequest()
	_, err := selectRoute(first, channels, name, 0, 0, now, true)
	require.NoError(t, err)
	key := currentRoute(first).key
	FinishRoute(first, types.WithOpenAIError(types.OpenAIError{}, 429))
	_, err = selectRoute(first, channels, name, 1, 0, now, true)
	require.Positive(t, RouteWaitSeconds(err), "same request must not be replayed")
	for _, at := range []int64{now, now + 16} {
		var wg sync.WaitGroup
		probes := make(chan *gin.Context, 20)
		for range 20 {
			c := breakerRequest()
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := selectRoute(c, channels, name, 0, 0, at, true)
				if got != nil {
					probes <- c
				} else if RouteWaitSeconds(err) == 0 {
					t.Errorf("unexpected selection error: %v", err)
				}
			}()
		}
		wg.Wait()
		close(probes)
		require.Len(t, probes, 1)
		probe := <-probes
		require.NotEmpty(t, currentRoute(probe).owner)
		stale := &routeAttempt{key: key}
		n, err := stale.transition(at, "success", "")
		require.NoError(t, err)
		require.Zero(t, n)
		ReleaseRoute(probe)
	}
	c := breakerRequest()
	_, err = selectRoute(c, channels, name, 0, 0, now+16, true)
	require.NoError(t, err)
	RecordRouteResponse(c, &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {time.Unix(now+120, 0).UTC().Format(http.TimeFormat)}}})
	FinishRoute(c, types.WithOpenAIError(types.OpenAIError{}, 500))
	_, err = selectRoute(breakerRequest(), channels, name, 0, 0, now+20, true)
	require.Equal(t, 100, RouteWaitSeconds(err))
	require.NotContains(t, err.Error(), key)
}

func TestRouteBreakerThresholdAndBackoff(t *testing.T) {
	breakerRedis(t)
	r := &routeAttempt{key: routeKey(1, common.GetUUID(), "fixture"), status: 502}
	now := time.Now().Unix()
	transition := func(action string) routeState {
		_, err := r.transition(now, action, "")
		require.NoError(t, err)
		states, err := readRoutes([]string{r.key})
		require.NoError(t, err)
		return states[r.key]
	}
	for _, action := range []string{"transient", "transient", "success", "transient", "transient"} {
		require.Zero(t, transition(action).Until)
	}
	now += 31
	require.Zero(t, transition("transient").Until)
	require.Zero(t, transition("transient").Until)
	for _, delay := range []int64{15, 30, 60, 120, 300, 300} {
		s := transition("transient")
		require.Equal(t, now+delay, s.Until)
		now = s.Until
		r.owner = common.GetUUID()
		require.Equal(t, now+120, transition("claim").Lease)
	}
	require.Zero(t, transition("success").Until)
	r.owner = ""
	require.Equal(t, now+60, transition("balance").Until)
}

func TestRouteBreakerFailOpenAndBackupCoverage(t *testing.T) {
	breakerRedis(t)
	name := "ds-" + common.GetUUID()
	primary := &model.Channel{Id: 42, Type: 1, Key: "one", Models: name, Group: "g1,g2"}
	other := &model.Channel{Id: 43, Type: 1, Key: "two", Models: name, Group: "g1"}
	require.False(t, hasReadyBackup(primary, nil, nil))
	require.False(t, hasReadyBackup(primary, []*model.Channel{other}, nil))
	other.Group = "g1,g2"
	require.True(t, hasReadyBackup(primary, []*model.Channel{other}, nil))
	r := routeAttempt{key: routeKey(43, name, "two"), status: 429}
	_, err := r.transition(time.Now().Unix(), "rate_limit", "")
	require.NoError(t, err)
	require.False(t, hasReadyBackup(primary, []*model.Channel{other}, nil))
	require.NoError(t, common.RDB.Close())
	require.False(t, hasReadyBackup(primary, []*model.Channel{other}, nil))
	got, err := selectRoute(breakerRequest(), []*model.Channel{other}, name, 0, 0, time.Now().Unix(), true)
	require.NoError(t, err)
	require.Same(t, other, got)
}

func TestRouteBreakerFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		status              int
		code, message, want string
	}{
		{403, "insufficient_user_quota", "", "balance"}, {403, "forbidden", "", "release"},
		{403, "fail_to_fetch_task", `{"error":{"code":"insufficient_quota"}}`, "balance"},
		{403, "forbidden", `{"other":"insufficient_user_quota"}`, "release"},
		{429, "rate_limit", "", "rate_limit"}, {401, "invalid_key", "", "auth"}, {504, "timeout", "", "transient"},
	} {
		err := types.WithOpenAIError(types.OpenAIError{Code: tc.code, Message: tc.message}, tc.status)
		require.Equal(t, tc.want, routeFailure(err, tc.status))
	}
	require.Equal(t, "release", routeFailure(types.NewErrorWithStatusCode(errors.New("quota"), types.ErrorCodeInsufficientUserQuota, 403), 0))
}

func TestRouteBreakerAdminStates(t *testing.T) {
	breakerRedis(t)
	name := "fixture-" + common.GetUUID()
	now := time.Now().Unix()
	ch := &model.Channel{Id: 42, Status: common.ChannelStatusEnabled, Key: "test-secret"}
	manual := &model.Channel{Id: 43, Status: common.ChannelStatusManuallyDisabled}
	auto := &model.Channel{Id: 44, Status: common.ChannelStatusAutoDisabled, OtherInfo: `{"status_reason":"status_code=401, test-secret"}`}
	r := routeAttempt{key: routeKey(ch.Id, name, ch.Key), status: 429}
	_, err := r.transition(now, "rate_limit", "")
	require.NoError(t, err)
	channels := []*model.Channel{ch, manual, auto}
	visible := map[int][]string{42: {name}, 43: {name}, 44: {name}}
	states := statusesForChannels(channels, visible, now)
	require.Empty(t, states[43])
	require.Equal(t, "disabled", states[44][0].State)
	require.Equal(t, "cooldown", states[42][0].State)
	require.Equal(t, 1, states[42][0].KeyNumber)
	require.Equal(t, "waiting", statusesForChannels(channels, visible, now+16)[42][0].State)
	r.owner = common.GetUUID()
	_, err = r.transition(now+16, "claim", "")
	require.NoError(t, err)
	states = statusesForChannels(channels, visible, now+16)
	require.Equal(t, "probing", states[42][0].State)
	data, err := common.Marshal(states)
	require.NoError(t, err)
	for _, secret := range []string{ch.Key, r.owner, r.key} {
		require.NotContains(t, string(data), secret)
	}
	visible[42] = []string{"other"}
	require.Empty(t, statusesForChannels(channels, visible, now)[42])
}
