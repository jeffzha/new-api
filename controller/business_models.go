package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/relaykit/dto"
	businessapi "github.com/QuantumNous/new-api/service/businessapi"
	"github.com/QuantumNous/new-api/service/modelmarketplace"
	"github.com/gin-gonic/gin"
)

const pricingVersionHeader = "X-Pricing-Version"

type businessModel struct {
	RetailPricing *modelmarketplace.Retail `json:"retail_pricing,omitempty"`
	dto.OpenAIModels
	DisplayName string              `json:"display_name"`
	ModelType   string              `json:"model_type"`
	Pricing     businessapi.Pricing `json:"pricing"`
}

func writeBusinessModels(c *gin.Context, models []dto.OpenAIModels) {
	names := make([]string, 0, len(models))
	for _, item := range models {
		names = append(names, item.Id)
	}
	prices, err := businessapi.PlatformPricing(names)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"type": "server_error", "code": "pricing_unavailable", "message": "Platform pricing is temporarily unavailable"}})
		return
	}
	withRetail := c.GetHeader(pricingVersionHeader) == "1.12"
	c.Writer.Header().Add("Vary", pricingVersionHeader)
	items := make([]businessModel, 0, len(models))
	for _, item := range models {
		// The current catalog has no separate display-name field. Keep the
		// documented ID fallback, rather than presenting a description as a name.
		items = append(items, businessModel{OpenAIModels: item, DisplayName: item.Id, ModelType: businessapi.ModelType(item.Id, item.SupportedEndpointTypes), Pricing: prices[item.Id]})
		if withRetail {
			row := &items[len(items)-1]
			row.RetailPricing = publicRetail(modelmarketplace.Price{}, row.Pricing, row.ModelType, false)
		}
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, gin.H{"success": true, "object": "list", "data": items})
}

// publicRetail uses the public direct quote only. A legacy suggested price is
// not a fallback for an absent or unsupported direct-sale policy.
func publicRetail(p modelmarketplace.Price, local businessapi.Pricing, kind string, withRows bool) *modelmarketplace.Retail {
	version := ""
	if local.Version != nil {
		version = *local.Version
	}
	return p.RetailQuote(kind, local.DirectBPS, "gateway", version, withRows)
}
