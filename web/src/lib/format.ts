export function formatDateTime(value: string | null | undefined): string {
  if (!value) return 'never'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })
}

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${String(bytes)} B`
  const units = ['KiB', 'MiB', 'GiB', 'TiB']
  let value = bytes / 1024
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit += 1
  }
  return `${value.toFixed(value < 10 ? 1 : 0)} ${units[unit] ?? 'TiB'}`
}

export function formatNumber(value: number): string {
  return value.toLocaleString()
}

export function formatValue(value: unknown): string {
  if (value === null || value === undefined) return 'not set'
  if (typeof value === 'string') return value
  if (typeof value === 'number' || typeof value === 'boolean') return String(value)
  return JSON.stringify(value)
}

/** The first day of the range the usage report shows: 30 days ago, UTC. */
export function daysAgoUtc(days: number, now = new Date()): string {
  const date = new Date(now.getTime() - days * 86_400_000)
  return date.toISOString().slice(0, 10)
}
