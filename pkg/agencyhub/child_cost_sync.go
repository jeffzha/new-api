package agencyhub

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type childPricingPropagationError struct {
	AgencyPath string
	Cause      error
}

func (e *childPricingPropagationError) Error() string {
	return "代理路径：" + e.AgencyPath + "；价格冲突：" + pricingErrorMessage(e.Cause)
}

func (e *childPricingPropagationError) Unwrap() error { return e.Cause }

type childCostBoundaryError struct {
	ModelName                         string
	Cost, Minimum, ParentCost, Spread int
}

type pricingBillingPathError struct{ message string }

func (e *pricingBillingPathError) Error() string { return e.message }

func (e *childCostBoundaryError) Error() string {
	name := e.ModelName
	if name == "" {
		name = "全局默认价格"
	}
	return fmt.Sprintf("模型 %s：在上级“代理商管理 → 管理下级成本”为该下级设置的“我的成本（系数）”为 %.4f，最低允许 %.4f = 上级“我的成本（系数）” %.4f + 适用最低价差 %.4f。可以低于上级“我的下级渠道价（系数）”单独优惠，但不能低于此成本底线；默认加点 0.0500 不是强制利润。请由上级在“管理下级成本”调整；下级自己的“我的成本（系数）”只读。", name, float64(e.Cost)/10000, float64(e.Minimum)/10000, float64(e.ParentCost)/10000, float64(e.Spread)/10000)
}

// directChildCost resolves the cost a parent charges for one direct child
// model. A zero value means that the parent did not configure that cost.
func directChildCost(policy agencycontract.Policy, modelName string) (int, bool) {
	if override := findModelOverride(policy, modelName); override != nil && override.ChildCostBPS != nil {
		return *override.ChildCostBPS, *override.ChildCostBPS != 0
	}
	return policy.DefaultChildCostBPS, policy.DefaultChildCostBPS != 0
}

// A child quote is a default, not the minimum for a negotiated child price.
func minimumDirectChildCost(parent, child agencycontract.Policy, modelName string) (int, int, error) {
	if modelName == "" {
		return parent.DefaultSettlementBPS + max(parent.MinSpreadBPS, child.MinSpreadBPS), parent.DefaultSettlementBPS, nil
	}
	resolved, err := agencycontract.Resolve(parent, modelName)
	if err != nil {
		return 0, 0, err
	}
	return resolved.SettlementBPS + max(parent.MinSpreadBPS, child.MinSpreadBPS), resolved.SettlementBPS, nil
}

func validateChildBoundary(parent, child agencycontract.Policy) error {
	if child.MinSpreadBPS < parent.MinSpreadBPS {
		return errors.New("child minimum spread cannot be below parent minimum spread")
	}
	spread := max(parent.MinSpreadBPS, child.MinSpreadBPS)
	check := func(name string, cost, parentCost int) error {
		minimum := parentCost + spread
		if cost >= minimum {
			return nil
		}
		return &childCostBoundaryError{ModelName: name, Cost: cost, Minimum: minimum, ParentCost: parentCost, Spread: spread}
	}
	if _, configured := directChildCost(parent, ""); configured {
		if err := check("", child.DefaultSettlementBPS, parent.DefaultSettlementBPS); err != nil {
			return err
		}
	}
	names := make(map[string]struct{})
	for _, policy := range []agencycontract.Policy{parent, child} {
		for _, override := range policy.ModelOverrides {
			names[override.OriginModelName] = struct{}{}
		}
	}
	if len(names) == 0 {
		return nil
	}
	if err := agencycontract.ValidatePolicy(child); err != nil {
		return err
	}
	if err := agencycontract.ValidatePolicy(parent); err != nil {
		return err
	}
	childCosts, parentCosts := indexSettlementCosts(child), indexSettlementCosts(parent)
	orderedNames := make([]string, 0, len(names))
	for name := range names {
		orderedNames = append(orderedNames, name)
	}
	slices.Sort(orderedNames)
	for _, name := range orderedNames {
		if err := check(name, childCosts.cost(name), parentCosts.cost(name)); err != nil {
			return err
		}
	}
	return nil
}

// synchronizeChildCostPolicy copies a parent's direct-child costs into the
// child's settlement boundary. Generated downstream and sales values follow
// the new cost; legacy/explicit values have no source marker and are therefore
// treated as manual values that must never be overwritten.
func synchronizeChildCostPolicy(parent, child agencycontract.Policy) (agencycontract.Policy, bool, error) {
	candidate := child
	candidate.ModelOverrides = append([]agencycontract.ModelOverride(nil), child.ModelOverrides...)
	changed := false
	cap := candidate.SalesCapBPS
	if cap == 0 {
		cap = agencycontract.DefaultSalesCapBPS
	}
	// A populated legacy value without a source marker is treated as an
	// explicit/manual value. Only an empty value or one previously generated
	// by propagation may be changed when the parent publishes again.
	if parent.DefaultChildCostBPS != 0 && (candidate.DefaultSettlementBPS == 0 || candidate.SettlementSource == agencycontract.PriceSourceInherited || candidate.SettlementSource == agencycontract.PriceSourceDefault) && candidate.DefaultSettlementBPS != parent.DefaultChildCostBPS {
		candidate.DefaultSettlementBPS = parent.DefaultChildCostBPS
		candidate.SettlementSource = agencycontract.PriceSourceInherited
		changed = true
	}
	if candidate.DefaultSettlementBPS != 0 {
		if candidate.DefaultChildCostBPS == 0 || candidate.ChildCostSource == agencycontract.PriceSourceDefault || candidate.ChildCostSource == agencycontract.PriceSourceInherited {
			defaultChild := candidate.DefaultSettlementBPS + agencycontract.DefaultChildMarkupBPS
			if defaultChild > cap {
				return agencycontract.Policy{}, false, errors.New("默认下级系数超过价格上限")
			}
			if candidate.DefaultChildCostBPS != defaultChild || candidate.ChildCostSource != agencycontract.PriceSourceDefault {
				candidate.DefaultChildCostBPS = defaultChild
				candidate.ChildCostSource = agencycontract.PriceSourceDefault
				changed = true
			}
		}
		if candidate.DefaultSalesBPS == 0 || candidate.SalesSource == agencycontract.PriceSourceDefault || candidate.SalesSource == agencycontract.PriceSourceInherited {
			defaultSales, err := inheritedSalesBPS(parent.DefaultSalesBPS, candidate.DefaultSettlementBPS, candidate.MinSpreadBPS, candidate.SalesCapBPS)
			if err != nil {
				return agencycontract.Policy{}, false, err
			}
			if candidate.DefaultSalesBPS != defaultSales || candidate.SalesSource != agencycontract.PriceSourceDefault {
				candidate.DefaultSalesBPS = defaultSales
				candidate.SalesSource = agencycontract.PriceSourceDefault
				changed = true
			}
		}
	}

	positions := make(map[string]int, len(candidate.ModelOverrides))
	for index, override := range candidate.ModelOverrides {
		key, err := agencycontract.ModelKey(override.OriginModelName)
		if err != nil {
			return agencycontract.Policy{}, false, err
		}
		positions[key] = index
		afterCost, afterConfigured := directChildCost(parent, override.OriginModelName)
		if !afterConfigured {
			continue
		}
		value := afterCost
		current := &candidate.ModelOverrides[index]
		if current.SettlementBPS == nil || current.SettlementSource == agencycontract.PriceSourceInherited || current.SettlementSource == agencycontract.PriceSourceDefault {
			if current.SettlementBPS != nil && *current.SettlementBPS == value && current.SettlementSource == agencycontract.PriceSourceInherited {
				// Already synchronized.
			} else {
				current.SettlementBPS = &value
				current.SettlementSource = agencycontract.PriceSourceInherited
				changed = true
			}
		}
		effectiveCost := value
		if current.SettlementBPS != nil {
			effectiveCost = *current.SettlementBPS
		}
		if current.ChildCostBPS == nil || current.ChildCostSource == agencycontract.PriceSourceDefault || current.ChildCostSource == agencycontract.PriceSourceInherited {
			defaultChild := effectiveCost + agencycontract.DefaultChildMarkupBPS
			if defaultChild > cap {
				return agencycontract.Policy{}, false, errors.New("默认下级系数超过价格上限")
			}
			if current.ChildCostBPS == nil || *current.ChildCostBPS != defaultChild || current.ChildCostSource != agencycontract.PriceSourceDefault {
				current.ChildCostBPS = &defaultChild
				current.ChildCostSource = agencycontract.PriceSourceDefault
				changed = true
			}
		}
		if current.SalesBPS == nil || current.SalesSource == agencycontract.PriceSourceDefault || current.SalesSource == agencycontract.PriceSourceInherited {
			parentResolved, err := agencycontract.Resolve(parent, override.OriginModelName)
			if err != nil {
				return agencycontract.Policy{}, false, err
			}
			defaultSales, err := inheritedSalesBPS(parentResolved.SalesBPS, effectiveCost, candidate.MinSpreadBPS, candidate.SalesCapBPS)
			if err != nil {
				return agencycontract.Policy{}, false, err
			}
			if current.SalesBPS == nil || *current.SalesBPS != defaultSales || current.SalesSource != agencycontract.PriceSourceDefault {
				current.SalesBPS = &defaultSales
				current.SalesSource = agencycontract.PriceSourceDefault
				changed = true
			}
		}
	}

	for _, override := range parent.ModelOverrides {
		afterCost, afterConfigured := directChildCost(parent, override.OriginModelName)
		if !afterConfigured {
			continue
		}
		key, err := agencycontract.ModelKey(override.OriginModelName)
		if err != nil {
			return agencycontract.Policy{}, false, err
		}
		if _, exists := positions[key]; exists {
			continue
		}
		value := afterCost
		defaultChild := value + agencycontract.DefaultChildMarkupBPS
		if defaultChild > cap {
			return agencycontract.Policy{}, false, errors.New("默认下级系数超过价格上限")
		}
		parentResolved, err := agencycontract.Resolve(parent, override.OriginModelName)
		if err != nil {
			return agencycontract.Policy{}, false, err
		}
		defaultSales, err := inheritedSalesBPS(parentResolved.SalesBPS, value, candidate.MinSpreadBPS, candidate.SalesCapBPS)
		if err != nil {
			return agencycontract.Policy{}, false, err
		}
		candidate.ModelOverrides = append(candidate.ModelOverrides, agencycontract.ModelOverride{OriginModelName: override.OriginModelName, SettlementBPS: &value, ChildCostBPS: &defaultChild, SalesBPS: &defaultSales, SettlementSource: agencycontract.PriceSourceInherited, ChildCostSource: agencycontract.PriceSourceDefault, SalesSource: agencycontract.PriceSourceDefault})
		positions[key] = len(candidate.ModelOverrides) - 1
		changed = true
	}

	if err := agencycontract.ValidatePolicy(candidate); err != nil {
		return agencycontract.Policy{}, false, err
	}
	if err := validateChildBoundary(parent, candidate); err != nil {
		return agencycontract.Policy{}, false, err
	}
	return candidate, changed, nil
}

func (a *App) syncDirectChildPoliciesTx(tx *gorm.DB, c *gin.Context, identity *Identity, parent model.Agency, after agencycontract.Policy, reason, actorType string) error {
	return a.syncChildPoliciesTx(tx, c, identity, parent, after, reason, actorType, parent.DisplayName)
}

func (a *App) syncChildPoliciesTx(tx *gorm.DB, c *gin.Context, identity *Identity, parent model.Agency, after agencycontract.Policy, reason, actorType, parentPath string) error {
	if parent.Depth > maxAgencyDepth {
		return errors.New("agency hierarchy depth limit exceeded")
	}
	var children []model.Agency
	if err := model.AgencyLockForUpdate(tx).Where("parent_agency_id = ?", parent.ID).Order("id ASC").Find(&children).Error; err != nil {
		return err
	}
	for _, child := range children {
		childPath := parentPath + " → " + child.DisplayName
		var current model.AgencyPricePolicyVersion
		if err := tx.Where("id = ? AND agency_id = ?", child.CurrentPolicyVersionID, child.ID).First(&current).Error; err != nil {
			return err
		}
		var childPolicy agencycontract.Policy
		if err := common.Unmarshal([]byte(current.PolicyJSON), &childPolicy); err != nil {
			return &childPricingPropagationError{AgencyPath: childPath, Cause: errors.New("代理商价格策略数据异常")}
		}
		platform, err := model.LoadAgencyPlatformPolicy(tx)
		if err != nil {
			return err
		}
		candidate, changed, err := synchronizeChildCostPolicy(after, agencycontract.ConfirmedModelPolicy(childPolicy, platform))
		if err != nil {
			return &childPricingPropagationError{AgencyPath: childPath, Cause: err}
		}
		if err := validateCustomerSalesForPlatformTx(tx, child.ID, candidate, platform); err != nil {
			return &childPricingPropagationError{AgencyPath: childPath, Cause: err}
		}
		if !changed {
			if err := a.syncChildPoliciesTx(tx, c, identity, child, candidate, reason, actorType, childPath); err != nil {
				return err
			}
			continue
		}
		candidate = preservePendingModelOverrides(candidate, childPolicy, platform)
		candidate.Revision = child.PriceRevision + 1
		encoded, err := common.Marshal(candidate)
		if err != nil {
			return err
		}
		hash, err := agencycontract.CanonicalHash(candidate)
		if err != nil {
			return err
		}
		childReason := "上级代理商同步成本"
		if reason != "" {
			childReason += "：" + reason
		}
		now := time.Now()
		row := model.AgencyPricePolicyVersion{AgencyID: child.ID, Revision: candidate.Revision, PolicyJSON: string(encoded), PolicyHash: hash, CreatedByType: actorType, CreatedByID: identity.ActorID, Reason: childReason, CreatedAtMS: now.UnixMilli()}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		if err := a.writePolicyItems(tx, row.ID, candidate); err != nil {
			return err
		}
		result := tx.Model(&child).Where("id = ? AND price_revision = ?", child.ID, child.PriceRevision).Updates(map[string]any{"current_policy_version_id": row.ID, "price_revision": candidate.Revision, "version": child.Version + 1, "updated_at": now.Unix()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return agencycontract.ErrPolicyRevision
		}
		if err := recordAuditTx(tx, c, identity, "pricing.inherited_cost.sync", "agency", stringID(child.ID), childReason, map[string]any{"revision": childPolicy.Revision}, map[string]any{"revision": candidate.Revision, "policy_version_id": row.ID, "source_agency_id": parent.ID}); err != nil {
			return err
		}
		child.CurrentPolicyVersionID = row.ID
		child.PriceRevision = candidate.Revision
		child.Version++
		if err := a.syncChildPoliciesTx(tx, c, identity, child, agencycontract.ConfirmedModelPolicy(candidate, platform), reason, actorType, childPath); err != nil {
			return err
		}
	}
	return nil
}

// Validate complete billing paths as the gateway uses the largest minimum
// spread on each root-to-customer path, not just the immediate parent edge.
func validatePricingBillingPaths(agencies []model.Agency, policies map[int64]agencycontract.Policy, platform agencycontract.PlatformPolicy) error {
	return validateChangedPricingBillingPaths(agencies, policies, platform, nil, agencycontract.PlatformPolicy{})
}

// A publication resolves every model on many overlapping billing paths. Build
// one index per validated policy, scoped to this transaction and revision.
type settlementIndex struct {
	defaultCost int
	byModel     map[string]int
}

func indexSettlementCosts(policy agencycontract.Policy) settlementIndex {
	costs := settlementIndex{defaultCost: policy.DefaultSettlementBPS, byModel: make(map[string]int, len(policy.ModelOverrides))}
	for _, override := range policy.ModelOverrides {
		if override.SettlementBPS != nil {
			costs.byModel[override.OriginModelName] = *override.SettlementBPS
		}
	}
	return costs
}

func (s settlementIndex) cost(name string) int {
	if cost, ok := s.byModel[name]; ok {
		return cost
	}
	return s.defaultCost
}

type billingPathPrices struct {
	policies map[int64]agencycontract.Policy
	platform agencycontract.PlatformPolicy
	prices   map[int64]settlementIndex
}

func newBillingPathPrices(policies map[int64]agencycontract.Policy, platform agencycontract.PlatformPolicy) *billingPathPrices {
	return &billingPathPrices{policies: policies, platform: platform, prices: make(map[int64]settlementIndex, len(policies))}
}

func (b *billingPathPrices) cost(agency model.Agency, name string) (int, error) {
	if costs, ok := b.prices[agency.ID]; ok {
		return costs.cost(name), nil
	}
	policy := b.policies[agency.ID]
	var err error
	if agency.ParentAgencyID == nil {
		// Applying platform overrides also validates the effective root policy.
		policy, err = agencycontract.ApplyPlatformPolicyForAgency(policy, b.platform, agency.ID)
	} else {
		err = agencycontract.ValidatePolicy(policy)
	}
	if err != nil {
		return 0, err
	}
	costs := indexSettlementCosts(policy)
	b.prices[agency.ID] = costs
	return costs.cost(name), nil
}

func validateChangedPricingBillingPaths(agencies []model.Agency, policies map[int64]agencycontract.Policy, platform agencycontract.PlatformPolicy, previous map[int64]agencycontract.Policy, previousPlatform agencycontract.PlatformPolicy) error {
	confirmedBefore := make(map[string]bool, len(previousPlatform.ModelPrices))
	for _, price := range previousPlatform.ModelPrices {
		confirmedBefore[price.OriginModelName] = price.IsPricingConfirmed()
	}
	for _, price := range platform.ModelPrices {
		if price.IsPricingConfirmed() {
			if _, err := agencycontract.ModelKey(price.OriginModelName); err != nil {
				return err
			}
		}
	}
	after := newBillingPathPrices(policies, platform)
	before := newBillingPathPrices(previous, previousPlatform)
	byID := make(map[int64]model.Agency, len(agencies))
	for _, agency := range agencies {
		byID[agency.ID] = agency
	}
	for _, leaf := range agencies {
		chain := []model.Agency{}
		current := leaf
		spread := 0
		for {
			if len(chain) >= maxAgencyDepth {
				return errors.New("agency hierarchy depth limit exceeded")
			}
			policy, ok := policies[current.ID]
			if !ok {
				return errors.New("agency pricing path is incomplete")
			}
			spread = max(spread, policy.MinSpreadBPS)
			chain = append(chain, current)
			if current.ParentAgencyID == nil {
				break
			}
			current, ok = byID[*current.ParentAgencyID]
			if !ok {
				return errors.New("agency pricing parent is missing")
			}
		}
		slices.Reverse(chain)
		path := chain[0].DisplayName
		for _, agency := range chain[1:] {
			path += " → " + agency.DisplayName
		}
		for _, price := range platform.ModelPrices {
			if !price.IsPricingConfirmed() {
				continue
			}
			// Existing unrelated conflicts must not block a negotiated price edit.
			if previous != nil && confirmedBefore[price.OriginModelName] && unchangedBillingPath(chain, price.OriginModelName, before, after) {
				continue
			}
			previous := 0
			for index, agency := range chain {
				cost, err := after.cost(agency, price.OriginModelName)
				if err != nil {
					return err
				}
				if index > 0 && cost < previous+spread {
					return &childPricingPropagationError{AgencyPath: path, Cause: &pricingBillingPathError{message: fmt.Sprintf("模型 %s：代理商 %s 的“我的成本（系数）” %.4f 低于整条计费路径允许的 %.4f（上级成本 %.4f + 路径最低价差 %.4f）。请由其上级在“代理商管理 → 管理下级成本”调整；路径中较深层代理商的最低价差也参与计费校验，默认加点 0.0500 不参与此底线计算。", price.OriginModelName, agency.DisplayName, float64(cost)/10000, float64(previous+spread)/10000, float64(previous)/10000, float64(spread)/10000)}}
				}
				previous = cost
			}
		}
	}
	return nil
}

func unchangedBillingPath(chain []model.Agency, name string, before, after *billingPathPrices) bool {
	for _, agency := range chain {
		oldPolicy, ok := before.policies[agency.ID]
		if !ok || oldPolicy.MinSpreadBPS != after.policies[agency.ID].MinSpreadBPS {
			return false
		}
		oldCost, oldErr := before.cost(agency, name)
		newCost, newErr := after.cost(agency, name)
		if oldErr != nil || newErr != nil || oldCost != newCost {
			return false
		}
	}
	return true
}

func loadPricingBillingPathsTx(tx *gorm.DB) ([]model.Agency, map[int64]agencycontract.Policy, agencycontract.PlatformPolicy, error) {
	var agencies []model.Agency
	if err := tx.Order("id ASC").Find(&agencies).Error; err != nil {
		return nil, nil, agencycontract.PlatformPolicy{}, err
	}
	policies, err := loadAgencyPricingPoliciesTx(tx, agencies)
	if err != nil {
		return nil, nil, agencycontract.PlatformPolicy{}, err
	}
	platform, err := model.LoadAgencyPlatformPolicy(tx)
	return agencies, policies, platform, err
}

func loadAgencyPricingPoliciesTx(tx *gorm.DB, agencies []model.Agency) (map[int64]agencycontract.Policy, error) {
	policies := make(map[int64]agencycontract.Policy, len(agencies))
	ids := make([]int64, 0, len(agencies))
	for _, agency := range agencies {
		ids = append(ids, agency.CurrentPolicyVersionID)
	}
	byID := make(map[int64]model.AgencyPricePolicyVersion, len(ids))
	for batch := range slices.Chunk(ids, 500) {
		var rows []model.AgencyPricePolicyVersion
		if err := tx.Select("id, agency_id, policy_json").Where("id IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, version := range rows {
			byID[version.ID] = version
		}
	}
	for _, agency := range agencies {
		version, ok := byID[agency.CurrentPolicyVersionID]
		if !ok || version.AgencyID != agency.ID {
			return nil, errors.New("agency pricing path is incomplete")
		}
		var policy agencycontract.Policy
		if err := common.UnmarshalJsonStr(version.PolicyJSON, &policy); err != nil {
			return nil, err
		}
		policies[agency.ID] = policy
	}
	return policies, nil
}

func validatePricingBillingPathsTx(tx *gorm.DB, previous map[int64]agencycontract.Policy, previousPlatform agencycontract.PlatformPolicy) error {
	agencies, policies, platform, err := loadPricingBillingPathsTx(tx)
	if err != nil {
		return err
	}
	return validateChangedPricingBillingPaths(agencies, policies, platform, previous, previousPlatform)
}

func preservePendingModelOverrides(candidate, stored agencycontract.Policy, platform agencycontract.PlatformPolicy) agencycontract.Policy {
	for _, override := range stored.ModelOverrides {
		if !agencycontract.ModelPricingConfirmed(platform, override.OriginModelName) {
			candidate.ModelOverrides = append(candidate.ModelOverrides, override)
		}
	}
	return candidate
}
