package controller

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/opsbridge"
	"github.com/QuantumNous/new-api/service/opscatalog"
	"github.com/QuantumNous/new-api/service/opsclient"
	"github.com/QuantumNous/new-api/service/opspricing"
	"github.com/gin-gonic/gin"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// RegisterOpsBridgeRoutes is mounted behind the existing Root authentication,
// request audit, rate limiting and cache controls.
func RegisterOpsBridgeRoutes(group *gin.RouterGroup) {
	group.GET("", func(c *gin.Context) {
		status := map[string]any{"enabled": false}
		if opsbridge.Default != nil {
			status = opsbridge.Default.Status()
		}
		station := opsclient.CurrentStation()
		key := station.Gateway
		connection := gin.H{"gateway": key, "configured": station.Complete(), "url": station.DisplayURL(), "revision": station.Revision, "partial_rollout": os.Getenv("OPS_STATION_PARTIAL_ROLLOUT") == "true", "pricing": opspricing.Default != nil, "fees": os.Getenv("OPS_FEES_ENABLED") == "true"}
		// This address is only for the administrator's browser. Signing and
		// security proofs remain bound to the station's actual service endpoint.
		if station.Complete() {
			raw := strings.TrimRight(os.Getenv("OPS_CONSOLE_URL"), "/")
			if u, err := url.Parse(raw); err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.ContainsAny(raw, "#\\") {
				connection["console_url"] = raw
			}
			deployed := opsclient.EnvironmentStation()
			connection["rotation_pending"] = deployed.Complete() && subtle.ConstantTimeCompare([]byte(station.Secret), []byte(deployed.Secret)) != 1
		}
		if opspricing.Default != nil {
			price := opspricing.Default.Status()
			connection["price_checked"] = price.CheckedAt
			connection["price_stale"] = price.Stale
		}
		if key != "" && model.DB != nil && os.Getenv("OPS_CATALOG_SYNC_ENABLED") == "true" {
			rows, err := opscatalog.Current(model.DB.WithContext(c.Request.Context()))
			snapshots := []gin.H{}
			if err != nil {
				connection["read_error"] = true
			}
			for _, r := range rows {
				snapshots = append(snapshots, gin.H{"kind": r.Kind, "items": r.Items, "checked": r.CheckedAt, "http": r.LastStatus, "failed": r.LastError != ""})
			}
			connection["snapshots"] = snapshots
		}
		status["connection"] = connection
		c.JSON(http.StatusOK, status)
	})
	// Root-only: verify the key without sending it upstream or altering any billing binding.
	group.POST("/verify-key", func(c *gin.Context) {
		var in struct {
			Secret string `json:"secret"`
		}
		if common.DecodeJsonStrict(http.MaxBytesReader(c.Writer, c.Request.Body, 2048), &in) != nil || in.Secret == "" {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		matches := subtle.ConstantTimeCompare([]byte(in.Secret), []byte(opsclient.CurrentStation().Secret)) == 1
		c.JSON(http.StatusOK, gin.H{"matches": matches})
	})
	group.POST("/test-station", func(c *gin.Context) {
		if http.NewCrossOriginProtection().Check(c.Request) != nil {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		station := opsclient.CurrentStation()
		connected := station.Complete() && opsclient.ValidateBase(station.URL) == nil && opscatalog.CheckStation(c.Request.Context(), station) == nil
		c.JSON(http.StatusOK, gin.H{"connected": connected})
	})
	group.POST("/station", saveOpsStation)
	group.Use(func(c *gin.Context) {
		if opsbridge.Default == nil {
			c.AbortWithStatusJSON(409, gin.H{"error": "Ops bridge is disabled"})
			return
		}
		c.Next()
	})
	group.POST("/imports/preview", func(c *gin.Context) {
		plan, err := opsbridge.Default.PreviewImport(c.Request.Context(), service.OpsPricingStore{})
		if err != nil {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, plan)
	})
	group.POST("/imports/:id/apply", func(c *gin.Context) {
		var input struct {
			Models    []string `json:"models"`
			Overwrite []string `json:"overwrite_models"`
		}
		if err := common.DecodeJsonStrict(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &input); err != nil {
			c.JSON(400, gin.H{"error": "invalid import selection"})
			return
		}
		if err := opsbridge.Default.ApplyImport(c.Request.Context(), service.OpsPricingStore{}, c.Param("id"), input.Models, input.Overwrite); err != nil {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "applied", "confirmation": "queued"})
	})
	group.POST("/deliveries/:id/retry", func(c *gin.Context) {
		if err := opsbridge.Default.Retry(c.Param("id")); err != nil {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "pending"})
	})
	group.POST("/notifications/refresh", func(c *gin.Context) {
		if err := opsbridge.Default.RefreshNotifications(c.Request.Context()); err != nil {
			c.JSON(503, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "ack_queued"})
	})
	group.POST("/objects/sync", func(c *gin.Context) {
		counts, err := service.SyncOpsObjects(c.Request.Context(), opsbridge.Default)
		if err != nil {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "queued", "counts": counts})
	})
	group.POST("/archive", func(c *gin.Context) {
		count, err := opsbridge.Default.ArchiveDelivered()
		if err != nil {
			c.JSON(503, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"archived": count})
	})
	group.POST("/pricing/sync", func(c *gin.Context) {
		count, err := service.SyncOpsPricing(c.Request.Context(), opsbridge.Default)
		if err != nil {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "queued", "models": count})
	})
}

func saveOpsStation(c *gin.Context) {
	if c.ContentType() != "application/json" || http.NewCrossOriginProtection().Check(c.Request) != nil {
		c.AbortWithStatus(403)
		return
	}
	var in opsclient.Station
	if common.DecodeJsonStrict(http.MaxBytesReader(c.Writer, c.Request.Body, 4096), &in) != nil || in.Revision == "" || len(in.Revision) > 64 {
		c.AbortWithStatus(400)
		return
	}
	binding, _ := common.Marshal(gin.H{"url": in.URL, "gateway": in.Gateway, "revision": in.Revision})
	if middleware.RequireSecurityProof(c, service.VerificationOperation{Scope: service.VerificationScopeStationWrite, Context: binding}) == nil {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 9*time.Second)
	defer cancel()
	err := opsclient.SaveStation(ctx, in, opscatalog.CheckStation)
	code := "saved"
	switch {
	case errors.Is(err, opsclient.ErrStationInvalid):
		code = "invalid"
	case errors.Is(err, opsclient.ErrStationConflict):
		code = "conflict"
	case errors.Is(err, opsclient.ErrStationCheck):
		code = "check_failed"
	case err != nil:
		code = "storage"
	}
	common.SysLog(fmt.Sprintf("TokenOps station update by root %d: %s", c.GetInt("id"), code))
	c.JSON(http.StatusOK, gin.H{"result": code})
}
