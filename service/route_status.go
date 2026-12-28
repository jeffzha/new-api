package service

import (
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

// RouteStatus deliberately excludes key hashes, provider text and lease IDs.
type RouteStatus struct {
	Model     string `json:"model"`
	KeyNumber int    `json:"key_number,omitempty"`
	State     string `json:"state"`
	Reason    string `json:"reason,omitempty"`
	Code      int    `json:"code,omitempty"`
	Until     int64  `json:"until,omitempty"`
	Strict    bool   `json:"strict,omitempty"`
}

// Query only this admin page, never SCAN the shared Redis database. A nil
// result means the state could not be read, not that every route is healthy.
func RouteStatuses(visible map[int][]string) map[int][]RouteStatus {
	if len(visible) == 0 {
		return map[int][]RouteStatus{}
	}
	ids := make([]int, 0, len(visible))
	for id := range visible {
		ids = append(ids, id)
	}
	channels, err := model.GetChannelsByIds(ids)
	if err != nil {
		return nil
	}
	return statusesForChannels(channels, visible, common.GetTimestamp())
}

func statusesForChannels(channels []*model.Channel, visible map[int][]string, now int64) map[int][]RouteStatus {
	result := map[int][]RouteStatus{}
	type item struct {
		channel int
		key     string
		status  RouteStatus
	}
	var batch []item
	flush := func() bool {
		keys := make([]string, len(batch))
		for i, it := range batch {
			keys[i] = it.key
		}
		states, err := readRoutes(keys)
		if err != nil {
			return false
		}
		for _, it := range batch {
			s := states[it.key]
			if s.Until == 0 {
				continue
			}
			switch s.Reason {
			case "auth", "rate_limit", "balance", "transient":
			default:
				continue
			}
			r := it.status
			r.Reason, r.Code, r.Until, r.Strict = s.Reason, s.Status, s.Until, s.Strict > now
			switch {
			case s.Lease > now:
				r.State = "probing"
			case s.Until > now:
				r.State = "cooldown"
			default:
				r.State = "waiting"
			}
			result[it.channel] = append(result[it.channel], r)
		}
		batch = batch[:0]
		return true
	}
	var recheck int64
	settings := operation_setting.GetMonitorSetting()
	for _, ch := range channels {
		if ch.Status == common.ChannelStatusAutoDisabled {
			r := RouteStatus{State: "disabled"}
			if reason, _ := ch.GetOtherInfo()["status_reason"].(string); strings.HasPrefix(reason, "status_code=401,") {
				r.Reason = "auth"
				r.Code = 401
			}
			if common.AutomaticEnableChannelEnabled && settings.AutoTestChannelEnabled && !IsMediaRoute(ch) && (settings.ChannelTestMode != operation_setting.ChannelTestModeAutoBanOnly || ch.GetAutoBan()) {
				if recheck == 0 {
					recheck = now
					if last, err := model.GetLatestSystemTask(model.SystemTaskTypeChannelTest); err == nil && last != nil && last.Status != model.SystemTaskStatusRunning && last.Status != model.SystemTaskStatusPending {
						interval := int64(settings.AutoTestChannelMinutes * 60)
						if interval <= 0 {
							interval = 600
						}
						recheck = max(now, last.UpdatedAt+interval)
					}
				}
				r.Until = recheck
			}
			result[ch.Id] = []RouteStatus{r}
			continue
		}
		if ch.Status != common.ChannelStatusEnabled || !common.RedisEnabled || common.RDB == nil {
			continue
		}
		for _, name := range visible[ch.Id] {
			routes := channelRoutes(ch, name).keys
			for idx, k := range routes {
				batch = append(batch, item{ch.Id, k, RouteStatus{Model: name, KeyNumber: idx + 1}})
				if len(batch) == 512 && !flush() {
					return nil
				}
			}
		}
	}
	if !flush() {
		return nil
	}
	for _, rows := range result {
		slices.SortFunc(rows, func(a, b RouteStatus) int {
			if a.Model != b.Model {
				return strings.Compare(a.Model, b.Model)
			}
			return a.KeyNumber - b.KeyNumber
		})
	}
	return result
}
