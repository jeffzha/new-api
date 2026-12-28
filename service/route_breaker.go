package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service/upstreamalerts"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/tidwall/gjson"
)

const routeContext = "gateway_route_attempt"

type routeAttempt struct {
	channel    int
	model      string
	key        string
	index      int
	owner      string
	retryAfter int64
	status     int
	stop       context.CancelFunc
}

// The fingerprint follows the credential across key rotation or reordering.
// Neither it nor the credential is included in the admin response.
func routeKey(id int, name, credential string) string {
	return fmt.Sprintf("gateway:route:v1:%d:%x:%x", id, sha256.Sum256([]byte(name)), sha256.Sum256([]byte(credential)))
}

type routeState struct {
	Reason string `json:"reason"`
	Status int    `json:"status"`
	Until  int64  `json:"untilAt"`
	Strict int64  `json:"strict"`
	Lease  int64  `json:"lease"`
}

// Keep counters and probe ownership in the same record. An ordinary in-flight
// response must not undo a newer trip, and an expired owner cannot close it.
var routeTransition = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
local s = raw and cjson.decode(raw) or {step=0, untilAt=0, lease=0, strict=0}
local now, action, owner = tonumber(ARGV[1]), ARGV[2], ARGV[3]
local function save(ttl)
  redis.call('SET', KEYS[1], cjson.encode(s), 'EX', ttl)
  return 1
end
if action == 'claim' then
  if not raw or s.step == 0 then return 2 end
  if s.lease > now or s.strict > now then return 0 end
  if s.untilAt > now and ARGV[4] ~= 'last' then return 0 end
  s.owner, s.lease = owner, now + 120
  return save(math.max(86400,s.untilAt-now+86400))
end
if action == 'verified' then
  if s.reason == 'auth' and s.strict <= now and s.lease <= now then return redis.call('DEL',KEYS[1]) end
  return 0
end
if owner ~= '' then
  if s.owner ~= owner then return 0 end
  if action == 'renew' then
    s.lease = now + 120
    return save(math.max(86400,s.untilAt-now+86400))
  end
elseif s.step > 0 then
  if tonumber(ARGV[6]) > s.strict then
    s.strict = tonumber(ARGV[6]); s.untilAt = math.max(s.strict,s.untilAt)
    return save(s.untilAt-now+86400)
  end
  return 0
end
if action == 'success' and s.strict <= now then return redis.call('DEL',KEYS[1]) end
if action == 'success' then action = 'release' end
if action == 'release' then
  if owner == '' then return 0 end
  s.owner, s.lease = nil, 0
  return save(math.max(86400,s.untilAt-now+86400))
end
if action == 'transient' and s.step == 0 then
  if not s.start or now - s.start >= 30 then s.start, s.count = now, 0 end
  s.count = s.count + 1
  if s.count < 3 then return save(30) end
end
local delay = ({15,30,60,120,300})[math.min(s.step+1,5)]
if action == 'balance' then delay = math.max(delay,60) end
if action == 'auth' then delay = 300 end
s.strict = math.max(s.strict,tonumber(ARGV[6]))
if s.strict > now then delay = s.strict - now end
s.reason, s.status = action, tonumber(ARGV[5])
s.step, s.untilAt = math.min(s.step+1,5), now + delay
s.owner, s.lease = nil, 0
return save(delay+86400)
`)

func (r *routeAttempt) transition(now int64, action, mode string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	return routeTransition.Run(ctx, common.RDB, []string{r.key}, now, action, r.owner, mode, r.status, r.retryAfter).Int()
}

// Long streams can outlive a lease. Only a live probe renews its own token.
func (r *routeAttempt) keepLease(ctx context.Context) {
	ctx, r.stop = context.WithCancel(ctx)
	lease := routeAttempt{key: r.key, owner: r.owner}
	go func() {
		ticker := time.NewTicker(40 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if n, err := lease.transition(now.Unix(), "renew", ""); err == nil && n == 0 {
					return
				}
			}
		}
	}()
}

func readRoutes(keys []string) (map[string]routeState, error) {
	states := map[string]routeState{}
	if len(keys) == 0 {
		return states, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	values, err := common.RDB.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for i, raw := range values {
		if text, ok := raw.(string); ok {
			var state routeState
			if err := common.UnmarshalJsonStr(text, &state); err != nil {
				return nil, err
			}
			states[keys[i]] = state
		}
	}
	return states, nil
}

func currentRoute(c *gin.Context) *routeAttempt {
	if c == nil {
		return nil
	}
	value, _ := c.Get(routeContext)
	r, _ := value.(*routeAttempt)
	return r
}

// Capture the upstream status before an adaptor applies a downstream status mapping.
func RecordRouteResponse(c *gin.Context, resp *http.Response) {
	r := currentRoute(c)
	if r == nil || resp == nil {
		return
	}
	r.status = resp.StatusCode
	if resp.StatusCode < 400 {
		return
	}
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if seconds, err := strconv.ParseUint(v, 10, 32); err == nil && seconds > 0 {
		r.retryAfter = time.Now().Unix() + int64(seconds)
	} else if at, err := http.ParseTime(v); err == nil {
		r.retryAfter = at.Unix()
	}
}

func routeFailure(err *types.NewAPIError, status int) string {
	if err == nil {
		return "success"
	}
	if status == 0 {
		if err.GetErrorType() == types.ErrorTypeNewAPIError && err.GetErrorCode() != types.ErrorCodeBadResponseStatusCode && err.GetErrorCode() != types.ErrorCodeDoRequestFailed {
			return "release"
		}
		status = err.StatusCode
	}
	if status == 401 {
		return "auth"
	}
	if status == 402 || status == 403 || status == 429 {
		if upstreamalerts.FromRelayError(err) != nil {
			return "balance"
		}
		if status == 403 && err.GetErrorType() != types.ErrorTypeNewAPIError {
			code := string(err.GetErrorCode())
			if code == "fail_to_fetch_task" && gjson.Valid(err.Error()) {
				code = gjson.Get(err.Error(), "error.code").String()
				if code == "" {
					code = gjson.Get(err.Error(), "code").String()
				}
			}
			if code == "insufficient_user_quota" || code == "insufficient_quota" || code == "quota_exhausted" {
				return "balance"
			}
		}
	}
	switch status {
	case 429:
		return "rate_limit"
	case 408, 500, 502, 503, 504, 529:
		return "transient"
	}
	return "release"
}

func FinishRoute(c *gin.Context, err *types.NewAPIError) {
	finishRouteAt(c, err, time.Now().Unix())
}

func finishRouteAt(c *gin.Context, err *types.NewAPIError, now int64) {
	r := currentRoute(c)
	if r == nil {
		return
	}
	c.Set(routeContext, (*routeAttempt)(nil))
	if r.stop != nil {
		r.stop()
	}
	action := routeFailure(err, r.status)
	c.Set("route_upstream_status", r.status)
	if err != nil && r.status == 0 {
		r.status = err.StatusCode
	}
	if c.Request != nil && c.Request.Context().Err() != nil {
		action = "release"
	}
	if action == "release" && r.owner == "" {
		return
	}
	if action == "transient" && r.retryAfter > now {
		action = "rate_limit"
	}
	if action != "success" && action != "release" {
		c.Set("route_failed_keys", append(c.GetStringSlice("route_failed_keys"), r.key))
	}
	_, _ = r.transition(now, action, "")
}

func ReleaseRoute(c *gin.Context) {
	if r := currentRoute(c); r != nil {
		c.Set(routeContext, (*routeAttempt)(nil))
		if r.stop != nil {
			r.stop()
		}
		if r.owner != "" {
			_, _ = r.transition(time.Now().Unix(), "release", "")
		}
	}
}

type routeOption struct {
	channel *model.Channel
	keys    map[int]string
}

func channelRoutes(ch *model.Channel, name string) routeOption {
	o := routeOption{ch, map[int]string{}}
	if !ch.ChannelInfo.IsMultiKey {
		o.keys[0] = routeKey(ch.Id, name, ch.Key)
		return o
	}
	lock := model.GetChannelPollingLock(ch.Id)
	lock.Lock()
	defer lock.Unlock()
	for idx, key := range ch.GetKeys() {
		if status, ok := ch.ChannelInfo.MultiKeyStatusList[idx]; !ok || status == common.ChannelStatusEnabled {
			o.keys[idx] = routeKey(ch.Id, name, key)
		}
	}
	return o
}

type routeWait int64

func (routeWait) Error() string {
	return "Upstream temporarily limited; retry after the indicated interval"
}

func RouteWaitSeconds(err error) int {
	var wait routeWait
	if errors.As(err, &wait) {
		return max(1, int(wait))
	}
	return 0
}

// Pick within already-authorized candidates. Only the chosen key may claim a
// half-open lease; all other callers use another key/channel, or a bounded
// last-route lane if there's no usable alternative. Never alter the catalog.
func selectRoute(c *gin.Context, channels []*model.Channel, name string, retry int, preferred int, now int64, allowLast bool) (*model.Channel, error) {
	if len(channels) == 0 {
		return nil, nil
	}
	if !common.RedisEnabled || common.RDB == nil || name == "" {
		return model.PickRoute(channels, retry), nil
	}
	var keys []string
	options := map[int]routeOption{}
	for _, ch := range channels {
		o := channelRoutes(ch, name)
		options[ch.Id] = o
		for _, key := range o.keys {
			keys = append(keys, key)
		}
	}
	states, err := readRoutes(keys)
	if err != nil {
		return model.PickRoute(channels, retry), nil
	}
	if len(keys) == 0 {
		return nil, nil
	}
	wait := int64(0)
	failed := map[string]bool{}
	for _, key := range c.GetStringSlice("route_failed_keys") {
		failed[key] = true
	}
	for _, mode := range []string{"normal", "last"} {
		if mode == "last" && !allowLast {
			break
		}
		eligible := map[int]map[int]bool{}
		var pool []*model.Channel
		for _, ch := range channels {
			allowed := map[int]bool{}
			for idx, key := range options[ch.Id].keys {
				s := states[key]
				ready := s.Strict
				if s.Lease > now {
					ready = max(ready, now+1)
				}
				if ready > now {
					if wait == 0 || ready-now < wait {
						wait = ready - now
					}
					continue
				}
				if failed[key] {
					continue
				}
				if (s.Until > now) == (mode == "last") {
					allowed[idx] = true
				}
			}
			if len(allowed) > 0 {
				pool = append(pool, ch)
				eligible[ch.Id] = allowed
			}
		}
		for len(pool) > 0 {
			priority := retry
			if len(pool) < len(channels) || len(failed) > 0 {
				priority = 0
			}
			ch := model.PickRoute(pool, priority)
			if allowed := eligible[preferred]; len(allowed) > 0 {
				ch = options[preferred].channel
			}
			_, idx, keyErr := ch.NextRouteKey(eligible[ch.Id])
			if keyErr != nil {
				return nil, keyErr
			}
			r := &routeAttempt{channel: ch.Id, model: name, key: options[ch.Id].keys[idx], index: idx}
			if states[r.key].Until != 0 {
				r.owner = common.GetUUID()
				claimed, err := r.transition(now, "claim", mode)
				if err != nil {
					return ch, nil
				}
				if claimed == 0 {
					delete(eligible[ch.Id], idx)
					if len(eligible[ch.Id]) == 0 {
						for i, item := range pool {
							if item == ch {
								pool = append(pool[:i], pool[i+1:]...)
								break
							}
						}
					}
					continue
				}
				if claimed == 2 {
					r.owner = ""
				} else if c.Request != nil {
					r.keepLease(c.Request.Context())
				}
			}
			c.Set(routeContext, r)
			return ch, nil
		}
	}
	return nil, routeWait(max(1, wait))
}

func routeForGroup(c *gin.Context, group, name string, retry int, preferred *model.Channel, allowLast bool) (*model.Channel, error) {
	filters := GetChannelConstraints(c).Filters
	if !common.RedisEnabled || common.RDB == nil || c == nil || c.Request == nil {
		if preferred != nil {
			return preferred, nil
		}
		return model.GetRandomSatisfiedChannel(group, name, retry, filters)
	}
	candidates, err := model.RouteCandidates(group, name, filters)
	if err != nil {
		return nil, err
	}
	id := 0
	if preferred != nil {
		id = preferred.Id
	}
	return selectRoute(c, candidates, name, retry, id, time.Now().Unix(), allowLast)
}

func PreparePreferredRoute(c *gin.Context, ch *model.Channel, group, name string, pinned bool) (*model.Channel, error) {
	if pinned {
		return selectRoute(c, []*model.Channel{ch}, name, 0, ch.Id, time.Now().Unix(), true)
	}
	return routeForGroup(c, group, name, 0, ch, true)
}

func SelectedRouteKey(c *gin.Context, ch *model.Channel, name string) (string, int, *types.NewAPIError) {
	r := currentRoute(c)
	if r == nil || r.channel != ch.Id || r.model != name {
		return ch.GetNextEnabledKey()
	}
	if !ch.ChannelInfo.IsMultiKey {
		return ch.Key, 0, nil
	}
	keys := ch.GetKeys()
	if r.index >= len(keys) || r.key != channelRoutes(ch, name).keys[r.index] {
		return "", 0, types.NewError(errors.New("route changed"), types.ErrorCodeGetChannelFailed)
	}
	return keys[r.index], r.index, nil
}
