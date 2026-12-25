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
