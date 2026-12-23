package plugins_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel"
	taskplugin "github.com/QuantumNous/new-api/relay/channel/task/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDengjiaSeedance(t *testing.T) {
	source, err := os.ReadFile("../scripts/overseas/dengjia-seedance.js")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	plugin, err := registry.Register(string(source), jsplugin.Options{})
	require.NoError(t, err)
	require.NoError(t, jsplugin.ValidateV1Meta(plugin.Meta))
	require.NoError(t, jsplugin.PreflightRoutingConflict(jsplugin.DefaultRegistry.Generation(), plugin))
	pricing, err := os.ReadFile("../scripts/overseas/dengjia-seedance-usd.json")
	require.NoError(t, err)
	var prices map[string]string
	require.NoError(t, common.Unmarshal(pricing, &prices))
	const (
		v20      = "dreamina-seedance-2-0-260128-max"
		v25      = "dreamina-seedance-2-5-260628-max"
		v26      = "dreamina-seedance-2-6-261215-max"
		v26Flash = "dreamina-seedance-2-6-flash-261215-max"
		s26Flash = "dreamina-seedance-2-6-flash"
		base     = "https://apihub.dengjia-ai.com"
		path     = base + "/v1/contents/generations/tasks"
	)
	const s20, s25, s26 = "dreamina-seedance-2-0", "dreamina-seedance-2-5", "dreamina-seedance-2-6"
	short := map[string]string{v20: s20, v25: s25, v26: s26, v26Flash: s26Flash}
	require.ElementsMatch(t, []string{s20, s25, s26, s26Flash, v20, v25, v26, v26Flash}, plugin.Meta.Models)
	require.Len(t, prices, len(short))
	decode := func(name string, body map[string]any) (any, error) {
		return plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{"model": name, "body": map[string]any{"kind": "json", "value": body}})
	}
	for _, tc := range []struct {
		name, resolution   string
		noVideo, withVideo int // expected quota for 100,000 actual video tokens at 1x
	}{
		{v20, "480p", 350000, 215000}, {v20, "720p", 350000, 215000}, {v20, "1080p", 385000, 235000}, {v20, "4k", 200000, 120000},
		{v25, "480p", 535000, 320000}, {v25, "720p", 535000, 320000}, {v25, "1080p", 585000, 350000},
		{v26, "720p", 585000, 350000}, {v26, "1080p", 640000, 385000},
		{v26Flash, "720p", 235000, 140000}, {v26Flash, "1080p", 210000, 125000},
	} {
		for _, name := range []string{tc.name, short[tc.name]} {
			t.Run(name+"/"+tc.resolution, func(t *testing.T) {
				_, ok := registry.Generation().LookupEndpoint("POST", "/v1/videos", name)
				require.True(t, ok)
				schema, _ := plugin.Meta.UsageForModel(name)
				expr := prices[billing_setting.PluginBillingExprKey(plugin.Meta.Key, tc.name)]
				require.NoError(t, billing_setting.SmokeTestTaskExpr(expr, schema))
				for input, expected := range map[string]int{"none": tc.noVideo, "video": tc.withVideo} {
					body := map[string]any{"prompt": "A curtain moves in daylight", "seconds": "4", "resolution": tc.resolution, "images": []any{"https://example.com/1.png", "https://example.com/2.png"}, "seed": 0, "generate_audio": false}
					if input == "video" {
						body["content"] = []any{map[string]any{"type": "video_url", "video_url": map[string]any{"url": "https://example.com/clip.mp4"}}}
					}
					intent, err := decode(name, body)
					require.NoError(t, err)
					require.Equal(t, name, intent.(map[string]any)["model"])
					ctx := map[string]any{"model": name, "upstreamModel": tc.name, "baseUrl": base, "apiKey": "synthetic", "requestBody": intent.(map[string]any)["requestBody"]}
					desc := callTaskPlugin(t, plugin, "buildSubmitRequest", ctx)
					assert.Equal(t, path, desc["url"])
					out := desc["body"].(map[string]any)
					assert.Equal(t, tc.name, out["model"])
					assert.Equal(t, false, out["generate_audio"])
					assert.Equal(t, float64(0), out["seed"])
					assert.Len(t, out["content"], 3+len(desc["mediaProbes"].([]any)))
					if input == "video" {
						_, err = plugin.Engine.Call(t.Context(), "extractUsage", ctx)
						require.Error(t, err)
						ctx["mediaDurations"] = map[string]any{"video_0": 4}
					}
					facts := callTaskPlugin(t, plugin, "extractUsage", ctx)
					require.Equal(t, input, facts["video_input"])
					snap := &billingexpr.BillingSnapshot{ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), TaskUsageBilling: true, QuotaPerUnit: 500000, GroupRatio: 1, UsageFacts: facts}
					estimate, _, err := service.EvaluateTaskCompletionUsage(snap, nil)
					require.NoError(t, err)
					assert.Positive(t, estimate.ActualQuotaAfterGroup)
					if tc.name == v26Flash && input == "none" {
						assert.Equal(t, map[string]int{"720p": 214273, "1080p": 415548}[tc.resolution], estimate.ActualQuotaAfterGroup)
						if tc.resolution == "720p" {
							actual, _, err := service.EvaluateTaskCompletionUsage(snap, map[string]any{"tokens": 87300})
							require.NoError(t, err)
							assert.Equal(t, 205155, actual.ActualQuotaAfterGroup)
						}
					}
					submit := callTaskPlugin(t, plugin, "parseSubmitResponse", ctx, map[string]any{"body": map[string]any{"id": "mvt-123", "status": "queued"}})
					ctx["taskId"] = submit["taskId"]
					assert.Equal(t, path+"/mvt-123", callTaskPlugin(t, plugin, "buildQueryRequest", ctx)["url"])
					task := &model.Task{TaskID: "task_public", Status: model.TaskStatusSuccess}
					task.Properties.OriginModelName = name
					task.Properties.UpstreamModelName = tc.name
					task.PrivateData.UpstreamTaskID = "mvt-123"
					task.PrivateData.PluginState, err = common.Marshal(submit["state"])
					require.NoError(t, err)
					adaptor := taskplugin.New(plugin)
					adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: base, ApiKey: "synthetic"}})
					for _, raw := range []string{`{"task":{"id":"mvt-123","status":"completed","outputs":["https://cdn.example.com/video.mp4"],"usage":{"completion_tokens":100000}}}`, `{"status":"succeeded","content":{"video_url":"https://cdn.example.com/video.mp4"},"usage":{"total_tokens":100000}}`} {
						task.Data = []byte(raw)
						result, err := adaptor.ParseTaskResult(task, nil, task.Data)
						require.NoError(t, err)
						require.Equal(t, "SUCCESS", result.Status)
						require.Equal(t, 100000, result.CompletionTokens)
						assert.Equal(t, input, result.UsageFacts["video_input"])
						settled, _, err := service.EvaluateTaskCompletionUsage(snap, result.UsageFacts)
						require.NoError(t, err)
						assert.Equal(t, expected, settled.ActualQuotaAfterGroup)
						download, err := adaptor.BuildContentRequest(task, "video", channel.TaskArtifactClientRequest{Method: "GET"})
						require.NoError(t, err)
						assert.True(t, download.Credentialless)
						assert.Empty(t, download.Headers)
						assert.Equal(t, "https://cdn.example.com/video.mp4", download.URL)
					}
				}
			})
		}
	}
	for alias, wrong := range map[string]string{s25: v26, s26Flash: v26, s26: v26Flash} {
		_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{"model": alias, "upstreamModel": wrong, "requestBody": map[string]any{"prompt": "synthetic"}})
		require.ErrorContains(t, err, "mapping mismatch")
	}
	_, err = decode("dreamina-seedance-2-7", map[string]any{"prompt": "synthetic"})
	require.Error(t, err)
	for _, invalid := range []map[string]any{{"duration": 0}, {"seconds": 3}, {"duration": 16}, {"metadata": map[string]any{"duration": 1e20}}, {"duration": 5, "seconds": 4}, {"seconds": 4.5}, {"frames": 200}, {"resolution": "4k"}, {"resolution": "480p"}, {"image": "asset://123"}, {"image": "file:///etc/passwd"}} {
		invalid["prompt"] = "synthetic"
		for _, name := range []string{v26, s26, v26Flash, s26Flash} {
			_, err := decode(name, invalid)
			assert.Error(t, err)
		}
	}
	for _, name := range []string{v25, s25} {
		_, err = decode(name, map[string]any{"prompt": "synthetic", "duration": 30})
		assert.NoError(t, err)
	}
	for status, want := range map[string]string{"running": "IN_PROGRESS", "queued": "QUEUED", "error": "FAILURE", "expired": "FAILURE", "cancelled": "FAILURE", "other": "UNKNOWN", "completed": "UNKNOWN"} {
		assert.Equal(t, want, callTaskPlugin(t, plugin, "parseTaskResult", map[string]any{}, map[string]any{"status": status})["status"])
	}
	for _, value := range []any{0, -1, 1.5, 2147483648, "40"} {
		result := callTaskPlugin(t, plugin, "parseTaskResult", map[string]any{"state": map[string]any{"resolution": "720p"}}, map[string]any{"status": "completed", "outputs": []any{"https://cdn.example.com/1.mp4"}, "usage": map[string]any{"completion_tokens": value}})
		assert.Equal(t, "UNKNOWN", result["status"], fmt.Sprint(value))
	}
}
