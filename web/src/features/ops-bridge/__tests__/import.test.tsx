import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { OpsBridgeSection } from '..'
import type { ImportPlan } from '../api'

const clients: QueryClient[] = []
afterEach(() => {
  clients.forEach((client) => client.clear())
  clients.length = 0
  vi.restoreAllMocks()
})

function renderBridge() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  clients.push(client)
  return render(
    <QueryClientProvider client={client}>
      <OpsBridgeSection />
    </QueryClientProvider>
  )
}

const plan: ImportPlan = {
  id: 'preview-1',
  catalog_version: 'catalog-1',
  before: { 'local-model': { configured: { ModelRatio: 0.5 } } },
  after: {
    'local-model': { 'billing_setting.billing_expr': 'tier("ops", p * 2)' },
  },
  protected_models: ['local-model'],
  unsupported_models: {},
}

it('requires explicit overwrite and confirmation before replacing a local price', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { enabled: true, deliveries: [] },
  })
  const post = vi.spyOn(api, 'post').mockResolvedValue({ data: plan })
  renderBridge()
  await userEvent.click(
    await screen.findByRole('button', { name: 'Preview official prices' })
  )
  const selection = await screen.findByRole('checkbox', {
    name: 'Select local-model',
  })
  expect(selection).not.toBeChecked()
  await userEvent.click(selection)
  const apply = screen.getByRole('button', { name: 'Import selected prices' })
  expect(apply).toBeDisabled()
  await userEvent.click(
    screen.getByRole('checkbox', { name: 'Replace local price local-model' })
  )
  await userEvent.click(apply)
  expect(post).toHaveBeenCalledTimes(1)
  const dialog = await screen.findByRole('alertdialog')
  await userEvent.click(within(dialog).getByRole('button', { name: 'Import' }))
  expect(await screen.findByRole('status')).toHaveTextContent(
    'Prices imported; confirmation queued'
  )
  expect(post).toHaveBeenCalledWith('/api/ops-bridge/imports/preview-1/apply', {
    models: ['local-model'],
    overwrite_models: ['local-model'],
  })
  expect(apply).toBeDisabled()
})

it('keeps import available after an apply failure without reporting success', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({ data: { enabled: true } })
  vi.spyOn(api, 'post').mockImplementation(async (path) => {
    if (path === '/api/ops-bridge/imports/preview') {
      return { data: { ...plan, protected_models: [] } }
    }
    throw new Error('Catalog changed')
  })
  renderBridge()
  await userEvent.click(
    await screen.findByRole('button', { name: 'Preview official prices' })
  )
  await userEvent.click(
    await screen.findByRole('button', { name: 'Import selected prices' })
  )
  const dialog = await screen.findByRole('alertdialog')
  await userEvent.click(within(dialog).getByRole('button', { name: 'Import' }))
  await waitFor(() =>
    expect(within(dialog).getByRole('button', { name: 'Import' })).toBeEnabled()
  )
  expect(
    screen.queryByText('Prices imported; confirmation queued')
  ).not.toBeInTheDocument()
})

it('shows disabled connection without offering write actions', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({ data: { enabled: false } })
  renderBridge()
  expect(await screen.findByRole('status')).toHaveTextContent(
    'Ops connection disabled'
  )
  expect(
    screen.queryByRole('button', { name: 'Preview official prices' })
  ).not.toBeInTheDocument()
})

it('queues local pricing evidence through the dedicated sync action', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({ data: { enabled: true } })
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { queued: true } })
  renderBridge()
  await userEvent.click(
    await screen.findByRole('button', { name: 'Sync local prices to Ops' })
  )
  expect(post).toHaveBeenCalledWith('/api/ops-bridge/pricing/sync')
})

it('does not allow importing when the catalog has no supported prices', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({ data: { enabled: true } })
  vi.spyOn(api, 'post').mockResolvedValue({
    data: {
      ...plan,
      after: {},
      unsupported_models: { 'local-model': 'Unsupported call type' },
    },
  })
  renderBridge()
  await userEvent.click(
    await screen.findByRole('button', { name: 'Preview official prices' })
  )
  expect(await screen.findByText('Unsupported call type')).toBeVisible()
  expect(
    screen.getByRole('checkbox', { name: 'Select local-model' })
  ).toHaveAttribute('aria-disabled', 'true')
  expect(
    screen.getByRole('button', { name: 'Import selected prices' })
  ).toBeDisabled()
})

it('shows the configured signed connection even when the legacy bridge is off', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      enabled: false,
      connection: {
        gateway: 'station-demo',
        configured: true,
        pricing: true,
        fees: true,
        snapshots: [],
      },
    },
  })
  renderBridge()
  expect(await screen.findByText('station-demo')).toBeInTheDocument()
  expect(screen.queryByText('Ops connection disabled')).not.toBeInTheDocument()
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { matches: true } })
  expect(screen.queryByLabelText('OPS station secret')).toBeNull()
  expect(screen.getByText('********')).toBeVisible()
  await userEvent.click(
    screen.getByRole('button', { name: 'Edit OPS connection' })
  )
  const input = screen.getByLabelText('OPS station secret')
  await userEvent.type(input, 'example-key')
  await userEvent.click(
    screen.getByRole('button', { name: 'Verify station key' })
  )
  expect(await screen.findByText('Key matches')).toBeInTheDocument()
  expect(input).toHaveValue('')
  expect(post).toHaveBeenCalledWith('/api/ops-bridge/verify-key', {
    secret: 'example-key',
  })
  expect(
    screen.queryByRole('button', { name: 'Preview official prices' })
  ).not.toBeInTheDocument()
})
it('connects an unconfigured station only after a scoped proof and clears the secret', async () => {
  const user = userEvent.setup()
  vi.spyOn(api, 'get').mockImplementation(async (path) =>
    path === '/api/verify/methods'
      ? {
          data: {
            success: true,
            data: {
              scope: 'ops.station.write',
              methods: [{ method: '2fa', available: true }],
              oauth_providers: [],
              password_encryption_enabled: false,
            },
          },
        }
      : {
          data: {
            enabled: false,
            connection: {
              url: '',
              gateway: '',
              configured: false,
              revision: 'environment',
            },
          },
        }
  )
  const post = vi.spyOn(api, 'post').mockImplementation(async (path) =>
    path === '/api/verify'
      ? {
          data: {
            success: true,
            data: {
              proof_token: 'local-proof',
              scope: 'ops.station.write',
              method: '2fa',
              expires_at: Math.floor(Date.now() / 1000) + 90,
            },
          },
        }
      : { data: { result: 'saved' } }
  )
  renderBridge()
  await user.click(
    await screen.findByRole('button', { name: 'Edit OPS connection' })
  )
  await user.type(
    await screen.findByLabelText('OPS base URL'),
    'https://ops.example.org'
  )
  await user.type(screen.getByLabelText('Station ID'), 'demo-one')
  const secret = screen.getByLabelText('OPS station secret')
  await user.type(secret, 'station-only-test-secret')
  await user.click(screen.getByRole('button', { name: 'Verify and save' }))
  const code = await screen.findByLabelText('Authenticator code or backup code')
  expect(post).not.toHaveBeenCalled()
  await user.type(code, '123456')
  await user.click(screen.getByRole('button', { name: 'Verify' }))
  expect(await screen.findByText('OPS connection saved')).toBeVisible()
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(post).toHaveBeenCalledWith(
    '/api/ops-bridge/station',
    {
      url: 'https://ops.example.org',
      gateway: 'demo-one',
      revision: 'environment',
      secret: 'station-only-test-secret',
    },
    expect.objectContaining({
      headers: { 'X-Security-Proof': 'local-proof' },
      skipAuthRefresh: true,
    })
  )
})

it('retains a bound station and cancels a key change without sending the secret', async () => {
  const user = userEvent.setup()
  vi.spyOn(api, 'get').mockImplementation(async (path) =>
    path === '/api/verify/methods'
      ? {
          data: {
            success: true,
            data: {
              scope: 'ops.station.write',
              methods: [{ method: '2fa', available: true }],
              oauth_providers: [],
              password_encryption_enabled: false,
            },
          },
        }
      : {
          data: {
            enabled: false,
            connection: {
              url: 'https://ops.example.org',
              gateway: 'demo-one',
              configured: true,
              revision: 'one',
            },
          },
        }
  )
  const post = vi.spyOn(api, 'post')
  renderBridge()
  await user.click(
    await screen.findByRole('button', { name: 'Edit OPS connection' })
  )
  expect(await screen.findByLabelText('OPS console URL')).toBeEnabled()
  expect(screen.getByLabelText('Station ID')).toHaveAttribute('readonly')
  const input = screen.getByLabelText('OPS station secret')
  expect(input).toHaveValue('')
  await user.type(input, 'new-key-for-local-test')
  await user.click(screen.getByRole('button', { name: 'Verify and save' }))
  await user.click(await screen.findByRole('button', { name: 'Cancel' }))
  await waitFor(() => expect(input).toHaveValue(''))
  expect(post).not.toHaveBeenCalled()
})

it('shows the OPS console and tests the stored connection without sending a secret', async () => {
  const user = userEvent.setup()
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      enabled: false,
      connection: {
        configured: true,
        url: 'https://ops.internal',
        console_url: 'https://console.example.org:8443',
        gateway: 'demo-one',
        partial_rollout: true,
        revision: 'environment',
      },
    },
  })
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValueOnce({ data: { connected: true } })
    .mockResolvedValueOnce({ data: { connected: false } })
  renderBridge()
  expect(
    await screen.findByRole('link', {
      name: 'https://console.example.org:8443',
    })
  ).toHaveAttribute('href', 'https://console.example.org:8443')
  expect(screen.queryByDisplayValue('https://ops.internal')).toBeNull()
  expect(screen.queryByText(/Some workers still use/)).toBeNull()
  const button = screen.getByRole('button', { name: 'Test Connection' })
  await user.click(button)
  expect(await screen.findByText('Connection successful')).toBeVisible()
  expect(post).toHaveBeenCalledWith('/api/ops-bridge/test-station')
  await user.click(button)
  expect(await screen.findByText('Connection failed')).toBeVisible()
  expect(screen.queryByText('Connection successful')).toBeNull()
  const edit = screen.getByRole('button', { name: 'Edit OPS connection' })
  await user.click(edit)
  expect(screen.getByLabelText('OPS console URL')).toBeEnabled()
  const input = screen.getByLabelText('OPS station secret')
  await user.type(input, 'new-key')
  expect(screen.getByText(/Before rotating/)).toBeVisible()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
  await user.click(edit)
  expect(screen.getByLabelText('OPS station secret')).toHaveValue('')
  expect(screen.queryByText(/Before rotating/)).toBeNull()
})
it('keeps the rotation reminder visible when the saved key differs from the worker key', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      enabled: false,
      connection: {
        configured: true,
        url: 'https://ops.example.org',
        gateway: 'demo-one',
        partial_rollout: true,
        rotation_pending: true,
      },
    },
  })
  renderBridge()
  expect(await screen.findByText(/The new key is saved/)).toBeVisible()
})

it('explains receipt totals and distinguishes a successful empty discount list from an error', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      enabled: false,
      connection: {
        gateway: 'demo',
        configured: true,
        pricing: true,
        fees: true,
        snapshots: [
          { kind: 'models', items: 13, checked: 100 },
          { kind: 'discounts', items: 0, checked: 100 },
        ],
      },
    },
  })
  renderBridge()
  expect(
    await screen.findByRole('button', { name: /Discounts.*0/ })
  ).toBeVisible()
  for (const [label, help] of [
    ['Models', /off-sale/],
    ['Discounts', /distributors and users/],
    ['Fee lookup', /switch/],
    ['Official prices', /price list/],
  ] as const) {
    const button = await screen.findByRole('button', {
      name: new RegExp(`^${label}`),
    })
    await userEvent.tab()
    button.focus()
    expect(await screen.findByText(help)).toBeVisible()
    button.blur()
    await waitFor(() => expect(screen.queryByRole('tooltip')).toBeNull())
  }
})
