// api-key-info exposes only credential metadata using the Gateway's existing
// authentication. It starts no relay, billing, migration or background workers.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/router"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

func main() {
	common.InitEnv()
	common.DebugEnabled = false // Never log credential/cache values.
	logger.SetupLogger()
	if err := i18n.Init(); err != nil {
		log.Fatal("credential metadata translations unavailable")
	}
	ratio_setting.InitRatioSettings()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := model.OpenCNIntegrityOperatorDB(ctx)
	if err != nil {
		log.Fatal("credential metadata database unavailable")
	}
	pool, err := db.DB()
	if err != nil {
		log.Fatal("credential metadata connection pool unavailable")
	}
	defer pool.Close()
	pool.SetMaxOpenConns(8)
	pool.SetMaxIdleConns(2)
	model.DB = db
	if err := common.InitRedisClient(); err != nil {
		log.Fatal("credential metadata cache unavailable")
	}
	if common.RDB != nil {
		defer common.RDB.Close()
	}
	model.InitOptionMap()
	// Keep group authorization aligned with administrator changes without
	// starting Gateway jobs or polling users, balances, tasks or model prices.
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				model.InitOptionMap()
			}
		}
	}()
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	engine.Use(gin.Recovery(), middleware.I18n())
	if err := middleware.ConfigureTrustedProxies(engine); err != nil {
		log.Fatal("credential metadata trusted proxies invalid")
	}
	router.SetAPIKeyInfoRouter(engine)
	engine.GET("/healthz", func(c *gin.Context) {
		check, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		if pool.PingContext(check) != nil || (common.RedisEnabled && common.RDB.Ping(check).Err() != nil) {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Status(http.StatusOK)
	})
	address := os.Getenv("API_KEY_INFO_ADDR")
	if address == "" {
		address = ":3001"
	}
	server := &http.Server{Addr: address, Handler: engine, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
	go func() {
		<-ctx.Done()
		drain, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = server.Shutdown(drain)
	}()
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal("credential metadata listener failed")
	}
}
