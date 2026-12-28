import {
  keepPreviousData,
  useMutation,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query'
import { Search, Settings2, Zap, RotateCcw, ClipboardCheck } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'
import {
  StaticDataTable,
  DataTablePagination,
  useDataTable,
} from '@/components/data-table'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { NativeSelect } from '@/components/ui/native-select'
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from '@/components/ui/sheet'
import { TableScrollArea } from '@/components/ui/table-scroll-area'
import { RouteIndicator } from '@/features/channels/components/route-status'
import { CompactDateTimeRangePicker } from '@/features/usage-logs/components/compact-date-time-range-picker'
import { toIntlLocale } from '@/i18n/languages'
import dayjs from '@/lib/dayjs'

import {
  loadHealth,
  money,
  saveHealth,
  when,
  type Access,
  type Endpoint,
  type Overview,
  type Plan,
  type Row,
  type Run,
  type Selection,
} from './api'
import { HealthCharts } from './health-charts'
import { resolveHealthTimeRange } from './lib/time-range'
import { HealthModelName } from './model-name'
import { DetectionRunSummary, ReconcileDialog } from './reconcile-dialog'
import { EvidenceButton } from './records'
import { Status } from './status'

const filters = {
  q: '',
  channel: '',
  group: '',
  endpoint: '',
  type: '',
  state: '',
  range: '24',
}
const timePresets = [
  {
    labelKey: 'signal.24h',
    range: () => {
      const end = new Date()
      return { start: new Date(end.getTime() - 86400000), end }
    },
  },
  {
    labelKey: 'Last 7 days',
    range: () => {
      const end = new Date()
      return { start: new Date(end.getTime() - 7 * 86400000), end }
    },
  },
]

const cycleUnits = [
  [86400, 'day'],
  [3600, 'hour'],
  [60, 'minute'],
] as const

function LastDetection({ details }: { details: Endpoint[] }) {
  const { t, i18n } = useTranslation()
  const last = Math.max(0, ...details.map((ep) => ep.last_probe))
  const covered = details.filter((ep) => ep.covered_by_user_at)
  if (!covered.length) return when(last)

  return (
    <div className='grid justify-items-start gap-1'>
      {covered.map((ep) => {
        const seconds = ep.coverage_seconds
        if (!seconds) return null
        const [divisor, unit] = cycleUnits.find(
          ([size]) => seconds % size === 0
        ) ?? [1, 'second']
        const period = new Intl.NumberFormat(toIntlLocale(i18n.language), {
          style: 'unit',
          unit,
          unitDisplay: 'long',
        }).format(seconds / divisor)
        return (
          <Badge key={ep.name} variant='secondary' className='h-auto py-1'>
            {details.length > 1 && <span className='font-mono'>{ep.name}</span>}
            {t('User success in the last {{period}}', { period })}
          </Badge>
        )
      })}
      {last > 0 && (
        <span className='text-muted-foreground text-xs'>{when(last)}</span>
      )}
    </div>
  )
}

export function HealthOverview(props: {
  access: Access
  onRules: (selection: Selection) => void
}) {
  const { t } = useTranslation()
  const [form, setForm] = useState(filters)
  const [expanded, setExpanded] = useState(false)
  const [params, setParams] = useState(filters)
  const [window, setWindow] = useState(() => {
    const to = Math.floor(Date.now() / 1000) + 1
    return { from: to - 86400, to }
  })
  const [customFrom, setCustomFrom] = useState<Date | undefined>(
    () => new Date(window.from * 1000)
  )
  const [customTo, setCustomTo] = useState<Date | undefined>(
    () => new Date(window.to * 1000)
  )
  const [rangeError, setRangeError] = useState('')
  const [pagination, setPagination] = useState({ pageIndex: 0, pageSize: 20 })
  const page = pagination.pageIndex + 1
  const setPage = (value: number) =>
    setPagination((p) => ({ ...p, pageIndex: value - 1 }))
  const [selected, setSelected] = useState<{ row: Row; endpoint: Endpoint }>()
  const [probe, setProbe] = useState<{ row: Row; endpoint: string }>()
  const query = useQuery({
    queryKey: ['model-health', 'overview', params, pagination, window],
    queryFn: ({ signal }) => {
      return loadHealth<Overview>(
        '/overview',
        {
          ...params,
          page,
          limit: pagination.pageSize,
          ...window,
        },
        signal
      )
    },
    staleTime: 20000,
    refetchInterval: (q) =>
      Object.keys(q.state.data?.route_states ?? {}).length ? 15000 : false,
    placeholderData: keepPreviousData,
  })
  const { table } = useDataTable({
    data: query.data?.rows ?? [],
    columns: [],
    manualPagination: true,
    totalCount: query.data?.total ?? 0,
    pagination,
    onPaginationChange: (update) =>
      setPagination((current) => {
        const next = typeof update === 'function' ? update(current) : update
        return next.pageSize !== current.pageSize
          ? { ...next, pageIndex: 0 }
          : next
      }),
  })
  const row =
    query.data?.rows.find((r) => r.id === selected?.row.id) ?? selected?.row
  const detail =
    row?.details.find((e) => e.name === selected?.endpoint.name) ??
    selected?.endpoint
  const evidence = [
    ...(detail?.recent ?? []),
    ...(detail?.recent_chat_failures ?? []),
  ].sort((a, b) => b.at - a.at)
  const options = [
    [
      'type',
      t('Model type'),
      [
        'llm',
        'video',
        'image',
        'embedding',
        'audio',
        'tts',
        'speech2text',
        'rerank',
      ],
    ],
    ['state', t('Health status'), ['healthy', 'abnormal', 'slow', 'waiting']],
  ] as const
  return (
    <div className='model-health-overview flex h-full min-h-0 flex-col gap-3 pt-3'>
      <form
        className='bg-card grid shrink-0 grid-cols-2 gap-2 rounded-xl border p-3 md:grid-cols-4 xl:grid-cols-[minmax(150px,1.5fr)_100px_repeat(4,minmax(95px,1fr))_minmax(210px,1.5fr)_auto_auto]'
        onSubmit={(event) => {
          event.preventDefault()
          const selectedRange = resolveHealthTimeRange(
            form.range,
            customFrom,
            customTo
          )
          if (selectedRange.error !== undefined) {
            setRangeError(selectedRange.error)
            return
          }
          setRangeError('')
          setPage(1)
          setParams(form)
          setWindow(selectedRange)
          setCustomFrom(new Date(selectedRange.from * 1000))
          setCustomTo(new Date(selectedRange.to * 1000))
        }}
      >
        {(
          [
            ['q', t('Channel or model')],
            ['channel', t('Channel ID')],
          ] as const
        ).map(([key, label]) => (
          <label
            key={key}
            className={
              key === 'q' || expanded ? 'min-w-0' : 'hidden min-w-0 sm:block'
            }
          >
            <span className='sr-only'>{label}</span>
            <Input
              placeholder={label}
              className='bg-background'
              value={form[key]}
              onChange={(e) => setForm({ ...form, [key]: e.target.value })}
              type={key === 'channel' ? 'number' : 'text'}
            />
          </label>
        ))}
        {(
          [
            ['group', t('Group'), query.data?.groups ?? []],
            ['endpoint', t('Endpoint'), query.data?.endpoints ?? []],
          ] as const
        ).map(([key, label, values]) => (
          <label
            key={key}
            className={expanded ? 'min-w-0' : 'hidden min-w-0 sm:block'}
          >
            <span className='sr-only'>{label}</span>
            <NativeSelect
              className='bg-background w-full'
              value={form[key]}
              onChange={(e) => setForm({ ...form, [key]: e.target.value })}
            >
              <option value=''>{label}</option>
              {values.map((value) => (
                <option key={value} value={value}>
                  {value}
                </option>
              ))}
            </NativeSelect>
          </label>
        ))}
        {options.map(([key, label, values]) => (
          <label
            key={key}
            className={expanded ? 'min-w-0' : 'hidden min-w-0 sm:block'}
          >
            <span className='sr-only'>{label}</span>
            <NativeSelect
              className='bg-background w-full'
              value={form[key]}
              onChange={(e) => setForm({ ...form, [key]: e.target.value })}
            >
              <option value=''>{label}</option>
              {values.map((v) => (
                <option key={v} value={v}>
                  {t(v === 'image' ? 'Image' : v)}
                </option>
              ))}
            </NativeSelect>
          </label>
        ))}
        <CompactDateTimeRangePicker
          className='min-w-0 max-sm:[&_span]:truncate max-sm:[&_span]:whitespace-nowrap'
          ariaLabel={t('Time range')}
          triggerLabel={
            customFrom && customTo
              ? `${dayjs(customFrom).format('MM/DD HH:mm')} ~ ${dayjs(customTo).format('MM/DD HH:mm')}`
              : t('Time range')
          }
          start={customFrom}
          end={customTo}
          presets={timePresets}
          description={t('Select a time range of at most 7 days')}
          validateRange={(range) => {
            const result = resolveHealthTimeRange(
              'custom',
              range.start,
              range.end
            )
            return result.error ? t(result.error) : undefined
          }}
          onChange={(range) => {
            setCustomFrom(range.start)
            setCustomTo(range.end)
            setForm({ ...form, range: 'custom' })
            setRangeError('')
          }}
        />
        <Button type='submit'>
          <Search aria-hidden='true' />
          {t('Search')}
        </Button>
        <Button
          type='button'
          variant='ghost'
          className='sm:hidden'
          aria-expanded={expanded}
          onClick={() => setExpanded(!expanded)}
        >
          {t(expanded ? 'Collapse' : 'Expand')}
        </Button>
        <Button
          type='button'
          variant='outline'
          aria-label={t('Reset filters')}
          onClick={() => {
            setForm(filters)
            setParams(filters)
            setPage(1)
            const to = Math.floor(Date.now() / 1000) + 1
            setWindow({ from: to - 86400, to })
            setCustomFrom(new Date((to - 86400) * 1000))
            setCustomTo(new Date(to * 1000))
            setRangeError('')
          }}
        >
          <RotateCcw aria-hidden='true' />
        </Button>
        <div id='health-range-error' className='col-span-full empty:hidden'>
          {rangeError && (
            <p role='alert' className='text-destructive text-sm'>
              {t(rangeError)}
            </p>
          )}
        </div>
      </form>
      {query.isPending && <LoadingState />}
      {query.isError && <ErrorState onRetry={() => void query.refetch()} />}
      {query.data && (
        <>
          <HealthCharts
            data={query.data}
            timeLabel={
              params.range === 'custom'
                ? `${when(window.from)} \u2013 ${when(window.to)}`
                : t(params.range === '168' ? 'Last 7 days' : 'signal.24h')
            }
          />
          <div className='bg-card flex min-h-0 flex-1 flex-col overflow-hidden rounded-xl border'>
            <div className='flex shrink-0 items-center justify-between border-b px-4 py-2.5'>
              <h2 className='font-semibold'>
                {t('Monitored models')}{' '}
                <span className='text-primary bg-primary/10 ms-2 rounded-md px-2 py-0.5 text-xs tabular-nums'>
                  {query.data.total}
                </span>
              </h2>
              <span className='text-muted-foreground text-xs'>
                {t('Enabled and auto-disabled channels')}
              </span>
            </div>
            <div
              role='region'
              aria-label={t('Monitored models')}
              tabIndex={0}
              className='min-h-0 flex-1 overflow-hidden'
            >
              <TableScrollArea
                key={JSON.stringify([
                  page,
                  pagination.pageSize,
                  params,
                  window,
                ])}
                className='table-scroll-area-fill h-full max-h-none'
              >
                <StaticDataTable
                  data={query.data.rows}
                  className='contents! rounded-none border-0'
                  tableProps={{ withContainer: false }}
                  tableClassName='min-w-[880px] [&_thead]:sticky [&_thead]:top-0 [&_thead]:z-10 [&_thead]:bg-muted [&_th]:h-10 [&_td]:py-2.5'
                  getRowKey={(r) => r.id}
                  emptyContent={t('No matching models')}
                  columns={[
                    {
                      id: 'model',
                      header: t('Channel and model'),
                      cell: (r) => (
                        <div className='max-w-64 min-w-44 py-1 break-words whitespace-normal'>
                          <HealthModelName model={r.model} />
                          <div
                            data-table-text='secondary'
                            className='text-muted-foreground mt-1 text-xs'
                          >
                            {r.channel}{' '}
                            <span className='opacity-60'>#{r.channel_id}</span>
                          </div>
                          <RouteIndicator
                            states={
                              query.data?.route_states === null
                                ? null
                                : query.data?.route_states?.[
                                    r.channel_id
                                  ]?.filter(
                                    (s) => !s.model || s.model === r.model
                                  )
                            }
                          />
                        </div>
                      ),
                    },
                    {
                      id: 'endpoints',
                      header: t('Endpoint health'),
                      cell: (r) => (
                        <div className='grid justify-items-start gap-1'>
                          {r.details.map((ep) => (
                            <Button
                              key={ep.name}
                              variant='ghost'
                              size='sm'
                              onClick={() =>
                                setSelected({ row: r, endpoint: ep })
                              }
                            >
                              <span className='font-mono text-xs'>
                                {ep.name}
                              </span>
                              <Status state={ep.state} />
                            </Button>
                          ))}
                        </div>
                      ),
                    },
                    {
                      id: 'probe',
                      header: t('Last detection success'),
                      cell: (r) => <LastDetection details={r.details} />,
                    },
                    {
                      id: 'user',
                      header: t('Last user success'),
                      cell: (r) =>
                        when(
                          Math.max(0, ...r.details.map((ep) => ep.last_user))
                        ),
                    },
                    {
                      id: 'latest',
                      header: t('Latest failure'),
                      cell: (r) => {
                        const fault = r.details
                          .flatMap((ep) => ep.recent)
                          .filter((s) =>
                            ['failed', 'uncertain'].includes(s.state)
                          )
                          .sort((a, b) => b.at - a.at)[0]
                        const image = r.details.find((ep) => ep.chat_failures)
                        return (
                          <div className='grid max-w-44 gap-1 text-xs break-words whitespace-normal'>
                            {fault &&
                              `${fault.status_code || ''} ${t(fault.reason || fault.stage)}`.trim()}
                            {image && (
                              <>
                                <Badge variant='warning'>
                                  {t('Chat')} · {t('Failures')}:{' '}
                                  {image.chat_failures}
                                </Badge>
                                <code className='text-muted-foreground'>
                                  /v1/chat/completions
                                </code>
                              </>
                            )}
                            {!fault && !image && '\u2014'}
                          </div>
                        )
                      },
                    },
                    {
                      id: 'actions',
                      header: <div className='text-right'>{t('Actions')}</div>,
                      cell: (r) => (
                        <div className='flex justify-end'>
                          {props.access.probe && !r.paused && r.details[0] && (
                            <Button
                              variant='outline'
                              size='sm'
                              onClick={() =>
                                setProbe({
                                  row: r,
                                  endpoint: r.details[0].name,
                                })
                              }
                            >
                              <Zap aria-hidden='true' />
                              {t('Run detection')}
                            </Button>
                          )}
                        </div>
                      ),
                    },
                  ]}
                />
              </TableScrollArea>
            </div>
            <div className='shrink-0 border-t px-4 py-2.5'>
              <DataTablePagination table={table} />
            </div>
          </div>
        </>
      )}
      <Sheet
        open={Boolean(row && detail)}
        onOpenChange={(open) => {
          if (!open) setSelected(undefined)
        }}
      >
        {row && detail && (
          <SheetContent className='w-full overflow-y-auto sm:max-w-lg'>
            <SheetHeader>
              <SheetTitle className='break-all'>{row.model}</SheetTitle>
              <SheetDescription>
                {row.channel} #{row.channel_id} · {detail.name}
              </SheetDescription>
            </SheetHeader>
            <div className='space-y-4 px-4 pb-4'>
              <div className='flex flex-wrap items-center gap-2'>
                <Status state={detail.state} />
                {row.paused && (
                  <Badge variant='outline'>{t('Monitoring paused')}</Badge>
                )}
                {detail.stale && (
                  <Badge variant='outline'>{t('Evidence expired')}</Badge>
                )}
                {!detail.configured && (
                  <Badge variant='outline'>
                    {t(
                      detail.template_state === 'draft'
                        ? 'Template needs confirmation'
                        : 'Template required'
                    )}
                  </Badge>
                )}
                {detail.run && <Status state={detail.run.state} />}
              </div>
              {detail.covered_by_user_at && (
                <p className='text-muted-foreground text-sm'>
                  {t(
                    'User call succeeded at {{time}}. Automatic detection is skipped for this cycle.',
                    {
                      time: when(detail.covered_by_user_at),
                      interpolation: { escapeValue: false },
                    }
                  )}
                </p>
              )}
              <dl className='grid grid-cols-2 gap-3 text-sm'>
                <div>
                  <dt className='text-muted-foreground'>
                    {t('Last user success')}
                  </dt>
                  <dd>{when(detail.last_user)}</dd>
                </div>
                <div>
                  <dt className='text-muted-foreground'>
                    {t('Last detection success')}
                  </dt>
                  <dd>
                    {when(detail.last_probe)}{' '}
                    {detail.last_probe_source && t(detail.last_probe_source)}
                  </dd>
                </div>
                <div>
                  <dt className='text-muted-foreground'>
                    {t('User successes / eligible samples')}
                  </dt>
                  <dd>
                    {detail.user_ok} / {detail.user_count} · {detail.excluded}{' '}
                    {t('excluded')}
                  </dd>
                </div>
                <div>
                  <dt className='text-muted-foreground'>
                    {t('Detection successes / samples')}
                  </dt>
                  <dd>
                    {detail.probe_ok} / {detail.probe_count}
                  </dd>
                </div>
                <div>
                  <dt className='text-muted-foreground'>
                    {t('Next detection')}
                  </dt>
                  <dd>{when(detail.next_at)}</dd>
                </div>
              </dl>
              <div className='flex flex-wrap gap-2'>
                {props.access.probe && !row.paused && (
                  <Button
                    onClick={() =>
                      setProbe({
                        row,
                        endpoint: detail.name,
                      })
                    }
                  >
                    <Zap aria-hidden='true' />
                    {t('Run detection')}
                  </Button>
                )}
                {props.access.rules && !row.paused && (
                  <Button
                    variant='outline'
                    onClick={() => {
                      props.onRules({
                        channel_id: row.channel_id,
                        model: row.model,
                        endpoint: detail.name,
                      })
                      setSelected(undefined)
                    }}
                  >
                    <Settings2 aria-hidden='true' />
                    {t('Configure rule')}
                  </Button>
                )}
              </div>
              <div className='space-y-2 border-t pt-3'>
                <h3 className='font-semibold'>{t('Recent evidence')}</h3>
                {Boolean(detail.chat_failures) && (
                  <div className='border-warning/50 space-y-1 border-l-2 pl-3 text-xs break-words'>
                    <Badge variant='warning'>
                      {t('Chat')} · {t('Failures')}: {detail.chat_failures} ·{' '}
                      {t('excluded')}
                    </Badge>
                    <div>
                      {t('Chat')}: <code>/v1/chat/completions</code>
                    </div>
                    <div>
                      {t('Image generation')}:{' '}
                      <code>POST /v1/images/generations</code>
                    </div>
                  </div>
                )}
                {evidence.length === 0 && (
                  <p className='text-muted-foreground'>{t('No Data')}</p>
                )}
                {evidence.map((sample) => (
                  <div
                    key={`${sample.source}-${sample.evidence_id ?? sample.run_id}`}
                    className='grid grid-cols-[minmax(0,1fr)_auto] items-start gap-2 border-b py-2'
                  >
                    <div className='min-w-0 space-y-1 text-xs break-words'>
                      <div className='flex flex-wrap items-center gap-2'>
                        <Status state={sample.state} />
                        {t(sample.source)} · {when(sample.at)}
                      </div>
                      <div className='text-muted-foreground'>
                        {t(sample.stage)} · {sample.status_code || '\u2014'} ·{' '}
                        {sample.duration_ms} ms{' '}
                        {sample.reason && `· ${t(sample.reason)}`}
                      </div>
                      {sample.request_id && (
                        <div className='font-mono break-all'>
                          {sample.request_id}
                        </div>
                      )}
                      {sample.source === 'user' && sample.key_index >= 0 && (
                        <div className='text-muted-foreground'>
                          {t('Channel key #{{number}}', {
                            number: sample.key_index + 1,
                          })}
                        </div>
                      )}
                    </div>
                    {props.access.export &&
                      Boolean(sample.run_id || sample.evidence_id) && (
                        <EvidenceButton
                          id={sample.run_id || sample.evidence_id || 0}
                          user={sample.source === 'user'}
                        />
                      )}
                  </div>
                ))}
              </div>
            </div>
          </SheetContent>
        )}
      </Sheet>
      {probe && (
        <ProbeDialog
          key={`${probe.row.id}/${probe.endpoint}`}
          row={probe.row}
          access={props.access}
          endpoint={probe.endpoint}
          onEndpoint={(endpoint) => setProbe({ ...probe, endpoint })}
          onClose={() => setProbe(undefined)}
        />
      )}
    </div>
  )
}

function ProbeDialog(props: {
  row: Row
  access: Access
  endpoint: string
  onEndpoint: (value: string) => void
  onClose: () => void
}) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const [reconcile, setReconcile] = useState<Run>()
  const selection = {
    channel_id: props.row.channel_id,
    model: props.row.model,
    endpoint: props.endpoint,
  }
  const plan = useQuery({
    queryKey: ['model-health', 'plan', selection],
    queryFn: ({ signal }) => loadHealth<Plan>('/plan', selection, signal),
    retry: false,
    staleTime: 0,
    refetchInterval: (query) =>
      query.state.data?.blocked.length === 1 &&
      query.state.data.blocked[0] === 'Monitoring queue is at capacity'
        ? 5000
        : false,
  })
  const mutation = useMutation({
    mutationFn: (p: Plan) =>
      saveHealth(
        '/probe',
        {
          ...selection,
          revision: p.revision,
          max_micro: p.template.max_micro,
        },
        'post'
      ),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ['model-health'] })
      props.onClose()
    },
  })
  if (reconcile) {
    return (
      <ReconcileDialog
        run={reconcile}
        onClose={() => setReconcile(undefined)}
      />
    )
  }
  const blockingRun = plan.data?.blocking_run
  return (
    <ConfirmDialog
      open
      onOpenChange={(open) => {
        if (!open && !mutation.isPending) props.onClose()
      }}
      title={t('Run detection')}
      desc={`${props.row.model} · ${props.row.channel}`}
      confirmText={t('Run detection')}
      disabled={!plan.data?.ready || plan.isError}
      isLoading={mutation.isPending}
      className='max-h-[90dvh] overflow-y-auto'
      handleConfirm={() => {
        if (plan.data) mutation.mutate(plan.data)
      }}
    >
      <label className='flex items-center gap-2 text-sm'>
        {t('Endpoint')}
        <NativeSelect
          value={props.endpoint}
          disabled={mutation.isPending}
          onChange={(e) => props.onEndpoint(e.target.value)}
        >
          {props.row.details.map((ep) => (
            <option key={ep.name} value={ep.name}>
              {ep.name}
            </option>
          ))}
        </NativeSelect>
      </label>
      {plan.isPending && <p className='text-sm'>{t('Loading...')}</p>}
      {plan.isError && <ErrorState onRetry={() => void plan.refetch()} />}
      {plan.data && !plan.data.ready && (
        <div className='text-sm'>
          <p className='font-medium'>{t('Detection not ready')}</p>
          <ul className='mt-1 list-disc space-y-1 ps-5'>
            {plan.data.blocked.map((reason) => (
              <li key={reason}>
                <div className='flex flex-wrap items-center gap-x-2 gap-y-1'>
                  <span>{t(reason)}</span>
                  {reason ===
                    'A detection is already running or requires reconciliation' &&
                    props.access.rules &&
                    blockingRun?.state === 'uncertain' &&
                    blockingRun.actual_micro === null && (
                      <Button
                        size='sm'
                        variant='outline'
                        onClick={() => setReconcile(blockingRun)}
                      >
                        <ClipboardCheck aria-hidden='true' />
                        {t('Verify detection cost')}
                      </Button>
                    )}
                </div>
              </li>
            ))}
          </ul>
          {blockingRun && (
            <div className='mt-3 border-t pt-3'>
              <DetectionRunSummary run={blockingRun} />
              {props.access.export && (
                <div className='mt-2'>
                  <EvidenceButton id={blockingRun.id} />
                </div>
              )}
            </div>
          )}
        </div>
      )}
      {plan.data?.ready && (
        <p className='text-sm'>
          {t('Cost ceiling')}: {money(plan.data.template.max_micro)}
        </p>
      )}
      {plan.data?.template.body && (
        <pre className='bg-muted max-h-52 overflow-auto rounded-md p-2 text-xs break-all whitespace-pre-wrap'>
          {JSON.stringify(plan.data.template.body, null, 2)}
        </pre>
      )}
    </ConfirmDialog>
  )
}
