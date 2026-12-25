import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  act,
  render,
  renderHook,
  waitFor,
  within,
} from '@testing-library/react'
import type { AxiosResponse, InternalAxiosRequestConfig } from 'axios'
import type { PropsWithChildren } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { useAuthStore } from '@/stores/auth-store'
import { useSystemConfigStore } from '@/stores/system-config-store'

import { ModelCard } from '../components/model-card'
import { ModelDetailsContent } from '../components/model-details'
import { PricingTable } from '../components/pricing-table'
import { usePricingData } from '../hooks/use-pricing-data'
import { filterByGroup } from '../lib/filters'
import type { PricingData } from '../types'

vi.mock('@visactor/react-vchart', () => ({ VChart: () => null }))

const previousAdapter = api.defaults.adapter
const previousAuth = useAuthStore.getState()
const previousConfig = useSystemConfigStore.getState()
const clients: QueryClient[] = []

afterEach(() => {
  clients.forEach((client) => client.clear())
  clients.length = 0
  api.defaults.adapter = previousAdapter
  useAuthStore.setState(previousAuth, true)
  useSystemConfigStore.setState(previousConfig, true)
  localStorage.removeItem('status')
})

function pricingResponse(sales?: number): PricingData {
  return {
    success: true,
    data: [
      {
        id: 1,
        model_name: 'hy3',
        quota_type: 0,
        model_ratio: 2,
        completion_ratio: 3,
        enable_groups: ['default'],
        sales_bps: sales,
      },
    ],
    vendors: [],
    group_ratio: { default: 2 },
    usable_group: { default: { desc: 'Default', ratio: 2 } },
    supported_endpoint: {},
    auto_groups: [],
    pricing_scope: sales == null ? 'standard' : 'agency',
  }
}

function pricingHookWrapper(props: PropsWithChildren) {
  const client = clients.at(-1)
  if (!client) throw new Error('Pricing query client was not initialized')
  return (
    <QueryClientProvider client={client}>{props.children}</QueryClientProvider>
  )
}

describe('viewer-scoped customer price loading', () => {
  it.each([
    { role: 1, sales: undefined, amount: '$10' },
    { role: 100, sales: undefined, retail: 9000, amount: '$9' },
    { role: 1, sales: undefined, retail: 9000, amount: '$9' },
    { role: 100, sales: 8000, amount: '$10' },
    { role: 1, sales: 8000, amount: '$8' },
    { role: 1, sales: 12500, amount: '$12.5' },
  ])(
    'uses the same OPS video base for role $role with sales $sales',
    ({ role, sales, retail, amount }) => {
      const client = new QueryClient()
      clients.push(client)
      const response = pricingResponse(sales)
      const local = response.data[0]
      local.retail_bps = retail
      response.list_price_data = [
        {
          ...local,
          sales_bps: undefined,
          list_price: {
            source: 'ops',
            comparison: 'review',
            local,
            display_rows: [
              { when: { resolution: '720p' }, prices: { per_second: '73' } },
            ],
          },
        },
      ]
      useAuthStore.getState().auth.setUser({ id: 1, username: 'viewer', role })
      client.setQueryData(['pricing', 1], response)
      client.setQueryData(['status'], { price: 1, usd_exchange_rate: 7.3 })
      client.setQueryData(['perf-metrics', local.model_name], {
        success: true,
        data: { groups: [] },
      })
      const hook = renderHook(() => usePricingData(false, true), {
        wrapper: pricingHookWrapper,
      })
      const { models, groupRatio, usableGroup, priceRate, usdExchangeRate } =
        hook.result.current
      const detail = render(
        <ModelDetailsContent
          model={models[0]}
          groupRatio={groupRatio}
          usableGroup={usableGroup}
          endpointMap={{}}
          autoGroups={[]}
          priceRate={priceRate}
          usdExchangeRate={usdExchangeRate}
          tokenUnit='K'
        />,
        { wrapper: pricingHookWrapper }
      )
      const view = within(detail.container)
      expect(view.getByText(amount)).toBeVisible()
      expect(view.getByText(amount).tagName).not.toBe('DEL')
      const exclusive = view.queryByRole('button', {
        name: 'View exclusive pricing',
      })
      if (role === 1 && sales != null) expect(exclusive).toBeVisible()
      else expect(exclusive).toBeNull()
      detail.unmount()
      hook.unmount()
    }
  )

  it.each([
    {
      name: 'doubao-seedance-2.0-pro',
      base: 46,
      video: 28,
      high: 51,
      highVideo: 31,
    },
    {
      name: 'doubao-seedance-2.5-pro',
      base: 70,
      video: 42,
      high: 77,
      highVideo: 46,
    },
  ])(
    'falls back to the configured $name customer matrix when OPS has no price',
    async (fixture) => {
      const client = new QueryClient({
        defaultOptions: { queries: { retry: false } },
      })
      clients.push(client)
      client.setQueryData(['status'], { price: 1, usd_exchange_rate: 7.3 })
      client.setQueryData(['perf-metrics', fixture.name], {
        success: true,
        data: { groups: [] },
      })
      useAuthStore
        .getState()
        .auth.setUser({ id: 1, username: 'pricing-fixture', role: 1 })
      const response = pricingResponse(9000)
      const fourK =
        fixture.name === 'doubao-seedance-2.0-pro'
          ? 'u("resolution") == "4k" && u("video_input") == "video" ? tier("4k_video", u("tokens") * 16/7.3/1000000) : u("resolution") == "4k" && u("video_input") == "none" ? tier("4k_none", u("tokens") * 26/7.3/1000000) : '
          : ''
      response.data[0] = {
        ...response.data[0],
        model_name: fixture.name,
        billing_mode: 'tiered_expr',
        billing_expr: `${
          fourK
        }u("resolution") == "1080p" && u("video_input") == "video" ? tier("high_video", u("tokens") * ${fixture.highVideo}/7.3/1000000) : u("resolution") == "1080p" && u("video_input") == "none" ? tier("high", u("tokens") * ${fixture.high}/7.3/1000000) : u("resolution") == "720p" && u("video_input") == "video" ? tier("720p_video", u("tokens") * ${fixture.video}/7.3/1000000) : u("resolution") == "480p" && u("video_input") == "video" ? tier("480p_video", u("tokens") * ${fixture.video}/7.3/1000000) : tier("base", u("tokens") * ${fixture.base}/7.3/1000000)`,
        billing_usage_schema: {
          tokens: { type: 'number', unit: 'token' },
          resolution: { enum: ['480p', '720p', '1080p', '4k'] },
          video_input: { enum: ['none', 'video'] },
        },
      }
      const local = response.data[0]
      response.list_price_data = fourK
        ? []
        : [
            {
              ...local,
              sales_bps: undefined,
              list_price: { source: 'local', comparison: 'unavailable', local },
            },
          ]
      const before = JSON.stringify(response)
      api.defaults.adapter = async (config) => ({
        config,
        status: 200,
        statusText: 'OK',
        headers: {},
        data: response,
      })
      const hook = renderHook(() => usePricingData(true, true), {
        wrapper: pricingHookWrapper,
      })
      await waitFor(() => expect(hook.result.current.models).toHaveLength(1))
      const model = hook.result.current.models[0]
      expect(model.provider_pricing?.tiers[0].without_video).toBeCloseTo(
        fixture.base
      )
      expect(model.provider_pricing?.tiers[2].with_video).toBeCloseTo(
        fixture.highVideo
      )
      expect(model.sales_bps).toBe(9000)
      expect(model.provider_pricing?.tiers).toHaveLength(fourK ? 4 : 3)
      if (fourK) {
        expect(model.provider_pricing?.tiers[3].with_video).toBeCloseTo(16)
      }
      expect(JSON.stringify(response)).toBe(before)
      const current = new Intl.NumberFormat(undefined, {
        style: 'currency',
        currency: 'CNY',
        minimumFractionDigits: 0,
        maximumFractionDigits: 6,
      }).format(fixture.base * 0.9)
      const card = render(
        <ModelCard model={model} onClick={() => undefined} />,
        { wrapper: pricingHookWrapper }
      )
      expect(card.container).not.toHaveTextContent('Special billing expression')
      expect(within(card.container).getByText(current)).toBeVisible()
      card.unmount()
      const table = render(<PricingTable models={[model]} />, {
        wrapper: pricingHookWrapper,
      })
      expect(within(table.container).getAllByText(current)).toHaveLength(2)
      table.unmount()
      const detail = render(
        <ModelDetailsContent
          model={model}
          groupRatio={{ default: 2 }}
          usableGroup={{ default: { desc: 'Default', ratio: 2 } }}
          endpointMap={{}}
          autoGroups={[]}
          priceRate={1}
          usdExchangeRate={7.3}
          tokenUnit='M'
        />,
        { wrapper: pricingHookWrapper }
      )
      for (const cell of within(detail.container).getAllByRole('cell', {
        name: current,
      })) {
        expect(cell).toBeVisible()
      }
      expect(detail.container).not.toHaveTextContent(
        'Special billing expression'
      )
      detail.unmount()
      hook.unmount()
    }
  )

  it.each([1, 100])(
    'shows direct retail separately from the OPS base for role %i',
    (role) => {
      const client = new QueryClient()
      clients.push(client)
      const response = pricingResponse()
      response.data[0].retail_bps = 8800
      response.data[0].enable_groups = ['default', 'partner', 'trial']
      response.retail_group_ratio = { partner: 0.95, trial: 0 }
      response.list_price_data = [
        {
          ...response.data[0],
          list_price: {
            source: 'ops',
            comparison: 'review',
            local: response.data[0],
            display_rows: [{ when: {}, prices: { input_per_million: '73' } }],
          },
        },
      ]
      useAuthStore.getState().auth.setUser({ id: 1, username: 'viewer', role })
      client.setQueryData(['pricing', 1], response)
      client.setQueryData(['status'], { price: 1, usd_exchange_rate: 7.3 })
      const hook = renderHook(() => usePricingData(false, true), {
        wrapper: pricingHookWrapper,
      })
      expect(hook.result.current.agencyPricing).toBe(false)
      for (const [group, expected] of [
        ['default', '$8.8'],
        ['partner', '$9.5'],
        ['trial', '$0'],
      ]) {
        const table = render(
          <PricingTable
            models={filterByGroup(hook.result.current.models, group)}
            selectedGroup={group}
            usdExchangeRate={7.3}
          />,
          { wrapper: pricingHookWrapper }
        )
        expect(within(table.container).getByText(expected)).toBeVisible()
        table.unmount()
      }
      hook.unmount()
    }
  )

  it('matches OPS prices to the customer by model, preserving local fallback and editor prices', async () => {
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    clients.push(client)
    client.setQueryData(['status'], { price: 1, usd_exchange_rate: 7.3 })
    useAuthStore
      .getState()
      .auth.setUser({ id: 1, username: 'customer-one', role: 1 })
    const response = pricingResponse(7000)
    const local = response.data[0]
    response.data.push({ ...local, model_name: 'local-only', sales_bps: 0 })
    response.list_price_data = [
      { ...local, model_name: 'not-visible' },
      {
        ...local,
        sales_bps: undefined,
        model_ratio: 3,
        list_price: {
          source: 'ops',
          comparison: 'differ',
          local,
          display_rows: [{ when: {}, prices: { input_per_million: '73' } }],
        },
      },
    ]
    response.list_price_status = { version: 'v1', stale: false }
    api.defaults.adapter = async (config) => ({
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: response,
    })
    const hook = renderHook(() => usePricingData(true, true), {
      wrapper: pricingHookWrapper,
    })
    await waitFor(() => expect(hook.result.current.models).toHaveLength(2))
    expect(hook.result.current.listPricing).toBe(true)
    expect(hook.result.current.agencyPricing).toBe(true)
    expect(hook.result.current.models).toMatchObject([
      { model_name: 'hy3', model_ratio: 3, sales_bps: 7000 },
      { model_name: 'local-only', model_ratio: 2, sales_bps: 0 },
    ])
    const table = render(
      <PricingTable
        models={hook.result.current.models}
        usdExchangeRate={7.3}
      />,
      { wrapper: pricingHookWrapper }
    )
    expect(within(table.container).getByText('$7')).toBeVisible()
    expect(within(table.container).getByText('$10').tagName).toBe('DEL')
    table.unmount()
    const localHook = renderHook(usePricingData, {
      wrapper: pricingHookWrapper,
    })
    expect(localHook.result.current.models[0].model_ratio).toBe(2)
    expect(localHook.result.current.models[0].sales_bps).toBe(7000)
    expect(localHook.result.current.listPricing).toBe(false)
    localHook.unmount()
    hook.unmount()
  })

  it('does not show a prior user price after switching accounts or signing out', async () => {
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    clients.push(client)
    client.setQueryData(['status'], { price: 1, usd_exchange_rate: 1 })
    useAuthStore
      .getState()
      .auth.setUser({ id: 1, username: 'customer-one', role: 1 })
    const pending = new Map<
      number,
      {
        config: InternalAxiosRequestConfig
        resolve: (response: AxiosResponse) => void
      }
    >()
    api.defaults.adapter = (config) => {
      expect(config.url).toBe('/api/pricing')
      const userID = useAuthStore.getState().auth.user?.id ?? 0
      return new Promise((resolve) => {
        pending.set(userID, { config, resolve })
      })
    }
    const hook = renderHook(() => usePricingData(true, true), {
      wrapper: pricingHookWrapper,
    })
    await waitFor(() => {
      expect(pending.has(1)).toBe(true)
    })
    await act(async () => {
      const request = pending.get(1)
      if (!request) throw new Error('Customer one pricing request is missing')
      request.resolve({
        config: request.config,
        status: 200,
        statusText: 'OK',
        headers: {},
        data: pricingResponse(9000),
      })
    })
    await waitFor(() => {
      expect(hook.result.current.models[0]?.sales_bps).toBe(9000)
    })
    act(() => {
      useAuthStore
        .getState()
        .auth.setUser({ id: 2, username: 'customer-two', role: 1 })
    })
    expect(hook.result.current.models).toEqual([])
    await waitFor(() => {
      expect(pending.has(2)).toBe(true)
    })
    await act(async () => {
      const request = pending.get(2)
      if (!request) throw new Error('Customer two pricing request is missing')
      request.resolve({
        config: request.config,
        status: 200,
        statusText: 'OK',
        headers: {},
        data: pricingResponse(12500),
      })
    })
    await waitFor(() => {
      expect(hook.result.current.models[0]?.sales_bps).toBe(12500)
    })
    act(() => {
      useAuthStore.getState().auth.setUser(null)
    })
    expect(hook.result.current.models).toEqual([])
    await waitFor(() => {
      expect(pending.has(0)).toBe(true)
    })
    await act(async () => {
      const request = pending.get(0)
      if (!request) throw new Error('Anonymous pricing request is missing')
      const response = pricingResponse()
      response.list_price_data = response.data.map((model) => ({
        ...model,
        model_ratio: 3,
      }))
      request.resolve({
        config: request.config,
        status: 200,
        statusText: 'OK',
        headers: {},
        data: response,
      })
    })
    await waitFor(() => {
      expect(hook.result.current.models).toHaveLength(1)
    })
    expect(hook.result.current.models[0].sales_bps).toBeUndefined()
    expect(hook.result.current.agencyPricing).toBe(false)
    expect(hook.result.current.listPricing).toBe(true)
    expect(hook.result.current.models[0].model_ratio).toBe(3)
    hook.unmount()
  })

  it('hides previously loaded customer prices when policy reload fails', async () => {
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    clients.push(client)
    client.setQueryData(['status'], { price: 1, usd_exchange_rate: 1 })
    useAuthStore
      .getState()
      .auth.setUser({ id: 1, username: 'customer-one', role: 1 })
    api.defaults.adapter = async (config) => ({
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: pricingResponse(9000),
    })
    const hook = renderHook(usePricingData, { wrapper: pricingHookWrapper })
    await waitFor(() => {
      expect(hook.result.current.models).toHaveLength(1)
    })
    api.defaults.adapter = async () => {
      throw new Error('Policy lookup unavailable')
    }
    await act(async () => {
      await hook.result.current.refetch()
    })
    await waitFor(() => {
      expect(hook.result.current.error).not.toBeNull()
    })
    expect(hook.result.current.models).toEqual([])
    hook.unmount()
  })
})
