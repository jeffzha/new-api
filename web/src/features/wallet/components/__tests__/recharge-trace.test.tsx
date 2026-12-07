import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { TooltipProvider } from '@/components/ui/tooltip'
import { InvoiceRechargeSources } from '@/features/invoices/components/invoice-recharge-sources'
import { api } from '@/lib/api'

import {
  LogRechargeTrace,
  RechargeTrace,
  type TopupTrace,
} from '../recharge-trace'

const trace: TopupTrace = {
  topup_id: 1,
  user_id: 7,
  trade_no: 'platform-order-1',
  provider: 'epay',
  method: 'wxpay',
  paid_at: 100,
  payment_reference: '202612041234567890123456789',
  wechat_transaction_id: '450000012345678901234567890',
  wechat_merchant_order: '202612041234567890123456789',
  wechat_merchant_id: '',
  evidence_status: 'partial',
  paid_cents: 10000,
  consumed_cents: 4000,
  remaining_cents: 6000,
  issued_cents: 1000,
  reserved_cents: 500,
  uninvoiced_cents: 3000,
  available_cents: 2500,
  allocation_basis: 'funding_ledger',
}

afterEach(() => vi.restoreAllMocks())

it('explains a zero pending invoice amount on keyboard focus without implying a wallet charge', async () => {
  render(
    <TooltipProvider>
      <RechargeTrace trace={{ ...trace, reserved_cents: 0 }} />
    </TooltipProvider>
  )
  const help = screen.getByRole('button', { name: 'Pending invoice amount' })
  await userEvent.tab()
  help.focus()
  const tooltip = await screen.findByText(
    /An application temporarily reserves/,
    {
      selector: '[data-slot="tooltip-content"]',
    }
  )
  expect(tooltip).toBeVisible()
  expect(tooltip).toHaveTextContent('not wallet funds')
  expect(tooltip).toHaveTextContent('Zero means')
})

it('loads historical recharge flow using the log identity when no order was recorded', async () => {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const get = vi
    .spyOn(api, 'get')
    .mockResolvedValue({ data: { success: true, data: trace } })
  const view = render(
    <QueryClientProvider client={client}>
      <LogRechargeTrace logId={123} enabled />
    </QueryClientProvider>
  )
  expect(await screen.findByText(trace.wechat_transaction_id)).toBeVisible()
  expect(get).toHaveBeenCalledWith('/api/log/topup-trace', {
    params: { log_id: 123 },
  })
  view.unmount()
  client.clear()
})

it('shows Alipay identifiers in logs and invoice sources without suggesting missing WeChat orders', async () => {
  const alipay = {
    ...trace,
    method: 'alipay',
    payment_transaction_id: '2026091822001432851428272396',
    payment_merchant_order: trace.payment_reference,
    payment_merchant_id: '',
    wechat_transaction_id: '',
    wechat_merchant_order: '',
    evidence_status: 'verified',
  }
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: alipay },
  })
  const view = render(
    <QueryClientProvider client={client}>
      <LogRechargeTrace tradeNo={alipay.trade_no} enabled />
    </QueryClientProvider>
  )
  expect(await screen.findByText(alipay.payment_transaction_id)).toBeVisible()
  expect(screen.getByText('Alipay transaction number')).toBeVisible()
  expect(
    screen.queryByText('WeChat transaction number')
  ).not.toBeInTheDocument()
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  view.unmount()
  client.clear()
  render(
    <InvoiceRechargeSources
      lines={[
        {
          id: 1,
          topup_id: 1,
          source_trade_no: alipay.trade_no,
          paid_cents: 10000,
          paid: '100.00',
          allocated_cents: 500,
          allocated: '5.00',
          currency_code: 'CNY',
          recharge: alipay,
        },
      ]}
    />
  )
  expect(screen.getByText(alipay.payment_transaction_id)).toBeVisible()
  expect(screen.getByText('Alipay')).toBeVisible()
  expect(screen.queryByText('WeChat Pay')).not.toBeInTheDocument()
})

it('groups payment identifiers into three linked stages without repeating matching merchant orders', () => {
  render(<RechargeTrace trace={trace} />)
  const flow = screen.getByRole('list', { name: 'Linked payment orders' })
  expect(within(flow).getAllByRole('listitem')).toHaveLength(3)
  expect(within(flow).getByText(trace.wechat_transaction_id)).toBeVisible()
  expect(within(flow).getAllByText(trace.trade_no)).toHaveLength(1)
  expect(within(flow).getAllByText(trace.payment_reference)).toHaveLength(1)
  expect(screen.queryByText('WeChat merchant number')).not.toBeInTheDocument()
  expect(screen.getByText('¥60.00')).toBeVisible()
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  const value = within(flow).getByText(trace.wechat_transaction_id)
  expect(value).toHaveClass('break-all')
  expect(
    screen.getByRole('progressbar', { name: 'Consumed amount' })
  ).toHaveAttribute('aria-valuenow', '40')
})

it('preserves different merchant orders and flags conflicting evidence instead of showing a verified state', () => {
  render(
    <RechargeTrace
      trace={{
        ...trace,
        evidence_status: 'mismatch',
        wechat_merchant_order: 'different-merchant-order',
        wechat_merchant_id: 'verified-merchant-1',
      }}
    />
  )
  expect(screen.getByText('different-merchant-order')).toBeVisible()
  expect(screen.getByText('verified-merchant-1')).toBeVisible()
  expect(screen.getByRole('alert')).toHaveTextContent(
    'Payment identifiers do not match'
  )
})

it('copies the full untruncated transaction number with a field-specific accessible button', async () => {
  const user = userEvent.setup()
  const clipboard = vi.spyOn(navigator.clipboard, 'writeText')
  render(<RechargeTrace trace={trace} />)
  await user.click(
    screen.getByRole('button', { name: 'Copy WeChat transaction number' })
  )
  expect(clipboard).toHaveBeenCalledWith(trace.wechat_transaction_id)
})

it('keeps unknown historical amounts distinct from zero and labels reconstructed allocation', () => {
  render(
    <RechargeTrace
      trace={{
        ...trace,
        paid_cents: null,
        consumed_cents: null,
        remaining_cents: null,
        allocation_basis: 'legacy_reconstruction',
      }}
    />
  )
  expect(screen.queryByText('¥0.00')).not.toBeInTheDocument()
  expect(screen.queryByRole('progressbar')).not.toBeInTheDocument()
  expect(
    screen.getByText(
      'Legacy allocation is reconstructed; amounts reflect current balances.'
    )
  ).toBeVisible()
})

it('allows retry after payment lookup fails and then shows the recovered order', async () => {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const get = vi
    .spyOn(api, 'get')
    .mockRejectedValueOnce(new Error('Unavailable'))
    .mockResolvedValueOnce({ data: { success: true, data: trace } })
  const view = render(
    <QueryClientProvider client={client}>
      <LogRechargeTrace tradeNo={trace.trade_no} enabled />
    </QueryClientProvider>
  )
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'Failed to load payment flow'
  )
  await userEvent.click(screen.getByRole('button', { name: 'Retry' }))
  expect(await screen.findByText(trace.wechat_transaction_id)).toBeVisible()
  expect(get).toHaveBeenLastCalledWith('/api/log/topup-trace', {
    params: { trade_no: trace.trade_no },
  })
  view.unmount()
  client.clear()
})

it('expands each recharge allocation independently when an invoice spans multiple payments', async () => {
  render(
    <InvoiceRechargeSources
      lines={[1, 2].map((id) => ({
        id,
        topup_id: id,
        source_trade_no: `platform-order-${id}`,
        paid_cents: 10000,
        paid: '100.00',
        allocated_cents: id * 1000,
        allocated: id === 1 ? '10.00' : '20.00',
        currency_code: 'CNY',
        recharge: {
          ...trace,
          topup_id: id,
          trade_no: `platform-order-${id}`,
          wechat_transaction_id: `${trace.wechat_transaction_id}${id}`,
        },
      }))}
    />
  )
  expect(screen.getByText('¥10.00', { selector: 'strong' })).toBeVisible()
  expect(screen.getByText('¥20.00', { selector: 'strong' })).toBeVisible()
  expect(
    screen.getByRole('button', { name: /Recharge source 1/ })
  ).toHaveAttribute('aria-expanded', 'true')
  const second = screen.getByRole('button', { name: /Recharge source 2/ })
  expect(second).toHaveAttribute('aria-expanded', 'false')
  await userEvent.click(second)
  expect(second).toHaveAttribute('aria-expanded', 'true')
  expect(
    await screen.findByText(`${trace.wechat_transaction_id}2`)
  ).toBeVisible()
})
