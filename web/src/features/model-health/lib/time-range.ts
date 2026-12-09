export function resolveHealthTimeRange(
  preset: string,
  start?: Date,
  end?: Date,
  now = Math.floor(Date.now() / 1000)
): { from: number; to: number; error?: never } | { error: string } {
  if (preset === '24' || preset === '168') {
    return { from: now + 1 - Number(preset) * 3600, to: now + 1 }
  }
  if (preset !== 'custom' || !start || !end) {
    return { error: 'Select both start and end times' }
  }
  const from = Math.floor(start.getTime() / 1000)
  const to = Math.floor(end.getTime() / 1000)
  if (
    !Number.isFinite(from) ||
    !Number.isFinite(to) ||
    from <= 0 ||
    to > now + 60
  ) {
    return { error: 'Select valid times that are not in the future' }
  }
  if (from >= to) return { error: 'End time must be after start time' }
  if (to - from > 7 * 86400) {
    return { error: 'Select a time range of at most 7 days' }
  }
  return { from, to }
}
