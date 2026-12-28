import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  fireEvent,
  render,
  screen,
  within,
  waitFor,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/http-client'

import type { Access, Overview, Run } from '../api'
import { HealthOverview } from '../overview'

const originalAdapter = api.defaults.adapter
const clients: QueryClient[] = []

afterEach(() => {
  api.defaults.adapter = originalAdapter
  for (const client of clients.splice(0)) client.clear()
})

it.each([
  ['missing', 'Template required'],
  ['draft', 'Template needs confirmation'],
] as const)(
  'shows a %s video template as waiting and prevents submission',
  async (templateState, label) => {
    const data: Overview = {
      rows: [
        {
          id: 'video-4',
          channel_id: 4,
          channel: 'Fixture provider',
          model: 'Video model',
          upstream: 'upstream-video',
          type: 'video',
          groups: ['default'],
          state: 'waiting',
          paused: false,
          details: [
            {
              name: 'openai-video',
              state: 'waiting',
              stale: false,
              configured: false,
              template_state: templateState,
              next_at: 0,
              last_user: 0,
              last_probe: 0,
              last_probe_source: '',
              user_count: 0,
              user_ok: 0,
              probe_count: 0,
              probe_ok: 0,
              excluded: 0,
              recent: [],
            },
          ],
        },
      ],
      total: 1,
      counts: { waiting: 1 },
    }
    api.defaults.adapter = async (config) => ({
      data: {
        success: true,
        data: config.url?.endsWith('/plan')
          ? { template: {}, ready: false, blocked: ['Template required'] }
          : data,
      },
      status: 200,
      statusText: 'OK',
      headers: {},
      config,
    })
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    clients.push(client)
    const user = userEvent.setup()
    render(
      <QueryClientProvider client={client}>
        <HealthOverview
          access={{
            probe: true,
            rules: true,
            notify: true,
            export: true,
            worker: true,
          }}
          onRules={vi.fn()}
        />
      </QueryClientProvider>
    )

    const row = await screen.findByRole('row', { name: /Video model/ })
    const distribution = screen.getByRole('region', {
      name: 'Health distribution',
    })
    expect(within(distribution).getByText('waiting')).toBeVisible()
    expect(within(distribution).getAllByText('1')).toHaveLength(1)
    const outcomes = screen.getByRole('region', { name: 'Call outcomes' })
    expect(within(outcomes).getByText('No completed samples')).toBeVisible()
    expect(within(row).getByText('waiting')).toBeVisible()
    expect(within(row).queryByText('upstream-video')).not.toBeInTheDocument()
    expect(screen.getAllByRole('columnheader').at(-1)).toHaveTextContent(
      'Actions'
    )
    await user.click(within(row).getByRole('button', { name: /openai-video/ }))
    expect(await screen.findByText(label)).toBeVisible()
    await user.keyboard('{Escape}')
    await user.click(within(row).getByRole('button', { name: 'Run detection' }))

    const details = await screen.findByRole('alertdialog')
    expect(await within(details).findByText('Template required')).toBeVisible()
    expect(
      within(details).getByRole('button', { name: 'Run detection' })
    ).toBeDisabled()
  }
)

it('keeps all matching outcome totals unchanged across pages and page sizes', async () => {
  api.defaults.adapter = async (config) => {
    const empty = config.params.q === 'missing-model'
    return {
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: {
        success: true,
        data: empty
          ? {
              total: 0,
              counts: {},
              rows: [],
              outcomes: {
                user_count: 0,
                user_ok: 0,
                probe_count: 0,
                probe_ok: 0,
              },
            }
          : {
              total: 25,
              counts: { healthy: 25 },
              outcomes: {
                user_count: 106,
                user_ok: 104,
                probe_count: 33,
                probe_ok: 32,
              },
              rows: [
                {
                  id: 'text-1',
                  model: 'Text fixture',
                  channel: 'Fixture',
                  details: [
                    {
                      name: 'openai',
                      state: 'healthy',
                      last_probe: 0,
                      last_user: 0,
                      recent: [],
                      user_count: 6,
                      user_ok: 4,
                      probe_count: 3,
                      probe_ok: 2,
                    },
                  ],
                },
              ],
            },
      },
    }
  }
  const client = new QueryClient()
  clients.push(client)
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <HealthOverview
        access={{
          probe: false,
          rules: false,
          notify: false,
          export: false,
          worker: false,
        }}
        onRules={vi.fn()}
      />
    </QueryClientProvider>
  )
  const outcomes = within(
    await screen.findByRole('region', { name: 'Call outcomes' })
  )
  expect(
    outcomes.getByText('succeeded: 104 · Failed or unconfirmed: 2')
  ).toBeVisible()
  expect(
    outcomes.getByText('succeeded: 32 · Failed or unconfirmed: 1')
  ).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Go to next page' }))
  expect(
    await screen.findByText('succeeded: 104 · Failed or unconfirmed: 2')
  ).toBeVisible()
  expect(screen.getByPlaceholderText('Channel or model')).toHaveAccessibleName(
    'Channel or model'
  )
  expect(screen.getByRole('region', { name: 'Monitored models' })).toHaveClass(
    'overflow-hidden'
  )
  await user.click(screen.getByRole('combobox', { name: '' }))
  await user.click(await screen.findByRole('option', { name: /^50$/ }))
  await waitFor(() =>
    expect(
      screen.getByText('succeeded: 104 · Failed or unconfirmed: 2')
    ).toBeVisible()
  )
  await user.type(screen.getByLabelText('Channel or model'), 'missing-model')
  await user.click(screen.getByRole('button', { name: 'Search' }))
  expect(
    await screen.findByText('No matching models', { selector: 'p' })
  ).toBeVisible()
  expect(screen.getByText('No completed samples')).toBeVisible()
  expect(screen.queryByText('Text fixture')).not.toBeInTheDocument()
})

it('keeps the range picker in a popover and queries only confirmed ranges up to seven days', async () => {
  const requests: { from: number; to: number; page: number }[] = []
  api.defaults.adapter = async (config) => {
    requests.push(config.params)
    return {
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: { success: true, data: { rows: [], total: 0, counts: {} } },
    }
  }
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  clients.push(client)
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <HealthOverview
        access={{
          probe: false,
          rules: false,
          notify: false,
          export: false,
          worker: false,
        }}
        onRules={vi.fn()}
      />
    </QueryClientProvider>
  )
  await screen.findByRole('region', { name: 'Health distribution' })
  const range = screen.getByRole('button', { name: 'Time range' })
  expect(screen.queryByLabelText('Start Time')).not.toBeInTheDocument()
  await user.click(range)
  expect(range).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByLabelText('Start Time')).toBeVisible()
  expect(
    screen.queryByRole('button', { name: 'Current month' })
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Last 7 days' }))
  expect(range).toHaveAttribute('aria-expanded', 'false')
  expect(requests).toHaveLength(1)
  await user.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() => {
    const last = requests.at(-1)
    expect(last && last.to - last.from).toBe(7 * 86400)
  })
  await user.click(range)
  const start = screen.getByLabelText('Start Time')
  const end = screen.getByLabelText('End Time')
  fireEvent.change(start, { target: { value: '2026-10-01T12:00:00' } })
  fireEvent.change(end, { target: { value: '2026-10-09T12:00:00' } })
  const before = requests.length
  await user.click(screen.getByRole('button', { name: /^Confirm$/ }))
  expect(screen.getByRole('alert')).toHaveTextContent(
    'Select a time range of at most 7 days'
  )
  expect(start).toHaveAttribute('aria-invalid', 'true')
  expect(requests).toHaveLength(before)
  expect(range).toHaveAttribute('aria-expanded', 'true')
  fireEvent.change(end, { target: { value: '2026-10-02T12:00:00' } })
  expect(start).not.toHaveAttribute('aria-invalid')
  await user.click(screen.getByRole('button', { name: /^Confirm$/ }))
  expect(range).toHaveAttribute('aria-expanded', 'false')
  expect(requests).toHaveLength(before)
  await user.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() => expect(requests).toHaveLength(before + 1))
  const custom = requests.at(-1)
  expect(custom).toBeDefined()
  if (!custom) throw new Error('Expected a custom time-range request')
  expect(custom.to - custom.from).toBe(86400)
  expect(custom.page).toBe(1)
  expect(screen.getAllByText(/\d{4}.*\u2013.*\d{4}/)).toHaveLength(2)
  await user.click(range)
  fireEvent.change(screen.getByLabelText('Start Time'), {
    target: { value: '' },
  })
  await user.click(screen.getByRole('button', { name: /^Confirm$/ }))
  expect(screen.getByRole('alert')).toHaveTextContent(
    'Select both start and end times'
  )
  expect(requests).toHaveLength(before + 1)
  await user.keyboard('{Escape}')
  await user.click(screen.getByRole('button', { name: 'Reset filters' }))
  await waitFor(() => {
    const last = requests.at(-1)
    expect(last && last.to - last.from).toBe(86400)
  })
  expect(screen.queryByLabelText('Start Time')).not.toBeInTheDocument()
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
})

function blockingDetectionFixture(state: string, rules = true) {
  const run: Run = {
    id: 290,
    channel_id: 7,
    model: 'kimi-k3',
    upstream: 'upstream-kimi',
    endpoint: 'claude',
    source: 'scheduled',
    state,
    stage: 'submission',
    reason: 'upstream_http_error',
    status_code: 503,
    actual_micro: null,
    created_at: 1796208529,
    request_id: 'fixture-request-290',
    upstream_task_id: '',
  }
  const data: Overview = {
    total: 1,
    counts: { abnormal: 1 },
    rows: [
      {
        id: 'kimi-7',
        channel_id: 7,
        channel: 'uzoom-Kimi',
        model: 'kimi-k3',
        upstream: 'upstream-kimi',
        type: 'llm',
        groups: ['default'],
        state: 'abnormal',
        paused: false,
        details: [
          {
            name: 'openai',
            state: 'abnormal',
            stale: false,
            configured: true,
            next_at: 0,
            last_user: 0,
            last_probe: 0,
            last_probe_source: '',
            user_count: 0,
            user_ok: 0,
            probe_count: 0,
            probe_ok: 0,
            excluded: 0,
            recent: [],
          },
        ],
      },
    ],
  }
  const access: Access = {
    probe: true,
    rules,
    notify: false,
    export: true,
    worker: true,
  }
  return { run, data, access }
}

it('isolates live route details by model and prevents probes on auto-disabled routes', async () => {
  const { data, access } = blockingDetectionFixture('waiting')
  data.rows.push({
    ...data.rows[0],
    id: 'off',
    channel_id: 8,
    channel: 'Stopped',
    paused: true,
  })
  data.route_states = {
    7: [
      {
        model: 'kimi-k3',
        key_number: 2,
        state: 'cooldown',
        reason: 'rate_limit',
        code: 429,
        until: Math.floor(Date.now() / 1000) + 30,
        strict: true,
      },
      { model: 'other', key_number: 1, state: 'probing' },
    ],
    8: [{ model: '', state: 'disabled', reason: 'auth', code: 401 }],
  }
  api.defaults.adapter = async (config) => ({
    data: { success: true, data },
    status: 200,
    statusText: 'OK',
    headers: {},
    config,
  })
  const client = new QueryClient()
  clients.push(client)
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <HealthOverview access={access} onRules={vi.fn()} />
    </QueryClientProvider>
  )
  const trigger = await screen.findByRole('button', {
    name: 'Temporary cooldown',
  })
  trigger.focus()
  await user.keyboard('{Enter}')
  const details = await screen.findByRole('dialog', { name: 'Route status' })
  expect(details).toHaveTextContent('HTTP 429')
  expect(details).toHaveTextContent('Key #2')
  expect(details).toHaveTextContent('Upstream wait:')
  expect(details).not.toHaveTextContent('other')
  await user.keyboard('{Escape}')
  const off = screen.getByRole('row', { name: /Stopped/ })
  expect(
    within(off).queryByRole('button', { name: 'Run detection' })
  ).not.toBeInTheDocument()
  await user.click(within(off).getByRole('button', { name: 'Auto Disabled' }))
  expect(await screen.findByText('Manual review required')).toBeVisible()
})

it('shows chat failures separately from the image endpoint and links their evidence', async () => {
  const { data, access } = blockingDetectionFixture('waiting')
  const model = 'doubao-seedream-5.0-flash'
  data.counts = { waiting: 1 }
  Object.assign(data.rows[0], {
    model,
    upstream: model,
    type: 'image',
    state: 'waiting',
  })
  data.rows[0].details[0] = {
    ...data.rows[0].details[0],
    name: 'image-generation',
    state: 'waiting',
    chat_failures: 16,
    recent_chat_failures: [
      {
        source: 'user',
        state: 'excluded',
        stage: '/v1/chat/completions',
        reason: 'InvalidEndpointOrModel.NotFound',
        status_code: 404,
        at: 1796100000,
        duration_ms: 120,
        request_id: 'chat-404',
        key_index: 0,
        run_id: 0,
        evidence_id: 321,
      },
    ],
  }
  api.defaults.adapter = async (config) => ({
    data: { success: true, data },
    status: 200,
    statusText: 'OK',
    headers: {},
    config,
  })
  const client = new QueryClient()
  clients.push(client)
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <HealthOverview access={access} onRules={vi.fn()} />
    </QueryClientProvider>
  )
  const row = await screen.findByRole('row', { name: /doubao-seedream/ })
  expect(row).toHaveTextContent('/v1/chat/completions')
  expect(row).toHaveTextContent('Failures: 16')
  await user.click(
    within(row).getByRole('button', { name: /image-generation/ })
  )
  const sheet = await screen.findByRole('dialog')
  expect(sheet).toHaveTextContent('/v1/images/generations')
  expect(sheet).toHaveTextContent('chat-404')
  expect(sheet).toHaveTextContent('InvalidEndpointOrModel.NotFound')
  expect(sheet).not.toHaveTextContent('No Data')
})

it('labels only the covered endpoint and keeps real probe history and manual detection', async () => {
  const { data, access } = blockingDetectionFixture('abnormal')
  const details = data.rows[0].details
  const last = 1796100000
  const userAt = last + 300
  details.push({ ...details[0], name: 'claude' })
  details[0] = {
    ...details[0],
    last_probe: last,
    last_probe_source: 'manual',
    covered_by_user_at: userAt,
    coverage_seconds: 7 * 86400,
    next_at: userAt + 7 * 86400,
  }
  api.defaults.adapter = async (config) => ({
    data: { success: true, data },
    status: 200,
    statusText: 'OK',
    headers: {},
    config,
  })
  const client = new QueryClient()
  clients.push(client)
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <HealthOverview access={access} onRules={vi.fn()} />
    </QueryClientProvider>
  )
  const row = await screen.findByRole('row', { name: /kimi-k3/ })
  const badge = within(row).getByText('User success in the last 7 days')
  expect(badge).toHaveTextContent('openai')
  expect(badge).not.toHaveTextContent('claude')
  expect(
    within(row).getByText(new Date(last * 1000).toLocaleString())
  ).toBeVisible()
  expect(
    within(row).getByRole('button', { name: 'Run detection' })
  ).toBeEnabled()
  await user.click(within(row).getByRole('button', { name: /openai/ }))
  const sheet = await screen.findByRole('dialog')
  expect(
    within(sheet).getByText(/Automatic detection is skipped/)
  ).toHaveTextContent(new Date(userAt * 1000).toLocaleString())
})

it('shows the monitoring token block and only refreshes the plan when the queue frees up', async () => {
  const { data, access } = blockingDetectionFixture('waiting')
  const quota = 'Dedicated monitoring token quota exhausted'
  const queue = 'Monitoring queue is at capacity'
  let blocked = [quota, queue]
  const posts: string[] = []
  api.defaults.adapter = async (config) => {
    if (config.method === 'post') posts.push(config.url ?? '')
    return {
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: {
        success: true,
        data: config.url?.endsWith('/plan')
          ? { ready: !blocked.length, blocked, template: { body: {} } }
          : data,
      },
    }
  }
  const client = new QueryClient()
  clients.push(client)
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <HealthOverview access={access} onRules={vi.fn()} />
    </QueryClientProvider>
  )
  await user.click(await screen.findByRole('button', { name: 'Run detection' }))
  const modal = within(await screen.findByRole('alertdialog'))
  expect(await modal.findByText(quota)).toBeVisible()
  const confirm = modal.getByRole('button', { name: 'Run detection' })
  expect(confirm).toBeDisabled()
  blocked = [queue]
  await client.invalidateQueries({ queryKey: ['model-health', 'plan'] })
  await waitFor(() => expect(modal.queryByText(quota)).toBeNull())
  expect(confirm).toBeDisabled()
  blocked = []
  await client.invalidateQueries({ queryKey: ['model-health', 'plan'] })
  await waitFor(() => expect(confirm).toBeEnabled())
  expect(posts).toEqual([])
})

it('verifies the exact blocking record beside the warning and refreshes readiness without rerunning detection', async () => {
  const { run, data, access } = blockingDetectionFixture('uncertain')
  const posted: { url: string; data: unknown }[] = []
  let reconciled = false
  let fail = true
  api.defaults.adapter = async (config) => {
    if (config.method === 'post') {
      posted.push({
        url: config.url ?? '',
        data: JSON.parse(config.data as string),
      })
      if (fail) throw new Error('Reconciliation failed')
      reconciled = true
    }
    return {
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: {
        success: true,
        data: config.url?.endsWith('/plan')
          ? {
              ready: reconciled,
              blocked: reconciled
                ? []
                : ['A detection is already running or requires reconciliation'],
              blocking_run: reconciled ? undefined : run,
              template: { max_micro: 100, body: {} },
            }
          : data,
      },
    }
  }
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  clients.push(client)
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <HealthOverview access={access} onRules={vi.fn()} />
    </QueryClientProvider>
  )
  await user.click(await screen.findByRole('button', { name: 'Run detection' }))
  const probe = await screen.findByRole('alertdialog')
  expect(await within(probe).findByText('fixture-request-290')).toBeVisible()
  expect(within(probe).getByText('#290')).toBeVisible()
  expect(
    within(probe).getByRole('button', { name: 'Run detection' })
  ).toBeDisabled()
  await user.click(
    within(probe).getByRole('button', { name: 'Verify detection cost' })
  )
  const verify = screen.getByRole('alertdialog', {
    name: 'Verify detection cost',
  })
  expect(within(verify).getByText('#290')).toBeVisible()
  expect(within(verify).getByText('claude')).toBeVisible()
  expect(within(verify).getByText('fixture-request-290')).toBeVisible()
  expect(
    within(verify).getByText(
      'The last detection has no confirmed final result. Verify that the original request has ended and check its charge before allowing another paid detection. Verification does not send a new request, charge again, or change wallet balances or OPS fees.'
    )
  ).toBeVisible()
  const amount = within(verify).getByLabelText('Verified cost (CNY)')
  expect(amount).toHaveAccessibleDescription(
    'Enter the final charge confirmed in the original detection billing record. Enter 0 only after confirming there was no charge. If the result or charge is unknown, cancel and keep it pending.'
  )
  expect(amount).toHaveValue(null)
  expect(
    within(verify).getByRole('button', { name: 'Reconcile' })
  ).toBeDisabled()
  await user.type(amount, '0')
  await user.click(within(verify).getByRole('button', { name: 'Reconcile' }))
  await waitFor(() => expect(posted).toHaveLength(1))
  expect(
    screen.getByRole('alertdialog', { name: 'Verify detection cost' })
  ).toBeVisible()
  expect(within(verify).getByLabelText('Verified cost (CNY)')).toHaveValue(0)
  fail = false
  await user.click(within(verify).getByRole('button', { name: 'Reconcile' }))
  await waitFor(() =>
    expect(
      screen.queryByRole('alertdialog', { name: 'Verify detection cost' })
    ).not.toBeInTheDocument()
  )
  expect(
    await screen.findByRole('button', { name: 'Run detection', hidden: false })
  ).toBeVisible()
  const refreshed = screen.getByRole('alertdialog', { name: 'Run detection' })
  await waitFor(() =>
    expect(
      within(refreshed).getByRole('button', { name: 'Run detection' })
    ).toBeEnabled()
  )
  expect(posted).toEqual([
    { url: '/api/model-health/reconcile', data: { id: 290, actual_micro: 0 } },
    { url: '/api/model-health/reconcile', data: { id: 290, actual_micro: 0 } },
  ])
})

it.each([
  ['submitting', true],
  ['uncertain', false],
] as const)(
  'shows the %s blocker but prevents verification when rules permission is %s',
  async (state, rules) => {
    const { run, data, access } = blockingDetectionFixture(state, rules)
    api.defaults.adapter = async (config) => ({
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: {
        success: true,
        data: config.url?.endsWith('/plan')
          ? {
              ready: false,
              template: {},
              blocked: [
                'A detection is already running or requires reconciliation',
              ],
              blocking_run: run,
            }
          : data,
      },
    })
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    clients.push(client)
    const user = userEvent.setup()
    render(
      <QueryClientProvider client={client}>
        <HealthOverview access={access} onRules={vi.fn()} />
      </QueryClientProvider>
    )
    await user.click(
      await screen.findByRole('button', { name: 'Run detection' })
    )
    const dialog = await screen.findByRole('alertdialog')
    expect(await within(dialog).findByText('#290')).toBeVisible()
    expect(within(dialog).getByText(state)).toBeVisible()
    expect(
      within(dialog).queryByRole('button', { name: 'Verify detection cost' })
    ).not.toBeInTheDocument()
    expect(
      within(dialog).getByRole('button', { name: 'Run detection' })
    ).toBeDisabled()
  }
)
