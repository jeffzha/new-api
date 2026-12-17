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
import { useQuery } from '@tanstack/react-query'
import { getRouteApi } from '@tanstack/react-router'
import { RotateCw } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { useStatus } from '@/hooks/use-status'
import { formatLogQuota } from '@/lib/format'
import { requireServerSuccess } from '@/lib/server-error-message'
import { cn } from '@/lib/utils'
import { useAuthStore } from '@/stores/auth-store'

import { getLogStats, getUserLogStats } from '../api'
import { buildApiParams } from '../lib/utils'
import {
  useLogsSearchParams,
  useLogsViewScope,
  useUsageLogsContext,
} from './usage-logs-provider'

const route = getRouteApi('/_authenticated/usage-logs/$section')

function StatBadge(props: {
  label: string
  value: string | number
  accent: string
}) {
  return (
    <span className='border-border/60 bg-muted/25 inline-flex h-7 items-center gap-2 rounded-md border px-2.5 text-xs shadow-xs'>
      <span className={cn('h-3.5 w-0.5 rounded-full', props.accent)} />
      <span className='text-muted-foreground'>{props.label}</span>
      <span className='text-foreground/85 font-mono font-semibold tabular-nums'>
        {props.value}
      </span>
    </span>
  )
}

export function CommonLogsStats() {
  const { t } = useTranslation()
  const { isAdminView: isAdmin, isRootView, viewAccess } = useLogsViewScope()
  const userId = useAuthStore((state) => state.auth.user?.id)
  const searchParams = useLogsSearchParams(route.useSearch())
  const { sensitiveVisible } = useUsageLogsContext()
  const { status } = useStatus()

  const {
    data: stats,
    isLoading,
    isError,
    isFetching,
    refetch,
  } = useQuery({
    queryKey: ['usage-logs-stats', userId, viewAccess, searchParams],
    queryFn: async () => {
      const params = buildApiParams({
        page: 1,
        pageSize: 1,
        searchParams,
        columnFilters: [],
        isAdmin,
      })

      const result = isAdmin
        ? requireServerSuccess(await getLogStats(params))
        : requireServerSuccess(await getUserLogStats(params))

      return result.data
    },
    retry: (failures, error) => {
      if (isRootView || failures > 0) return false
      const status = (error as { response?: { status?: number } })?.response
        ?.status
      return !status || status >= 500
    },
    retryDelay: 700,
    // Only refresh fresh receipts, never repeatedly scan a historical gap.
    refetchInterval: ({ state }) => {
      if (
        !isRootView ||
        state.status !== 'success' ||
        !state.data?.ops_fee?.pending
      ) {
        return false
      }
      return [3000, 10000, 30000][state.dataUpdateCount - 1] ?? false
    },
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: true,
    refetchOnMount: true,
    staleTime: 2000,
  })

  if (isLoading) {
    return (
      <div className='flex items-center gap-2'>
        <Skeleton className='h-7 w-[150px] rounded-md' />
        <Skeleton className='h-7 w-[100px] rounded-md' />
        <Skeleton className='h-7 w-[120px] rounded-md' />
      </div>
    )
  }

  if (
    isError ||
    !stats ||
    (isRootView && status?.ops_fees_enabled && !stats.ops_fee)
  ) {
    return (
      <div className='flex flex-wrap items-center gap-2' role='status'>
        <StatBadge
          label={t('Usage')}
          value={t('Unavailable')}
          accent='bg-amber-500/70'
        />
        <StatBadge
          label={t('RPM')}
          value={t('Unavailable')}
          accent='bg-amber-500/70'
        />
        <StatBadge
          label={t('TPM')}
          value={t('Unavailable')}
          accent='bg-amber-500/70'
        />
        <Button
          variant='ghost'
          size='icon-sm'
          aria-label={t('Retry')}
          title={t('Retry')}
          disabled={isFetching}
          onClick={() => void refetch()}
        >
          <RotateCw className={cn('size-3.5', isFetching && 'animate-spin')} />
        </Button>
      </div>
    )
  }

  const fee = isRootView ? stats.ops_fee : undefined
  const showNet = fee?.net_amount != null
  let cost = formatLogQuota(stats.quota || 0)
  if (showNet) {
    cost =
      !fee.net_confirmed && (fee.net_pending || fee.net_historical)
        ? '—'
        : `¥${fee.net_amount}`
  }
  return (
    <div className='flex flex-wrap items-center gap-2'>
      {(!fee || showNet) && (
        <StatBadge
          label={showNet ? t('Net charged') : t('Usage')}
          value={sensitiveVisible ? cost : '••••'}
          accent='bg-sky-500/70'
        />
      )}
      {!!fee?.net_pending && (
        <StatBadge
          label={t('Pending deductions')}
          value={fee.net_pending}
          accent='bg-amber-500/70'
        />
      )}
      {!!fee?.net_historical && (
        <StatBadge
          label={t('Historical deductions without receipts')}
          value={fee.net_historical}
          accent='bg-slate-400/70'
        />
      )}
      {fee && fee.confirmed > 0 && (
        <StatBadge
          label={t('OPS calculated fee')}
          value={sensitiveVisible ? `¥${fee.amount}` : '••••'}
          accent='bg-slate-400/70'
        />
      )}
      {!!fee?.pending && (
        <StatBadge
          label={t('Calculating fee')}
          value={fee.pending}
          accent='bg-amber-500/70'
        />
      )}
      {!!fee?.historical && (
        <StatBadge
          label={t('Historical fee not synced')}
          value={fee.historical}
          accent='bg-slate-400/70'
        />
      )}
      {!!fee?.missing_basis && (
        <StatBadge
          label={t('Missing billing basis')}
          value={fee.missing_basis}
          accent='bg-amber-500/70'
        />
      )}
      {!!fee?.refunded && (
        <StatBadge
          label={t('Fully refunded')}
          value={fee.refunded}
          accent='bg-slate-400/70'
        />
      )}
      <StatBadge
        label={t('RPM')}
        value={stats?.rpm || 0}
        accent='bg-rose-500/65'
      />
      <StatBadge
        label={t('TPM')}
        value={stats?.tpm || 0}
        accent='bg-slate-400/70'
      />
    </div>
  )
}
