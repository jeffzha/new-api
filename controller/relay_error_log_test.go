package controller

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRelayRejectsVideoOnTextEndpointBeforeBilling(t *testing.T) {
	t.Setenv("FEISHU_ALERT_WEBHOOK_URL", "")
	for _, tc := range []struct {
		path   string
		format types.RelayFormat
	}{
		{"/v1/chat/completions", types.RelayFormatOpenAI},
		{"/v1/responses", types.RelayFormatOpenAIResponses},
	} {
		t.Run(tc.path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"doubao-seedance-2-0-fast-260128"}`))
			ctx.Request.Header.Set("Content-Type", "application/json")
			Relay(ctx, tc.format)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var response struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, "invalid_request", response.Error.Code)
			assert.Contains(t, response.Error.Message, "POST /v1/videos")
			assert.Contains(t, response.Error.Message, tc.path)
			assert.NotContains(t, response.Error.Message, "expr")
		})
	}
}

func TestRelayChatResponseSchemaBeforeBilling(t *testing.T) {
	t.Setenv("FEISHU_ALERT_WEBHOOK_URL", "")
	const prefix = `{"model":"qwen3.8-flash","stream":true,"messages":[{"role":"user","content":"private prompt"}],"response_format":`
	for _, tc := range []struct {
		name   string
		format string
		valid  bool
	}{
		{"false root", `{"type":"json_schema","json_schema":{"name":"answer","schema":false}}`, false},
		{"missing schema", `{"type":"json_schema","json_schema":{"name":"answer"}}`, false},
		{"null root", `{"type":"json_schema","json_schema":{"schema":null}}`, false},
		{"wrong envelope", `{"type":"json_schema","json_schema":false}`, false},
		{"string root", `{"type":"json_schema","json_schema":{"schema":"private schema"}}`, false},
		{"nested booleans", `{"type":"json_schema","json_schema":{"name":"answer","strict":false,"schema":{"type":"object","properties":{"enabled":{"type":"boolean","default":false}},"additionalProperties":false}}}`, true},
		{"plain JSON", `{"type":"json_object"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(prefix+tc.format+`}`))
			ctx.Request.Header.Set("Content-Type", "application/json")
			defer common.CleanupBodyStorage(ctx)
			if tc.valid {
				req, err := helper.GetAndValidateRequest(ctx, types.RelayFormatOpenAI)
				require.NoError(t, err)
				body, err := common.Marshal(req)
				require.NoError(t, err)
				var result struct {
					Format common.RawMessage `json:"response_format"`
				}
				require.NoError(t, common.Unmarshal(body, &result))
				assert.JSONEq(t, tc.format, string(result.Format))
				return
			}

			Relay(ctx, types.RelayFormatOpenAI)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var response struct {
				Error types.OpenAIError `json:"error"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, "invalid_request", response.Error.Code)
			assert.Contains(t, response.Error.Message, "response_format.json_schema.schema must be a JSON object")
			assert.Contains(t, response.Error.Message, "json_object")
			assert.NotContains(t, recorder.Body.String(), "private")
		})
	}
}

func TestRelayRejectsDeepSeekAudioBeforeBilling(t *testing.T) {
	t.Setenv("FEISHU_ALERT_WEBHOOK_URL", "")
	const audio = `{"type":"input_audio","input_audio":{"data":"AQID","format":"wav"}}`
	const history = `{"model":"deepseek-v4-pro","messages":[{"role":"user","content":[{"type":"text","text":"listen"},` + audio + `]},{"role":"user","content":"again"}]}`
	for _, tc := range []struct {
		name   string
		path   string
		format types.RelayFormat
		body   string
	}{
		{"chat history", "/v1/chat/completions", types.RelayFormatOpenAI, history},
		{"claude history", "/v1/messages", types.RelayFormatClaude, history},
		{"streaming responses", "/v1/responses", types.RelayFormatOpenAIResponses,
			`{"model":"deepseek-v4.1-flash","stream":true,"input":[{"role":"user","content":[{"type":"input_text","text":"listen"},` + audio + `]}]}`},
		{"responses item", "/v1/responses", types.RelayFormatOpenAIResponses,
			`{"model":"deepseek-v4.1-flash","input":[` + audio + `]}`},
		{"escaped type", "/v1/responses", types.RelayFormatOpenAIResponses,
			`{"model":"deepseek-v4.1-flash","input":[{"role":"user","content":[{"type":"input\u005faudio","data":"AQID"}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			ctx.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(ctx, constant.ContextKeyChannelType, constant.ChannelTypeDeepSeek)
			defer common.CleanupBodyStorage(ctx)
			Relay(ctx, tc.format)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var response struct {
				Error types.OpenAIError `json:"error"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			if tc.format != types.RelayFormatClaude {
				assert.Equal(t, "invalid_request", response.Error.Code)
			}
			assert.Contains(t, response.Error.Message, "DeepSeek does not support input_audio")
			assert.Contains(t, response.Error.Message, "transcribe")
			assert.NotContains(t, recorder.Body.String(), "AQID")
		})
	}
}

func TestRelayInputAudioValidationScope(t *testing.T) {
	const audio = `[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AQID","format":"wav"}}]}]`
	for _, tc := range []struct {
		path    string
		format  types.RelayFormat
		channel int
		body    string
	}{
		{"/v1/responses", types.RelayFormatOpenAIResponses, constant.ChannelTypeDeepSeek,
			`{"model":"deepseek-v4.1-flash","input":[{"role":"user","content":[{"type":"input_text","text":"explain input_audio"},{"type":"input_image","image_url":"data:image/png;base64,AQID"}]}]}`},
		{"/v1/chat/completions", types.RelayFormatOpenAI, constant.ChannelTypeOpenAI, `{"model":"gpt-audio","messages":` + audio + `}`},
		{"/v1/responses", types.RelayFormatOpenAIResponses, constant.ChannelTypeOpenAI, `{"model":"audio-test","input":` + audio + `}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			ctx.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(ctx, constant.ContextKeyChannelType, tc.channel)
			defer common.CleanupBodyStorage(ctx)
			request, err := helper.GetAndValidateRequest(ctx, tc.format)
			require.NoError(t, err)
			if tc.channel == constant.ChannelTypeOpenAI {
				// A later retry must validate the same request against the newly selected channel.
				assert.ErrorContains(t, helper.ValidateChannelInput(constant.ChannelTypeDeepSeek, request), "input_audio")
			}
		})
	}
}

func TestProcessChannelErrorUsesSnapshotWithoutLeakingChannelMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedisEnabled := common.RedisEnabled
	previousMainDatabaseType := common.MainDatabaseType()
	previousLogDatabaseType := common.LogDatabaseType()
	previousErrorLogEnabled := constant.ErrorLogEnabled

	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Log{}))
	model.DB, model.LOG_DB = database, database
	common.RedisEnabled = false
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	constant.ErrorLogEnabled = true
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled = previousRedisEnabled
		common.SetDatabaseTypes(previousMainDatabaseType, previousLogDatabaseType)
		constant.ErrorLogEnabled = previousErrorLogEnabled
		require.NoError(t, sqlDB.Close())
	})

	require.NoError(t, database.Create(&model.User{Id: 7, Username: "log-owner", Group: "default"}).Error)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Set("id", 7)
	ctx.Set("username", "log-owner")
	ctx.Set("token_name", "test-token")
	ctx.Set("token_id", 11)
	ctx.Set("original_model", "gpt-test")
	ctx.Set("group", "default")
	ctx.Set("channel_id", 202)
	ctx.Set("channel_name", "mutable-context-channel")
	ctx.Set("channel_type", 9)
	ctx.Set("use_channel", []string{"101"})
	common.SetContextKey(ctx, constant.ContextKeyRequestStartTime, time.Now().Add(-time.Second))

	channelSnapshot := types.ChannelError{
		ChannelId:   101,
		ChannelType: 1,
		ChannelName: "snapshot-channel",
		AutoBan:     false,
	}
	apiErr := types.NewOpenAIError(errors.New("upstream failed"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway)

	processChannelError(ctx, channelSnapshot, apiErr, nil)

	var stored model.Log
	require.NoError(t, database.First(&stored).Error)
	assert.Equal(t, channelSnapshot.ChannelId, stored.ChannelId)
	storedOther, err := common.StrToMap(stored.Other)
	require.NoError(t, err)
	assert.Equal(t, float64(http.StatusBadGateway), storedOther["status_code"])
	for _, key := range []string{"channel_id", "channel_name", "channel_type"} {
		assert.NotContains(t, storedOther, key)
	}
	adminInfo, ok := storedOther["admin_info"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{"101"}, adminInfo["use_channel"])

	logs, total, err := model.GetUserLogs(7, model.LogTypeError, 0, 0, "", "", 0, 10, "", "", "")
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, logs, 1)
	assert.Equal(t, channelSnapshot.ChannelId, logs[0].ChannelId)
	assert.Empty(t, logs[0].ChannelName)
	userOther, err := common.StrToMap(logs[0].Other)
	require.NoError(t, err)
	assert.NotContains(t, userOther, "admin_info")
	for _, key := range []string{"channel_id", "channel_name", "channel_type"} {
		assert.NotContains(t, userOther, key)
	}
}
