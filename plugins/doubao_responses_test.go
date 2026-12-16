package plugins_test

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestDengjiaResolutionOnWireAndEstimate(t *testing.T) {
	plugin := loadTaskPlugin(t, "doubao")
	const base = "https://apihub.dengjia-ai.com"
	for _, test := range []struct {
		name, model, host string
		req               map[string]any
		want              string
	}{
		{"default", "doubao-seedance-2-5-260628", base, map[string]any{}, "720p"},
		{"top level", "doubao-seedance-2-0-260128", base, map[string]any{"resolution": "1080P"}, "1080p"},
		{"portrait", "doubao-seedance-2-5-260628", base + "/", map[string]any{"size": "1080*1920"}, "1080p"},
		{"metadata", "doubao-seedance-2-0-260128", base, map[string]any{"metadata": map[string]any{"resolution": "480p"}, "size": "1920x1080"}, "480p"},
		{"malformed", "doubao-seedance-2-0-260128", base, map[string]any{"size": "badxsize"}, "error"},
		{"other provider", "doubao-seedance-2-5-260628", base + ".example", map[string]any{}, ""},
		{"other model", "doubao-seedance-2-0-fast-260128", base, map[string]any{}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.req["prompt"] = "example"
			test.req["seconds"] = 5
			ctx := map[string]any{"baseUrl": test.host, "model": "doubao-seedance-2.5-pro", "upstreamModel": test.model, "requestBody": test.req}
			for _, hook := range []string{"buildSubmitRequest", "extractUsage"} {
				v, err := plugin.Engine.Call(t.Context(), hook, ctx)
				if test.want == "error" {
					require.Error(t, err)
					continue
				}
				require.NoError(t, err)
				data, err := common.Marshal(v)
				require.NoError(t, err)
				var out struct {
					Body       struct{ Resolution string }
					Resolution string
					Tokens     float64
				}
				require.NoError(t, common.Unmarshal(data, &out))
				if hook == "buildSubmitRequest" {
					require.Equal(t, test.want, out.Body.Resolution)
					continue
				}
				if test.want == "" {
					require.Equal(t, "1080p", out.Resolution)
					continue
				}
				require.Equal(t, test.want, out.Resolution)
				if test.want == "720p" {
					require.Equal(t, 108000.0, out.Tokens)
				}
			}
		})
	}
}

func TestDoubaoResponsesProtocol(t *testing.T) {
	testVideoResponsesProtocol(t, videoResponsesTestCase{
		pluginKey: "doubao",
		model:     "doubao-seedance-2-0-260128",
		requestBody: map[string]any{
			"model": "doubao-seedance-2-0-260128",
			"input": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "a running fox"},
				map[string]any{"type": "input_image", "image_url": "https://cdn.example/frame.png"},
			}}},
			"seconds": 6,
			"size":    "1920x1080",
		},
		wantAction: "image_to_video",
		wantRequest: map[string]any{
			"model":   "doubao-seedance-2-0-260128",
			"prompt":  "a running fox",
			"images":  []any{"https://cdn.example/frame.png"},
			"seconds": float64(6),
			"metadata": map[string]any{
				"resolution": "1080p",
			},
		},
		wantUsageKeys:  []string{"resolution", "tokens", "video_input"},
		wantVendorName: "doubao",
	})
}
