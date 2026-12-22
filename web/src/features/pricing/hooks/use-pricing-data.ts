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
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useMemo } from 'react'

import { useCanEditModelPricing } from '@/features/model-pricing/api'
import { useStatus } from '@/hooks/use-status'
import { requireServerSuccess } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import { getPricing } from '../api'
import { getExpressionVideoTokenMatrixPricing } from '../lib/provider-pricing'

export function usePricingData(enabled = true, preferListPrices = false) {
  const { status } = useStatus()
  const userId = useAuthStore((state) => state.auth.user?.id ?? 0)
  const canCompare = useCanEditModelPricing()
  const queryClient = useQueryClient()

  const { data, isLoading, error, refetch } = useQuery({
    queryKey: ['pricing', userId],
    queryFn: async () => requireServerSuccess(await getPricing()),
    staleTime: 5 * 60 * 1000,
    enabled,
  })

  // Ensure rates never reach zero to prevent division errors
  const priceRate = useMemo(
    () => Math.max((status?.price as number) ?? 1, 0.001),
    [status?.price]
  )
  const usdExchangeRate = useMemo(
    () => Math.max((status?.usd_exchange_rate as number) ?? priceRate, 0.001),
    [status?.usd_exchange_rate, priceRate]
  )

  const effectiveData =
    data ??
    (userId === 0
      ? queryClient.getQueryData<typeof data>(['pricing'])
      : undefined)

  // Editors and usage-log explanations also use this hook. Only the model
  // catalog opts into OPS display prices; all other consumers keep local data.
  const listPricing = preferListPrices && effectiveData != null
  const agencyPricing =
    effectiveData?.pricing_scope === 'agency' && !(listPricing && canCompare)
  const groupRatio = useMemo(() => {
    const ratios = effectiveData?.group_ratio ?? {}
    return listPricing
      ? Object.fromEntries(Object.keys(ratios).map((group) => [group, 1]))
      : ratios
  }, [effectiveData, listPricing])

  const models = useMemo(() => {
    if (error || !effectiveData?.data || !effectiveData?.vendors) return []

    const vendorMap = new Map(effectiveData.vendors.map((v) => [v.id, v]))

    // The viewer's local rows own visibility and sales policy. OPS supplies
    // only the base price, and may omit models or return a different order.
    const prices = listPricing
      ? new Map(
          effectiveData.list_price_data?.map((row) => [row.model_name, row])
        )
      : undefined
    return effectiveData.data.map((local) => {
      const projected = prices?.get(local.model_name)
      const model =
        projected?.list_price?.source === 'local'
          ? { ...local, list_price: projected.list_price }
          : (projected ?? local)
      const vendor = model.vendor_id
        ? vendorMap.get(model.vendor_id)
        : undefined
      return {
        ...model,
        provider_pricing:
          model.provider_pricing ??
          getExpressionVideoTokenMatrixPricing(model, usdExchangeRate) ??
          undefined,
        key: model.model_name,
        vendor_name: vendor?.name,
        vendor_icon: vendor?.icon,
        vendor_description: vendor?.description,
        enable_groups: local.enable_groups,
        sales_bps: listPricing && !agencyPricing ? undefined : local.sales_bps,
        retail_bps: listPricing && !canCompare ? local.retail_bps : undefined,
        retail_group_ratio:
          listPricing && !canCompare && local.retail_bps != null
            ? effectiveData.retail_group_ratio
            : undefined,
        group_ratio: groupRatio,
      }
    })
  }, [
    effectiveData,
    error,
    groupRatio,
    listPricing,
    agencyPricing,
    canCompare,
    usdExchangeRate,
  ])

  return {
    models,
    vendors: effectiveData?.vendors ?? [],
    groupRatio,
    agencyPricing,
    listPricing,
    listPriceStatus: effectiveData?.list_price_status,
    usableGroup: effectiveData?.usable_group ?? {},
    endpointMap: effectiveData?.supported_endpoint ?? {},
    autoGroups: effectiveData?.auto_groups ?? [],
    isLoading,
    error,
    refetch,
    priceRate,
    usdExchangeRate,
  }
}
