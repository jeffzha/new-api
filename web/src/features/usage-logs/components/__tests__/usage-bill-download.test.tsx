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
import { Blob as NodeBlob } from 'node:buffer'

import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { AxiosError, AxiosHeaders } from 'axios'
import { toast } from 'sonner'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { CommonLogsHeaderActions } from '../common-logs-header-actions'
import { UsageLogsProvider, useLogsViewScope } from '../usage-logs-provider'

function DownloadFixture() {
  const scope = useLogsViewScope()
  return (
    <>
      {scope.canManageScope && (
        <button type='button' onClick={() => scope.setViewScope('self')}>
          Only Mine
        </button>
      )}
      <CommonLogsHeaderActions />
    </>
  )
}

function DownloadFixtureProvider() {
  return (
    <UsageLogsProvider>
      <DownloadFixture />
    </UsageLogsProvider>
  )
}

function renderDownload(initialEntry: string) {
  const root = createRootRoute()
  const auth = createRoute({
    getParentRoute: () => root,
    id: '_authenticated',
  })
  const logs = createRoute({
    getParentRoute: () => auth,
    path: '/usage-logs/$section',
    component: DownloadFixtureProvider,
    validateSearch: (search: Record<string, unknown>) => search,
  })
  const router = createRouter({
    routeTree: root.addChildren([auth.addChildren([logs])]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
  })
  render(<RouterProvider router={router} />)
}

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  useAuthStore.getState().auth.setUser(null)
})

it.each([
  { label: 'Consume', type: 2, relayFilters: true },
  { label: 'Top-up', type: 1, relayFilters: false },
  { label: 'Quota Adjustment', type: 8, relayFilters: false },
  { label: 'System', type: 4, relayFilters: false },
  { label: 'Error', type: 5, relayFilters: true },
  { label: 'Refund', type: 6, relayFilters: true },
])(
  'exports $label with its own type and applicable filters',
  async (testCase) => {
    useAuthStore
      .getState()
      .auth.setUser({ id: 7, username: 'owner', role: ROLE.USER })
    const get = vi
      .spyOn(api, 'get')
      .mockResolvedValue({ data: new Blob(['bill']) })
    vi.stubGlobal(
      'URL',
      Object.assign(class extends URL {}, {
        createObjectURL: vi.fn(() => 'blob:bill'),
        revokeObjectURL: vi.fn(),
      })
    )
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(
      () => undefined
    )
    renderDownload(
      '/usage-logs/common?type=5&model=deepseek-chat&group=premium&username=other&channel=7'
    )
    await userEvent.click(
      await screen.findByRole('button', { name: 'Download bill' })
    )
    await userEvent.click(screen.getByRole('combobox', { name: 'Type' }))
    await userEvent.click(
      await screen.findByRole('option', { name: testCase.label })
    )
    await userEvent.click(screen.getByRole('button', { name: 'Download bill' }))
    await waitFor(() => expect(get).toHaveBeenCalledOnce())
    const url = String(get.mock.calls[0][0])
    expect(url).toContain('/api/log/self/export?')
    expect(new URL(url, 'http://localhost').searchParams.get('type')).toBe(
      String(testCase.type)
    )
    expect(url.includes('model_name=deepseek-chat')).toBe(testCase.relayFilters)
    expect(url).not.toContain('username=')
    expect(url).not.toContain('channel=')
  }
)

it.each([ROLE.USER, ROLE.ADMIN, ROLE.SUPER_ADMIN])(
  'restricts comprehensive summary to the super administrator (role %i)',
  async (role) => {
    useAuthStore.getState().auth.setUser({ id: 1, username: 'viewer', role })
    renderDownload('/usage-logs/common')
    await userEvent.click(
      await screen.findByRole('button', { name: 'Download bill' })
    )
    await userEvent.click(screen.getByRole('combobox', { name: 'Type' }))
    const option = screen.queryByRole('option', {
      name: 'Comprehensive summary',
    })
    if (role === ROLE.SUPER_ADMIN) {
      expect(option).toBeVisible()
      await userEvent.click(
        screen.getByRole('option', { name: 'Comprehensive summary' })
      )
      expect(screen.getByRole('combobox', { name: 'Type' })).toHaveTextContent(
        'Comprehensive summary'
      )
    } else {
      expect(option).not.toBeInTheDocument()
    }
  }
)

it.each([
  {
    role: ROLE.ADMIN,
    endpoint: '/api/log/export',
    adminFilters: ['channel=7'],
    selfScope: false,
  },
  {
    role: ROLE.ADMIN,
    endpoint: '/api/log/self/export',
    adminFilters: [],
    selfScope: true,
  },
  {
    role: ROLE.USER,
    endpoint: '/api/log/self/export',
    adminFilters: [],
    selfScope: false,
  },
])(
  'downloads the $endpoint bill with filters allowed for its scope',
  async (testCase) => {
    useAuthStore
      .getState()
      .auth.setUser({ id: 1, username: 'viewer', role: testCase.role })
    const blob = new Blob(['bill'])
    const get = vi.spyOn(api, 'get').mockResolvedValue({ data: blob })
    const createObjectURL = vi.fn(() => 'blob:usage-bill')
    const revokeObjectURL = vi.fn()
    vi.stubGlobal(
      'URL',
      Object.assign(class extends URL {}, { createObjectURL, revokeObjectURL })
    )
    const click = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(() => undefined)

    renderDownload(
      '/usage-logs/common?model=deepseek-chat&group=premium&username=alice&channel=7&requestId=req-1&startTime=1756684800000&endTime=1759276799000'
    )
    if (testCase.selfScope) {
      await userEvent.click(
        await screen.findByRole('button', { name: 'Only Mine' })
      )
    }
    await userEvent.click(
      await screen.findByRole('button', { name: 'Download bill' })
    )
    expect(
      await screen.findByText(
        'No date selected. The bill will include all matching records.'
      )
    ).toBeInTheDocument()
    expect(
      screen.getByText(
        "Actual consumption is the customer's final charge after agency sales pricing, customer-specific pricing, and applicable discounts. Exported files show whether each charge used an agency discount and the discount amount."
      )
    ).toBeInTheDocument()
    expect(screen.queryByRole('textbox', { name: 'Username' })).toBeNull()
    await userEvent.click(screen.getByRole('button', { name: 'Download bill' }))

    await waitFor(() => expect(get).toHaveBeenCalledOnce())
    const [requestURL, requestConfig] = get.mock.calls[0]
    expect(requestURL).toContain(`${testCase.endpoint}?`)
    expect(requestURL).toContain('model_name=deepseek-chat')
    expect(requestURL).toContain('group=premium')
    expect(requestURL).toContain('request_id=req-1')
    expect(requestURL).toContain('format=xlsx')
    expect(requestURL).not.toContain('start_timestamp=')
    expect(requestURL).not.toContain('end_timestamp=')
    for (const filter of testCase.adminFilters) {
      expect(requestURL).toContain(filter)
    }
    expect(requestURL).not.toContain('username=')
    if (testCase.role === ROLE.USER || testCase.selfScope) {
      expect(requestURL).not.toContain('channel=')
    }
    expect(requestConfig).toMatchObject({
      responseType: 'blob',
      skipErrorHandler: true,
    })
    expect(createObjectURL).toHaveBeenCalledWith(blob)
    expect(click).toHaveBeenCalledOnce()
    expect(revokeObjectURL).toHaveBeenCalledWith('blob:usage-bill')
  }
)

it('lets a super admin download a bill for one username', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  const blob = new Blob(['bill'])
  const get = vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (String(url).startsWith('/api/user/search?')) {
      return {
        data: {
          success: true,
          data: {
            items: [
              {
                id: 27,
                username: 'target-user',
                display_name: 'Target Customer',
              },
            ],
            total: 1,
            page: 1,
            page_size: 20,
          },
        },
      }
    }
    return { data: blob }
  })
  vi.stubGlobal(
    'URL',
    Object.assign(class extends URL {}, {
      createObjectURL: vi.fn(() => 'blob:usage-bill'),
      revokeObjectURL: vi.fn(),
    })
  )
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(
    () => undefined
  )

  renderDownload('/usage-logs/common?username=page-user&channel=7')
  await userEvent.click(
    await screen.findByRole('button', { name: 'Download bill' })
  )
  const username = screen.getByRole('combobox', { name: 'Username' })
  expect(username).toHaveValue('All users')
  await userEvent.click(username)
  await userEvent.type(username, 'target-user')
  const option = await screen.findByRole('option', {
    name: /target-user.*Target Customer.*ID 27/,
  })
  await userEvent.click(option)
  await waitFor(() => expect(username).toHaveValue('target-user'))
  await userEvent.click(screen.getByRole('button', { name: 'Download bill' }))

  await waitFor(() =>
    expect(
      get.mock.calls.some(([url]) => String(url).includes('/api/log/export?'))
    ).toBe(true)
  )
  const exportCall = get.mock.calls.find(([url]) =>
    String(url).includes('/api/log/export?')
  )
  const requestURL = String(exportCall?.[0])
  expect(
    get.mock.calls.some(([url]) =>
      String(url).includes('/api/user/search?keyword=target-user')
    )
  ).toBe(true)
  expect(requestURL).toContain('/api/log/export?')
  expect(requestURL).toContain('username=target-user')
  expect(requestURL).not.toContain('username=page-user')
})

it('uses the bill-specific date range when selected', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'viewer', role: ROLE.USER })
  const blob = new Blob(['bill'])
  const get = vi.spyOn(api, 'get').mockResolvedValue({ data: blob })
  vi.stubGlobal(
    'URL',
    Object.assign(class extends URL {}, {
      createObjectURL: vi.fn(() => 'blob:usage-bill'),
      revokeObjectURL: vi.fn(),
    })
  )
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(
    () => undefined
  )

  renderDownload('/usage-logs/common')
  await userEvent.click(
    await screen.findByRole('button', { name: 'Download bill' })
  )
  await userEvent.click(screen.getByRole('button', { name: 'All time' }))
  const start = screen.getByLabelText('Start Time')
  const end = screen.getByLabelText('End Time')
  fireEvent.change(start, { target: { value: '2025-09-01T00:00:17' } })
  fireEvent.change(end, { target: { value: '2025-09-30T23:59:43' } })
  await userEvent.click(screen.getByRole('button', { name: 'Confirm' }))
  await userEvent.click(screen.getByRole('button', { name: 'Download bill' }))

  await waitFor(() => expect(get).toHaveBeenCalledOnce())
  const requestURL = String(get.mock.calls[0][0])
  const expectedStart = Math.floor(
    new Date('2025-09-01T00:00:17').getTime() / 1000
  )
  const expectedEnd = Math.floor(
    new Date('2025-09-30T23:59:43').getTime() / 1000
  )
  expect(requestURL).toContain(`start_timestamp=${expectedStart}`)
  expect(requestURL).toContain(`end_timestamp=${expectedEnd}`)
})

it('locks the type, format and dialog while the selected bill is downloading', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 7, username: 'owner', role: ROLE.USER })
  let rejectDownload: (reason: Error) => void = () => undefined
  vi.spyOn(api, 'get').mockImplementation(
    () =>
      new Promise((_, reject) => {
        rejectDownload = reject
      })
  )
  vi.spyOn(toast, 'error').mockImplementation(() => '')
  renderDownload('/usage-logs/common')
  await userEvent.click(
    await screen.findByRole('button', { name: 'Download bill' })
  )
  await userEvent.click(screen.getByRole('button', { name: 'Download bill' }))
  await screen.findByRole('button', { name: 'Downloading...' })
  expect(screen.getByRole('combobox', { name: 'Type' })).toBeDisabled()
  expect(screen.getByRole('combobox', { name: 'File format' })).toBeDisabled()
  expect(screen.getByRole('button', { name: 'All time' })).toBeDisabled()
  expect(screen.getByRole('button', { name: 'Cancel' })).toBeDisabled()
  await userEvent.keyboard('{Escape}')
  expect(screen.getByRole('dialog')).toBeInTheDocument()
  rejectDownload(new Error('Download failed'))
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Download bill' })).toBeEnabled()
  )
  expect(screen.getByRole('combobox', { name: 'Type' })).toBeEnabled()
})

it('shows the specific JSON error from a failed bill download instead of HTTP 400', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'viewer', role: ROLE.USER })
  const message = 'Export is already running. Please wait and try again.'
  const error = new AxiosError('Request failed with status code 400')
  error.response = {
    data: new NodeBlob([JSON.stringify({ success: false, message })], {
      type: 'application/json; charset=utf-8',
    }),
    status: 400,
    statusText: 'Bad Request',
    headers: {},
    config: { headers: new AxiosHeaders() },
  }
  vi.spyOn(api, 'get').mockRejectedValue(error)
  const showError = vi.spyOn(toast, 'error')
  const click = vi
    .spyOn(HTMLAnchorElement.prototype, 'click')
    .mockImplementation(() => undefined)

  renderDownload('/usage-logs/common')
  await userEvent.click(
    await screen.findByRole('button', { name: 'Download bill' })
  )
  await userEvent.click(screen.getByRole('button', { name: 'Download bill' }))

  await waitFor(() => expect(showError).toHaveBeenCalledWith(message))
  expect(click).not.toHaveBeenCalled()
  expect(screen.getByRole('button', { name: 'Download bill' })).toBeEnabled()
})

it('rejects a successful HTTP response containing a bill business error instead of downloading JSON', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'viewer', role: ROLE.USER })
  const message = 'You do not have permission to export this bill.'
  vi.spyOn(api, 'get').mockResolvedValue({
    data: new NodeBlob([JSON.stringify({ success: false, message })], {
      type: 'application/json',
    }),
  })
  const showError = vi.spyOn(toast, 'error')
  const click = vi
    .spyOn(HTMLAnchorElement.prototype, 'click')
    .mockImplementation(() => undefined)

  renderDownload('/usage-logs/common')
  await userEvent.click(
    await screen.findByRole('button', { name: 'Download bill' })
  )
  await userEvent.click(screen.getByRole('button', { name: 'Download bill' }))

  await waitFor(() => expect(showError).toHaveBeenCalledWith(message))
  expect(click).not.toHaveBeenCalled()
})
