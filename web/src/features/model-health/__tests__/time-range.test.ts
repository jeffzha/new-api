import { expect, it } from 'vitest'

import { resolveHealthTimeRange } from '../lib/time-range'

const now = Date.UTC(2026, 11, 9, 10) / 1000
const date = (seconds: number) => new Date(seconds * 1000)

it.each(['24', '168'])(
  'resolves the %s-hour preset from a fixed current time',
  (preset) => {
    expect(resolveHealthTimeRange(preset, undefined, undefined, now)).toEqual({
      from: now + 1 - Number(preset) * 3600,
      to: now + 1,
    })
  }
)

it('accepts a historical custom range exactly seven days long', () => {
  expect(
    resolveHealthTimeRange(
      'custom',
      date(now - 21 * 86400),
      date(now - 14 * 86400),
      now
    )
  ).toEqual({
    from: now - 21 * 86400,
    to: now - 14 * 86400,
  })
})

it.each([
  [undefined, date(now), 'Select both start and end times'],
  [date(now - 1), undefined, 'Select both start and end times'],
  [date(now), date(now), 'End time must be after start time'],
  [date(now), date(now - 1), 'End time must be after start time'],
  [
    date(now - 7 * 86400 - 1),
    date(now),
    'Select a time range of at most 7 days',
  ],
  [
    date(now - 1),
    date(now + 3600),
    'Select valid times that are not in the future',
  ],
  [
    new Date('invalid'),
    date(now),
    'Select valid times that are not in the future',
  ],
] as const)(
  'rejects invalid custom bounds %# without changing the requested window',
  (start, end, error) => {
    expect(resolveHealthTimeRange('custom', start, end, now)).toEqual({ error })
  }
)
