package controller

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// APIKeyInfo returns only metadata for the credential authenticated by TokenAuth.
// It deliberately does not accept a token ID or return the token secret.
func APIKeyInfo(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"id":   c.GetInt("token_id"),
			"name": c.GetString("token_name"),
		},
	})
}
