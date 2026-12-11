/* Copyright (C) 2023-2026 QuantumNous
 * SPDX-License-Identifier: AGPL-3.0-or-later
 */
import { BadgePercent } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { Badge } from '@/components/ui/badge'
import { toIntlLocale } from '@/i18n/languages'

export function AgencyDiscountBadge(props: { salesBps?: number }) {
  const { t, i18n } = useTranslation()
  const bps = props.salesBps
  if (bps == null || !Number.isInteger(bps) || bps < 0 || bps >= 10000) {
    return null
  }
  const savings = new Intl.NumberFormat(toIntlLocale(i18n.language), {
    maximumFractionDigits: 2,
  }).format((10000 - bps) / 100)
  return (
    <Badge
      variant='secondary'
      className='border-primary/20 bg-primary/10 text-primary w-fit max-w-full gap-1 whitespace-normal'
    >
      <BadgePercent aria-hidden='true' className='size-3 shrink-0' />
      {t('Save {{value}}%', { value: savings })}
    </Badge>
  )
}

export function AgencyPriceAmount(props: {
  current: string
  standard?: string
}) {
  const { t } = useTranslation()
  if (props.standard == null || props.standard === props.current) {
    return (
      <span className='text-foreground font-mono font-semibold tabular-nums'>
        {props.current}
      </span>
    )
  }
  return (
    <span className='inline-flex max-w-full min-w-0 flex-wrap items-baseline gap-x-1.5 [overflow-wrap:anywhere]'>
      <span className='sr-only'>{t('Standard price')}: </span>
      <del className='text-muted-foreground font-mono text-xs! tabular-nums'>
        {props.standard}
      </del>
      <span className='sr-only'>{t('Your price')}: </span>
      <span className='text-primary font-mono font-semibold! tabular-nums'>
        {props.current}
      </span>
    </span>
  )
}
