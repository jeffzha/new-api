package helper

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// The same protocol may have several client-facing routes, including the
// legacy video API. Only these submission paths participate in the guard.
var submissionEndpoints = map[string]struct {
	kind   string
	format types.RelayFormat
}{
	"/v1/chat/completions":     {"chat", types.RelayFormatOpenAI},
	"/pg/chat/completions":     {"chat", types.RelayFormatOpenAI},
	"/v1/completions":          {"chat", types.RelayFormatOpenAI},
	"/v1/messages":             {"chat", types.RelayFormatClaude},
	"/v1/responses":            {"chat", types.RelayFormatOpenAIResponses},
	"/v1/responses/compact":    {"chat", types.RelayFormatOpenAIResponsesCompaction},
	"/v1/edits":                {"image", types.RelayFormatOpenAIImage},
	"/v1/images/generations":   {"image", types.RelayFormatOpenAIImage},
	"/v1/images/edits":         {"image", types.RelayFormatOpenAIImage},
	"/v1/videos":               {"video", types.RelayFormatTask},
	"/v1/video/generations":    {"video", types.RelayFormatTask},
	"/v1/embeddings":           {"embedding", types.RelayFormatEmbedding},
	"/v1/rerank":               {"rerank", types.RelayFormatRerank},
	"/v1/audio/speech":         {"speech", types.RelayFormatOpenAIAudio},
	"/v1/audio/transcriptions": {"transcription", types.RelayFormatOpenAIAudio},
	"/v1/audio/translations":   {"translation", types.RelayFormatOpenAIAudio},
}

// Only enforce known contracts. The catalogue also uses fuzzy matches such as
// "video" for display, which would reject video-understanding chat models.
func modelEndpoint(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	name, _, _ = strings.Cut(name, "@")
	switch {
	case strings.HasPrefix(name, "qwen-image-3.0"):
		return "image-chat"
	case strings.HasPrefix(name, "doubao-seedream-"), strings.HasPrefix(name, "seedream-"), strings.HasPrefix(name, "image-01"), common.IsImageGenerationModel(name):
		return "image"
	case common.IsVideoGenerationModel(name), strings.HasPrefix(name, "happywan"), strings.HasPrefix(name, "happyhorse"), name == "h3-video", strings.HasPrefix(name, "kling-v") && !strings.Contains(name, "image"):
		return "video"
	case strings.HasPrefix(name, "rerank-"), strings.Contains(name, "-rerank"):
		return "rerank"
	case strings.HasPrefix(name, "embedding-"), strings.Contains(name, "-embedding"), strings.HasPrefix(name, "text2vec-"), strings.HasPrefix(name, "bge-"), strings.HasPrefix(name, "embed-"):
		return "embedding"
	case strings.HasPrefix(name, "whisper-"):
		return "whisper"
	case strings.HasPrefix(name, "fun-asr-"), strings.HasPrefix(name, "gpt-4o-transcribe"), strings.HasPrefix(name, "gpt-4o-mini-transcribe"):
		return "transcription"
	case strings.HasPrefix(name, "tts-"), strings.HasPrefix(name, "gpt-4o-mini-tts"), strings.HasPrefix(name, "qwen-tts"), strings.HasPrefix(name, "qwen3-tts"):
		return "speech"
	case strings.HasPrefix(name, "deepseek-v"), strings.HasPrefix(name, "deepseek-r1"), name == "deepseek-chat", name == "deepseek-reasoner",
		strings.HasPrefix(name, "doubao-seed-"), strings.HasPrefix(name, "claude-"), strings.HasPrefix(name, "kimi-k"), strings.HasPrefix(name, "minimax-m"),
		strings.HasPrefix(name, "gpt-4"), strings.HasPrefix(name, "gpt-5"), strings.HasPrefix(name, "qwen3.8-"), strings.HasPrefix(name, "qwen3-vl-"),
		strings.HasPrefix(name, "glm-5."), strings.HasPrefix(name, "glm-4."):
		return "chat"
	}
	return ""
}

// ValidateModelEndpoint checks the client-facing API, never the provider URL.
// Explicit advanced custom routes have already passed SupportsPathForModel.
func ValidateModelEndpoint(model, upstream, path string, channelType int) (types.RelayFormat, error) {
	actual, ok := submissionEndpoints[path]
	if !ok || constant.IsAdvancedCustomChannel(channelType) {
		return actual.format, nil
	}
	kind := modelEndpoint(upstream)
	if kind == "" && upstream != model {
		kind = modelEndpoint(model)
	}
	// Do not use the display catalogue here: generic providers infer endpoints
	// for unknown models. Only dedicated adapters can identify opaque aliases.
	if kind == "" {
		switch channelType {
		case constant.ChannelTypeSeedreamArkOpenAI:
			kind = "image"
		case constant.ChannelTypeSora, constant.ChannelTypeDoubaoVideo:
			kind = "video"
		}
	}
	if kind == "image-chat" {
		if path == "/v1/chat/completions" || path == "/pg/chat/completions" {
			return actual.format, nil
		}
		kind = "image"
	}
	if kind == "whisper" {
		if actual.kind == "translation" {
			return actual.format, nil
		}
		kind = "transcription"
	}
	if kind == "" || kind == actual.kind {
		return actual.format, nil
	}
	var label, use string
	switch kind {
	case "image":
		label, use = "图片生成", "POST /v1/images/generations"
	case "video":
		label, use = "视频生成", "POST /v1/videos（兼容渠道也可使用 POST /v1/video/generations）"
	case "embedding":
		label, use = "向量", "POST /v1/embeddings"
	case "rerank":
		label, use = "重排序", "POST /v1/rerank"
	case "speech":
		label, use = "语音合成", "POST /v1/audio/speech"
	case "transcription":
		label, use = "语音识别", "POST /v1/audio/transcriptions（multipart/form-data，提交 model 和 file）"
	case "chat":
		label, use = "对话", "POST /v1/chat/completions"
	}
	return actual.format, fmt.Errorf("%s模型 %q 不支持 %s，请改用 %s", label, model, path, use)
}

func ValidateTextModelEndpoint(c *gin.Context, model string) error {
	if model != "" && c.GetString("endpoint_validated_model") == model {
		return nil
	}
	channelType := common.GetContextKeyInt(c, constant.ContextKeyChannelType)
	mapped, _ := ResolveMappedModel(model, common.GetContextKeyString(c, constant.ContextKeyChannelModelMapping))
	_, err := ValidateModelEndpoint(model, mapped, c.Request.URL.Path, channelType)
	return err
}
