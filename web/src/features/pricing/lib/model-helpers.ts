/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { EXCLUDED_GROUPS, FILTER_ALL, QUOTA_TYPE_VALUES } from '../constants'
import type { PricingModel } from '../types'

// ----------------------------------------------------------------------------
// Model Helper Utilities
// ----------------------------------------------------------------------------

/**
 * Get available groups for a model
 */
export function getAvailableGroups(
  model: PricingModel,
  usableGroup: Record<string, { desc: string; ratio: number }>
): string[] {
  const modelEnableGroups = Array.isArray(model.enable_groups)
    ? model.enable_groups
    : []

  return Object.keys(usableGroup)
    .filter((g) => !EXCLUDED_GROUPS.includes(g))
    .filter((g) => modelEnableGroups.includes(g))
}

/**
 * Read a configured group ratio while preserving valid zero ratios.
 */
export function getConfiguredGroupRatio(
  groupRatio: Record<string, number>,
  group: string
): number {
  const ratio = groupRatio[group]
  return typeof ratio === 'number' && Number.isFinite(ratio) ? ratio : 1
}

/**
 * Resolve the group ratio used by model square summary prices.
 *
 * When no specific group is selected, the model square shows the best price
 * available to the viewer. When a group filter is active, it shows that
 * group's price instead.
 */
export function getDisplayGroupRatio(
  model: PricingModel,
  selectedGroup?: string
): number {
  const salesRatio = getCustomerSalesRatio(model, selectedGroup)
  // Agency customers receive the sales coefficient as their complete
  // effective multiplier. The normal group ratio is the base-user price and
  // must not be stacked a second time on customer-facing pricing.
  if (salesRatio != null) return salesRatio
  const modelEnableGroups = Array.isArray(model.enable_groups)
    ? model.enable_groups
    : []
  const groupRatio = model.group_ratio || {}

  let ratio: number
  if (
    selectedGroup &&
    selectedGroup !== FILTER_ALL &&
    modelEnableGroups.includes(selectedGroup)
  ) {
    ratio = getConfiguredGroupRatio(groupRatio, selectedGroup)
  } else {
    if (modelEnableGroups.length === 0) {
      ratio = 1
    } else {
      let minRatio = Number.POSITIVE_INFINITY
      for (const group of modelEnableGroups) {
        const groupValue = groupRatio[group]
        if (
          typeof groupValue === 'number' &&
          Number.isFinite(groupValue) &&
          groupValue < minRatio
        ) {
          minRatio = groupValue
        }
      }
      ratio = minRatio === Number.POSITIVE_INFINITY ? 1 : minRatio
    }
  }
  return ratio
}

/** A zero sales coefficient is an intentional free customer price. */
export function getCustomerSalesRatio(
  model: PricingModel,
  group?: string
): number | undefined {
  if (model.sales_bps != null) return model.sales_bps / 10000
  if (model.retail_bps == null) return undefined
  const retail = model.retail_bps / 10000
  const overrides = model.retail_group_ratio
  if (!overrides) return retail
  const groups = model.enable_groups ?? []
  const selected = group && groups.includes(group) ? group : model.retail_group
  if (selected && groups.includes(selected)) {
    return overrides[selected] ?? retail
  }
  let lowest = Number.POSITIVE_INFINITY
  for (const name of groups) {
    if (!EXCLUDED_GROUPS.includes(name)) {
      lowest = Math.min(lowest, overrides[name] ?? retail)
    }
  }
  return Number.isFinite(lowest) ? lowest : retail
}

/** Compare identical billing rules at 100%, without a group multiplier or OPS quote. */
export function getDiscountBaseline(
  model: PricingModel
): PricingModel | undefined {
  const ratio = getCustomerSalesRatio(model)
  if (ratio == null || !Number.isFinite(ratio) || ratio < 0 || ratio >= 1) {
    return undefined
  }
  return { ...model, sales_bps: 10000 }
}

/** Agency sales replaces the ordinary group multiplier for customer pricing. */
export function getEffectiveGroupRatio(
  model: PricingModel,
  groupRatio: Record<string, number>,
  group: string
): number {
  return (
    getCustomerSalesRatio(model, group) ??
    getConfiguredGroupRatio(groupRatio, group)
  )
}

/** Replace model placeholder in endpoint path. */
export function replaceModelInPath(path: string, modelName: string): string {
  return path.replaceAll('{model}', modelName)
}

/**
 * Check if model is token-based pricing
 */
export function isTokenBasedModel(model: PricingModel): boolean {
  return model.quota_type === QUOTA_TYPE_VALUES.TOKEN
}
