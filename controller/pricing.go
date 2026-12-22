package controller

import (
	"maps"
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/opspricing"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

func filterPricingByUsableGroups(pricing []model.Pricing, usableGroup map[string]string) []model.Pricing {
	if len(pricing) == 0 {
		return pricing
	}
	if len(usableGroup) == 0 {
		return []model.Pricing{}
	}

	filtered := make([]model.Pricing, 0, len(pricing))
	for _, item := range pricing {
		groups := visibleModelGroups(item.EnableGroup, usableGroup)
		if len(groups) == 0 {
			continue
		}
		item.EnableGroup = groups
		filtered = append(filtered, item)
	}
	return filtered
}

// visibleModelGroups keeps only the routing groups the caller may select. A
// model routed through the "all" wildcard is visible in every usable group,
// while internal routing groups never leave the backend.
func visibleModelGroups(enableGroups []string, usableGroup map[string]string) []string {
	if common.StringsContains(enableGroups, "all") {
		groups := make([]string, 0, len(usableGroup))
		for group := range usableGroup {
			if ratio_setting.IsInternalGroup(group) {
				continue
			}
			groups = append(groups, group)
		}
		slices.Sort(groups)
		return groups
	}
	groups := make([]string, 0, len(enableGroups))
	for _, group := range enableGroups {
		if ratio_setting.IsInternalGroup(group) {
			continue
		}
		if _, ok := usableGroup[group]; !ok {
			continue
		}
		groups = append(groups, group)
	}
	return groups
}

func GetPricing(c *gin.Context) {
	// This endpoint can include customer-specific prices. Never allow an HTTP
	// cache/CDN to serve one customer's policy to another viewer.
	c.Header("Cache-Control", "private, no-store")
	c.Header("Vary", "Cookie, Authorization, New-Api-User")
	pricing := model.GetPricing()
	userId, exists := c.Get("id")
	usableGroup := map[string]string{}
	groupRatio := map[string]float64{}
	maps.Copy(groupRatio, ratio_setting.GetGroupRatioCopy())
	var group string
	if exists {
		user, err := model.GetUserCache(userId.(int))
		if err == nil {
			group = user.Group
			for g := range groupRatio {
				ratio, ok := ratio_setting.GetGroupGroupRatio(group, g)
				if ok {
					groupRatio[g] = ratio
				}
			}
		}
	}

	usableGroup = service.GetUserUsableGroups(group)
	pricing = filterPricingByUsableGroups(pricing, usableGroup)
	var pricingData any = pricing
	pricingScope := "standard"
	var retailGroupRatios map[string]float64
	if exists {
		modelNames := make([]string, len(pricing))
		for i, item := range pricing {
			modelNames[i] = item.ModelName
		}
		sales, err := service.AgencyCustomerSales(c.GetInt("id"), modelNames)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "pricing is unavailable"})
			return
		}
		if sales != nil {
			type customerPricing struct {
				model.Pricing
				SalesBPS int `json:"sales_bps"`
			}
			// Do not edit GetPricing's shared cached slice, expressions or provider
			// price matrices; only attach the customer sales coefficient.
			customerPrices := make([]customerPricing, len(pricing))
			for i, item := range pricing {
				customerPrices[i] = customerPricing{Pricing: item, SalesBPS: sales[item.ModelName]}
			}
			pricingData, pricingScope = customerPrices, "agency"
		} else if retail, err := service.DirectRetailPrices(c.GetInt("id"), ""); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "pricing is unavailable"})
			return
		} else if len(retail) > 0 {
			// Like HandleGroupRatio, retain special agreements and free groups.
			// All other groups use the published retail rate, without stacking.
			retailGroupRatios = make(map[string]float64)
			for name := range usableGroup {
				if ratio_setting.IsInternalGroup(name) {
					continue
				}
				if ratio, special := ratio_setting.GetGroupGroupRatio(group, name); special {
					retailGroupRatios[name] = ratio
				} else if ratio, ok := groupRatio[name]; ok && ratio == 0 {
					retailGroupRatios[name] = 0
				}
			}
			type retailPricing struct {
				model.Pricing
				RetailBPS int `json:"retail_bps,omitempty"`
			}
			visible := make([]retailPricing, len(pricing))
			for i, item := range pricing {
				visible[i] = retailPricing{Pricing: item, RetailBPS: retail[item.ModelName]}
			}
			pricingData = visible
		}
	}
	// check groupRatio contains usableGroup
	for group := range ratio_setting.GetGroupRatioCopy() {
		if _, ok := usableGroup[group]; !ok {
			delete(groupRatio, group)
		}
	}

	response := gin.H{
		"success":            true,
		"data":               pricingData,
		"pricing_scope":      pricingScope,
		"vendors":            model.GetVendors(),
		"group_ratio":        groupRatio,
		"usable_group":       usableGroup,
		"supported_endpoint": model.GetSupportedEndpointMap(),
		"auto_groups":        service.GetUserAutoGroup(group),
		"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
	}
	if len(retailGroupRatios) > 0 {
		response["retail_group_ratio"] = retailGroupRatios
	}
	if reader := opspricing.Default; reader != nil {
		// A separate display projection keeps existing API consumers (including
		// the OPS catalog collector) on the unchanged local pricing contract.
		response["list_price_data"] = reader.Display(pricing, operation_setting.USDExchangeRate, common.QuotaPerUnit)
		response["list_price_status"] = reader.Status()
	}
	c.JSON(200, response)
}

func ResetModelRatio(c *gin.Context) {
	defaultStr := ratio_setting.DefaultModelRatio2JSONString()
	err := model.UpdateOption("ModelRatio", defaultStr)
	if err != nil {
		c.JSON(200, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	err = ratio_setting.UpdateModelRatioByJSONString(defaultStr)
	if err != nil {
		c.JSON(200, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	c.JSON(200, gin.H{
		"success": true,
		"message": "重置模型倍率成功",
	})
}
