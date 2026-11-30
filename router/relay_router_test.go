package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func TestAPIKeyInfo(t *testing.T) {
	setupRelayRouterTestDB(t)
	user := model.User{Username: "key-info-user", AffCode: "keyinfo", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	blockedUser := model.User{Username: "key-info-blocked", AffCode: "keyblocked", Status: common.UserStatusDisabled, Group: "default"}
	require.NoError(t, model.DB.Create(&blockedUser).Error)
	allowedIPs := "192.0.2.1"
	tokens := []model.Token{
		{UserId: user.Id, Key: "keyinfovalid", Name: "abulin-test 中文", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100},
		{UserId: user.Id, Key: "keyinfodisabled", Name: "hidden", Status: common.TokenStatusDisabled, ExpiredTime: -1, UnlimitedQuota: true},
		{UserId: user.Id, Key: "keyinfoexpired", Name: "hidden", Status: common.TokenStatusEnabled, ExpiredTime: time.Now().Unix() - 60, UnlimitedQuota: true},
		{UserId: user.Id, Key: "keyinfoexhausted", Name: "hidden", Status: common.TokenStatusEnabled, ExpiredTime: -1},
		{UserId: blockedUser.Id, Key: "keyinfoblocked", Name: "hidden", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true},
		{UserId: user.Id, Key: "keyinfoip", Name: "hidden", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true, AllowIps: &allowedIPs},
	}
	require.NoError(t, model.DB.Create(&tokens).Error)
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies(nil))
	SetRelayRouter(engine)

	for _, test := range []struct {
		name, key, query string
		status           int
	}{
		{name: "own metadata only", key: "sk-keyinfovalid", query: "?id=999&user_id=999", status: http.StatusOK},
		{name: "missing", status: http.StatusUnauthorized},
		{name: "invalid", key: "sk-keyinfoinvalid", status: http.StatusUnauthorized},
		{name: "query cannot authenticate", query: "?key=keyinfovalid", status: http.StatusUnauthorized},
		{name: "disabled", key: "sk-keyinfodisabled", status: http.StatusUnauthorized},
		{name: "expired", key: "sk-keyinfoexpired", status: http.StatusUnauthorized},
		{name: "exhausted", key: "sk-keyinfoexhausted", status: http.StatusUnauthorized},
		{name: "disabled owner", key: "sk-keyinfoblocked", status: http.StatusForbidden},
		{name: "IP denied", key: "sk-keyinfoip", status: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/v1/api-key/info"+test.query, nil)
			request.RemoteAddr = "198.51.100.1:1234"
			if test.key != "" {
				request.Header.Set("Authorization", "Bearer "+test.key)
			}
			engine.ServeHTTP(recorder, request)
			require.Equal(t, test.status, recorder.Code, recorder.Body.String())
			assert.Contains(t, recorder.Header().Get("Cache-Control"), "no-store")
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			if test.status == http.StatusOK {
				assert.Equal(t, map[string]any{"success": true, "data": map[string]any{"id": float64(tokens[0].Id), "name": tokens[0].Name}}, payload)
			} else {
				assert.NotContains(t, payload, "data")
				assert.NotContains(t, recorder.Body.String(), "hidden")
			}
			for _, token := range tokens {
				assert.NotContains(t, recorder.Body.String(), token.Key)
			}
		})
	}

	// Renaming the same credential is reflected without consuming quota.
	tokens[0].Name = "renamed credential"
	require.NoError(t, tokens[0].Update())
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/api-key/info", nil)
	request.Header.Set("Authorization", "Bearer sk-keyinfovalid")
	engine.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "renamed credential")
	var persisted model.Token
	require.NoError(t, model.DB.First(&persisted, tokens[0].Id).Error)
	assert.Equal(t, 100, persisted.RemainQuota)
	assert.Zero(t, persisted.UsedQuota)
	var persistedUser model.User
	require.NoError(t, model.DB.First(&persistedUser, user.Id).Error)
	assert.Equal(t, 100, persistedUser.Quota)
	assert.Zero(t, persistedUser.UsedQuota)
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{}, &model.Model{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}
