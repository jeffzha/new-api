package modelhealth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/opsclient"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func healthDB(t *testing.T) *gorm.DB {
	t.Helper()
	var dialect gorm.Dialector = sqlite.Open(filepath.ToSlash(filepath.Join(t.TempDir(), "health.db")) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if dsn := os.Getenv("TEST_MODEL_HEALTH_POSTGRES_DSN"); dsn != "" {
		dialect = postgres.Open(dsn)
	}
	if dsn := os.Getenv("TEST_MODEL_HEALTH_MYSQL_DSN"); dsn != "" {
		dialect = mysql.Open(dsn)
	}
	db, err := gorm.Open(dialect, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	old := model.DB
	model.DB = db
	models := []any{&model.ModelHealthDelivery{}, &model.ModelHealthRun{}, &model.ModelHealthConfig{}, &model.OpsRequestEvent{}, &model.OpsUpstreamAttempt{}, &model.Task{}, &model.Channel{}, &model.Option{}, &model.TaskPlugin{}, &model.Model{}, &model.Token{}}
	for _, m := range models {
		if db.Migrator().HasTable(m) {
			t.Fatal("model health integration tests require an empty, dedicated database")
		}
	}
	t.Cleanup(func() {
		model.DB = old
		for _, m := range models {
			if err := db.Migrator().DropTable(m); err != nil {
				t.Error(err)
			}
		}
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
	if err := db.AutoMigrate(models[3:]...); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedHealth(t *testing.T, db *gorm.DB, kind string) (Selection, Plan) {
	t.Helper()
	const origin = "https://provider.example"
	channel := model.Channel{Name: "Local fixture", Type: constant.ChannelTypeOpenAI, Key: "unused-customer-key", Models: "example-" + kind, BaseURL: common.GetPointer(origin)}
	if err := db.Create(&channel).Error; err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	t.Setenv("MODEL_HEALTH_KEY_FIXTURE", "test-monitoring-key")
	t.Setenv("MODEL_HEALTH_KEY_FIXTURE_ORIGIN", origin)
	selection := Selection{Channel: channel.Id, Model: channel.Models, Endpoint: "openai"}
	p := Template{Selection: selection, Path: "/v1/chat/completions", Credential: "MODEL_HEALTH_KEY_FIXTURE", Auth: "bearer", Body: map[string]any{"max_tokens": float64(4)}, MaxTokens: 20, MaxMicro: 100, TimeoutSeconds: 60, MinimumConfirmed: true}
	if kind == "video" {
		selection.Endpoint = "openai-video"
		p.Selection = selection
		p.Path = "/v1/videos"
		p.Body = map[string]any{"seconds": float64(4)}
		p.PollPath = "/v1/videos/{task_id}"
		p.TaskField = "id"
		p.StatusField = "status"
		p.ResultField = "metadata.url"
		p.SuccessValues = []string{"done"}
		p.PendingValues = []string{"queued"}
		p.FailureValues = []string{"failed"}
	}
	if err := SaveTemplate(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := SaveBudget(ctx, Budget{Run: 100, Day: 200, Month: 1000, Concurrent: 2, ChannelRPM: 2, ChannelTPM: 200}); err != nil {
		t.Fatal(err)
	}
	bindings, err := workerBindings(db)
	require.NoError(t, err)
	owned, err := acquireWorker(ctx, "fixture", bindings)
	require.NoError(t, err)
	require.True(t, owned)
	plan, err := GetPlan(ctx, selection)
	if err != nil || !plan.Ready {
		t.Fatalf("expected ready plan: %v", err)
	}
	return selection, plan
}

func migrateHealth(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(&model.ModelHealthConfig{}, &model.ModelHealthRun{}, &model.ModelHealthDelivery{}); err != nil {
		t.Fatal(err)
	}
}

type mockProvider func(*http.Request) (*http.Response, error)

func (f mockProvider) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func reply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestMigrationAdmissionAndAmbiguousSubmission(t *testing.T) {
	db := healthDB(t)
	if err := db.Create(&model.OpsRequestEvent{RequestID: "old-request"}).Error; err != nil {
		t.Fatal(err)
	}
	migrateHealth(t, db)
	sel, p := seedHealth(t, db, "video")
	migrateHealth(t, db)
	var old int64
	if err := db.Model(&model.OpsRequestEvent{}).Where("request_id = ?", "old-request").Count(&old).Error; err != nil || old != 1 {
		t.Fatalf("existing telemetry lost: %d, %v", old, err)
	}
	ctx := context.Background()
	if _, err := Enqueue(ctx, sel, p.Revision, 99); !IsValidation(err) {
		t.Fatalf("stale cost confirmation: %v", err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Go(func() { _, err := Enqueue(ctx, sel, p.Revision, 100); results <- err })
	}
	wg.Wait()
	close(results)
	won := 0
	for err := range results {
		if err == nil {
			won++
		} else if !IsValidation(err) {
			t.Fatal(err)
		}
	}
	if won != 1 {
		t.Fatalf("admissions=%d, want 1", won)
	}
	posts := 0
	client := &http.Client{Transport: mockProvider(func(r *http.Request) (*http.Response, error) {
		posts++
		data, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.String() != "https://provider.example/v1/videos" || r.Header.Get("Authorization") != "Bearer test-monitoring-key" || !strings.Contains(string(data), `"model":"example-video"`) {
			t.Errorf("probe did not use the bound endpoint, model and isolated credential")
		}
		return reply(500, `{"code":"do_request_failed","message":"private material https://cdn.example/path?token=secret"}`), nil
	})}
	for range 2 {
		if err := work(ctx, client, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	var run model.ModelHealthRun
	if err := db.First(&run).Error; err != nil {
		t.Fatal(err)
	}
	if run.State != "uncertain" || run.Stage != "submission" || run.ReservationMicro != 100 || run.ActualMicro != nil || posts != 1 {
		t.Fatalf("ambiguous submission was retried or treated as free: %+v, posts=%d", run, posts)
	}
	if _, err := Enqueue(ctx, sel, p.Revision, 100); !IsValidation(err) {
		t.Fatalf("ambiguous result no longer blocks duplicate attempt: %v", err)
	}
	text, err := Evidence(ctx, run.ID)
	if err != nil || strings.Contains(text, "private material") || strings.Contains(text, "test-monitoring-key") || strings.Contains(text, "cdn.example") || !strings.Contains(text, "do_request_failed") && !strings.Contains(text, `"code"`) {
		t.Fatalf("unexpected evidence: %q / %v", text, err)
	}
	if err := Reconcile(ctx, run.ID, 12); err != nil {
		t.Fatal(err)
	}
	if n, err := spend(db, dayStart(time.Now().Unix())); err != nil || n != 12 {
		t.Fatalf("reconciled spend: %d / %v", n, err)
	}
}

func TestMediaSchedulePreflightAndNotificationPages(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := context.Background()
	sel, _ := seedHealth(t, db, "video")
	global := defaultRule
	global.Enabled = true
	require.NoError(t, SaveRule(ctx, "global", Selection{}, global))
	pl, err := GetPlan(ctx, sel)
	require.NoError(t, err)
	require.Equal(t, 7*86400, pl.Rule.IntervalSeconds)
	require.False(t, pl.Rule.Enabled)
	img, err := GetRule(ctx, "image")
	require.NoError(t, err)
	require.Equal(t, 5*86400, img.IntervalSeconds)
	require.Equal(t, 1, img.PerCycle)
	img.Enabled = true
	require.NoError(t, SaveRule(ctx, "video", Selection{}, img))
	pl, err = GetPlan(ctx, sel)
	require.NoError(t, err)
	require.Equal(t, img, pl.Rule)
	_, err = Enqueue(ctx, sel, pl.Revision, pl.Template.MaxMicro)
	require.NoError(t, err)
	require.NoError(t, releaseWorker(ctx, "fixture"))
	t.Setenv("MODEL_HEALTH_KEY_FIXTURE", "")
	pl, err = GetPlan(ctx, sel)
	require.NoError(t, err)
	require.False(t, pl.Ready)
	require.Contains(t, pl.Blocked, "Monitoring worker is disabled")
	require.NotContains(t, pl.Blocked, "Dedicated probe credential missing or not bound to this upstream")
	require.Contains(t, pl.Blocked, "A detection is already running or requires reconciliation")
	for i := range 21 {
		id := fmt.Sprintf("target-%02d", i)
		require.NoError(t, model.SaveModelHealthConfig(db, "notify-"+id, "notification", Destination{ID: id}))
		require.NoError(t, db.Create(&model.ModelHealthDelivery{ID: id, CreatedAt: 123}).Error)
	}
	a, err := ListDestinations(ctx, 1)
	require.NoError(t, err)
	require.Len(t, a.Items, 20)
	require.True(t, a.HasMore)
	b, err := ListDestinations(ctx, 2)
	require.NoError(t, err)
	require.False(t, b.HasMore)
	require.Equal(t, "target-20", b.Items[0].ID)
	c, err := ListDeliveries(ctx, 1)
	require.NoError(t, err)
	require.Len(t, c.Items, 20)
	require.True(t, c.HasMore)
	d, err := ListDeliveries(ctx, 2)
	require.NoError(t, err)
	require.False(t, d.HasMore)
	require.Equal(t, "target-00", d.Items[0].ID)
}

func TestPlanIdentifiesBlockingRunAcrossEndpoints(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := context.Background()
	sel, _ := seedHealth(t, db, "text")
	target, err := findTarget(db, sel.Channel, sel.Model, sel.Endpoint)
	require.NoError(t, err)
	blocked := model.ModelHealthRun{Target: target.ID, ChannelID: sel.Channel, ModelName: sel.Model, Endpoint: "claude", State: "uncertain", Stage: "submission", Reason: "upstream_http_error", StatusCode: 503, CreatedAt: time.Now().Unix() - 86400, Evidence: "private evidence", Template: "private template"}
	require.NoError(t, db.Create(&blocked).Error)
	require.NoError(t, db.Create(&model.ModelHealthRun{Target: target.ID, Endpoint: sel.Endpoint, State: "succeeded"}).Error)
	plan, err := GetPlan(ctx, sel)
	require.NoError(t, err)
	data, err := common.Marshal(plan)
	require.NoError(t, err)
	var response struct {
		BlockingRun *model.ModelHealthRun `json:"blocking_run"`
	}
	require.NoError(t, common.Unmarshal(data, &response))
	require.NotNil(t, response.BlockingRun)
	assert.Equal(t, blocked.ID, response.BlockingRun.ID)
	assert.Equal(t, "claude", response.BlockingRun.Endpoint)
	assert.Equal(t, "uncertain", response.BlockingRun.State)
	assert.Equal(t, 503, response.BlockingRun.StatusCode)
	assert.NotContains(t, string(data), "private evidence")
	assert.NotContains(t, string(data), "private template")
	require.NoError(t, Reconcile(ctx, blocked.ID, 0))
	plan, err = GetPlan(ctx, sel)
	require.NoError(t, err)
	assert.NotContains(t, plan.Blocked, "A detection is already running or requires reconciliation")
	data, err = common.Marshal(plan)
	require.NoError(t, err)
	response.BlockingRun = nil
	require.NoError(t, common.Unmarshal(data, &response))
	assert.Nil(t, response.BlockingRun)
}

func TestDetectionRuleCadence(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := context.Background()
	video, _ := seedHealth(t, db, "video")
	text, _ := seedHealth(t, db, "text")
	target, err := findTarget(db, video.Channel, video.Model, video.Endpoint)
	require.NoError(t, err)
	old := defaultRule
	old.Enabled, old.IntervalSeconds, old.PerCycle, old.PerDay = true, 1800, 2, 12
	old.FailAfter = 3
	require.NoError(t, SaveRule(ctx, "global", Selection{}, old))
	require.NoError(t, model.SaveModelHealthConfig(db, "type-video", "rule", old))
	require.NoError(t, model.SaveModelHealthConfig(db, "r-"+hash(target.ID, video.Endpoint)[:62], "rule", old))
	typed, err := GetRule(ctx, "video")
	require.NoError(t, err)
	assert.Equal(t, 7*86400, typed.IntervalSeconds)
	assert.Equal(t, 1, typed.PerCycle)
	assert.Equal(t, 1, typed.PerDay)
	assert.True(t, typed.Enabled)
	assert.Equal(t, 3, typed.FailAfter)
	plan, err := GetPlan(ctx, video)
	require.NoError(t, err)
	assert.Equal(t, typed, plan.Rule)
	textPlan, err := GetPlan(ctx, text)
	require.NoError(t, err)
	assert.Equal(t, 86400, textPlan.Rule.IntervalSeconds)
	assert.Equal(t, 1, textPlan.Rule.PerCycle)
	assert.Equal(t, 1, textPlan.Rule.PerDay)
	assert.ErrorContains(t, SaveRule(ctx, "video", Selection{}, old), "Paid media")
	assert.ErrorContains(t, SaveRule(ctx, "model", video, old), "Paid media")
	typed.IntervalSeconds = 4 * 86400
	require.NoError(t, SaveRule(ctx, "model", video, typed))
	plan, err = GetPlan(ctx, video)
	require.NoError(t, err)
	assert.Equal(t, typed, plan.Rule)
	assert.NoError(t, SaveRule(ctx, "llm", Selection{}, old))
	textPlan, err = GetPlan(ctx, text)
	require.NoError(t, err)
	assert.Equal(t, old, textPlan.Rule)
}

func TestUserSuccessCoversOnlyCompletedVideoOnSameChannel(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := t.Context()
	sel, plan := seedHealth(t, db, "video")
	other, _ := seedHealth(t, db, "video")
	r := recommendedRule("video")
	r.Enabled = true
	require.NoError(t, SaveRule(ctx, "video", Selection{}, r))
	now := time.Now().Unix()
	finished := now - 6*daySeconds
	for _, s := range []Selection{sel, other} {
		target, err := findTarget(db, s.Channel, s.Model, s.Endpoint)
		require.NoError(t, err)
		require.NoError(t, model.SaveModelHealthConfig(db, "s-"+hash(target.ID, s.Endpoint)[:62], "media-schedule", now-60))
		event := model.OpsRequestEvent{RequestID: fmt.Sprintf("submit-%d", s.Channel), ChannelID: s.Channel, UserID: 42,
			ModelName: s.Model, UpstreamModelName: s.Model, Method: "POST", Path: "/v1/videos", EndpointType: "video_submit",
			OccurredAtMs: (finished - 60) * 1000, CompletedAtMs: (finished - 58) * 1000, TaskID: fmt.Sprintf("task-%d", s.Channel), Success: true}
		require.NoError(t, db.Create(&event).Error)
		task := model.Task{UserId: event.UserID, ChannelId: s.Channel, TaskID: event.TaskID, Status: model.TaskStatusSuccess, FinishTime: finished,
			Properties: model.Properties{OriginModelName: s.Model, UpstreamModelName: s.Model}}
		if s == other {
			task.Status = model.TaskStatusFailure
		}
		require.NoError(t, db.Create(&task).Error)
	}
	// Only the failed channel needs a probe. The earlier success is outside
	// the default 24-hour chart and must not be added to either series.
	covered := make(map[string]int64)
	schedule(ctx, now, covered)
	view, err := List(ctx, Filter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, view.Rows, 2)
	first := view.Rows[0].Details[0]
	assert.Equal(t, finished, first.CoveredByUserAt)
	assert.EqualValues(t, 7*daySeconds, first.CoverageSeconds)
	assert.Equal(t, finished+7*daySeconds, first.NextAt)
	assert.Zero(t, first.LastUser)
	assert.Zero(t, first.LastProbe)
	assert.Zero(t, view.Outcomes)
	assert.Nil(t, first.Run)
	assert.Zero(t, view.Rows[1].Details[0].CoveredByUserAt)
	require.NotNil(t, view.Rows[1].Details[0].Run)
	assert.Equal(t, "queued", view.Rows[1].Details[0].Run.State)
	// A real completion during the queue wait releases the reservation before submission.
	require.NoError(t, db.Model(&model.Task{}).Where("channel_id = ?", other.Channel).Updates(map[string]any{"status": model.TaskStatusSuccess, "finish_time": now}).Error)
	run, err := claim(ctx, now)
	require.NoError(t, err)
	assert.Zero(t, run.ID)
	var skipped model.ModelHealthRun
	require.NoError(t, db.First(&skipped).Error)
	assert.Equal(t, "skipped", skipped.State)
	assert.Equal(t, "user_success_in_cycle", skipped.Reason)
	assert.Zero(t, skipped.StartedAt)
	spent, err := spend(db, dayStart(now))
	require.NoError(t, err)
	assert.Zero(t, spent)
	manual, err := Enqueue(ctx, sel, plan.Revision, plan.Template.MaxMicro)
	require.NoError(t, err)
	run, err = claim(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, manual.ID, run.ID)
	assert.Equal(t, "submitting", run.State)
}

func TestShorterMediaRuleExpiresCachedUserSuccess(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := t.Context()
	sel, _ := seedHealth(t, db, "video")
	target, err := findTarget(db, sel.Channel, sel.Model, sel.Endpoint)
	require.NoError(t, err)
	now := time.Now().Unix()
	r := recommendedRule("video")
	r.Enabled = true
	require.NoError(t, SaveRule(ctx, "video", Selection{}, r))
	require.NoError(t, model.SaveModelHealthConfig(db, "s-"+hash(target.ID, sel.Endpoint)[:62], "media-schedule", now-60))
	require.NoError(t, db.Create(&model.OpsRequestEvent{RequestID: "success", UserID: 8, ChannelID: sel.Channel, ModelName: sel.Model, UpstreamModelName: sel.Model,
		EndpointType: "video_submit", Method: "POST", Path: "/v1/videos", TaskID: "completed", Success: true, OccurredAtMs: (now - 8*daySeconds) * 1000}).Error)
	require.NoError(t, db.Create(&model.Task{TaskID: "completed", UserId: 8, ChannelId: sel.Channel, Status: model.TaskStatusSuccess, FinishTime: now - 6*daySeconds,
		Properties: model.Properties{OriginModelName: sel.Model, UpstreamModelName: sel.Model}}).Error)
	covered := make(map[string]int64)
	schedule(ctx, now, covered)
	var n int64
	require.NoError(t, db.Model(&model.ModelHealthRun{}).Count(&n).Error)
	assert.Zero(t, n)
	r.IntervalSeconds = 4 * daySeconds
	require.NoError(t, SaveRule(ctx, "model", sel, r))
	schedule(ctx, now, covered)
	run, err := claim(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, "scheduled", run.Source)
	assert.Equal(t, "submitting", run.State)
}

func TestUserSuccessUsesRollingRuleNotLastSampleOrProbe(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := t.Context()
	sel, _ := seedHealth(t, db, "text")
	target, err := findTarget(db, sel.Channel, sel.Model, sel.Endpoint)
	require.NoError(t, err)
	r := recommendedRule("llm")
	r.Enabled, r.PerCycle, r.PerDay = true, 3, 3
	require.NoError(t, SaveRule(ctx, "model", sel, r))
	now := time.Now().Unix()
	at := now - 20*3600
	probe := model.Token{UserId: 9, Name: "model-health/fixture"}
	require.NoError(t, db.Create(&probe).Error)
	require.NoError(t, db.Create(&model.ModelHealthRun{Target: target.ID, Source: "manual", RequestID: "probe", State: "succeeded", CreatedAt: now - 1}).Error)
	base := model.OpsRequestEvent{ChannelID: sel.Channel, UserID: 9, ModelName: sel.Model, UpstreamModelName: sel.Model, Method: "POST", Path: "/v1/chat/completions", OccurredAtMs: now * 1000, CompletedAtMs: now * 1000, Success: true}
	for _, key := range []string{"probe", "token", "internal", "mapping", "endpoint", "future", "limited", "expired", "pending"} {
		e := base
		e.RequestID = key
		switch key {
		case "token":
			e.TokenID = probe.Id
		case "internal":
			e.UserID = 0
		case "mapping":
			e.UpstreamModelName = "other"
		case "endpoint":
			e.Path = "/v1/responses"
		case "future":
			e.CompletedAtMs += 10000
		case "limited":
			e.BusinessLimited = true
		case "expired":
			e.OccurredAtMs, e.CompletedAtMs = (now-daySeconds)*1000, (now-daySeconds)*1000
		case "pending":
			e.TaskID = "not-completed"
		}
		require.NoError(t, db.Create(&e).Error)
	}
	windows := []probeWindow{{target, sel.Endpoint, daySeconds}}
	covered, err := userSuccesses(db, windows, now)
	require.NoError(t, err)
	assert.Empty(t, covered)
	e := base
	e.RequestID, e.OccurredAtMs, e.CompletedAtMs = "customer", at*1000, at*1000
	require.NoError(t, db.Create(&e).Error)
	var failures []model.OpsRequestEvent
	for i := range 61 {
		e := base
		e.RequestID, e.Success, e.StatusCode = fmt.Sprintf("failed-%d", i), false, 502
		failures = append(failures, e)
	}
	require.NoError(t, db.Create(&failures).Error)
	view, err := List(ctx, Filter{Endpoint: sel.Endpoint, Limit: 1})
	require.NoError(t, err)
	require.Len(t, view.Rows, 1)
	ep := view.Rows[0].Details[0]
	assert.Equal(t, at, ep.CoveredByUserAt)
	assert.Equal(t, "abnormal", ep.State)
	assert.GreaterOrEqual(t, ep.NextAt, at+daySeconds)
	windows[0].interval = now - at
	covered, err = userSuccesses(db, windows, now)
	require.NoError(t, err)
	assert.Empty(t, covered, "the exact expiry second is eligible for a probe")
}

func TestMediaScheduleWaitsFullIntervalAfterLastProbe(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := context.Background()
	t.Setenv("CHANNEL_TEST_ENABLED", "false")
	sel, _ := seedHealth(t, db, "video")
	rule := recommendedRule("video")
	rule.Enabled = true
	require.NoError(t, SaveRule(ctx, "video", Selection{}, rule))
	target, err := findTarget(db, sel.Channel, sel.Model, sel.Endpoint)
	require.NoError(t, err)
	now := time.Now().Unix()
	start := now - int64(rule.IntervalSeconds) + 120
	require.NoError(t, db.Create(&model.ModelHealthRun{
		Target: target.ID, ChannelID: sel.Channel, ModelName: sel.Model, Endpoint: sel.Endpoint,
		Source: "manual", State: "succeeded", CreatedAt: start - 180, StartedAt: start,
		ActualMicro: common.GetPointer(int64(1)),
	}).Error)
	covered := make(map[string]int64)
	schedule(ctx, now, covered)
	var queued int64
	query := func() *gorm.DB {
		return db.Model(&model.ModelHealthRun{}).Where("target = ? AND source = ? AND state = ?", target.ID, "scheduled", "queued")
	}
	require.NoError(t, query().Count(&queued).Error)
	assert.Zero(t, queued)
	require.NoError(t, db.Model(&model.ModelHealthRun{}).Where("target = ?", target.ID).Update("started_at", start-240).Error)
	t.Setenv("CHANNEL_TEST_ENABLED", "")
	t.Setenv("CHANNEL_TEST_FREQUENCY", "")
	require.NoError(t, db.Create(&model.Option{Key: "monitor_setting.auto_test_channel_enabled", Value: "true"}).Error)
	schedule(ctx, now, covered)
	require.NoError(t, query().Count(&queued).Error)
	assert.Zero(t, queued, "the legacy all-channel scheduler covers this target")
	require.NoError(t, db.Create(&model.Option{Key: "monitor_setting.channel_test_mode", Value: "auto_ban_only"}).Error)
	schedule(ctx, now, covered)
	schedule(ctx, now, covered)
	require.NoError(t, query().Count(&queued).Error)
	assert.EqualValues(t, 1, queued)
}

func TestStandaloneWorkerAdmissionAndHandoff(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := context.Background()
	sel, plan := seedHealth(t, db, "text")
	d := Destination{ID: "ops", Name: "Ops", Kind: "feishu", URLRef: "MODEL_HEALTH_HOOK_FIXTURE", Interval: 60, MaxPerIncident: 1, MaxPerDay: 2, EndHour: 24}
	t.Setenv(d.URLRef, "https://open.feishu.cn/open-apis/bot/v2/hook/private-fixture")
	require.NoError(t, SaveDestination(ctx, d))
	bindings, err := workerBindings(db)
	require.NoError(t, err)
	owned, err := acquireWorker(ctx, "fixture", bindings)
	require.NoError(t, err)
	require.True(t, owned)

	// Act as an HTTP slot without either of the executor's secrets.
	t.Setenv("MODEL_HEALTH_KEY_FIXTURE", "")
	t.Setenv(d.URLRef, "")
	require.True(t, WorkerAvailable(ctx))
	current, err := GetPlan(ctx, sel)
	require.NoError(t, err)
	require.True(t, current.Ready)
	var row model.ModelHealthConfig
	require.NoError(t, db.Take(&row, "id = ?", workerStateID).Error)
	assert.NotContains(t, row.Value, "test-monitoring-key")
	assert.NotContains(t, row.Value, "private-fixture")
	assert.NotContains(t, row.Value, "provider.example")
	require.NoError(t, TestDestination(ctx, d.ID))
	run, err := Enqueue(ctx, sel, plan.Revision, plan.Template.MaxMicro)
	require.NoError(t, err)
	assert.Equal(t, "queued", run.State)

	owned, err = acquireWorker(ctx, "standby", workerState{})
	require.NoError(t, err)
	assert.False(t, owned)
	require.NoError(t, releaseWorker(ctx, "standby"))
	assert.True(t, WorkerAvailable(ctx))

	// An expired executor is offline even if the queue serializer is still used.
	require.NoError(t, model.SaveModelHealthConfig(db, workerStateID, "internal", workerState{Owner: "fixture", ExpiresAt: time.Now().Unix() - 1}))
	require.NoError(t, model.ModelHealthTransaction(ctx, func(*gorm.DB) error { return nil }))
	assert.False(t, WorkerAvailable(ctx))
	_, err = Enqueue(ctx, sel, plan.Revision, plan.Template.MaxMicro)
	assert.EqualError(t, err, "Monitoring worker is disabled")
	assert.EqualError(t, TestDestination(ctx, d.ID), "Monitoring worker is disabled")
	owned, err = acquireWorker(ctx, "standby", workerState{})
	require.NoError(t, err)
	require.True(t, owned)
	require.NoError(t, releaseWorker(ctx, "fixture"))
	assert.True(t, WorkerAvailable(ctx))
	current, err = GetPlan(ctx, sel)
	require.NoError(t, err)
	assert.Contains(t, current.Blocked, "Dedicated probe credential missing or not bound to this upstream")
	assert.EqualError(t, TestDestination(ctx, d.ID), "Notification destination is not configured on the monitoring worker")
	require.NoError(t, releaseWorker(ctx, "standby"))
	assert.False(t, WorkerAvailable(ctx))
}

func TestStandaloneWorkerDrainsClaimedSubmission(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx, cancel := context.WithCancel(context.Background())
	sel, plan := seedHealth(t, db, "video")
	run, err := Enqueue(ctx, sel, plan.Revision, plan.Template.MaxMicro)
	require.NoError(t, err)
	require.NoError(t, releaseWorker(ctx, "fixture"))

	started, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	allowResponse := sync.OnceFunc(func() { close(finish) })
	var methods []string
	client := &http.Client{Transport: mockProvider(func(r *http.Request) (*http.Response, error) {
		methods = append(methods, r.Method)
		if r.Method == http.MethodGet {
			assert.Equal(t, "/v1/videos/task-fixture", r.URL.Path)
			return reply(200, `{"status":"queued"}`), nil
		}
		close(started)
		select {
		case <-finish:
			return reply(202, `{"id":"task-fixture"}`), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})}
	go func() {
		defer close(done)
		runWorker(ctx, client, "active")
	}()
	t.Cleanup(func() {
		cancel()
		allowResponse()
		<-done
	})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not reach the queued submission")
	}
	cancel()
	allowResponse()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not drain and release its lease")
	}
	require.NoError(t, db.First(&run, run.ID).Error)
	require.Equal(t, "polling", run.State)
	require.Equal(t, "task-fixture", run.UpstreamTaskID)
	assert.False(t, WorkerAvailable(context.Background()))
	require.NoError(t, work(context.Background(), client, run.NextPoll))
	assert.Equal(t, []string{http.MethodPost, http.MethodGet}, methods)
}

func TestOpsCostsUseOnlyConfirmedMatchingReceipts(t *testing.T) {
	now := time.Date(2026, 11, 22, 16, 30, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, opsCostsPath, r.URL.Path)
		require.NotEmpty(t, r.Header.Get("X-Signature"))
		refs := r.URL.Query()["probe"]
		require.Len(t, refs, 2)
		require.NotContains(t, r.URL.RawQuery, "task-fixture")
		week := time.Date(2026, 11, 23, 0, 0, 0, 0, cst).Unix()
		require.Equal(t, fmt.Sprint(week), r.URL.Query().Get("week_start"))
		fmt.Fprintf(w, `{"data":{"source":"model_health_receipts","currency":"CNY","week_start":%d,"week_micro":0,"total_micro":10,"amounts":{%q:0,%q:null,"unrelated":10}}}`, week, refs[0], refs[1])
	}))
	defer server.Close()
	local := int64(888)
	result := readOpsCosts(context.Background(), opsclient.New(server.URL, "test", "fixture-secret-only", time.Second), []model.ModelHealthRun{
		{ID: 1, ChannelID: 3, UpstreamTaskID: "task-fixture", ActualMicro: &local},
		{ID: 2, ChannelID: 3, RequestID: "fixture-request", ActualMicro: &local},
		{ID: 3, ChannelID: 3, ActualMicro: &local},
	}, now)
	require.Equal(t, "confirmed", result.State)
	require.Equal(t, map[int64]int64{1: 0}, result.Amounts)
	require.EqualValues(t, 0, *result.WeekMicro)
	require.EqualValues(t, 10, *result.TotalMicro)
}

func TestUserEvidenceShowsOnlyMatchingChannelAndTaskMetadata(t *testing.T) {
	db := healthDB(t)
	ch := model.Channel{Name: "Local evidence provider", Key: "private-channel-key"}
	require.NoError(t, db.Create(&ch).Error)
	event := model.OpsRequestEvent{RequestID: "local-call", ChannelID: ch.Id, UserID: 3, ModelName: "platform-video", TaskID: "local-task"}
	require.NoError(t, db.Create(&event).Error)
	for i, channel := range []int{ch.Id, ch.Id + 1} {
		require.NoError(t, db.Create(&model.OpsUpstreamAttempt{RequestID: event.RequestID, ChannelID: channel, AttemptIndex: i, StatusCode: 502 + i}).Error)
	}
	task := model.Task{UserId: event.UserID, ChannelId: ch.Id, TaskID: event.TaskID, Status: model.TaskStatusSuccess,
		PrivateData: model.TaskPrivateData{UpstreamTaskID: "provider-task", Key: "private-task-key"}}
	require.NoError(t, db.Create(&task).Error)
	text, err := UserEvidence(context.Background(), event.ID)
	require.NoError(t, err)
	for _, value := range []string{"Local evidence provider", "provider-task", "HTTP 502", "SUCCESS", "未采集"} {
		require.Contains(t, text, value)
	}
	for _, value := range []string{"HTTP 503", "private-channel-key", "private-task-key"} {
		require.NotContains(t, text, value)
	}
}

func TestTaskSubmissionDoesNotMeanArtifactSuccess(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	sel, p := seedHealth(t, db, "video")
	ctx := context.Background()
	r, err := Enqueue(ctx, sel, p.Revision, 100)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: mockProvider(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/videos":
			return reply(202, `{"id":"task-123"}`), nil
		case "/v1/videos/task-123":
			return reply(200, `{"status":"done","metadata":{"url":"https://cdn.example/video.mp4?sig=private-signature"},"private_key_name":"private content"}`), nil
		case "/video.mp4":
			if req.Header.Get("Authorization") != "" {
				t.Error("download leaked provider authorization")
			}
			res := reply(206, "\x00\x00\x00\x10ftypisom\x00\x00\x00\x00")
			res.Header.Set("Content-Type", "text/plain")
			res.Header.Set("Content-Range", "bytes 0-15/42")
			res.Header.Set("Set-Cookie", "session=private-cookie")
			return res, nil
		default:
			t.Fatalf("wrong probe endpoint: %v", req.URL.Path)
			return nil, nil
		}
	})}
	now := time.Now().Unix()
	if err := work(ctx, client, now); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&r, r.ID).Error; err != nil {
		t.Fatal(err)
	}
	if r.State != "polling" || r.UpstreamTaskID != "task-123" {
		t.Fatalf("submission not kept pending: %+v", r)
	}
	if err := work(ctx, client, r.NextPoll); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&r, r.ID).Error; err != nil {
		t.Fatal(err)
	}
	if r.State != "failed" || r.Stage != "validation" {
		t.Fatalf("broken artifact incorrectly healthy: %+v", r)
	}
	require.Equal(t, "video_download_content_type_mismatch", r.Reason)
	md, err := Evidence(ctx, r.ID)
	require.NoError(t, err)
	for _, observed := range []string{"task-123", "请求头", "请求体", "等待响应头", "响应头", "响应体", "text/plain", "Content-Range", "isom", "206"} {
		require.Contains(t, md, observed)
	}
	for _, secret := range []string{"private-signature", "private-cookie", "private_key_name", "test-monitoring-key", "cdn.example/video.mp4"} {
		require.NotContains(t, md, secret)
	}
}

func TestNotificationDedupAndRecovery(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	now := time.Now().Unix()
	d := Destination{ID: "team", MaxPerDay: 20, MaxPerIncident: 2, Interval: 60, Recovery: true}
	target := Target{ID: "target", ChannelID: 1, Model: "test", Upstream: "test-v2"}
	rule := Rule{FailAfter: 2, RecoverAfter: 2}
	failed := []Sample{{State: "failed", Source: "user", RequestID: "r2", At: now - 2}, {State: "failed", Source: "user", RequestID: "r1", At: now - 10}}
	for range 2 {
		notifyTarget(context.Background(), db, target, "openai", rule, d, failed, now)
	}
	var deliveries []model.ModelHealthDelivery
	if err := db.Find(&deliveries).Error; err != nil || len(deliveries) != 1 {
		t.Fatalf("dedup deliveries: %d %v", len(deliveries), err)
	}
	if err := db.Model(&deliveries[0]).Update("state", "sent").Error; err != nil {
		t.Fatal(err)
	}
	recovered := append([]Sample{{State: "succeeded", At: now}, {State: "succeeded", At: now - 1}}, failed...)
	for range 2 {
		notifyTarget(context.Background(), db, target, "openai", rule, d, recovered, now)
	}
	deliveries = nil
	if err := db.Where("event = ?", "recovery").Find(&deliveries).Error; err != nil || len(deliveries) != 1 {
		t.Fatalf("recovery deliveries: %d %v", len(deliveries), err)
	}
}

func TestChannelAndEndpointEvidenceStaySeparate(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	now := time.Now().Unix()
	rows := []model.OpsRequestEvent{
		{ChannelID: 4, ModelName: "example", UpstreamModelName: "mapped", Method: "POST", Path: "/v1/messages", OccurredAtMs: now * 1000, CompletedAtMs: now * 1000, StatusCode: 500, UpstreamStatusCode: 500},
		{ChannelID: 4, ModelName: "example", UpstreamModelName: "mapped", Method: "POST", Path: "/v1/chat/completions", OccurredAtMs: now * 1000, CompletedAtMs: now * 1000, Success: true},
		{ChannelID: 5, ModelName: "example", UpstreamModelName: "mapped", Method: "POST", Path: "/v1/messages", OccurredAtMs: now * 1000, CompletedAtMs: now * 1000, Success: true},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	target := Target{ChannelID: 4, Model: "example", Upstream: "mapped"}
	for endpoint, want := range map[string]string{"anthropic": "abnormal", "openai": "healthy"} {
		obs, err := samples(db, target, endpoint, now-1, now+1)
		if err != nil {
			t.Fatal(err)
		}
		if status := summarize(endpoint, obs, defaultRule, now); status.State != want || status.UserCount != 1 || status.ProbeCount != 0 {
			t.Fatalf("%s: %+v", endpoint, status)
		}
	}
}

func TestOverviewSeparatesChatFailuresFromImageHealth(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ch := model.Channel{Name: "image fixture", Type: constant.ChannelTypeOpenAISeedance, Models: "doubao-seedream-5.0-flash", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&ch).Error)
	now := time.Now().Unix()
	e := model.OpsRequestEvent{ChannelID: ch.Id, ModelName: ch.Models, UpstreamModelName: ch.Models, UserID: 9, Method: "POST", Path: "/v1/chat/completions", StatusCode: 404, ErrorCode: "InvalidEndpointOrModel.NotFound"}
	var events []model.OpsRequestEvent
	for i := range 61 {
		e.RequestID = fmt.Sprintf("chat-%d", i)
		e.OccurredAtMs = (now - 90 + int64(i)) * 1000
		e.CompletedAtMs = e.OccurredAtMs
		if i == 60 {
			e.StatusCode, e.ErrorCode = 429, "ModelAccountRpmRateLimitExceeded"
		}
		events = append(events, e)
	}
	other := e
	other.RequestID, other.ChannelID = "other-channel", ch.Id+1
	events = append(events, other)
	other = e
	other.RequestID, other.UpstreamModelName = "old-mapping", "old-upstream"
	events = append(events, other)
	e.RequestID, e.Path, e.Success, e.StatusCode, e.ErrorCode = "image", "/v1/images/generations", true, 200, ""
	e.OccurredAtMs, e.CompletedAtMs = (now-2*86400)*1000, (now-2*86400)*1000
	events = append(events, e)
	require.NoError(t, db.CreateInBatches(events, 10).Error)
	page, err := List(t.Context(), Filter{})
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	require.Len(t, page.Rows[0].Details, 1)
	ep := page.Rows[0].Details[0]
	assert.Equal(t, "waiting", ep.State)
	assert.Empty(t, ep.Recent)
	assert.Zero(t, page.Outcomes.UserCount)
	assert.Equal(t, 61, ep.ChatFailures)
	require.Len(t, ep.RecentChatFailures, 12)
	latest := ep.RecentChatFailures[0]
	assert.Equal(t, "chat-60", latest.RequestID)
	assert.Equal(t, 429, latest.HTTP)
	assert.Equal(t, "excluded", latest.State)
	assert.Positive(t, latest.EvidenceID)
	assert.Equal(t, "InvalidEndpointOrModel.NotFound", ep.RecentChatFailures[1].Reason)
	page, err = List(t.Context(), Filter{From: now - 7*86400, To: now})
	require.NoError(t, err)
	ep = page.Rows[0].Details[0]
	assert.Equal(t, "healthy", ep.State)
	assert.Equal(t, int64(now-2*86400), ep.LastUser)
	assert.Equal(t, Outcomes{UserCount: 1, UserOK: 1}, page.Outcomes)
	require.Len(t, ep.Recent, 1)
	assert.Equal(t, "image", ep.Recent[0].RequestID)
}

func TestOverviewIsReadOnlyAndLimitedToSevenDays(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	channel := model.Channel{Name: "Needs review", Type: constant.ChannelTypeAdvancedCustom, Models: "example-chat", Status: common.ChannelStatusEnabled, OtherSettings: "invalid json"}
	require.NoError(t, db.Create(&channel).Error)
	now := time.Now().Unix()
	filter := Filter{From: now - 7*86400, To: now, Limit: 20}
	result, err := List(context.Background(), filter)
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	assert.True(t, result.Rows[0].Paused)
	var current model.Channel
	require.NoError(t, db.First(&current, channel.Id).Error)
	assert.Equal(t, channel.OtherSettings, current.OtherSettings)
	filter.From--
	_, err = List(context.Background(), filter)
	assert.True(t, IsValidation(err))
	assert.EqualError(t, err, "Select a time range of at most 7 days")
	// Historical custom ranges use the same half-open boundaries as presets.
	channel.Type, channel.OtherSettings = constant.ChannelTypeOpenAI, ""
	require.NoError(t, db.Save(&channel).Error)
	from, to := now-14*86400, now-13*86400
	for i, at := range []int64{from - 1, from, to - 1, to} {
		require.NoError(t, db.Create(&model.OpsRequestEvent{RequestID: fmt.Sprintf("custom-range-%d", i), ChannelID: channel.Id, ModelName: channel.Models, UpstreamModelName: channel.Models, Method: "POST", Path: "/v1/chat/completions", OccurredAtMs: at * 1000, CompletedAtMs: at * 1000, Success: true}).Error)
	}
	result, err = List(context.Background(), Filter{From: from, To: to, Limit: 20})
	require.NoError(t, err)
	assert.Equal(t, 2, result.Outcomes.UserOK)
	for _, invalidRange := range []Filter{{From: to, To: from}, {From: from, To: from}, {From: now, To: now + 3600}} {
		_, err = List(context.Background(), invalidRange)
		assert.True(t, IsValidation(err))
	}
}

func TestOverviewTotalsIncludeEveryActiveTargetRegardlessOfPage(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	now := time.Now().Unix()
	channel := model.Channel{Name: "Active", Type: constant.ChannelTypeOpenAI, Models: "example-a,example-b"}
	require.NoError(t, db.Create(&channel).Error)
	disabled := model.Channel{Name: "Disabled", Type: constant.ChannelTypeOpenAI, Models: "removed"}
	require.NoError(t, db.Create(&disabled).Error)
	require.NoError(t, db.Model(&disabled).Update("status", common.ChannelStatusManuallyDisabled).Error)
	for i := range 65 {
		require.NoError(t, db.Create(&model.OpsRequestEvent{RequestID: fmt.Sprintf("all-%d", i), ChannelID: channel.Id, ModelName: "example-a", UpstreamModelName: "example-a", Method: "POST", Path: "/v1/chat/completions", OccurredAtMs: now * 1000, CompletedAtMs: now * 1000, Success: true}).Error)
		target := targetFor(&channel, "example-a")
		require.NoError(t, db.Create(&model.ModelHealthRun{Target: target.ID, ChannelID: channel.Id, ModelName: target.Model, UpstreamModel: target.Upstream, Endpoint: "openai", Source: "manual", State: "succeeded", CreatedAt: now, FinishedAt: now}).Error)
	}
	var previous Overview
	for page := 1; page <= 2; page++ {
		result, err := List(context.Background(), Filter{Page: page, Limit: 1, From: now - 1, To: now + 1})
		require.NoError(t, err)
		require.Len(t, result.Rows, 1)
		assert.Equal(t, 2, result.Total)
		assert.Equal(t, 65, result.Outcomes.UserOK)
		assert.Equal(t, 65, result.Outcomes.ProbeOK)
		assert.Equal(t, map[string]int{"healthy": 1, "waiting": 1}, result.Counts)
		if page == 2 {
			assert.Equal(t, previous.Outcomes, result.Outcomes)
		}
		previous = result
	}
	metadata := model.Model{ModelName: "example-a", Status: 2}
	require.NoError(t, db.Create(&metadata).Error)
	result, err := List(context.Background(), Filter{Limit: 20})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Total, "disabled model metadata must be hidden")
	require.NoError(t, db.Delete(&metadata).Error)
	result, err = List(context.Background(), Filter{Limit: 20})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Total, "a deleted model must not reappear through a remaining channel entry")
	require.NoError(t, db.Model(&channel).Update("models", "example-b").Error)
	_, err = findTarget(db, channel.Id, "example-a", "openai")
	assert.True(t, IsValidation(err))
}

func TestModelMockChannelIsExcludedFromHealthMonitoring(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	ctx := context.Background()
	now := time.Now().Unix()
	for i, name := range []string{"model-mock", " MODEL-MOCK ", "model-mock-backup", "model-mock-seedance", " MODEL-MOCK-deepseek ", "custom-model-mock", "model-moc"} {
		channel := model.Channel{Name: name, Type: constant.ChannelTypeOpenAI, Models: "example-chat", Status: common.ChannelStatusEnabled}
		require.NoError(t, db.Create(&channel).Error)
		excluded := i < 5
		require.NoError(t, db.Create(&model.OpsRequestEvent{RequestID: fmt.Sprintf("mock-exclusion-%d", i), ChannelID: channel.Id, ModelName: channel.Models, UpstreamModelName: channel.Models, Method: "POST", Path: "/v1/chat/completions", OccurredAtMs: now * 1000, CompletedAtMs: now * 1000, Success: !excluded, StatusCode: 200}).Error)
		if !excluded {
			_, err := findTarget(db, channel.Id, channel.Models, "openai")
			require.NoError(t, err)
			continue
		}
		target := targetFor(&channel, channel.Models)
		history := model.ModelHealthRun{Target: target.ID, ChannelID: channel.Id, ModelName: channel.Models, UpstreamModel: channel.Models, Endpoint: "openai", Source: "manual", State: "failed", CreatedAt: now, FinishedAt: now}
		require.NoError(t, db.Create(&history).Error)
		_, err := GetPlan(ctx, Selection{Channel: channel.Id, Model: channel.Models, Endpoint: "openai"})
		assert.True(t, IsValidation(err), "excluded channels must not accept new probes")
		result, err := List(ctx, Filter{Channel: fmt.Sprint(channel.Id), Limit: 20})
		require.NoError(t, err)
		assert.Empty(t, result.Rows)
		assert.Zero(t, result.Total)
		require.NoError(t, db.First(&history, history.ID).Error, "historical evidence must be retained")
		var current model.Channel
		require.NoError(t, db.First(&current, channel.Id).Error)
		assert.Equal(t, common.ChannelStatusEnabled, current.Status, "normal channel routing must remain enabled")
		assert.Equal(t, channel.Models, current.Models)
	}
	result, err := List(ctx, Filter{Limit: 20, From: now - 1, To: now + 1})
	require.NoError(t, err)
	require.Len(t, result.Rows, 2)
	assert.Equal(t, 2, result.Total)
	assert.Equal(t, "custom-model-mock", result.Rows[0].Channel)
	assert.Equal(t, "model-moc", result.Rows[1].Channel)
	assert.Equal(t, map[string]int{"healthy": 2}, result.Counts)
	assert.Equal(t, Outcomes{UserCount: 2, UserOK: 2}, result.Outcomes)
}

func TestAutoDisabledRouteIsVisibleOnlyForReview(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	sel, _ := seedHealth(t, db, "llm")
	ctx := context.Background()
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", sel.Channel).Update("status", common.ChannelStatusAutoDisabled).Error)
	result, err := List(ctx, Filter{Channel: fmt.Sprint(sel.Channel), Limit: 20})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	assert.True(t, result.Rows[0].Paused)
	for _, ep := range result.Rows[0].Details {
		assert.Zero(t, ep.NextAt)
	}
	_, err = GetPlan(ctx, sel)
	assert.True(t, IsValidation(err))
	targets, err := catalog(db, sel.Channel)
	require.NoError(t, err)
	assert.Empty(t, targets)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", sel.Channel).Update("status", common.ChannelStatusManuallyDisabled).Error)
	result, err = List(ctx, Filter{Channel: fmt.Sprint(sel.Channel), Limit: 20})
	require.NoError(t, err)
	assert.Empty(t, result.Rows)
}

func TestQueuedDetectionIsNotSubmittedAfterTargetIsRetired(t *testing.T) {
	for _, retired := range []string{"channel disabled", "channel deleted", "channel excluded", "model disabled", "model removed"} {
		t.Run(retired, func(t *testing.T) {
			db := healthDB(t)
			migrateHealth(t, db)
			sel, plan := seedHealth(t, db, "llm")
			run, err := Enqueue(context.Background(), sel, plan.Revision, plan.Template.MaxMicro)
			require.NoError(t, err)
			switch retired {
			case "channel disabled":
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", sel.Channel).Update("status", common.ChannelStatusManuallyDisabled).Error)
			case "channel deleted":
				require.NoError(t, db.Delete(&model.Channel{}, sel.Channel).Error)
			case "channel excluded":
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", sel.Channel).Update("name", "model-mock-seedance").Error)
			case "model disabled":
				require.NoError(t, db.Create(&model.Model{ModelName: sel.Model, Status: 2}).Error)
			case "model removed":
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", sel.Channel).Update("models", "").Error)
			}
			calls := 0
			client := &http.Client{Transport: mockProvider(func(*http.Request) (*http.Response, error) { calls++; return reply(200, `{}`), nil })}
			require.NoError(t, work(context.Background(), client, time.Now().Unix()))
			require.NoError(t, db.First(&run, run.ID).Error)
			assert.Equal(t, "skipped", run.State)
			assert.Zero(t, calls)
			rows, err := catalog(db, 0)
			require.NoError(t, err)
			assert.Empty(t, rows)
		})
	}
}

func TestUnverifiedPreviousMonthChargeStillReservesBudget(t *testing.T) {
	db := healthDB(t)
	migrateHealth(t, db)
	now := time.Now().Unix()
	require.NoError(t, db.Create(&model.ModelHealthRun{State: "succeeded", CreatedAt: monthStart(now) - 1, ReservationMicro: 100}).Error)
	used, err := spend(db, monthStart(now))
	require.NoError(t, err)
	assert.EqualValues(t, 100, used)
}

func TestDownloadedMP4RequiresACompleteContainer(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "web", "public", "images", "home", "underwater.mp4"))
	require.NoError(t, err)
	assert.True(t, validProbeMP4(data))
	assert.False(t, validProbeMP4(data[:len(data)/2]), "an interrupted download must not be marked healthy")
}

func TestMonitoringEgressDeniesPrivateAndTranslatedAddresses(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "169.254.169.254", "100.100.100.200", "::1", "::ffff:127.0.0.1", "fc00::1", "64:ff9b::7f00:1"} {
		if publicIP(netip.MustParseAddr(ip)) {
			t.Errorf("blocked address accepted: %s", ip)
		}
	}
	for _, address := range []string{"http://provider.example", "https://user@provider.example", "https://provider.example:8080", "https://127.0.0.1/"} {
		if _, err := checkedURL(address); err == nil {
			t.Errorf("invalid address accepted: %s", address)
		}
	}
}
