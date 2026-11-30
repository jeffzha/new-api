package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
)

// SetAPIKeyInfoRouter also supports an independently deployed metadata listener.
func SetAPIKeyInfoRouter(router *gin.Engine) {
	apiKeyRouter := router.Group("/v1/api-key")
	apiKeyRouter.Use(middleware.RouteTag("relay"), middleware.DisableCache(), middleware.AuthSessionRateLimit("api-key-info"), middleware.TokenAuth())
	apiKeyRouter.GET("/info", controller.APIKeyInfo)
}
