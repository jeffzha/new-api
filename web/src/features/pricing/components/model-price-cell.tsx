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
import { useMemo } from 'react'
import { useTranslation } from 'react-i18next'

import { getCurrencyLabel } from '@/lib/currency'
import { useSystemConfigStore } from '@/stores/system-config-store'

import { DEFAULT_TOKEN_UNIT } from '../constants'
import { useBillingTime } from '../hooks/use-billing-time'
import {
  formatTaskUsageUnitPrice,
  getDynamicDisplayGroupRatio,
  getDynamicPriceUnitLabelKey,
  getDynamicPricingSummary,
  getSpecialExpressionPriceNote,
  isUnconfiguredTaskUsageModel,
} from '../lib/dynamic-price'
import { getDiscountBaseline, isTokenBasedModel } from '../lib/model-helpers'
import { formatPrice, formatRequestPrice } from '../lib/price'
import { getVideoTokenMatrixPricing } from '../lib/provider-pricing'
import { taskUsageUnitLabel } from '../lib/task-price-display'
import {
  getVideoPricingTable,
  videoPriceRowConditions,
} from '../lib/video-pricing-table'
import { OfficialPrice } from '../ops-list-prices/official-price'
import { getOfficialRows } from '../ops-list-prices/official-price-data'
import type { PricingModel, TokenUnit } from '../types'
import { AgencyDiscountBadge, AgencyPriceAmount } from './agency-price'
import { VideoTokenMatrixPricing } from './video-token-matrix-pricing'

export type ModelPriceCellOptions = {
  tokenUnit?: TokenUnit
  priceRate?: number
  usdExchangeRate?: number
  showRechargePrice?: boolean
  selectedGroup?: string
}

export function ModelPriceCell(props: {
  model: PricingModel
  options?: ModelPriceCellOptions
  showExpression?: boolean
}) {
  const { t, i18n } = useTranslation()
  const currency = useSystemConfigStore((state) => state.config.currency)
  const currencyLabel =
    currency.quotaDisplayType === 'TOKENS' ? 'USD' : getCurrencyLabel()
  const options = props.options ?? {}
  const tokenUnit = options.tokenUnit ?? DEFAULT_TOKEN_UNIT
  const tokenUnitLabel = tokenUnit === 'K' ? '1K' : '1M'
  const billingTime = useBillingTime(props.model.billing_expr)
  const providerVideoPricing = getVideoTokenMatrixPricing(props.model)
  const { dynamic, standardDynamic } = useMemo(
    () => {
      const priceOptions = {
        priceRate: options.priceRate,
        usdExchangeRate: options.usdExchangeRate,
        showRechargePrice: options.showRechargePrice,
        now: billingTime === undefined ? undefined : new Date(billingTime),
        tokenUnit,
        showCurrencySymbol: false,
        groupRatioMultiplier: getDynamicDisplayGroupRatio(
          props.model,
          options.selectedGroup
        ),
      }
      const baseline = getDiscountBaseline(props.model)
      const dynamic = getDynamicPricingSummary(props.model, priceOptions)
      return {
        dynamic,
        standardDynamic:
          baseline && dynamic?.primaryEntries.length
            ? getDynamicPricingSummary(baseline, {
                ...priceOptions,
                groupRatioMultiplier: 1,
              })
            : null,
      }
    },
    // Currency is read indirectly by the price formatter.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [
      props.model,
      tokenUnit,
      options.priceRate,
      options.usdExchangeRate,
      options.showRechargePrice,
      options.selectedGroup,
      billingTime,
      currency,
    ]
  )
  const baseline = getDiscountBaseline(props.model)
  const discountBadge = baseline && (
    <AgencyDiscountBadge salesBps={props.model.sales_bps} />
  )
  let metrics: Array<{ label: string; value: string; standard?: string }>
  if (getOfficialRows(props.model)) {
    return (
      <OfficialPrice
        model={props.model}
        tokenUnit={tokenUnit}
        usdExchangeRate={options.usdExchangeRate ?? currency.usdExchangeRate}
        showRechargePrice={options.showRechargePrice}
        priceRate={options.priceRate}
      />
    )
  }
  if (providerVideoPricing) {
    return (
      <div className='space-y-1.5'>
        <VideoTokenMatrixPricing
          pricing={providerVideoPricing}
          groupRatio={getDynamicDisplayGroupRatio(
            props.model,
            options.selectedGroup
          )}
          compareStandard={Boolean(baseline)}
          variant='summary'
        />
        {discountBadge}
      </div>
    )
  }
  const videoPricing = getVideoPricingTable(props.model)
  if (videoPricing?.outputRows.some((row) => row.durationBasis)) {
    const priceOptions = {
      tokenUnit,
      priceRate: options.priceRate,
      usdExchangeRate: options.usdExchangeRate,
      showRechargePrice: options.showRechargePrice,
      groupRatioMultiplier: getDynamicDisplayGroupRatio(
        props.model,
        options.selectedGroup
      ),
    }
    return (
      <span className='block space-y-1 whitespace-normal'>
        {videoPricing.outputRows.map((row) => (
          <span key={row.key} className='block whitespace-normal'>
            <span className='text-muted-foreground'>
              {videoPriceRowConditions(
                row,
                videoPricing.usageSchema,
                i18n.language,
                t
              )}
            </span>{' '}
            {row.resolution}{' '}
            <AgencyPriceAmount
              current={formatTaskUsageUnitPrice(row.amountUSD, priceOptions)}
              standard={
                baseline &&
                formatTaskUsageUnitPrice(row.amountUSD, {
                  ...priceOptions,
                  groupRatioMultiplier: 1,
                })
              }
            />{' '}
            / {row.rule === 'second' ? t('s') : t('request')}
          </span>
        ))}
        {discountBadge}
      </span>
    )
  }
  const providerCaption = dynamic?.providerCount
    ? t('{{count}} providers', { count: dynamic.providerCount })
    : ''
  const unconfiguredCaption = dynamic?.hasUnconfiguredProviders
    ? t('Not configured for some providers')
    : ''
  let caption = t('{{currency}} / {{unit}} tokens', {
    currency: currencyLabel,
    unit: tokenUnitLabel,
  })

  if (dynamic) {
    if (dynamic.isSpecialExpression) {
      const priceNote = getSpecialExpressionPriceNote(props.model)
      if (priceNote) {
        return (
          <span className='text-muted-foreground block max-w-full text-sm'>
            {t(priceNote)}
          </span>
        )
      }
      return (
        <span className='block max-w-full min-w-0'>
          <span className='text-muted-foreground block truncate text-sm'>
            {t('Special billing expression')}
          </span>
          {providerCaption && (
            <span className='text-muted-foreground block text-xs'>
              {[providerCaption, unconfiguredCaption]
                .filter(Boolean)
                .join(' · ')}
            </span>
          )}
          {props.showExpression !== false && (
            <code className='text-muted-foreground mt-1 line-clamp-2 block text-xs break-all whitespace-normal'>
              {dynamic.rawExpression}
            </code>
          )}
        </span>
      )
    }
    const hasRequestPrice = dynamic.primaryEntries.some(
      (entry) => entry.unit === 'request' || entry.unit === 'image'
    )
    metrics = dynamic.primaryEntries
      .slice(0, hasRequestPrice ? 3 : 2)
      .map((entry) => {
        const standard = standardDynamic?.primaryEntries.find(
          (item) => item.key === entry.key
        )
        const unit = getDynamicPriceUnitLabelKey(entry)
        const unitLabel = taskUsageUnitLabel(
          entry,
          i18n.language,
          unit ? t(unit) : ''
        )
        let suffix = unitLabel ? `/${unitLabel}` : ''
        if (hasRequestPrice && entry.unit === 'token') {
          suffix = `/${t('{{unit}} tokens', { unit: tokenUnitLabel })}`
        }
        return {
          label:
            entry.labelKind === 'schema'
              ? entry.shortLabel
              : t(entry.shortLabel),
          value: `${entry.formattedRange ?? entry.formatted}${suffix}`,
          standard:
            standard &&
            `${standard.formattedRange ?? standard.formatted}${suffix}`,
        }
      })
    if (metrics.length === 0) {
      return (
        <span className='text-muted-foreground text-sm'>
          {dynamic.hasUnconfiguredProviders
            ? t('Not configured')
            : t('Dynamic Pricing')}
          {providerCaption && (
            <span className='block text-xs'>
              {[providerCaption, unconfiguredCaption]
                .filter(Boolean)
                .join(' · ')}
            </span>
          )}
        </span>
      )
    }
    if (dynamic.isTaskUsage || hasRequestPrice) caption = currencyLabel
    if (dynamic.isTimePricing) caption += ` · ${t('Current period price')}`
    if (dynamic.isMixedBilling) {
      caption += ` · ${t('Token or per-call pricing')}`
    }
    if (providerCaption) caption += ` · ${providerCaption}`
    if (unconfiguredCaption) caption += ` · ${unconfiguredCaption}`
    if (dynamic.tierCount > 1) {
      caption += ` · ${t('{{count}} tiers', { count: dynamic.tierCount })}`
    }
  } else {
    if (isUnconfiguredTaskUsageModel(props.model)) {
      return (
        <span className='text-muted-foreground text-sm'>
          {t('Not configured')}
        </span>
      )
    }
    const tokenBased = isTokenBasedModel(props.model)
    if (
      !Number.isFinite(
        tokenBased ? props.model.model_ratio : props.model.model_price
      )
    ) {
      return (
        <span className='text-muted-foreground text-sm'>
          {t('Unset price')}
        </span>
      )
    }
    if (tokenBased) {
      const units = [
        ['input', t('Input')],
        ['output', t('Output')],
      ] as const
      metrics = units.map(([type, label]) => {
        const price = (model: PricingModel) =>
          formatPrice(
            model,
            type,
            tokenUnit,
            options.showRechargePrice,
            options.priceRate,
            options.usdExchangeRate,
            options.selectedGroup,
            false
          )
        return {
          label,
          value: price(props.model),
          standard: baseline && price(baseline),
        }
      })
    } else {
      const price = (model: PricingModel) =>
        formatRequestPrice(
          model,
          options.showRechargePrice,
          options.priceRate,
          options.usdExchangeRate,
          options.selectedGroup,
          false
        )
      metrics = [
        {
          label: t('Per-request'),
          value: price(props.model),
          standard: baseline && price(baseline),
        },
      ]
      caption = `${currencyLabel} / ${t('request')}`
    }
  }
  return (
    <span
      role={baseline ? undefined : 'img'}
      aria-label={
        baseline
          ? undefined
          : metrics
              .map((metric) =>
                metric.value.startsWith('$') ? metric.value : `$${metric.value}`
              )
              .join(' / ')
      }
      className='block w-full max-w-full min-w-0 space-y-1.5'
    >
      <span
        className={metrics.length > 1 ? 'grid grid-cols-2 gap-x-4' : 'grid'}
      >
        {metrics.map((metric) => (
          <span
            key={metric.label}
            className='flex min-w-0 flex-col items-start gap-y-0.5 sm:flex-row sm:flex-wrap sm:items-baseline sm:gap-x-1.5'
          >
            <span
              className='text-muted-foreground min-w-0 truncate text-xs font-normal'
              title={metric.label}
            >
              {metric.label}
            </span>
            {baseline ? (
              <AgencyPriceAmount
                current={metric.value}
                standard={metric.standard}
              />
            ) : (
              <span
                className='min-w-0 font-mono text-sm break-words whitespace-normal tabular-nums'
                title={metric.value}
              >
                {metric.value}
              </span>
            )}
          </span>
        ))}
      </span>
      {discountBadge}
      <span
        className='text-muted-foreground block text-xs font-normal break-words whitespace-normal sm:truncate'
        title={caption}
      >
        {caption}
      </span>
    </span>
  )
}
