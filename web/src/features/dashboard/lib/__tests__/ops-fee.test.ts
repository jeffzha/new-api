import { describe, expect, test } from 'vitest'

import { processChartData } from '../charts'
import { calculateDashboardStats } from '../stats'

describe('confirmed OPS dashboard fees', () => {
  test('tiny fees retain six decimals while pending records remain visible', () => {
    const rows = [
      {
        created_at: 1796270400,
        model_name: 'qwen',
        count: 2,
        token_used: 50,
        quota: 3,
        ops_fee: {
          amount: '0.000040',
          currency: 'CNY',
          confirmed: 1,
          pending: 1,
        },
      },
    ]
    expect(calculateDashboardStats(rows)).toMatchObject({
      totalCount: 2,
      totalTokens: 50,
      opsFee: 0.00004,
      opsPending: 1,
      hasOpsFee: true,
    })
    expect(processChartData(rows).totalQuotaDisplay).toBe('¥0.000040')
  })
  test('legacy quota data keeps its existing source when OPS is not enabled', () => {
    expect(
      calculateDashboardStats([{ created_at: 1, quota: 500000 }])
    ).toMatchObject({ totalQuota: 500000, hasOpsFee: false })
  })
})
