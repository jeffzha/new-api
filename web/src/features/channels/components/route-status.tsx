import { ChevronDown, Clock3, Activity, CirclePause } from 'lucide-react'
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import {
  Popover,
  PopoverContent,
  PopoverTitle,
  PopoverTrigger,
} from '@/components/ui/popover'

import type { RouteStatus } from '../types'

function RouteDetails({ route }: { route: RouteStatus }) {
  const { t } = useTranslation()
  const [now, setNow] = useState(() => Math.floor(Date.now() / 1000))
  const remaining = Math.max(0, (route.until ?? 0) - now)
  const counting = remaining > 0 && route.state !== 'probing'
  useEffect(() => {
    if (!counting) return
    const timer = window.setInterval(
      () => setNow(Math.floor(Date.now() / 1000)),
      1000
    )
    return () => window.clearInterval(timer)
  }, [counting])
  const reasons = {
    auth: t('Upstream authentication failed'),
    balance: t('Upstream quota exhausted'),
    rate_limit: t('Upstream rate limit'),
    transient: t('Repeated upstream failures'),
  }
  function recovery() {
    if (route.state === 'disabled') {
      if (!route.until) return t('Manual review required')
      return remaining
        ? t('Recheck in ~{{seconds}}s', { seconds: remaining })
        : t('Recheck pending')
    }
    if (route.state === 'probing') return t('Recovery probe in progress')
    if (!remaining) return t('Awaiting next request')
    return route.strict
      ? t('Upstream wait: {{seconds}}s', { seconds: remaining })
      : t('Cooldown: {{seconds}}s', { seconds: remaining })
  }
  return (
    <li className='grid gap-1 py-2 first:pt-0 last:pb-0'>
      {route.model && (
        <span className='font-medium break-all'>{route.model}</span>
      )}
      <div className='flex flex-wrap items-center gap-1.5 text-xs'>
        {route.key_number && (
          <span className='text-muted-foreground'>
            {t('Key')} #{route.key_number}
          </span>
        )}
        {route.reason && <span>{reasons[route.reason]}</span>}
        {route.code && <code>HTTP {route.code}</code>}
      </div>
      <span className='text-muted-foreground text-xs tabular-nums'>
        {recovery()}
      </span>
    </li>
  )
}

export function RouteIndicator({ states }: { states?: RouteStatus[] | null }) {
  const { t } = useTranslation()
  if (states === null) {
    return (
      <StatusBadge
        variant='neutral'
        label={t('Route status unavailable')}
        copyable={false}
      />
    )
  }
  if (!states?.length) return null
  const first = states[0]
  const multiple = states.length > 1
  const appearance = {
    disabled: { icon: CirclePause, variant: 'danger' },
    cooldown: { icon: Clock3, variant: 'warning' },
    waiting: { icon: Clock3, variant: 'info' },
    probing: { icon: Activity, variant: 'info' },
  } as const
  const style = appearance[first.state]
  const labels = {
    cooldown: t('Temporary cooldown'),
    disabled: t('Auto Disabled'),
    waiting: t('Awaiting next request'),
    probing: t('Recovery probe in progress'),
  }
  return (
    <Popover>
      <PopoverTrigger
        render={
          <Button
            variant='ghost'
            size='sm'
            className='h-auto max-w-full gap-0.5 px-0 py-0.5'
          />
        }
      >
        <StatusBadge
          type='text'
          icon={style.icon}
          variant={multiple ? 'warning' : style.variant}
          label={
            multiple
              ? t('Affected routes: {{total}}', { total: states.length })
              : labels[first.state]
          }
          copyable={false}
          className='text-xs whitespace-normal'
        />
        <ChevronDown aria-hidden='true' className='size-3' />
      </PopoverTrigger>
      <PopoverContent
        align='start'
        className='w-80 max-w-[calc(100vw-2rem)] gap-3 p-4'
      >
        <PopoverTitle>{t('Route status')}</PopoverTitle>
        <ul className='max-h-[50dvh] divide-y overflow-y-auto whitespace-normal'>
          {states.map((route) => (
            <RouteDetails
              key={`${route.model}:${route.key_number}:${route.until}`}
              route={route}
            />
          ))}
        </ul>
      </PopoverContent>
    </Popover>
  )
}
