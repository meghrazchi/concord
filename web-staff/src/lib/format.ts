// Display helpers. Everything returned is text for React to render as text.

/** An int64 arrives as a JSON string (protobuf JSON); a number is accepted too. */
export function toInteger(value: string | number | undefined): number {
  if (value === undefined || value === '') return 0
  const parsed = typeof value === 'number' ? value : Number(value)
  return Number.isSafeInteger(parsed) ? parsed : 0
}

/** An amount in the smallest unit of the currency, for example 2500 usd is "$25.00". */
export function formatMinorUnits(amount: number, currency: string): string {
  const code = currency.toUpperCase()
  try {
    const format = new Intl.NumberFormat('en', { style: 'currency', currency: code })
    const digits = format.resolvedOptions().maximumFractionDigits ?? 2
    return format.format(amount / 10 ** digits)
  } catch {
    return `${String(amount)} ${currency}`
  }
}

export function formatTime(value: string | undefined): string {
  if (!value) return 'none'
  const time = new Date(value)
  if (Number.isNaN(time.getTime())) return 'unknown'
  return `${time.toISOString().slice(0, 16).replace('T', ' ')} UTC`
}

/** "SETTING_SOURCE_OVERRIDE" with prefix "SETTING_SOURCE_" is "override". */
export function enumName(value: string | undefined, prefix: string): string {
  if (!value) return 'unspecified'
  return (value.startsWith(prefix) ? value.slice(prefix.length) : value).toLowerCase()
}

/** A setting value as text; the empty string is shown as quotes so it is visible. */
export function formatValue(value: unknown): string {
  if (value === null || value === undefined) return 'not set'
  if (typeof value === 'string') return value === '' ? '""' : value
  if (typeof value === 'number' || typeof value === 'boolean') return String(value)
  return JSON.stringify(value)
}

/** The RFC 3339 time of a `datetime-local` value read as UTC, or undefined when empty. */
export function utcTimeOf(localValue: string): string | undefined {
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(localValue)) return undefined
  const time = new Date(`${localValue}:00Z`)
  return Number.isNaN(time.getTime()) ? undefined : time.toISOString().replace('.000Z', 'Z')
}

/** The text, or the fallback when it is missing or empty. */
export function orElse(text: string | undefined, fallback: string): string {
  return text === undefined || text === '' ? fallback : text
}
