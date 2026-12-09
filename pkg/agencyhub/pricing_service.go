package agencyhub

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type rootPricingRequest struct {
	ExpectedRevision     int64                          `json:"expected_revision"`
	DefaultSettlementBPS int                            `json:"default_settlement_bps"`
	DefaultSalesBPS      int                            `json:"default_sales_bps"`
	MinSpreadBPS         int                            `json:"min_spread_bps"`
	SalesCapBPS          int                            `json:"sales_cap_bps"`
	DefaultChildCostBPS  int                            `json:"default_child_cost_bps"`
	ModelOverrides       []agencycontract.ModelOverride `json:"model_overrides"`
	Reason               string                         `json:"reason"`
}
type salesPricingRequest struct {
	MinSpreadBPS        *int  `json:"min_spread_bps"`
	ExpectedRevision    int64 `json:"expected_revision"`
	DefaultSalesBPS     int   `json:"default_sales_bps"`
	DefaultChildCostBPS *int  `json:"default_child_cost_bps"`
	ModelSalesOverrides []struct {
		OriginModelName string `json:"origin_model_name"`
		SalesBPS        *int   `json:"sales_bps"`
	} `json:"model_sales_overrides"`
	ModelChildCostOverrides []struct {
		OriginModelName string `json:"origin_model_name"`
		ChildCostBPS    *int   `json:"child_cost_bps"`
	} `json:"model_child_cost_overrides"`
	Reason string `json:"reason"`
}

func pricingErrorMessage(err error) string {
	if propagation, ok := err.(*childPricingPropagationError); ok {
		return propagation.Error() + " 修改位置：对应代理商 → 价格策略，客户单独定价请到客户管理 → 客户销售系数。"
	}
	var customerErr *customerSalesPolicyError
	var boundaryErr *childCostBoundaryError
	var pathErr *pricingBillingPathError
	if errors.As(err, &pathErr) {
		return pathErr.Error()
	}
	if errors.As(err, &boundaryErr) {
		return boundaryErr.Error()
	}
	if errors.As(err, &customerErr) {
		var coefficientErr *customerSalesCoefficientError
		if errors.As(customerErr.Cause, &coefficientErr) {
			modelName := customerErr.ModelName
			if modelName == "" {
				modelName = "全局默认价格"
			}
			return fmt.Sprintf("客户 %d，模型 %s：客户销售系数当前为 %.4f；平台调整后该代理商成本为 %.4f，最低允许值为 %.4f。请到“客户管理 → 客户销售系数”将该模型调整至至少 %.4f，或先降低本次平台代理商成本。", customerErr.UserID, modelName, float64(coefficientErr.SalesBPS)/10000, float64(coefficientErr.CostBPS)/10000, float64(coefficientErr.MinimumBPS)/10000, float64(coefficientErr.MinimumBPS)/10000)
		}
		return fmt.Sprintf("客户 %d（模型 %s）：%s", customerErr.UserID, customerErr.ModelName, pricingErrorMessage(customerErr.Cause))
	}
	var coefficientErr *agencycontract.PolicyCoefficientError
	if errors.As(err, &coefficientErr) {
		field := map[string]string{
			"default_settlement_bps": "默认代理商成本系数",
			"default_child_cost_bps": "默认下一级代理商成本系数",
			"default_sales_bps":      "默认销售系数",
			"settlement_bps":         "代理商成本系数",
			"child_cost_bps":         "下一级代理商成本系数",
			"sales_bps":              "销售系数",
		}[coefficientErr.Field]
		if field != "" {
			if coefficientErr.OriginModelName != "" {
				field = "模型 " + coefficientErr.OriginModelName + "：" + field
			}
			if coefficientErr.BelowCost {
				return fmt.Sprintf("%s为 %.4f，最低应为 %.4f（代理商成本 %.4f + 最低价差 %.4f）。", field, float64(coefficientErr.ValueBPS)/10000, float64(coefficientErr.MinimumBPS)/10000, float64(coefficientErr.SettlementBPS)/10000, float64(coefficientErr.MinSpreadBPS)/10000)
			}
			return fmt.Sprintf("%s为 %.4f，允许范围为 %.4f 到 %.4f。", field, float64(coefficientErr.ValueBPS)/10000, float64(coefficientErr.MinimumBPS)/10000, float64(coefficientErr.MaximumBPS)/10000)
		}
	}
	message := err.Error()
	if rest, ok := strings.CutPrefix(message, "model "); ok {
		if modelName, matched := strings.CutSuffix(rest, " child cost violates minimum spread"); matched {
			return "模型 " + modelName + "：下一级代理商成本系数必须不低于代理商成本系数与最低价差之和。"
		}
		if modelName, matched := strings.CutSuffix(rest, " child cost coefficient must cover agency cost"); matched {
			return "模型 " + modelName + "：下一级代理商成本系数不能低于代理商成本系数。"
		}
		if modelName, matched := strings.CutSuffix(rest, " sales coefficient must cover agency cost"); matched {
			return "模型 " + modelName + "：销售系数不能低于代理商成本系数。"
		}
		if modelName, matched := strings.CutSuffix(rest, " violates minimum spread"); matched {
			return "模型 " + modelName + "：销售系数必须不低于代理商成本系数与最低价差之和。"
		}
	}
	if strings.HasPrefix(message, "coefficient ") && strings.Contains(message, " is outside ") {
		return "价格系数超出允许范围，请填写 0 到 10 之间的数值，最多保留四位小数。"
	}
	switch {
	case strings.HasPrefix(message, "duplicate platform model price:"):
		return "同一个模型只能配置一条平台价格策略。"
	case strings.Contains(message, "duplicate platform channel cost:"):
		return "同一个模型中的同一渠道只能配置一条平台成本系数。"
	case strings.Contains(message, "invalid platform channel cost"):
		return "渠道成本配置无效，请刷新渠道列表后重新填写。"
	case strings.HasPrefix(message, "duplicate model override:"):
		return "同一个模型只能配置一条销售系数。"
	case message == "default sales coefficient must be at least settlement plus spread":
		return "默认销售系数必须不低于代理商成本系数与最低价差之和。"
	case message == "default child cost coefficient must be at least settlement plus spread":
		return "默认下一级代理商成本系数必须不低于代理商成本系数与最低价差之和；不配置时请留空。"
	case message == "parent child agency cost is not configured; configure it before creating a child agency":
		return "暂时无法创建下级代理商，请先在价格策略中设置下一级代理商成本系数。"
	case strings.HasPrefix(message, "invalid minimum spread:"):
		return "最低价差设置无效，请检查后重试。"
	case strings.HasPrefix(message, "invalid sales cap:"):
		return "销售系数上限设置无效，请检查后重试。"
	case message == "sales coefficient model is not managed by platform pricing":
		return "该模型尚未纳入平台价格策略，请先由超级管理员配置平台价格。"
	default:
		return "价格策略配置不符合要求，请检查成本顺序、销售系数、最低价差和数值范围。"
	}
}

func (a *App) loadAgencyPolicy(agencyID int64) (model.Agency, agencycontract.Policy, error) {
	var agency model.Agency
	if err := a.db.First(&agency, agencyID).Error; err != nil {
		return agency, agencycontract.Policy{}, err
	}
	var row model.AgencyPricePolicyVersion
	if err := a.db.Where("id = ?", agency.CurrentPolicyVersionID).First(&row).Error; err != nil {
		return agency, agencycontract.Policy{}, err
	}
	var policy agencycontract.Policy
	if err := common.Unmarshal([]byte(row.PolicyJSON), &policy); err != nil {
		return agency, agencycontract.Policy{}, err
	}
	policy.Revision = row.Revision
	return agency, policy, nil
}
func (a *App) policyView(agency model.Agency, policy agencycontract.Policy) gin.H {
	childCost := policy.DefaultChildCostBPS
	return gin.H{"agency_id": agency.ID, "revision": policy.Revision, "default_settlement_bps": policy.DefaultSettlementBPS, "default_child_cost_bps": childCost, "default_sales_bps": policy.DefaultSalesBPS, "min_spread_bps": policy.MinSpreadBPS, "sales_cap_bps": policy.SalesCapBPS, "model_overrides": policy.ModelOverrides}
}
func (a *App) ownAgency(c *gin.Context) (model.Agency, agencycontract.Policy, bool) {
	identity := currentIdentity(c)
	if identity == nil || identity.AgencyID == nil {
		respondError(c, http.StatusForbidden, "agency_required", "当前会话没有代理商范围", nil)
		return model.Agency{}, agencycontract.Policy{}, false
	}
	agency, policy, err := a.loadAgencyPolicy(*identity.AgencyID)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", err.Error(), nil)
		return model.Agency{}, agencycontract.Policy{}, false
	}
	return agency, policy, true
}
func (a *App) getOwnPricing(c *gin.Context) {
	agency, policy, ok := a.ownAgency(c)
	if ok {
		respondOK(c, a.policyView(agency, policy))
	}
}
func (a *App) getRootPricing(c *gin.Context) {
	id, err := parseID(c.Param("id"))
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_id", "无效的代理商ID", nil)
		return
	}
	agency, policy, err := a.loadAgencyPolicy(id)
	if err != nil {
		respondError(c, http.StatusNotFound, "not_found", "代理商或价格不存在", nil)
		return
	}
	respondOK(c, a.policyView(agency, policy))
}

func (a *App) getOwnModelSales(c *gin.Context) {
	agency, policy, ok := a.ownAgency(c)
	if ok {
		a.respondModelSales(c, agency, policy, false)
	}
}

func (a *App) getRootModelSales(c *gin.Context) {
	id, err := parseID(c.Param("id"))
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_id", "无效的代理商", nil)
		return
	}
	agency, policy, err := a.loadAgencyPolicy(id)
	if err != nil {
		respondError(c, http.StatusNotFound, "not_found", "代理商或价格策略不存在", nil)
		return
	}
	a.respondModelSales(c, agency, policy, true)
}

func (a *App) respondModelSales(c *gin.Context, agency model.Agency, policy agencycontract.Policy, includeChannels bool) {
	platform, err := model.LoadAgencyPlatformPolicy(a.db)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取平台价格策略失败", nil)
		return
	}
	rows, err := loadLiveModelChannels(a.db)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取实时模型与渠道失败", nil)
		return
	}
	publicModels := make(map[string]struct{})
	for _, row := range publicLiveModelChannels(rows) {
		publicModels[row.Model] = struct{}{}
	}
	effective, err := a.effectiveAgencyPolicy(agency, policy)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "invalid_pricing", "代理商价格策略无效", nil)
		return
	}
	overrides := make(map[string]*int, len(policy.ModelOverrides))
	childOverrides := make(map[string]*int, len(policy.ModelOverrides))
	salesSources := make(map[string]string, len(policy.ModelOverrides))
	childSources := make(map[string]string, len(policy.ModelOverrides))
	for _, override := range policy.ModelOverrides {
		salesSources[override.OriginModelName] = override.SalesSource
		childSources[override.OriginModelName] = override.ChildCostSource
		if override.SalesBPS != nil && override.SalesSource != agencycontract.PriceSourceDefault && override.SalesSource != agencycontract.PriceSourceInherited {
			value := *override.SalesBPS
			overrides[override.OriginModelName] = &value
		}
		if override.ChildCostBPS != nil && override.ChildCostSource != agencycontract.PriceSourceDefault && override.ChildCostSource != agencycontract.PriceSourceInherited {
			value := *override.ChildCostBPS
			childOverrides[override.OriginModelName] = &value
		}
	}
	items := make([]gin.H, 0, len(platform.ModelPrices))
	platformModelNames := make([]string, 0, len(platform.ModelPrices))
	for _, price := range platform.ModelPrices {
		platformModelNames = append(platformModelNames, price.OriginModelName)
	}
	// Provider names only decorate the matrix, so a metadata read failure must
	// never block an agency from reading its sales coefficients.
	modelVendors, vendorErr := model.ResolveModelVendors(a.db, platformModelNames)
	if vendorErr != nil {
		common.SysLog("agency hub model sales: resolve model vendors failed: " + vendorErr.Error())
		modelVendors = nil
	}
	// Channel identity is platform-only. Ordinary agencies price public models
	// without seeing which physical upstream routes currently serve them.
	var modelChannels map[string][]gin.H
	if includeChannels {
		modelChannels = liveModelChannelSummary(rows)
	}
	for _, price := range platform.ModelPrices {
		_, hasPublicAbility := publicModels[price.OriginModelName]
		// Historical prices remain stored for settlement and future reactivation,
		// but are not offers when no enabled public channel serves the model.
		if !price.IsPricingConfirmed() || !hasPublicAbility {
			continue
		}
		resolved, resolveErr := agencycontract.Resolve(effective, price.OriginModelName)
		if resolveErr != nil {
			respondError(c, http.StatusInternalServerError, "invalid_pricing", "代理商价格策略无效", nil)
			return
		}
		sales := resolved.SalesBPS
		override := overrides[price.OriginModelName]
		if override != nil {
			sales = *override
		}
		// A platform policy no longer supplies a default for an agency's own
		// children. A blank value is intentional and requires the agency to set
		// its child cost before creating a new level.
		childCost := resolvedChildCost(effective, price.OriginModelName, 0)
		item := gin.H{
			"origin_model_name":          price.OriginModelName,
			"agency_cost_bps":            resolved.SettlementBPS,
			"child_cost_bps":             childCost,
			"platform_default_sales_bps": price.DefaultSalesBPS,
			"sales_bps":                  sales,
			"override_sales_bps":         override,
			"sales_source":               salesSources[price.OriginModelName],
			"child_cost_source":          childSources[price.OriginModelName],
			"override_child_cost_bps":    childOverrides[price.OriginModelName],
			"default_child_cost_bps":     effective.DefaultChildCostBPS,
		}
		if includeChannels {
			channels := modelChannels[price.OriginModelName]
			if channels == nil {
				channels = []gin.H{}
			}
			item["channels"] = channels
		}
		if vendor, ok := modelVendors[price.OriginModelName]; ok {
			item["vendor_name"] = vendor.Name
			item["vendor_icon"] = vendor.Icon
		}
		items = append(items, item)
	}
	respondOK(c, gin.H{"agency_id": agency.ID, "agency_name": agency.DisplayName, "revision": policy.Revision, "platform_revision": platform.Revision, "min_spread_bps": effective.MinSpreadBPS, "default_sales_bps": effective.DefaultSalesBPS, "default_child_cost_bps": effective.DefaultChildCostBPS, "items": items})
}

func (a *App) getOwnPricingHistory(c *gin.Context) {
	identity := currentIdentity(c)
	if identity == nil || identity.AgencyID == nil {
		respondError(c, http.StatusForbidden, "agency_required", "当前会话没有代理商范围", nil)
		return
	}
	a.getPricingHistory(c, *identity.AgencyID)
}

func (a *App) getRootPricingHistory(c *gin.Context) {
	id, err := parseID(c.Param("id"))
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_id", "无效的代理商ID", nil)
		return
	}
	a.getPricingHistory(c, id)
}

func (a *App) getPricingHistory(c *gin.Context, agencyID int64) {
	var agency model.Agency
	if err := a.db.Select("id").First(&agency, agencyID).Error; err != nil {
		respondError(c, http.StatusNotFound, "not_found", "代理商不存在", nil)
		return
	}
	limit := 50
	if value := strings.TrimSpace(c.Query("limit")); value != "" {
		if parsed, parseErr := strconv.Atoi(value); parseErr == nil && parsed > 0 && parsed <= 200 {
			limit = parsed
		}
	}
	var rows []model.AgencyPricePolicyVersion
	if err := a.db.Where("agency_id = ?", agencyID).Order("revision DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取价格历史失败", nil)
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		var policy agencycontract.Policy
		if err := common.Unmarshal([]byte(row.PolicyJSON), &policy); err != nil {
			respondError(c, http.StatusInternalServerError, "invalid_policy", "价格历史数据损坏", nil)
			return
		}
		policy.Revision = row.Revision
		items = append(items, gin.H{
			"policy_version_id": row.ID,
			"revision":          row.Revision,
			"policy":            policy,
			"policy_hash":       row.PolicyHash,
			"created_by_type":   row.CreatedByType,
			"created_by_id":     row.CreatedByID,
			"reason":            row.Reason,
			"created_at_ms":     row.CreatedAtMS,
		})
	}
	respondOK(c, gin.H{"items": items})
}

func (a *App) listPublicModels(c *gin.Context) {
	query := strings.ToLower(strings.TrimSpace(c.Query("q")))
	limit := 200
	if value := strings.TrimSpace(c.Query("limit")); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}
	rows, err := loadLiveModelChannels(a.db)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取模型列表失败", nil)
		return
	}
	platform, err := model.LoadAgencyPlatformPolicy(a.db)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取平台价格策略失败", nil)
		return
	}
	seen := make(map[string]struct{}, len(rows))
	models := make([]string, 0, len(rows))
	for _, row := range publicLiveModelChannels(rows) {
		if !agencycontract.ModelPricingConfirmed(platform, row.Model) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(row.Model), query) {
			continue
		}
		if _, exists := seen[row.Model]; exists {
			continue
		}
		seen[row.Model] = struct{}{}
		models = append(models, row.Model)
	}
	sort.Strings(models)
	if len(models) > limit {
		models = models[:limit]
	}
	vendors, vendorErr := model.ResolveModelVendors(a.db, models)
	if vendorErr != nil {
		common.SysLog("agency hub public model catalog: resolve model vendors failed: " + vendorErr.Error())
		vendors = nil
	}
	catalog := make([]gin.H, 0, len(models))
	for _, name := range models {
		item := gin.H{"model": name}
		if vendor, ok := vendors[name]; ok {
			item["vendor_name"] = vendor.Name
			item["vendor_icon"] = vendor.Icon
		}
		catalog = append(catalog, item)
	}
	respondOK(c, gin.H{"items": models, "catalog": catalog, "count": len(models)})
}

func (a *App) previewRootPricing(c *gin.Context) {
	var request rootPricingRequest
	if err := common.DecodeJsonStrict(c.Request.Body, &request); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "请求格式错误", nil)
		return
	}
	policy := agencycontract.Policy{Revision: request.ExpectedRevision, DefaultSettlementBPS: request.DefaultSettlementBPS, DefaultChildCostBPS: request.DefaultChildCostBPS, DefaultSalesBPS: request.DefaultSalesBPS, MinSpreadBPS: request.MinSpreadBPS, SalesCapBPS: request.SalesCapBPS, ModelOverrides: request.ModelOverrides}
	if policy.SalesCapBPS == 0 {
		policy.SalesCapBPS = a.config.SalesCapBPS
	}
	if err := agencycontract.ValidatePolicy(policy); err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	preview, err := pricePreview(policy)
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	respondOK(c, preview)
}
func pricePreview(policy agencycontract.Policy) (gin.H, error) {
	if err := agencycontract.ValidatePolicy(policy); err != nil {
		return nil, err
	}
	standard := int64(10000)
	resolved := agencycontract.ResolvedPolicy{SalesBPS: policy.DefaultSalesBPS, SettlementBPS: policy.DefaultSettlementBPS}
	// A preview has no funding allocation. Show theoretical commission, not
	// a fabricated paid allocation which can exceed discounted customer cost.
	result, err := agencycontract.Calculate(standard, resolved, 0, true)
	if err != nil {
		return nil, err
	}
	models := make([]gin.H, 0, len(policy.ModelOverrides))
	for _, override := range policy.ModelOverrides {
		modelPolicy := resolved
		if override.SalesBPS != nil {
			modelPolicy.SalesBPS = *override.SalesBPS
		}
		if override.SettlementBPS != nil {
			modelPolicy.SettlementBPS = *override.SettlementBPS
		}
		modelResult, err := agencycontract.Calculate(standard, modelPolicy, 0, true)
		if err != nil {
			return nil, err
		}
		models = append(models, gin.H{"origin_model_name": override.OriginModelName, "customer_quota": modelResult.ChargedQuota, "settlement_quota": modelResult.SettlementCostQuota, "commission_quota": modelResult.TheoreticalCommissionQuota, "sales_bps": modelPolicy.SalesBPS, "settlement_bps": modelPolicy.SettlementBPS})
	}
	return gin.H{"standard_quota": standard, "customer_quota": result.ChargedQuota, "settlement_quota": result.SettlementCostQuota, "commission_quota": result.TheoreticalCommissionQuota, "sales_bps": resolved.SalesBPS, "settlement_bps": resolved.SettlementBPS, "model_previews": models}, nil
}

func (a *App) previewSalesPricing(c *gin.Context) {
	agency, policy, ok := a.ownAgency(c)
	if !ok {
		return
	}
	_ = agency
	var request salesPricingRequest
	if err := common.DecodeJsonStrict(c.Request.Body, &request); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "请求格式错误", nil)
		return
	}
	candidate, err := a.mergePublishedSalesPolicy(policy, request)
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	if err := agencycontract.ValidatePolicy(candidate); err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	effective, err := a.effectiveAgencyPolicy(agency, candidate)
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	preview, err := pricePreview(effective)
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	respondOK(c, preview)
}

func (a *App) previewRootSalesPricing(c *gin.Context) {
	a.handleRootSalesPricing(c, false)
}

func (a *App) publishRootSalesPricing(c *gin.Context) {
	a.handleRootSalesPricing(c, true)
}

func (a *App) handleRootSalesPricing(c *gin.Context, publish bool) {
	id, err := parseID(c.Param("id"))
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_id", "无效的代理商", nil)
		return
	}
	_, old, err := a.loadAgencyPolicy(id)
	if err != nil {
		respondError(c, http.StatusNotFound, "not_found", "代理商或价格策略不存在", nil)
		return
	}
	var request salesPricingRequest
	if err = common.DecodeJsonStrict(c.Request.Body, &request); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "请求格式错误", nil)
		return
	}
	candidate, err := a.mergePublishedSalesPolicy(old, request)
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	if publish {
		if request.MinSpreadBPS != nil {
			candidate.MinSpreadBPS = *request.MinSpreadBPS
		}
		_ = a.publishPolicy(c, id, request.ExpectedRevision, candidate, request.Reason, ActorTypeRoot, request.DefaultChildCostBPS != nil || len(request.ModelChildCostOverrides) > 0)
		return
	}
	agency, _, loadErr := a.loadAgencyPolicy(id)
	if loadErr != nil {
		respondError(c, http.StatusNotFound, "not_found", "代理商或价格策略不存在", nil)
		return
	}
	effective, err := a.effectiveAgencyPolicy(agency, candidate)
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	preview, err := pricePreview(effective)
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	respondOK(c, preview)
}
func (a *App) publishRootPricing(c *gin.Context) {
	id, err := parseID(c.Param("id"))
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_id", "无效的代理商ID", nil)
		return
	}
	var request rootPricingRequest
	if err = common.DecodeJsonStrict(c.Request.Body, &request); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "请求格式错误", nil)
		return
	}
	policy := agencycontract.Policy{DefaultSettlementBPS: request.DefaultSettlementBPS, DefaultChildCostBPS: request.DefaultChildCostBPS, DefaultSalesBPS: request.DefaultSalesBPS, MinSpreadBPS: request.MinSpreadBPS, SalesCapBPS: request.SalesCapBPS, ModelOverrides: request.ModelOverrides}
	if policy.SalesCapBPS == 0 {
		policy.SalesCapBPS = a.config.SalesCapBPS
	}
	if err = a.publishPolicy(c, id, request.ExpectedRevision, policy, request.Reason, ActorTypeRoot, true, true); err != nil {
		return
	}
}
func (a *App) publishSalesPricing(c *gin.Context) {
	agency, old, ok := a.ownAgency(c)
	if !ok {
		return
	}
	var request salesPricingRequest
	if err := common.DecodeJsonStrict(c.Request.Body, &request); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "请求格式错误", nil)
		return
	}
	if request.MinSpreadBPS != nil {
		respondError(c, http.StatusForbidden, "spread_read_only", "最低价差只能由平台管理员设置", nil)
		return
	}
	candidate, err := a.mergePublishedSalesPolicy(old, request)
	if err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return
	}
	identity := currentIdentity(c)
	actorType := ActorTypeOperator
	if identity != nil && identity.ActorType == ActorTypeRoot {
		// Root may publish the sales half while explicitly acting within an
		// agency. Preserve the real actor in the immutable policy history.
		actorType = ActorTypeRoot
	}
	_ = a.publishPolicy(c, agency.ID, request.ExpectedRevision, candidate, request.Reason, actorType, request.DefaultChildCostBPS != nil || len(request.ModelChildCostOverrides) > 0)
}

func (a *App) effectivePolicy(policy agencycontract.Policy) (agencycontract.Policy, error) {
	platform, err := model.LoadAgencyPlatformPolicy(a.db)
	if err != nil {
		return agencycontract.Policy{}, err
	}
	return agencycontract.ApplyPlatformPolicy(policy, platform)
}

// effectiveAgencyPolicy applies platform-owned procurement prices only to
// root agencies. Child agencies carry their inherited cost policy in their
// own revision and must never be overwritten by the platform boundary.
func (a *App) effectiveAgencyPolicy(agency model.Agency, policy agencycontract.Policy) (agencycontract.Policy, error) {
	if agency.ParentAgencyID != nil {
		platform, err := model.LoadAgencyPlatformPolicy(a.db)
		if err != nil {
			return agencycontract.Policy{}, err
		}
		policy = agencycontract.ConfirmedModelPolicy(policy, platform)
		if err := agencycontract.ValidatePolicy(policy); err != nil {
			return agencycontract.Policy{}, err
		}
		return policy, nil
	}
	platform, err := model.LoadAgencyPlatformPolicy(a.db)
	if err != nil {
		return agencycontract.Policy{}, err
	}
	return agencycontract.ApplyPlatformPolicyForAgency(policy, platform, agency.ID)
}

func (a *App) mergePublishedSalesPolicy(base agencycontract.Policy, request salesPricingRequest) (agencycontract.Policy, error) {
	platform, err := model.LoadAgencyPlatformPolicy(a.db)
	if err != nil {
		return agencycontract.Policy{}, err
	}
	if len(platform.ModelPrices) == 0 {
		return mergeSalesPolicy(base, request)
	}

	platformModels := make(map[string]struct{}, len(platform.ModelPrices))
	for _, price := range platform.ModelPrices {
		if !price.IsPricingConfirmed() {
			continue
		}
		key, keyErr := agencycontract.ModelKey(price.OriginModelName)
		if keyErr != nil {
			return agencycontract.Policy{}, keyErr
		}
		platformModels[key] = struct{}{}
	}

	candidate := base
	if candidate.DefaultSalesBPS != request.DefaultSalesBPS {
		candidate.SalesSource = agencycontract.PriceSourceManual
	}
	candidate.DefaultSalesBPS = request.DefaultSalesBPS
	if request.DefaultChildCostBPS != nil {
		if candidate.DefaultChildCostBPS != *request.DefaultChildCostBPS {
			candidate.ChildCostSource = agencycontract.PriceSourceManual
			if *request.DefaultChildCostBPS == 0 {
				candidate.ChildCostSource = ""
			}
		}
		candidate.DefaultChildCostBPS = *request.DefaultChildCostBPS
	}
	candidate.ModelOverrides = make([]agencycontract.ModelOverride, 0, len(base.ModelOverrides)+len(request.ModelSalesOverrides))
	positions := make(map[string]int, len(base.ModelOverrides)+len(request.ModelSalesOverrides))
	for _, override := range base.ModelOverrides {
		key, keyErr := agencycontract.ModelKey(override.OriginModelName)
		if keyErr != nil {
			return agencycontract.Policy{}, keyErr
		}
		copy := override
		if copy.SettlementBPS == nil && copy.ChildCostBPS == nil && copy.SalesBPS == nil {
			continue
		}
		positions[key] = len(candidate.ModelOverrides)
		candidate.ModelOverrides = append(candidate.ModelOverrides, copy)
	}
	for _, override := range request.ModelSalesOverrides {
		key, keyErr := agencycontract.ModelKey(override.OriginModelName)
		if keyErr != nil {
			return agencycontract.Policy{}, keyErr
		}
		if _, managed := platformModels[key]; !managed {
			return agencycontract.Policy{}, errors.New("sales coefficient model is not managed by platform pricing")
		}
		if position, exists := positions[key]; exists {
			current := &candidate.ModelOverrides[position]
			updateManualCoefficient(&current.SalesBPS, &current.SalesSource, override.SalesBPS)
			continue
		}
		if override.SalesBPS != nil {
			positions[key] = len(candidate.ModelOverrides)
			candidate.ModelOverrides = append(candidate.ModelOverrides, agencycontract.ModelOverride{OriginModelName: override.OriginModelName, SalesBPS: override.SalesBPS, SalesSource: agencycontract.PriceSourceManual})
		}
	}
	for _, override := range request.ModelChildCostOverrides {
		key, keyErr := agencycontract.ModelKey(override.OriginModelName)
		if keyErr != nil {
			return agencycontract.Policy{}, keyErr
		}
		if _, managed := platformModels[key]; !managed {
			return agencycontract.Policy{}, errors.New("sales coefficient model is not managed by platform pricing")
		}
		if position, exists := positions[key]; exists {
			current := &candidate.ModelOverrides[position]
			updateManualCoefficient(&current.ChildCostBPS, &current.ChildCostSource, override.ChildCostBPS)
		} else if override.ChildCostBPS != nil {
			positions[key] = len(candidate.ModelOverrides)
			candidate.ModelOverrides = append(candidate.ModelOverrides, agencycontract.ModelOverride{OriginModelName: override.OriginModelName, ChildCostBPS: override.ChildCostBPS, ChildCostSource: agencycontract.PriceSourceManual})
		}
	}
	return candidate, nil
}

func mergeSalesPolicy(base agencycontract.Policy, request salesPricingRequest) (agencycontract.Policy, error) {
	candidate := base
	if candidate.DefaultSalesBPS != request.DefaultSalesBPS {
		candidate.SalesSource = agencycontract.PriceSourceManual
	}
	candidate.DefaultSalesBPS = request.DefaultSalesBPS
	if request.DefaultChildCostBPS != nil {
		if candidate.DefaultChildCostBPS != *request.DefaultChildCostBPS {
			candidate.ChildCostSource = agencycontract.PriceSourceManual
			if *request.DefaultChildCostBPS == 0 {
				candidate.ChildCostSource = ""
			}
		}
		candidate.DefaultChildCostBPS = *request.DefaultChildCostBPS
	}
	byKey := make(map[string]agencycontract.ModelOverride, len(base.ModelOverrides)+len(request.ModelSalesOverrides))
	order := make([]string, 0, len(base.ModelOverrides)+len(request.ModelSalesOverrides))
	remember := func(key string) {
		if _, exists := byKey[key]; !exists {
			order = append(order, key)
		}
	}
	for _, override := range base.ModelOverrides {
		key, err := agencycontract.ModelKey(override.OriginModelName)
		if err != nil {
			return agencycontract.Policy{}, err
		}
		remember(key)
		byKey[key] = override
	}
	for _, override := range request.ModelSalesOverrides {
		key, err := agencycontract.ModelKey(override.OriginModelName)
		if err != nil {
			return agencycontract.Policy{}, err
		}
		remember(key)
		current := byKey[key]
		if current.OriginModelName == "" {
			current.OriginModelName = override.OriginModelName
		}
		updateManualCoefficient(&current.SalesBPS, &current.SalesSource, override.SalesBPS)
		byKey[key] = current
	}
	for _, override := range request.ModelChildCostOverrides {
		key, err := agencycontract.ModelKey(override.OriginModelName)
		if err != nil {
			return agencycontract.Policy{}, err
		}
		remember(key)
		current := byKey[key]
		if current.OriginModelName == "" {
			current.OriginModelName = override.OriginModelName
		}
		updateManualCoefficient(&current.ChildCostBPS, &current.ChildCostSource, override.ChildCostBPS)
		byKey[key] = current
	}
	candidate.ModelOverrides = make([]agencycontract.ModelOverride, 0, len(byKey))
	for _, key := range order {
		override := byKey[key]
		if override.SettlementBPS == nil && override.ChildCostBPS == nil && override.SalesBPS == nil {
			continue
		}
		candidate.ModelOverrides = append(candidate.ModelOverrides, override)
	}
	return candidate, nil
}

// Re-submitting an unchanged amount must not convert an automatic price to a manual one.
func updateManualCoefficient(current **int, source *string, requested *int) {
	if (*current == nil && requested == nil) || (*current != nil && requested != nil && **current == *requested) {
		return
	}
	*current = requested
	*source = ""
	if requested != nil {
		*source = agencycontract.PriceSourceManual
	}
}

func (a *App) publishPolicy(c *gin.Context, agencyID, expectedRevision int64, policy agencycontract.Policy, reason, actorType string, syncChildren bool, editRootCosts ...bool) error {
	reason = strings.TrimSpace(reason)
	if len(reason) > 2000 {
		respondError(c, http.StatusUnprocessableEntity, "invalid_reason", "价格调整原因不能超过2000字节", nil)
		return errors.New("pricing reason too long")
	}
	if expectedRevision <= 0 {
		respondError(c, http.StatusUnprocessableEntity, "expected_revision_required", "必须提供当前价格版本", nil)
		return errors.New("expected revision required")
	}
	if err := agencycontract.ValidatePolicy(policy); err != nil {
		respondError(c, http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err), nil)
		return err
	}
	var targetAgency model.Agency
	if err := a.db.First(&targetAgency, agencyID).Error; err != nil {
		respondError(c, http.StatusNotFound, "not_found", "代理商不存在", nil)
		return err
	}
	rootCostEdit := len(editRootCosts) > 0 && editRootCosts[0] && targetAgency.ParentAgencyID == nil && actorType == ActorTypeRoot
	identity := currentIdentity(c)
	if identity == nil {
		respondError(c, http.StatusUnauthorized, "unauthorized", "请先登录", nil)
		return errors.New("unauthorized")
	}
	now := time.Now().UnixMilli()
	var row model.AgencyPricePolicyVersion
	err := model.AgencyOpsTransaction(a.db, func(tx *gorm.DB) error {
		if rootCostEdit {
			// Match global publication's lock order before updating its overlay.
			var agencies []model.Agency
			if err := model.AgencyLockForUpdate(tx).Order("id ASC").Find(&agencies).Error; err != nil {
				return err
			}
		}
		// Serialize with parent publication and child creation in parent-first order.
		if targetAgency.ParentAgencyID != nil {
			var parent model.Agency
			if err := model.AgencyLockForUpdate(tx).First(&parent, *targetAgency.ParentAgencyID).Error; err != nil {
				return err
			}
			if err := validateChildPolicyTx(tx, parent.ID, policy); err != nil {
				return err
			}
		}
		var agency model.Agency
		if err := model.AgencyLockForUpdate(tx).First(&agency, agencyID).Error; err != nil {
			return err
		}
		if agency.Status != AgencyStatusActive {
			return errors.New("agency is disabled")
		}
		if agency.PriceRevision != expectedRevision {
			return agencycontract.ErrPolicyRevision
		}
		var currentVersion model.AgencyPricePolicyVersion
		if err := tx.Where("id = ? AND agency_id = ?", agency.CurrentPolicyVersionID, agency.ID).First(&currentVersion).Error; err != nil {
			return err
		}
		_, previousPolicies, previousPlatform, err := loadPricingBillingPathsTx(tx)
		if err != nil {
			return err
		}
		if rootCostEdit {
			if err := publishRootAgencyCostsTx(tx, identity, agency.ID, policy, previousPlatform, reason); err != nil {
				return err
			}
		}
		effective, err := (&App{db: tx}).effectiveAgencyPolicy(agency, policy)
		if err != nil {
			return &childPricingPropagationError{AgencyPath: agency.DisplayName, Cause: err}
		}
		policy = effective
		if err := validateCustomerSalesPolicyTx(tx, agency.ID, policy); err != nil {
			return &childPricingPropagationError{AgencyPath: agency.DisplayName, Cause: err}
		}
		{
			if err := a.syncDirectChildPoliciesTx(tx, c, identity, agency, policy, reason, actorType); err != nil {
				return err
			}
		}
		policy.Revision = agency.PriceRevision + 1
		var previousPolicy agencycontract.Policy
		if err := common.Unmarshal([]byte(currentVersion.PolicyJSON), &previousPolicy); err != nil {
			return err
		}
		policy = preservePendingModelOverrides(policy, previousPolicy, previousPlatform)
		encoded, err := common.Marshal(policy)
		if err != nil {
			return err
		}
		hash, err := agencycontract.CanonicalHash(policy)
		if err != nil {
			return err
		}
		row = model.AgencyPricePolicyVersion{AgencyID: agencyID, Revision: policy.Revision, PolicyJSON: string(encoded), PolicyHash: hash, CreatedByType: actorType, CreatedByID: identity.ActorID, Reason: reason, CreatedAtMS: now}
		if err = tx.Create(&row).Error; err != nil {
			return err
		}
		if err = a.writePolicyItems(tx, row.ID, policy); err != nil {
			return err
		}
		result := tx.Model(&agency).Where("id = ? AND price_revision = ?", agencyID, agency.PriceRevision).Updates(map[string]any{"current_policy_version_id": row.ID, "price_revision": policy.Revision, "version": agency.Version + 1, "updated_at": now / 1000})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return agencycontract.ErrPolicyRevision
		}
		if err := validatePricingBillingPathsTx(tx, previousPolicies, previousPlatform); err != nil {
			return err
		}
		return recordAuditTx(tx, c, identity, "pricing.publish", "agency", stringID(agencyID), reason,
			map[string]any{"revision": agency.PriceRevision},
			map[string]any{"revision": policy.Revision, "policy_version_id": row.ID})
	})
	if err != nil {
		status := http.StatusInternalServerError
		code := "publish_failed"
		if errors.Is(err, agencycontract.ErrPolicyRevision) {
			status = http.StatusConflict
			code = "price_revision_conflict"
		} else if _, ok := err.(*childPricingPropagationError); ok {
			status = http.StatusConflict
			code = "child_pricing_conflict"
		}
		respondError(c, status, code, pricingErrorMessage(err), nil)
		return err
	}
	respondOK(c, gin.H{"policy_version_id": row.ID, "revision": policy.Revision, "committed_at_ms": now})
	return nil
}

func childCostOverride(policy agencycontract.Policy, modelName string) *int {
	for _, override := range policy.ModelOverrides {
		if override.OriginModelName == modelName && override.ChildCostBPS != nil {
			value := *override.ChildCostBPS
			return &value
		}
	}
	return nil
}

func resolvedChildCost(policy agencycontract.Policy, modelName string, fallback int) int {
	if override := childCostOverride(policy, modelName); override != nil {
		return *override
	}
	if policy.DefaultChildCostBPS != 0 {
		return policy.DefaultChildCostBPS
	}
	return 0
}
