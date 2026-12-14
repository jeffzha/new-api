/* Copyright (C) 2023-2026 QuantumNous
 * SPDX-License-Identifier: AGPL-3.0-or-later
 */
import { act, cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it } from 'vitest'

import { useAuthStore } from '@/stores/auth-store'
import {
  DEFAULT_CURRENCY_CONFIG,
  useSystemConfigStore,
} from '@/stores/system-config-store'

import { CachedPriceCell } from '../../components/cached-price-cell'
import { ModelCard } from '../../components/model-card'
import { parseTaskTiersFromExpr } from '../../lib/billing-expr'
import { getDynamicPricingSummary } from '../../lib/dynamic-price'
import type { PricingModel } from '../../types'
import { ListPriceNotice } from '../list-price-notice'
import { OfficialPrice } from '../official-price'

const previousAuth = useAuthStore.getState()

afterEach(() => {
  cleanup()
  useAuthStore.setState(previousAuth, true)
  useSystemConfigStore
    .getState()
    .setConfig({ currency: { ...DEFAULT_CURRENCY_CONFIG } })
})

const local: PricingModel = {
  id: 1,
  model_name: 'text',
  model_ratio: 1,
  completion_ratio: 2,
  quota_type: 0,
  enable_groups: ['default'],
}
const ops: PricingModel = {
  ...local,
  model_ratio: 2,
  list_price: { source: 'ops', comparison: 'differ', local },
}

it('opens the comparison with separate price sources and no discounts', async () => {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'root', role: 100 })
  render(
    <ListPriceNotice
      models={[
        { ...ops, sales_bps: 7000 },
        { ...local, model_name: 'local-only' },
      ]}
      status={{ version: 'v1', stale: false }}
      priceRate={1}
      usdExchangeRate={7.3}
    />
  )
  const user = userEvent.setup()
  expect(screen.getByRole('alert')).toHaveTextContent(
    'Operations list prices: 1 models'
  )
  const button = screen.getByRole('button', { name: 'Compare list prices' })
  button.focus()
  await user.keyboard('{Enter}')
  const dialog = screen.getByRole('dialog', { name: 'List price comparison' })
  expect(within(dialog).getByText('Operations platform')).toBeInTheDocument()
  expect(within(dialog).getByText('Unit prices differ')).toBeInTheDocument()
  expect(dialog.querySelector('del')).not.toBeInTheDocument()
  expect(
    within(dialog).getByRole('region', { name: 'List price comparison' })
  ).toHaveClass('overflow-x-auto')
  expect(
    within(dialog).getByRole('columnheader', { name: 'Local list price' })
  ).toBeInTheDocument()
  await user.keyboard('{Escape}')
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
})

it('explains retained prices after a failed refresh', () => {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'root', role: 100 })
  render(
    <ListPriceNotice
      models={[ops]}
      status={{ version: 'v1', stale: true }}
      priceRate={1}
      usdExchangeRate={7.3}
    />
  )
  expect(screen.getByRole('alert')).toHaveTextContent(
    'Previously loaded list prices are still shown.'
  )
})

it('explains local fallback before the first successful read and handles an empty catalog', async () => {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'admin', role: 100 })
  render(
    <ListPriceNotice
      models={[]}
      status={{ stale: true, error: 'OPS read HTTP 403' }}
      priceRate={1}
      usdExchangeRate={7.3}
    />
  )
  expect(screen.getByRole('alert')).toHaveTextContent(
    'Local list prices are shown.'
  )
  expect(screen.queryByText('OPS read HTTP 403')).not.toBeInTheDocument()
  await userEvent.click(
    screen.getByRole('button', { name: 'Compare list prices' })
  )
  expect(screen.getByRole('dialog')).toHaveTextContent('No models available')
})

it.each([
  null,
  { id: 2, username: 'customer', role: 1 },
  { id: 3, username: 'admin', role: 10 },
])(
  'hides the list price notice and comparison without super admin access: %j',
  (user) => {
    useAuthStore.getState().auth.setUser(user)
    render(
      <ListPriceNotice
        models={[ops]}
        status={{ version: 'v1', stale: false }}
        priceRate={1}
        usdExchangeRate={7.3}
      />
    )
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(
      screen.queryByRole('button', { name: 'Compare list prices' })
    ).not.toBeInTheDocument()
  }
)

it('closes the administrator comparison when switching to a customer account', async () => {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'root', role: 100 })
  render(
    <ListPriceNotice
      models={[ops]}
      status={{ version: 'v1', stale: false }}
      priceRate={1}
      usdExchangeRate={7.3}
    />
  )
  await userEvent.click(
    screen.getByRole('button', { name: 'Compare list prices' })
  )
  expect(screen.getByRole('dialog')).toBeInTheDocument()
  act(() => {
    useAuthStore
      .getState()
      .auth.setUser({ id: 2, username: 'customer', role: 1 })
  })
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
})

it('renders projected token prices as unit prices instead of a special expression', () => {
  const summary = getDynamicPricingSummary(
    {
      ...local,
      billing_mode: 'tiered_expr',
      billing_expr: 'tier("default", p * 2 + c * 8 + cr * 0.2)',
    },
    { tokenUnit: 'M' }
  )
  expect(summary?.isSpecialExpression).toBe(false)
  expect(summary?.primaryEntries).toEqual(
    expect.arrayContaining([
      expect.objectContaining({ value: 2 }),
      expect.objectContaining({ value: 8 }),
    ])
  )
})

it('preserves resolution tiers and per-second units in projected task prices', () => {
  const schema = {
    seconds: { type: 'number' as const, unit: 'second' as const },
    input_images: { type: 'number' as const, unit: 'count' as const },
    resolution: { enum: ['2K'] },
  }
  const tiers = parseTaskTiersFromExpr(
    'u("resolution") == "2K" ? tier("ops-0", u("seconds") * 0.8 + u("input_images") * 0.2) : tier("default", u("seconds") * 0.5 + u("input_images") * 0.2)',
    schema
  )
  expect(tiers).toHaveLength(2)
  expect(tiers[0].conditions).toEqual([{ field: 'resolution', value: '2K' }])
  expect(tiers[0].unitPrices.seconds).toBe(0.8)
  expect(tiers[1].unitPrices.seconds).toBe(0.5)
})

const detailed: PricingModel = {
  ...local,
  group_ratio: { default: 0.1 },
  list_price: {
    source: 'ops',
    comparison: 'review',
    local,
    display_rows: [
      {
        when: { inputMax: 32000 },
        prices: {
          input_per_million: '0.2',
          audio_input_per_million: '20.4',
          cache_read_per_million: '0',
        },
      },
      {
        when: { inputMax: 128000 },
        prices: {
          input_per_million: '0.4',
          audio_input_per_million: '20.4',
          cache_read_per_million: '0.08',
        },
      },
      {
        when: {},
        prices: {
          input_per_million: '0.8',
          audio_input_per_million: '20.4',
          cache_read_per_million: '0.16',
        },
      },
    ],
  },
}

it('applies exclusive pricing once to OPS ranges, cache reads, and recharge amounts', () => {
  const customer = { ...detailed, sales_bps: 8000 }
  const options = {
    priceRate: 0.5,
    usdExchangeRate: 1,
    showRechargePrice: true,
  }
  render(<ModelCard model={customer} onClick={() => {}} {...options} />)
  expect(screen.getByText('$0.08–$0.32')).toBeVisible()
  expect(screen.getByText('$0.1–$0.4').tagName).toBe('DEL')
  render(
    <CachedPriceCell
      model={customer}
      options={{ ...options, tokenUnit: 'K' }}
    />
  )
  expect(screen.getByText('$0–$0.000064')).toBeVisible()
})

it('respects a zero customer coefficient in OPS details without labelling it a list price', () => {
  render(
    <OfficialPrice
      model={{ ...detailed, sales_bps: 0 }}
      usdExchangeRate={1}
      variant='details'
    />
  )
  expect(screen.getByText('Your price')).toBeVisible()
  expect(
    screen.queryByText('Operations list prices before discounts')
  ).not.toBeInTheDocument()
  expect(screen.getAllByText('$0').length).toBeGreaterThan(0)
})
