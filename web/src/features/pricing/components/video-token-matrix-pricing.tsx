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
import { useTranslation } from 'react-i18next'

import { StaticDataTable } from '@/components/data-table'
import { cn } from '@/lib/utils'

import {
  formatProviderPrice,
  scaleVideoTokenPricingTiers,
} from '../lib/provider-pricing'
import type { VideoTokenMatrixPricing } from '../types'
import { AgencyPriceAmount } from './agency-price'

interface VideoTokenMatrixPricingProps {
  pricing: VideoTokenMatrixPricing
  groupRatio?: number
  compareStandard?: boolean
  variant?: 'summary' | 'table'
  maxTiers?: number
  className?: string
}

export function VideoTokenMatrixPricing(props: VideoTokenMatrixPricingProps) {
  const { t } = useTranslation()
  const unitLabel =
    props.pricing.unit === 'request'
      ? t('CNY / request')
      : t('CNY / 1M video tokens')
  const tiers = scaleVideoTokenPricingTiers(
    props.pricing,
    props.groupRatio ?? 1
  )

  if (props.variant !== 'table') {
    const visibleTiers = props.maxTiers ? tiers.slice(0, props.maxTiers) : tiers
    const hiddenTierCount = tiers.length - visibleTiers.length
    return (
      <div className={cn('min-w-0', props.className)}>
        <div className='space-y-0.5'>
          {visibleTiers.map((tier, index) => (
            <div
              key={tier.resolution}
              className='grid grid-cols-[3.5rem_minmax(0,1fr)] items-baseline gap-2 text-xs'
            >
              <span className='text-muted-foreground font-medium'>
                {tier.resolution}
              </span>
              <span className='flex min-w-0 flex-wrap items-baseline gap-x-1'>
                <AgencyPriceAmount
                  current={formatProviderPrice(
                    tier.without_video,
                    props.pricing.currency
                  )}
                  standard={
                    props.compareStandard
                      ? formatProviderPrice(
                          props.pricing.tiers[index].without_video,
                          props.pricing.currency
                        )
                      : undefined
                  }
                />
                <span className='text-muted-foreground/60'>/</span>
                <AgencyPriceAmount
                  current={formatProviderPrice(
                    tier.with_video,
                    props.pricing.currency
                  )}
                  standard={
                    props.compareStandard
                      ? formatProviderPrice(
                          props.pricing.tiers[index].with_video,
                          props.pricing.currency
                        )
                      : undefined
                  }
                />
              </span>
            </div>
          ))}
          {hiddenTierCount > 0 && (
            <div className='text-muted-foreground/60 text-[10px]'>
              {t('{{count}} tiers', { count: hiddenTierCount })}
            </div>
          )}
        </div>
        <div className='text-muted-foreground mt-1 text-[10px] whitespace-normal'>
          {t('Without input video')} / {t('With input video')} {'\u00b7'}{' '}
          {unitLabel}
        </div>
      </div>
    )
  }

  const thClass =
    'text-muted-foreground py-2 text-[10px] font-medium tracking-wider uppercase'

  return (
    <div className={props.className}>
      <StaticDataTable
        className='rounded-none border-0'
        tableClassName='text-sm'
        headerRowClassName='hover:bg-transparent'
        data={tiers}
        getRowKey={(tier) => tier.resolution}
        columns={[
          {
            id: 'resolution',
            header: t('Resolution'),
            className: thClass,
            cellClassName: 'py-2.5 font-medium',
            cell: (tier) => tier.resolution,
          },
          {
            id: 'without-video',
            header: t('Without input video'),
            className: `${thClass} text-right`,
            cellClassName: 'py-2.5 text-right font-mono tabular-nums',
            cell: (tier) =>
              formatProviderPrice(tier.without_video, props.pricing.currency),
          },
          {
            id: 'with-video',
            header: t('With input video'),
            className: `${thClass} text-right`,
            cellClassName: 'py-2.5 text-right font-mono tabular-nums',
            cell: (tier) =>
              formatProviderPrice(tier.with_video, props.pricing.currency),
          },
        ]}
      />
      <p className='text-muted-foreground/50 mt-1.5 text-[10px]'>
        {t('Prices shown per')} {unitLabel}
      </p>
    </div>
  )
}
