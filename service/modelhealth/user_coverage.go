package modelhealth

import (
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// Gateway probes also produce request events. Include retired probe tokens and
// recorded request IDs so a probe cannot extend its own coverage after rotation.
func userEvents(db *gorm.DB) *gorm.DB {
	tokens := db.Unscoped().Model(&model.Token{}).Select("id").Where("name LIKE ?", "model-health/%")
	requests := db.Model(&model.ModelHealthRun{}).Select("request_id").Where("request_id <> ''")
	return db.Model(&model.OpsRequestEvent{}).
		Where("token_id NOT IN (?) AND request_id NOT IN (?)", tokens, requests)
}

type probeWindow struct {
	target   Target
	endpoint string
	interval int64
}

// Look up only the due probes or the visible page, independently of chart
// filters and the 60-event evidence limit. Values are real completion times.
func userSuccesses(db *gorm.DB, windows []probeWindow, now int64) (map[string]int64, error) {
	covered := make(map[string]int64)
	if len(windows) == 0 {
		return covered, nil
	}
	selected := make(map[string][]probeWindow)
	var channels []int
	var names []string
	from := now
	syncCalls := false
	for _, w := range windows {
		t := w.target
		key := overviewEventKey(t.ChannelID, t.Model, t.Upstream)
		selected[key] = append(selected[key], w)
		channels = append(channels, t.ChannelID)
		names = append(names, t.Model)
		from = min(from, now-w.interval)
		syncCalls = syncCalls || w.endpoint != string(constant.EndpointTypeOpenAIVideo)
	}
	record := func(event model.OpsRequestEvent, at int64) {
		for _, w := range selected[overviewEventKey(event.ChannelID, event.ModelName, event.UpstreamModelName)] {
			if at > now-w.interval && at <= now && matchesEndpoint(event, w.endpoint) {
				key := overviewKey(w.target, w.endpoint)
				covered[key] = max(covered[key], at)
			}
		}
	}
	events := userEvents(db).Where("channel_id IN ? AND model_name IN ? AND user_id > 0 AND success = ? AND business_limited = ?", channels, names, true, false).Session(&gorm.Session{})
	const fields = "channel_id, model_name, upstream_model_name, path, method, endpoint_type"
	if syncCalls {
		var rows []model.OpsRequestEvent
		err := events.Select(fields+", MAX(completed_at_ms) AS completed_at_ms").
			Where("task_id = '' AND endpoint_type <> ? AND completed_at_ms >= ? AND completed_at_ms < ?", "video_submit", (from+1)*1000, (now+1)*1000).
			Group(fields).Find(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, event := range rows {
			record(event, event.CompletedAtMs/1000)
		}
	}
	// A successful submission is not a successful generation. A task can
	// finish in the cycle even when the original request predates the cycle.
	submissions := events.Select(fields + ", task_id, user_id").Where("task_id <> ''")
	rows, err := db.Table("(?) AS e", submissions).
		Select("e.channel_id, e.model_name, e.upstream_model_name, e.path, e.method, e.endpoint_type, t.properties, t.finish_time").
		Joins("JOIN tasks AS t ON t.task_id = e.task_id AND t.channel_id = e.channel_id AND t.user_id = e.user_id").
		Where("t.status = ? AND t.finish_time > ? AND t.finish_time <= ?", model.TaskStatusSuccess, from, now).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var event model.OpsRequestEvent
		var props model.Properties
		var finished int64
		if err := rows.Scan(&event.ChannelID, &event.ModelName, &event.UpstreamModelName, &event.Path, &event.Method, &event.EndpointType, &props, &finished); err != nil {
			return nil, err
		}
		if props.OriginModelName == event.ModelName && props.UpstreamModelName == event.UpstreamModelName {
			record(event, finished)
		}
	}
	return covered, rows.Err()
}
