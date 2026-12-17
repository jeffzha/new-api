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
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { createInstance } from 'i18next'
import { describe, expect, test } from 'vitest'

import zh from '@/i18n/locales/zh.json'

import { usageLogSchema } from '../../data/schema'
import { OpsFeeCell } from '../ops-fee-cell'

describe('operations fee display', () => {
  test('shows the OPS quote exactly without a comparison popup on hover or keyboard navigation', async () => {
    const user = userEvent.setup()
    render(
      <>
        <OpsFeeCell
          fee={{
            status: 'available',
            amount: '0.004054',
            currency: 'CNY',
            station_amount: '0.004059',
            difference: '0.000005',
          }}
        />
        <button type='button'>Next action</button>
      </>
    )
    const amount = screen.getByLabelText('¥0.004054')
    expect(amount).toBeVisible()
    await user.hover(amount)
    await user.tab()
    expect(screen.getByRole('button', { name: 'Next action' })).toHaveFocus()
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument()
    expect(
      screen.queryByText(/Actual customer deduction/)
    ).not.toBeInTheDocument()
    expect(
      screen.queryByText(/Deduction minus calculated fee/)
    ).not.toBeInTheDocument()
    expect(screen.queryByText(/0[.]004059|0[.]000005/)).not.toBeInTheDocument()
  })
  test('distinguishes a zero settlement marker from a free call', () => {
    const fee = { status: 'available' as const, amount: '0.000000', currency: 'CNY' }
    const view = render(<OpsFeeCell fee={fee} other='{"task_id":"t","settlement_stage":"settle"}' />)
    expect(screen.queryByText(/¥/)).toBeNull()
    view.rerender(<OpsFeeCell fee={fee} />)
    expect(screen.getByLabelText('¥0.000000')).toBeVisible()
  })
  test('keeps refunded and unpriced station charges distinct', () => {
    const view = render(
      <OpsFeeCell
        fee={{
          status: 'available',
          amount: '24.548832',
          currency: 'CNY',
          station_amount: '0',
          refund_amount: '24.548834',
          display_state: 'refunded',
        }}
      />
    )
    expect(screen.getByLabelText('¥0')).toBeVisible()
    view.rerender(
      <OpsFeeCell
        fee={{
          status: 'unconfirmed',
          amount: null,
          currency: 'CNY',
          station_amount: '0.119997',
        }}
      />
    )
    expect(screen.queryByLabelText('¥0.119997')).toBeNull()
  })

  test('keeps historical gaps, missing evidence and confirmed refunds separate', () => {
    const renderState = (state: string, net?: string) => {
      const log = usageLogSchema.parse({
        id: 1, user_id: 1, created_at: 1, type: 2, content: '',
        ops_fee: {
          status: net ? 'unconfirmed' : 'waiting', amount: null, currency: 'CNY',
          display_state: state, station_amount: net, refund_amount: net === '0' ? '2' : null,
        },
      })
      return <OpsFeeCell fee={log.ops_fee} />
    }
    const view = render(renderState('historical'))
    expect(screen.getByText('Historical fee not synced')).toBeVisible()
    expect(screen.queryByText(/¥/)).not.toBeInTheDocument()
    view.rerender(renderState('calculating'))
    expect(screen.getByText('Calculating fee')).toBeVisible()
    view.rerender(renderState('missing_basis', '0.119997'))
    expect(screen.queryByLabelText('¥0.119997')).toBeNull()
    expect(screen.getByText('Missing billing basis')).toBeVisible()
    view.rerender(renderState('refunded', '0'))
    expect(screen.getByLabelText('¥0')).toBeVisible()
    expect(screen.getByText('Fully refunded')).toBeVisible()
    expect(screen.queryByText('Calculating fee')).not.toBeInTheDocument()
  })

  test('Chinese users see translated fee labels and calculation states', async () => {
    const i18n = createInstance()
    await i18n.init({ lng: 'zh', resources: { zh } })
    expect(i18n.t('Cost')).toBe('费用')
    expect(i18n.t('Awaiting operations fee')).toBe('等待运营计算')
    expect(i18n.t('Operations fee unconfirmed')).toBe('运营费用待确认')
    expect(i18n.t('Operations fee received')).toBe('已取得运营费用')
    expect(i18n.t('No operations fee for this call')).toBe(
      '该调用未纳入运营扣费'
    )
  })

  test('waiting and unconfirmed fees never appear as free', () => {
    const view = render(
      <OpsFeeCell fee={{ status: 'waiting', amount: null, currency: 'CNY' }} />
    )
    expect(screen.getByText('Awaiting operations fee')).toBeInTheDocument()
    expect(screen.queryByText(/¥/)).not.toBeInTheDocument()
    view.rerender(
      <OpsFeeCell
        fee={{ status: 'unconfirmed', amount: null, currency: 'CNY' }}
      />
    )
    expect(screen.getByText('Operations fee unconfirmed')).toBeInTheDocument()
    expect(screen.queryByText(/¥/)).not.toBeInTheDocument()
  })

  test('zero is a real amount and decimal precision is retained', () => {
    const view = render(
      <OpsFeeCell fee={{ status: 'available', amount: '0', currency: 'CNY' }} />
    )
    expect(screen.getByLabelText('¥0')).toBeInTheDocument()
    view.rerender(
      <OpsFeeCell
        fee={{ status: 'available', amount: '0.000001', currency: 'CNY' }}
      />
    )
    expect(screen.getByLabelText('¥0.000001')).toBeInTheDocument()
    expect(
      screen.queryByText('Operations fee received')
    ).not.toBeInTheDocument()
  })

  test('original log remains compatible when fee readback is disabled', () => {
    const log = usageLogSchema.parse({
      id: 1,
      user_id: 1,
      created_at: 1,
      type: 2,
      content: '',
    })
    expect(log.ops_fee).toBeUndefined()
    expect(log.quota).toBe(0)
    render(<OpsFeeCell fee={log.ops_fee} />)
    expect(screen.getByText('—')).toBeInTheDocument()
  })
})
