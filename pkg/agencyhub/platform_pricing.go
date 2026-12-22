package agencyhub

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type platformPricingPublishRequest struct {
	ExpectedRevision int64                               `json:"expected_revision"`
	ModelPrices      []agencycontract.PlatformModelPrice `json:"model_prices"`
	Reason           string                              `json:"reason"`
}

type liveModelChannel struct {
	Model       string
	Group       string
	ChannelID   int
	ChannelName string
}

type platformPricingAgencyPolicy struct {
	AgencyID       int64
	ParentAgencyID *int64
	DisplayName    string
	PolicyJSON     string
}

type platformPricingConflictError struct {
	Conflicts []string
}

func (e *platformPricingConflictError) Error() string {
	return strings.Join(e.Conflicts, "；")
}

func validatePlatformPricingCustomerSales(db *gorm.DB, policy agencycontract.PlatformPolicy) ([]string, error) {
	_, conflicts, err := platformPricingCandidates(db, policy)
	return conflicts, err
}

func platformPricingCandidates(db *gorm.DB, policy agencycontract.PlatformPolicy) (map[int64]agencycontract.Policy, []string, error) {
	var activePolicies []platformPricingAgencyPolicy
	if err := db.Table((model.Agency{}).TableName() + " AS agency").
		Select("agency.id AS agency_id, agency.parent_agency_id, agency.display_name, version.policy_json").
		Joins("JOIN " + (model.AgencyPricePolicyVersion{}).TableName() + " AS version ON version.id = agency.current_policy_version_id AND version.agency_id = agency.id").
		Scan(&activePolicies).Error; err != nil {
		return nil, nil, err
	}
	candidates := make(map[int64]agencycontract.Policy, len(activePolicies))
	paths := make(map[int64]string, len(activePolicies))
	pending := append([]platformPricingAgencyPolicy(nil), activePolicies...)
	conflicts := make([]string, 0)
	for depth := 0; len(pending) > 0 && depth <= maxAgencyDepth; depth++ {
		next := make([]platformPricingAgencyPolicy, 0)
		for _, row := range pending {
			if row.ParentAgencyID != nil {
				if _, ready := candidates[*row.ParentAgencyID]; !ready {
					next = append(next, row)
					continue
				}
			}
			var agencyPolicy agencycontract.Policy
			if err := common.Unmarshal([]byte(row.PolicyJSON), &agencyPolicy); err != nil {
				return nil, nil, fmt.Errorf("代理商价格策略数据异常：%s", row.DisplayName)
			}
			path := row.DisplayName
			var validationErr error
			effectivePolicy := agencyPolicy
			if row.ParentAgencyID == nil {
				effectivePolicy, validationErr = agencycontract.ApplyPlatformPolicyForAgency(agencyPolicy, policy, row.AgencyID)
			} else {
				path = paths[*row.ParentAgencyID] + " → " + row.DisplayName
				effectivePolicy, _, validationErr = synchronizeChildCostPolicy(candidates[*row.ParentAgencyID], agencycontract.ConfirmedModelPolicy(agencyPolicy, policy))
			}
			if validationErr == nil {
				validationErr = validateCustomerSalesForPlatformTx(db, row.AgencyID, effectivePolicy, policy)
			}
			if validationErr != nil {
				conflicts = append(conflicts, path+"："+pricingErrorMessage(validationErr)+" 修改位置：对应代理商 → 价格策略 / 客户管理 → 客户销售系数。")
				return nil, conflicts, nil
			}
			candidates[row.AgencyID] = effectivePolicy
			paths[row.AgencyID] = path
		}
		pending = next
	}
	if len(pending) > 0 {
		return nil, nil, errors.New("代理商层级存在循环、缺失上级或超过最大深度")
	}
	return candidates, conflicts, nil
}

type PlatformPricingCatalogChannel struct {
	ChannelID       int    `json:"channel_id"`
	ChannelName     string `json:"channel_name"`
	Available       bool   `json:"available"`
	PlatformCostBPS *int   `json:"platform_cost_bps"`
}

type PlatformPricingCatalogRow struct {
	// VendorName and VendorIcon mirror the model square provider so the
	// pricing matrix filters by the vendor an agency actually resells.
	VendorName      string                          `json:"vendor_name,omitempty"`
	VendorIcon      string                          `json:"vendor_icon,omitempty"`
	OriginModelName string                          `json:"origin_model_name"`
	ChannelNames    []string                        `json:"channel_names"`
	ChannelCosts    []PlatformPricingCatalogChannel `json:"channel_costs"`
	// PlatformCostBPS is a read-only legacy fallback for a policy published
	// before per-channel platform costs were introduced.
	PlatformCostBPS     *int  `json:"platform_cost_bps"`
	AgencyCostBPS       *int  `json:"agency_cost_bps"`
	ChildCostBPS        *int  `json:"child_cost_bps"`
	DefaultSalesBPS     *int  `json:"default_sales_bps"`
	PricingConfirmed    *bool `json:"pricing_confirmed"`
	AgencyCostConfirmed *bool `json:"agency_cost_confirmed"`
}

// PlatformPricingCatalog is the current, read-only view of the pricing
// policy combined with live model/channel abilities. Both the agency hub and
// internal integrations use it so they cannot drift apart.
type PlatformPricingCatalog struct {
	Revision      int64                       `json:"revision"`
	Items         []PlatformPricingCatalogRow `json:"items"`
	RefreshedAtMS int64                       `json:"refreshed_at_ms"`
}

func loadLiveModelChannels(db *gorm.DB) ([]liveModelChannel, error) {
	var rows []liveModelChannel
	err := db.Table("abilities").
		Select("abilities.*, channels.name AS channel_name").
		Joins("JOIN channels ON channels.id = abilities.channel_id").
		Where("abilities.enabled = ? AND channels.status = ?", true, common.ChannelStatusEnabled).
		Order("abilities.model ASC, channels.name ASC, abilities.channel_id ASC").
		Scan(&rows).Error
	return rows, err
}

// publicLiveModelChannels drops abilities that only route platform-internal
// traffic, so mock upstreams never reach agency or customer catalogs.
func publicLiveModelChannels(rows []liveModelChannel) []liveModelChannel {
	live := make([]liveModelChannel, 0, len(rows))
	for _, row := range rows {
		if ratio_setting.IsInternalGroup(row.Group) || isCustomMockChannel(row.ChannelName) {
			continue
		}
		live = append(live, row)
	}
	return live
}

func isCustomMockChannel(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(name, "mock") || strings.HasPrefix(name, "model-mock")
}

// internalChannelIDs lists channels whose enabled abilities all belong to
// internal routing groups. Costs published for them must stay hidden even if
// they were configured while the channel was still public.
func internalChannelIDs(rows []liveModelChannel) map[int]struct{} {
	internal := make(map[int]struct{})
	public := make(map[int]struct{})
	for _, row := range rows {
		if isCustomMockChannel(row.ChannelName) {
			internal[row.ChannelID] = struct{}{}
			continue
		}
		if ratio_setting.IsInternalGroup(row.Group) {
			internal[row.ChannelID] = struct{}{}
			continue
		}
		public[row.ChannelID] = struct{}{}
	}
	for channelID := range public {
		delete(internal, channelID)
	}
	return internal
}

// publicChannelCosts keeps only the configured costs that belong to channels
// reachable through a public routing group.
func publicChannelCosts(costs []agencycontract.PlatformChannelCost, internalChannels map[int]struct{}) []agencycontract.PlatformChannelCost {
	public := make([]agencycontract.PlatformChannelCost, 0, len(costs))
	for _, cost := range costs {
		if _, internal := internalChannels[cost.ChannelID]; internal {
			continue
		}
		public = append(public, cost)
	}
	return public
}

// liveModelChannelSummary groups the enabled channels that route each model
// through a public group. Channels that only serve internal routing groups
// stay hidden, so an agency can filter its pricing table by the same channel
// names the platform catalog shows.
func liveModelChannelSummary(rows []liveModelChannel) map[string][]gin.H {
	summary := make(map[string][]gin.H)
	seen := make(map[string]map[int]struct{})
	for _, row := range publicLiveModelChannels(rows) {
		channels := seen[row.Model]
		if channels == nil {
			channels = make(map[int]struct{})
			seen[row.Model] = channels
		}
		if _, exists := channels[row.ChannelID]; exists {
			continue
		}
		channels[row.ChannelID] = struct{}{}
		summary[row.Model] = append(summary[row.Model], gin.H{"channel_id": row.ChannelID, "channel_name": row.ChannelName})
	}
	return summary
}

// priceVisibleToAgencies hides a configured price only when every one of its
// channels is internal and no public ability routes the model. Configured
// prices without channel costs stay visible for backward compatibility.
func priceVisibleToAgencies(price agencycontract.PlatformModelPrice, hasPublicAbility bool, internalChannels map[int]struct{}) bool {
	if hasPublicAbility || len(price.ChannelCosts) == 0 {
		return true
	}
	return len(publicChannelCosts(price.ChannelCosts, internalChannels)) > 0
}

func LoadPlatformPricingCatalog(db *gorm.DB) (*PlatformPricingCatalog, error) {
	policy, err := model.LoadAgencyPlatformPolicy(db)
	if err != nil {
		return nil, err
	}
	rows, err := loadLiveModelChannels(db)
	if err != nil {
		return nil, err
	}
	live := publicLiveModelChannels(rows)
	internalChannels := internalChannelIDs(rows)
	configured := make(map[string]agencycontract.PlatformModelPrice, len(policy.ModelPrices))
	publicModels := make(map[string]struct{}, len(live))
	publicChannels := make(map[int]struct{}, len(live))
	for _, item := range live {
		publicModels[item.Model] = struct{}{}
		publicChannels[item.ChannelID] = struct{}{}
	}
	for _, price := range policy.ModelPrices {
		configured[price.OriginModelName] = price
	}
	channelIDs := make([]int, 0)
	seenChannels := make(map[int]struct{})
	for _, price := range configured {
		for _, cost := range publicChannelCosts(price.ChannelCosts, internalChannels) {
			if _, seen := seenChannels[cost.ChannelID]; seen {
				continue
			}
			seenChannels[cost.ChannelID] = struct{}{}
			channelIDs = append(channelIDs, cost.ChannelID)
		}
	}
	type channelIdentity struct {
		ID   int
		Name string
	}
	channelNames := make(map[int]string)
	if len(channelIDs) > 0 {
		var identities []channelIdentity
		if err := db.Table("channels").Select("id, name").Where("id IN ?", channelIDs).Scan(&identities).Error; err != nil {
			return nil, err
		}
		for _, identity := range identities {
			channelNames[identity.ID] = identity.Name
			if isCustomMockChannel(identity.Name) {
				internalChannels[identity.ID] = struct{}{}
			}
		}
	}
	byModel := make(map[string]*PlatformPricingCatalogRow)
	order := make([]string, 0)
	for _, item := range live {
		row := byModel[item.Model]
		if row == nil {
			pending := false
			row = &PlatformPricingCatalogRow{OriginModelName: item.Model, ChannelNames: []string{}, ChannelCosts: []PlatformPricingCatalogChannel{}, PricingConfirmed: &pending, AgencyCostConfirmed: &pending}
			if price, ok := configured[item.Model]; ok {
				agencyCost, defaultSales := price.AgencyCostBPS, price.DefaultSalesBPS
				row.AgencyCostBPS, row.DefaultSalesBPS = &agencyCost, &defaultSales
				row.PricingConfirmed, row.AgencyCostConfirmed = price.PricingConfirmed, price.AgencyCostConfirmed
				if len(price.ChannelCosts) == 0 {
					legacyCost := price.PlatformCostBPS
					row.PlatformCostBPS = &legacyCost
				}
			}
			byModel[item.Model] = row
			order = append(order, item.Model)
		}
		if containsCatalogChannel(row.ChannelCosts, item.ChannelID) {
			continue
		}
		var channelCost *int
		if price, configuredNow := configured[item.Model]; configuredNow {
			channelCost = configuredChannelCost(price, item.ChannelID)
		}
		row.ChannelNames = append(row.ChannelNames, item.ChannelName)
		row.ChannelCosts = append(row.ChannelCosts, PlatformPricingCatalogChannel{ChannelID: item.ChannelID, ChannelName: item.ChannelName, Available: true, PlatformCostBPS: channelCost})
	}
	// Keep a configured row visible even if its channel was disabled after publication.
	for name, price := range configured {
		row := byModel[name]
		_, hasPublicAbility := publicModels[name]
		if !priceVisibleToAgencies(price, hasPublicAbility, internalChannels) {
			// A model priced only through internal channels must not reappear
			// in any outward facing catalog.
			continue
		}
		publicCosts := publicChannelCosts(price.ChannelCosts, internalChannels)
		if row == nil {
			agencyCost, defaultSales := price.AgencyCostBPS, price.DefaultSalesBPS
			row = &PlatformPricingCatalogRow{OriginModelName: name, ChannelNames: []string{}, ChannelCosts: []PlatformPricingCatalogChannel{}, AgencyCostBPS: &agencyCost, DefaultSalesBPS: &defaultSales, PricingConfirmed: price.PricingConfirmed, AgencyCostConfirmed: price.AgencyCostConfirmed}
			if len(price.ChannelCosts) == 0 {
				legacyCost := price.PlatformCostBPS
				row.PlatformCostBPS = &legacyCost
			}
			byModel[name] = row
			order = append(order, name)
		}
		for _, cost := range publicCosts {
			if containsCatalogChannel(row.ChannelCosts, cost.ChannelID) {
				continue
			}
			// The channel is still public but now serves another model. Keeping
			// its old association would show a fake unavailable channel after a
			// model rename or route migration.
			if _, remapped := publicChannels[cost.ChannelID]; remapped {
				continue
			}
			costBPS := cost.PlatformCostBPS
			name := channelNames[cost.ChannelID]
			if name == "" {
				name = fmt.Sprintf("#%d", cost.ChannelID)
			}
			row.ChannelCosts = append(row.ChannelCosts, PlatformPricingCatalogChannel{ChannelID: cost.ChannelID, ChannelName: name, Available: false, PlatformCostBPS: &costBPS})
		}
	}
	sort.Strings(order)
	// Provider names only decorate the matrix, so a metadata read failure must
	// never take the pricing catalog down.
	vendors, vendorErr := model.ResolveModelVendors(db, order)
	if vendorErr != nil {
		common.SysLog("agency hub pricing: resolve model vendors failed: " + vendorErr.Error())
		vendors = nil
	}
	items := make([]PlatformPricingCatalogRow, 0, len(order))
	for _, name := range order {
		row := byModel[name]
		if row.AgencyCostConfirmed != nil && !*row.AgencyCostConfirmed {
			row.AgencyCostBPS = nil
		}
		if row.PricingConfirmed != nil && !*row.PricingConfirmed && len(row.ChannelCosts) == 0 {
			row.PlatformCostBPS = nil
		}
		if vendor, ok := vendors[name]; ok {
			byModel[name].VendorName = vendor.Name
			byModel[name].VendorIcon = vendor.Icon
		}
		items = append(items, *byModel[name])
	}
	return &PlatformPricingCatalog{Revision: policy.Revision, Items: items, RefreshedAtMS: time.Now().UnixMilli()}, nil
}

func (a *App) getPlatformPricing(c *gin.Context) {
	catalog, err := LoadPlatformPricingCatalog(a.db)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取平台价格策略失败", nil)
		return
	}
	respondOK(c, catalog)
}

func containsCatalogChannel(costs []PlatformPricingCatalogChannel, channelID int) bool {
	for _, cost := range costs {
		if cost.ChannelID == channelID {
			return true
		}
	}
	return false
}

func configuredChannelCost(price agencycontract.PlatformModelPrice, channelID int) *int {
	if len(price.ChannelCosts) == 0 {
		if price.PricingConfirmed != nil && !*price.PricingConfirmed {
			return nil
		}
		cost := price.PlatformCostBPS
		return &cost
	}
	for _, cost := range price.ChannelCosts {
		if cost.ChannelID == channelID {
			configured := cost.PlatformCostBPS
			return &configured
		}
	}
	return nil
}

func (a *App) publishPlatformPricing(c *gin.Context) {
	var request platformPricingPublishRequest
	if err := common.DecodeJsonStrict(c.Request.Body, &request); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "请求格式错误", nil)
		return
	}
	previous, err := model.LoadAgencyPlatformPolicy(a.db)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "database_error", "读取当前平台价格策略失败", nil)
		return
	}
	// Native editors cannot turn a suggested price into a direct charge, or
	// silently remove a price managed by OPS when editing another model.
	managed := make(map[string]int)
	for _, price := range previous.ModelPrices {
		if price.DirectRetailBPS != 0 {
			managed[price.OriginModelName] = price.DirectRetailBPS
		}
	}
	for i := range request.ModelPrices {
		row := &request.ModelPrices[i]
		row.DirectRetailBPS = managed[row.OriginModelName]
		if row.DirectRetailBPS != 0 && (row.DefaultSalesBPS != row.DirectRetailBPS || !row.IsPricingConfirmed()) {
			continue
		}
		delete(managed, row.OriginModelName)
	}
	if len(managed) > 0 {
		respondError(c, http.StatusConflict, "retail_strategy_managed", "该模型已由运营平台管理零售价，请先在定价策略中调整。", nil)
		return
	}
	// Native publications replace global defaults but retain negotiated costs.
	policy := agencycontract.PlatformPolicy{ModelPrices: request.ModelPrices, RootAgencyCosts: previous.RootAgencyCosts, DirectCustomers: previous.DirectCustomers}
	revision, err := a.publishPlatformPolicy(c, currentIdentity(c), request.ExpectedRevision, policy, request.Reason)
	if err != nil {
		var validation *platformPricingValidationError
		var conflict *platformPricingConflictError
		switch {
		case errors.As(err, &validation):
			respondError(c, validation.Status, validation.Code, validation.Message, nil)
		case errors.As(err, &conflict):
			respondError(c, http.StatusConflict, "agency_sales_below_cost", "以下代理商的价格策略不符合要求，请先调整："+conflict.Error(), nil)
		case errors.Is(err, agencycontract.ErrPolicyRevision):
			respondError(c, http.StatusConflict, "price_revision_conflict", "平台价格策略已更新，请刷新后重试", nil)
		default:
			respondError(c, http.StatusInternalServerError, "publish_failed", "发布平台价格策略失败", nil)
		}
		return
	}
	respondOK(c, gin.H{"revision": revision, "committed_at_ms": time.Now().UnixMilli()})
}

type platformPricingValidationError struct {
	Status  int
	Code    string
	Message string
}

func (e *platformPricingValidationError) Error() string { return e.Message }

// A native root-cost publication updates the same tenant-owned overlay OPS
// manages. Its surrounding transaction publishes the agency and descendants.
func publishRootAgencyCostsTx(tx *gorm.DB, identity *Identity, agencyID int64, agencyPolicy agencycontract.Policy, platform agencycontract.PlatformPolicy, reason string) error {
	costs := make([]agencycontract.RootAgencyCost, 0, len(platform.RootAgencyCosts)+1)
	for _, cost := range platform.RootAgencyCosts {
		if cost.AgencyID != agencyID {
			costs = append(costs, cost)
		}
	}
	costs = append(costs, agencycontract.RootAgencyCost{AgencyID: agencyID, OriginModelName: "*", SettlementBPS: agencyPolicy.DefaultSettlementBPS})
	for _, override := range agencyPolicy.ModelOverrides {
		if override.SettlementBPS != nil {
			costs = append(costs, agencycontract.RootAgencyCost{AgencyID: agencyID, OriginModelName: override.OriginModelName, SettlementBPS: *override.SettlementBPS})
		}
	}
	platform.RootAgencyCosts = costs
	if err := agencycontract.ValidatePlatformPolicy(platform); err != nil {
		return &childPricingPropagationError{AgencyPath: stringID(agencyID), Cause: err}
	}
	expected := platform.Revision
	platform.Revision++
	encoded, err := common.Marshal(platform)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(encoded)
	now := time.Now().UnixMilli()
	version := model.AgencyPlatformPriceVersion{Revision: platform.Revision, PolicyJSON: string(encoded),
		PolicyHash: hex.EncodeToString(digest[:]), CreatedByID: identity.ActorID, Reason: reason, CreatedAtMS: now}
	if err := tx.Create(&version).Error; err != nil {
		return err
	}
	if expected == 0 {
		if err := tx.Create(&model.AgencyPlatformPriceState{ID: 1, Revision: platform.Revision, CurrentVersionID: version.ID, UpdatedAtMS: now}).Error; err != nil {
			return err
		}
	} else {
		result := tx.Model(&model.AgencyPlatformPriceState{}).Where("id = ? AND revision = ?", 1, expected).
			Updates(map[string]any{"revision": platform.Revision, "current_version_id": version.ID, "updated_at_ms": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return agencycontract.ErrPolicyRevision
		}
	}
	return recordAuditTx(tx, nil, identity, "pricing.platform.root_cost", "agency", stringID(agencyID), reason,
		gin.H{"platform_revision": expected}, gin.H{"platform_revision": platform.Revision})
}

// Both native and OPS publications use the same catalog, customer-floor,
// descendant propagation and immutable-version transaction.
func (a *App) publishPlatformPolicy(c *gin.Context, identity *Identity, expected int64, policy agencycontract.PlatformPolicy, reason string) (int64, error) {
	reason = strings.TrimSpace(reason)
	if len(reason) > 2000 {
		return 0, &platformPricingValidationError{http.StatusUnprocessableEntity, "invalid_reason", "价格调整原因不能超过2000字节"}
	}
	if err := agencycontract.ValidatePlatformPolicy(policy); err != nil {
		return 0, &platformPricingValidationError{http.StatusUnprocessableEntity, "invalid_pricing", pricingErrorMessage(err)}
	}
	previousPolicy, err := model.LoadAgencyPlatformPolicy(a.db)
	if err != nil {
		return 0, err
	}
	rows, err := loadLiveModelChannels(a.db)
	if err != nil {
		return 0, err
	}
	live := publicLiveModelChannels(rows)
	internalChannels := internalChannelIDs(rows)
	liveModels := make(map[string]struct{}, len(live))
	liveChannels := make(map[string]map[int]struct{}, len(live))
	for _, item := range live {
		liveModels[item.Model] = struct{}{}
		if liveChannels[item.Model] == nil {
			liveChannels[item.Model] = make(map[int]struct{})
		}
		liveChannels[item.Model][item.ChannelID] = struct{}{}
	}
	previousModels := make(map[string]struct{}, len(previousPolicy.ModelPrices))
	previousChannelCosts := make(map[string]map[int]struct{}, len(previousPolicy.ModelPrices))
	for _, price := range previousPolicy.ModelPrices {
		previousModels[price.OriginModelName] = struct{}{}
		for _, cost := range price.ChannelCosts {
			if previousChannelCosts[price.OriginModelName] == nil {
				previousChannelCosts[price.OriginModelName] = make(map[int]struct{})
			}
			previousChannelCosts[price.OriginModelName][cost.ChannelID] = struct{}{}
		}
	}
	for _, price := range policy.ModelPrices {
		_, liveNow := liveModels[price.OriginModelName]
		_, configuredBefore := previousModels[price.OriginModelName]
		if !liveNow && !configuredBefore {
			return 0, &platformPricingValidationError{http.StatusConflict, "model_unavailable", "模型已不在启用渠道中，请刷新后重试：" + price.OriginModelName}
		}
		if len(price.ChannelCosts) == 0 {
			continue
		}
		for _, cost := range price.ChannelCosts {
			if _, internal := internalChannels[cost.ChannelID]; internal {
				return 0, &platformPricingValidationError{http.StatusConflict, "channel_unavailable", "渠道已不属于该模型或当前不可用，请刷新后重试。"}
			}
			_, liveNow := liveChannels[price.OriginModelName][cost.ChannelID]
			_, configuredBefore := previousChannelCosts[price.OriginModelName][cost.ChannelID]
			if liveNow || configuredBefore {
				continue
			}
			return 0, &platformPricingValidationError{http.StatusConflict, "channel_unavailable", "渠道已不属于该模型或当前不可用，请刷新后重试。"}
		}
		if active := liveChannels[price.OriginModelName]; len(active) > 0 && price.IsPricingConfirmed() {
			configured := make(map[int]struct{}, len(price.ChannelCosts))
			for _, cost := range price.ChannelCosts {
				configured[cost.ChannelID] = struct{}{}
			}
			for channelID := range active {
				if _, ok := configured[channelID]; !ok {
					return 0, &platformPricingValidationError{http.StatusUnprocessableEntity, "channel_cost_required", "已配置的模型必须为每个启用渠道填写平台成本系数。"}
				}
			}
		}
	}
	conflicts, err := validatePlatformPricingCustomerSales(a.db, policy)
	if err != nil {
		return 0, err
	}
	if len(conflicts) > 0 {
		return 0, &platformPricingConflictError{Conflicts: conflicts}
	}
	now := time.Now().UnixMilli()
	err = a.db.Transaction(func(tx *gorm.DB) error {
		// Customer price changes lock their agency first. Taking the same locks
		// here serializes the final validation with concurrent customer updates.
		var agencies []model.Agency
		if lockErr := model.AgencyLockForUpdate(tx).Order("id ASC").Find(&agencies).Error; lockErr != nil {
			return lockErr
		}
		_, previousPolicies, previousPlatform, err := loadPricingBillingPathsTx(tx)
		if err != nil {
			return err
		}
		candidates, transactionConflicts, validationErr := platformPricingCandidates(tx, policy)
		if validationErr != nil {
			return validationErr
		}
		if len(transactionConflicts) > 0 {
			return &platformPricingConflictError{Conflicts: transactionConflicts}
		}
		var state model.AgencyPlatformPriceState
		findErr := tx.First(&state, 1).Error
		if errors.Is(findErr, gorm.ErrRecordNotFound) {
			if expected != 0 {
				return agencycontract.ErrPolicyRevision
			}
			state = model.AgencyPlatformPriceState{ID: 1}
		} else if findErr != nil {
			return findErr
		} else if state.Revision != expected {
			return agencycontract.ErrPolicyRevision
		}
		policy.Revision = expected + 1
		encoded, marshalErr := common.Marshal(policy)
		if marshalErr != nil {
			return marshalErr
		}
		digest := sha256.Sum256(encoded)
		version := model.AgencyPlatformPriceVersion{Revision: policy.Revision, PolicyJSON: string(encoded), PolicyHash: hex.EncodeToString(digest[:]), CreatedByID: identity.ActorID, Reason: reason, CreatedAtMS: now}
		if createErr := tx.Create(&version).Error; createErr != nil {
			return createErr
		}
		if state.Revision == 0 {
			state.Revision, state.CurrentVersionID, state.UpdatedAtMS = policy.Revision, version.ID, now
			if createErr := tx.Create(&state).Error; createErr != nil {
				return createErr
			}
		} else {
			result := tx.Model(&state).Where("id = ? AND revision = ?", state.ID, expected).Updates(map[string]any{"revision": policy.Revision, "current_version_id": version.ID, "updated_at_ms": now})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return agencycontract.ErrPolicyRevision
			}
		}
		for _, agency := range agencies {
			candidate, exists := candidates[agency.ID]
			if !exists {
				return errors.New("代理商价格策略缺失")
			}
			var current model.AgencyPricePolicyVersion
			if err := tx.First(&current, agency.CurrentPolicyVersionID).Error; err != nil {
				return err
			}
			var stored agencycontract.Policy
			if err := common.Unmarshal([]byte(current.PolicyJSON), &stored); err != nil {
				return err
			}
			candidate = preservePendingModelOverrides(candidate, stored, policy)
			if reflect.DeepEqual(candidate, stored) {
				continue
			}
			candidate.Revision = agency.PriceRevision + 1
			encoded, err := common.Marshal(candidate)
			if err != nil {
				return err
			}
			hash, err := agencycontract.CanonicalHash(candidate)
			if err != nil {
				return err
			}
			row := model.AgencyPricePolicyVersion{AgencyID: agency.ID, Revision: candidate.Revision, PolicyJSON: string(encoded), PolicyHash: hash, CreatedByType: ActorTypeRoot, CreatedByID: identity.ActorID, Reason: reason, CreatedAtMS: now}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			if err := a.writePolicyItems(tx, row.ID, candidate); err != nil {
				return err
			}
			result := tx.Model(&agency).Where("id = ? AND price_revision = ?", agency.ID, agency.PriceRevision).Updates(map[string]any{"current_policy_version_id": row.ID, "price_revision": candidate.Revision, "version": agency.Version + 1, "updated_at": now / 1000})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return agencycontract.ErrPolicyRevision
			}
			if err := recordAuditTx(tx, c, identity, "pricing.inherited_cost.sync", "agency", stringID(agency.ID), reason, gin.H{"revision": agency.PriceRevision}, gin.H{"revision": candidate.Revision, "platform_revision": policy.Revision}); err != nil {
				return err
			}
		}
		if err := validatePricingBillingPathsTx(tx, previousPolicies, previousPlatform); err != nil {
			return &platformPricingConflictError{Conflicts: []string{pricingErrorMessage(err)}}
		}
		return recordAuditTx(tx, c, identity, "pricing.platform.publish", "platform_pricing", "current", reason, gin.H{"revision": expected}, gin.H{"revision": policy.Revision, "model_count": len(policy.ModelPrices)})
	})
	return policy.Revision, err
}
