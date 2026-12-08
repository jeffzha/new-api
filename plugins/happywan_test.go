package plugins_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHappyWan(t *testing.T) {
	source, err := builtinplugins.Source("alibaba-happywan")
	require.NoError(t, err)
	plugin, err := jsplugin.NewRegistry().RegisterFactory(source, jsplugin.Options{})
	require.NoError(t, err)
	require.NoError(t, jsplugin.ValidateV1Meta(plugin.Meta))
	decode := func(t *testing.T, model string, body map[string]any) map[string]any {
		t.Helper()
		value, callErr := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{"model": model, "body": map[string]any{"kind": "json", "value": body}})
		require.NoError(t, callErr)
		return happyWanObject(t, value)["requestBody"].(map[string]any)
	}
	context := func(model string, body map[string]any) map[string]any {
		return map[string]any{"model": model, "upstreamModel": model, "baseUrl": "https://workspace.cn-beijing.maas.aliyuncs.com", "apiKey": "fixture-key", "requestBody": body}
	}
	t.Run("native defaults and explicit low-cost controls", func(t *testing.T) {
		for _, model := range []string{"happywan", "happywan-prime"} {
			body := decode(t, model, map[string]any{"prompt": "A red cube rotates on a white table."})
			assert.Equal(t, true, body["auto_duration"])
			assert.NotContains(t, body, "duration")
			value, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", context(model, body))
			require.NoError(t, callErr)
			parameters := happyWanObject(t, value)["body"].(map[string]any)["parameters"].(map[string]any)
			assert.Equal(t, map[string]any{"duration": float64(-1), "resolution": "1080P", "ratio": "adaptive", "reference_task_type": "auto"}, parameters)
			body = decode(t, model, map[string]any{"prompt": "cube", "seconds": 2, "resolution": "480p", "audio": false, "watermark": false, "return_last_frame": false})
			value, callErr = plugin.Engine.Call(t.Context(), "buildSubmitRequest", context(model, body))
			require.NoError(t, callErr)
			request := happyWanObject(t, value)
			assert.Equal(t, "https://workspace.cn-beijing.maas.aliyuncs.com/api/v1/services/aigc/video-generation/video-synthesis", request["url"])
			parameters = request["body"].(map[string]any)["parameters"].(map[string]any)
			assert.Equal(t, false, parameters["audio"])
			assert.Equal(t, false, parameters["watermark"])
			assert.Equal(t, false, parameters["return_last_frame"])
			assert.NotContains(t, parameters, "prompt_extend")
			value, callErr = plugin.Engine.Call(t.Context(), "extractUsage", context(model, body))
			require.NoError(t, callErr)
			assert.Equal(t, map[string]any{"input_seconds": float64(0), "output_seconds": float64(2), "resolution": "480P"}, happyWanObject(t, value))
		}
	})
	t.Run("native and multipart requests preserve explicit duration and flags", func(t *testing.T) {
		for _, tc := range []struct {
			name, hook, member string
			body               map[string]any
			failure            string
		}{
			{"native", "native", "createTask", map[string]any{"kind": "json", "value": map[string]any{"model": "happywan", "input": map[string]any{"prompt": "cube"}, "parameters": map[string]any{"duration": 2, "resolution": "480P", "audio": false}}}, ""},
			{"multipart", "protocols", "openai_video", map[string]any{"kind": "multipart", "fields": map[string]any{"prompt": []string{"cube"}, "seconds": []string{"2"}, "resolution": []string{"480P"}, "audio": []string{"false"}}}, ""},
			{"conflicting auto duration", "protocols", "openai_video", map[string]any{"kind": "json", "value": map[string]any{"prompt": "cube", "seconds": 2, "auto_duration": true}}, "cannot be combined"},
			{"invalid auto duration", "protocols", "openai_video", map[string]any{"kind": "json", "value": map[string]any{"prompt": "cube", "auto_duration": "true"}}, "must be a boolean"},
			{"multipart file", "protocols", "openai_video", map[string]any{"kind": "multipart", "files": []any{map[string]any{"name": "frame.png"}}}, "requires media URLs"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := []string{tc.member}
				if tc.hook == "protocols" {
					path = append(path, "decodeRequest")
				}
				value, callErr := plugin.Engine.CallPath(t.Context(), tc.hook, path, map[string]any{"model": "happywan", "body": tc.body})
				if tc.failure != "" {
					require.ErrorContains(t, callErr, tc.failure)
					return
				}
				require.NoError(t, callErr)
				request := happyWanObject(t, value)["requestBody"].(map[string]any)
				value, callErr = plugin.Engine.Call(t.Context(), "buildSubmitRequest", context("happywan", request))
				require.NoError(t, callErr)
				parameters := happyWanObject(t, value)["body"].(map[string]any)["parameters"].(map[string]any)
				assert.Equal(t, float64(2), parameters["duration"])
				assert.Equal(t, "480P", parameters["resolution"])
				assert.Equal(t, false, parameters["audio"])
			})
		}
	})
	t.Run("media capabilities and invalid native metadata cannot bypass limits", func(t *testing.T) {
		media := func(kind string, count int) []any {
			entries := make([]any, count)
			for i := range count {
				entries[i] = map[string]any{"type": kind, "url": fmt.Sprintf("https://media.example/%d.mp4", i)}
			}
			return entries
		}
		cases := []struct {
			name    string
			body    map[string]any
			failure string
		}{
			{"last frame only", map[string]any{"media": media("last_frame", 1), "seconds": 45, "ratio": "21:9"}, ""},
			{"fifty reference images", map[string]any{"media": media("reference_image", 50)}, ""},
			{"ten videos", map[string]any{"media": media("reference_video", 10)}, ""},
			{"ten audios", map[string]any{"media": media("reference_audio", 10)}, ""},
			{"image overflow", map[string]any{"media": media("reference_image", 51)}, "too many"},
			{"video overflow", map[string]any{"media": media("reference_video", 11)}, "too many"},
			{"audio overflow", map[string]any{"media": media("reference_audio", 11)}, "too many"},
			{"mixed frames", map[string]any{"media": append(media("first_frame", 1), media("reference_image", 1)...)}, "cannot be combined"},
			{"duration ceiling", map[string]any{"prompt": "cube", "metadata": map[string]any{"parameters": map[string]any{"duration": 46}}}, "between 2 and 45"},
			{"duration overflow", map[string]any{"prompt": "cube", "seconds": 1e30}, "between 2 and 45"},
			{"fractional duration", map[string]any{"prompt": "cube", "seconds": 2.5}, "between 2 and 45"},
			{"zero duration", map[string]any{"prompt": "cube", "seconds": 0}, "between 2 and 45"},
			{"unsupported native parameter", map[string]any{"prompt": "cube", "metadata": map[string]any{"parameters": map[string]any{"seed": 0}}}, "unsupported HappyWan parameter"},
			{"edit", map[string]any{"media": media("reference_video", 1), "reference_task_type": "edit", "auto_duration": true}, ""},
			{"edit fixed duration", map[string]any{"media": media("reference_video", 1), "reference_task_type": "edit", "seconds": 2}, "edit requires"},
			{"extend", map[string]any{"media": media("reference_video", 1), "reference_task_type": "extend", "seconds": 2}, ""},
			{"extend nonadaptive", map[string]any{"media": media("reference_video", 1), "reference_task_type": "extend", "ratio": "16:9"}, "extend requires"},
			{"text nonauto", map[string]any{"prompt": "cube", "reference_task_type": "reference"}, "require reference_task_type auto"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", context("happywan", tc.body))
				if tc.failure != "" {
					require.ErrorContains(t, callErr, tc.failure)
				} else {
					require.NoError(t, callErr)
				}
			})
		}
		alias := context("public-alias", map[string]any{"prompt": "cube", "seconds": 2})
		alias["upstreamModel"] = "happywan-prime"
		value, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", alias)
		require.NoError(t, callErr)
		assert.Equal(t, "happywan-prime", happyWanObject(t, value)["body"].(map[string]any)["model"])
		assert.NotContains(t, happyWanObject(t, value), "model")
	})
	t.Run("polling and usage reject incomplete or unsafe upstream evidence", func(t *testing.T) {
		for _, tc := range []struct{ status, expected string }{{"PENDING", "QUEUED"}, {"RUNNING", "IN_PROGRESS"}, {"FAILED", "FAILURE"}, {"CANCELED", "FAILURE"}, {"UNKNOWN", "UNKNOWN"}, {"NEW_STATUS", "UNKNOWN"}, {"SUCCEEDED", "UNKNOWN"}} {
			value, callErr := plugin.Engine.Call(t.Context(), "parseTaskResult", map[string]any{}, map[string]any{"output": map[string]any{"task_status": tc.status}})
			require.NoError(t, callErr)
			assert.Equal(t, tc.expected, happyWanObject(t, value)["status"])
		}
		for _, usage := range []map[string]any{
			{"output_video_duration": 2}, {"input_video_duration": 0},
			{"input_video_duration": -1, "output_video_duration": 2},
			{"input_video_duration": 46, "output_video_duration": 2},
			{"input_video_duration": 0, "output_video_duration": 1e30},
			{"input_video_duration": 0, "output_video_duration": 2, "duration": 5},
			{"input_video_duration": "0", "output_video_duration": 2},
		} {
			_, callErr := plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{"usage": usage})
			require.Error(t, callErr)
		}
		value, callErr := plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{"usage": map[string]any{"input_video_duration": 0, "output_video_duration": 0, "SR": 480}})
		require.NoError(t, callErr)
		assert.Equal(t, float64(0), happyWanObject(t, value)["output_seconds"])
	})
	t.Run("official prices preserve separate input and output across resolutions", func(t *testing.T) {
		for _, tc := range []struct {
			model         string
			input, output float64
		}{{"happywan", 0.30, 0.30}, {"happywan-prime", 0.27, 0.45}} {
			expr := fmt.Sprintf(`u("resolution") == "480P" ? tier("480P", u("input_seconds") * %.16g + u("output_seconds") * %.16g) : u("resolution") == "720P" ? tier("720P", u("input_seconds") * %.16g + u("output_seconds") * %.16g) : tier("1080P", u("input_seconds") * %.16g + u("output_seconds") * %.16g)`, tc.input/7.3, tc.output/7.3, tc.input*2/7.3, tc.output*2/7.3, tc.input*4/7.3, tc.output*4/7.3)
			for _, tier := range []struct {
				resolution string
				multiplier float64
			}{{"480P", 1}, {"720P", 2}, {"1080P", 4}} {
				cost, _, callErr := billingexpr.RunExprWithRequest(expr, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: map[string]any{"input_seconds": 3.5, "output_seconds": 2.0, "resolution": tier.resolution}})
				require.NoError(t, callErr)
				assert.InDelta(t, (3.5*tc.input+2*tc.output)*tier.multiplier, cost*7.3, 1e-10)
			}
		}
	})
	t.Run("fake upstream submit poll artifact and final usage", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer fixture-key", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				assert.Equal(t, "/api/v1/services/aigc/video-generation/video-synthesis", r.URL.Path)
				assert.Equal(t, "enable", r.Header.Get("X-DashScope-Async"))
				var body map[string]any
				require.NoError(t, common.DecodeJson(r.Body, &body))
				assert.Equal(t, float64(2), body["parameters"].(map[string]any)["duration"])
				_, err := io.WriteString(w, `{"output":{"task_id":"upstream-id","task_status":"PENDING"}}`)
				require.NoError(t, err)
				return
			}
			assert.Equal(t, "/api/v1/tasks/upstream-id", r.URL.Path)
			_, err := io.WriteString(w, `{"output":{"task_id":"upstream-id","task_status":"SUCCEEDED","video_url":"https://cdn.example/video.mp4"},"usage":{"input_video_duration":0,"output_video_duration":2,"duration":2,"SR":480}}`)
			require.NoError(t, err)
		}))
		defer server.Close()
		ctx := context("happywan-prime", decode(t, "happywan-prime", map[string]any{"prompt": "cube", "seconds": 2, "resolution": "480p"}))
		ctx["baseUrl"] = server.URL
		descriptor, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", ctx)
		require.NoError(t, callErr)
		submitted := happyWanHTTP(t, happyWanObject(t, descriptor))
		parsed, callErr := plugin.Engine.Call(t.Context(), "parseSubmitResponse", ctx, map[string]any{"body": submitted})
		require.NoError(t, callErr)
		ctx["taskId"] = happyWanObject(t, parsed)["taskId"]
		ctx["state"] = happyWanObject(t, parsed)["state"]
		descriptor, callErr = plugin.Engine.Call(t.Context(), "buildQueryRequest", ctx)
		require.NoError(t, callErr)
		completed := happyWanHTTP(t, happyWanObject(t, descriptor))
		result, callErr := plugin.Engine.Call(t.Context(), "parseTaskResult", ctx, completed)
		require.NoError(t, callErr)
		assert.Equal(t, "SUCCESS", happyWanObject(t, result)["status"])
		facts, callErr := plugin.Engine.Call(t.Context(), "extractUsageOnComplete", ctx, result, completed)
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"input_seconds": float64(0), "output_seconds": float64(2), "resolution": "480P"}, happyWanObject(t, facts))
		ctx["data"] = completed
		ctx["artifactKey"] = "video"
		ctx["clientRequest"] = map[string]any{"method": "GET"}
		content, callErr := plugin.Engine.Call(t.Context(), "buildContentRequest", ctx)
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"url": "https://cdn.example/video.mp4", "method": "GET", "credentialless": true}, happyWanObject(t, content))
	})
}

func happyWanObject(t *testing.T, value any) map[string]any {
	t.Helper()
	encoded, err := common.Marshal(value)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, common.Unmarshal(encoded, &decoded))
	return decoded
}

func happyWanHTTP(t *testing.T, descriptor map[string]any) map[string]any {
	t.Helper()
	var body io.Reader
	if value, ok := descriptor["body"]; ok {
		encoded, err := common.Marshal(value)
		require.NoError(t, err)
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(descriptor["method"].(string), descriptor["url"].(string), body)
	require.NoError(t, err)
	for key, value := range descriptor["headers"].(map[string]any) {
		request.Header.Set(key, value.(string))
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var result map[string]any
	require.NoError(t, common.DecodeJson(response.Body, &result))
	return result
}
