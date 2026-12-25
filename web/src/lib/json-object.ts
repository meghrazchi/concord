import { userError } from '@/lib/api'

/** Reads a JSON object typed by a person; empty text is an empty object. */
export function parseJsonObject(text: string, label: string): Record<string, unknown> {
  if (!text.trim()) return {}
  let value: unknown
  try {
    value = JSON.parse(text)
  } catch {
    throw userError(`${label} must be valid JSON.`)
  }
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    throw userError(`${label} must be a JSON object, for example {"name": "Ana"}.`)
  }
  return value as Record<string, unknown>
}
