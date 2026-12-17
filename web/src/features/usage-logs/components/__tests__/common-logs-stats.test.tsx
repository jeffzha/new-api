/* Copyright (C) 2023-2026 QuantumNous
 * SPDX-License-Identifier: AGPL-3.0-or-later
 */
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { STATUS_QUERY_KEY } from '@/lib/status-query'
import { useAuthStore } from '@/stores/auth-store'

import { CommonLogsStats } from '../common-logs-stats'
import { UsageLogsProvider } from '../usage-logs-provider'

let client: QueryClient
async function renderStats(role = 100) {
  vi.spyOn(window, 'scrollTo').mockImplementation(() => {})
  useAuthStore.getState().auth.setUser({ id: 1, username: 'preview', role })
  client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  client.setQueryData(STATUS_QUERY_KEY, { ops_fees_enabled: true })
  const root = createRootRoute()
  const auth = createRoute({ getParentRoute: () => root, id: '_authenticated' })
  const route = createRoute({
    getParentRoute: () => auth,
    path: '/usage-logs/$section',
    validateSearch: (s: Record<string, unknown>) => s,
    component: () => (
      <UsageLogsProvider>
        <CommonLogsStats />
      </UsageLogsProvider>
    ),
  })
  const router = createRouter({
    routeTree: root.addChildren([auth.addChildren([route])]),
    history: createMemoryHistory({ initialEntries: ['/usage-logs/common'] }),
  })
  await router.load()
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
}

afterEach(() => {
  cleanup()
  client?.clear()
  vi.restoreAllMocks()
  useAuthStore.getState().auth.reset()
})

it.each([1, 10])(
  'only shows plain usage for role %i, even with cached fees',
  async (role) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          quota: 999,
          rpm: 1,
          tpm: 2,
          ops_fee: {
            net_amount: '8.12',
            amount: '9.13',
            confirmed: 3,
            pending: 5,
            net_pending: 3,
            refunded: 1,
          },
        },
      },
    })
    await renderStats(role)
    await screen.findByText('Usage')
    for (const label of [
      'Net charged',
      'OPS calculated fee',
      'Pending deductions',
      'Calculating fee',
      'Fully refunded',
      'Unavailable',
    ]) {
      expect(screen.queryByText(label)).not.toBeInTheDocument()
    }
  }
)

it('shows unavailable statistics on failure and retries without presenting zero or legacy fees', async () => {
  const get = vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: false, message: 'statistics timeout' },
  })
  await renderStats()
  await screen.findByRole('button', { name: 'Retry' })
  expect(screen.getAllByText('Unavailable')).toHaveLength(3)
  expect(screen.queryByText('0')).not.toBeInTheDocument()
  get.mockResolvedValue({
    data: {
      success: true,
      data: {
        quota: 999,
        rpm: 4,
        tpm: 200,
        ops_fee: {
          amount: '0.123456',
          net_amount: '0.000000',
          net_confirmed: 5,
          net_pending: 1,
          currency: 'CNY',
          confirmed: 4,
          pending: 2,
          historical: 7,
          missing_basis: 8,
          refunded: 9,
        },
      },
    },
  })
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await screen.findByText('¥0.123456')
  expect(screen.getByText('Net charged')).toBeVisible()
  expect(screen.getByText('¥0.000000')).toBeVisible()
  expect(screen.getByText('OPS calculated fee')).toBeVisible()
  expect(screen.getByText('Pending deductions')).toBeVisible()
  expect(screen.getByText('Calculating fee')).toBeVisible()
  expect(screen.getByText('Historical fee not synced')).toBeVisible()
  expect(screen.getByText('Missing billing basis')).toBeVisible()
  expect(screen.getByText('Fully refunded')).toBeVisible()
  expect(screen.getByText('200')).toBeVisible()
  expect(screen.queryByText('Unavailable')).not.toBeInTheDocument()

  // A failed refresh must not keep the previous filter's amount visible.
  get.mockRejectedValue(new Error('network unavailable'))
  await act(async () => {
    await client.invalidateQueries({ queryKey: ['usage-logs-stats'] })
  })
  await waitFor(() =>
    expect(screen.getAllByText('Unavailable')).toHaveLength(3)
  )
  expect(screen.queryByText('¥0.123456')).not.toBeInTheDocument()
})

it('does not fall back to a quota estimate when OPS statistics are missing', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: { quota: 999, rpm: 1, tpm: 2 } },
  })
  await renderStats()
  await screen.findByRole('button', { name: 'Retry' })
  expect(screen.getAllByText('Unavailable')).toHaveLength(3)
})
