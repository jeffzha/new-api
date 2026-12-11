/* Copyright (C) 2023-2026 QuantumNous
 * SPDX-License-Identifier: AGPL-3.0-or-later
 */
import { useTranslation } from 'react-i18next'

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
