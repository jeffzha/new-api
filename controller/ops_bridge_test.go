package controller

import (
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpsBridgeSignedStatusAndKeyCheck(t *testing.T) {
	t.Setenv("OPS_PUSH_URL", "https://ops.invalid")
	t.Setenv("OPS_PUSH_KEY_ID", "test-gateway")
	t.Setenv("OPS_PUSH_SECRET", "local-only-dummy-secret")
	t.Setenv("OPS_CATALOG_SYNC_ENABLED", "false")
	router := gin.New()
	RegisterOpsBridgeRoutes(router.Group("/api/ops-bridge"))
	for _, tc := range []struct {
		body   string
		status int
		want   string
	}{
		{"", 200, `"configured":true`},
		{`{"secret":"local-only-dummy-secret"}`, 200, `"matches":true`},
		{`{"secret":"wrong-value"}`, 200, `"matches":false`},
		{`{"secret":""}`, 400, ""},
		{`{"secret":"local-only-dummy-secret","gateway":"other"}`, 400, ""},
	} {
		method, path := http.MethodGet, "/api/ops-bridge"
		if tc.body != "" {
			method, path = http.MethodPost, path+"/verify-key"
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(tc.body)))
		require.Equal(t, tc.status, w.Code)
		assert.Contains(t, w.Body.String(), tc.want)
		assert.NotContains(t, w.Body.String(), "local-only-dummy-secret")
		assert.NotContains(t, w.Body.String(), "wrong-value")
	}
}

func TestOpsStationRejectsUnverifiedChanges(t *testing.T) {
	r := gin.New()
	RegisterOpsBridgeRoutes(r.Group("/api/ops-bridge"))
	for _, site := range []string{"same-origin", "cross-site"} {
		req := httptest.NewRequest(http.MethodPost, "/api/ops-bridge/station", strings.NewReader(`{"url":"https://ops.example.org","gateway":"demo","secret":"local-secret-never-echoed","revision":"environment"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", site)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, 403, w.Code)
		assert.NotContains(t, w.Body.String(), "local-secret-never-echoed")
	}
}

func TestOpsBridgeConsoleIsNotTheSignedEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/catalog/v1/models", r.URL.Path)
		assert.NotEmpty(t, r.Header.Get("X-Signature"))
		_, _ = w.Write([]byte(`{"data":{"version":"1","generatedAt":"2026-12-25T00:00:00Z","items":[]}}`))
	}))
	defer server.Close()
	t.Setenv("OPS_PUSH_URL", server.URL)
	t.Setenv("OPS_PUSH_SECRET", "test-station-secret-local")
	t.Setenv("OPS_PUSH_KEY_ID", "test-station")
	t.Setenv("OPS_CATALOG_SYNC_ENABLED", "false")
	t.Setenv("OPS_STATION_PARTIAL_ROLLOUT", "true")
	r := gin.New()
	RegisterOpsBridgeRoutes(r.Group("/api/ops-bridge"))
	for _, raw := range []string{"https://ops.example.org:8443/", "https://someone@ops.invalid", "javascript:invalid", "https://ops.invalid?private=yes"} {
		t.Setenv("OPS_CONSOLE_URL", raw)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/ops-bridge", nil))
		require.Equal(t, 200, w.Code)
		if raw == "https://ops.example.org:8443/" {
			assert.Contains(t, w.Body.String(), `"console_url":"https://ops.example.org:8443"`)
		} else {
			assert.NotContains(t, w.Body.String(), `"console_url"`)
		}
		assert.Contains(t, w.Body.String(), `"rotation_pending":false`)
		assert.NotContains(t, w.Body.String(), "test-station-secret-local")
	}
	t.Setenv("OPS_CONSOLE_URL", "https://ops.example.org:8443")
	for _, tc := range []struct {
		site string
		code int
	}{{"cross-site", 403}, {"same-origin", 200}} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/ops-bridge/test-station", nil)
		req.Header.Set("Sec-Fetch-Site", tc.site)
		r.ServeHTTP(w, req)
		require.Equal(t, tc.code, w.Code)
		if tc.code == 200 {
			assert.JSONEq(t, `{"connected":true}`, w.Body.String())
		}
	}
}
