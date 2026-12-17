import { formatValue } from './format'
import type { Setting, SettingRange } from './types'

// Turns what a staff member typed into the JSON value the API takes for a
// setting, using the setting's type and range. The core still validates.

export type ParsedValue = { value: unknown } | { problem: string }

export function settingTypeName(type: string): 'int' | 'bool' | 'duration' | 'enum' | 'string' {
  const name = type.replace('SETTING_TYPE_', '').toLowerCase()
  return name === 'int' || name === 'bool' || name === 'duration' || name === 'enum'
    ? name
    : 'string'
}

const durationPattern = /^\d+(ns|us|ms|s|m|h)$/

function numberOf(value: number | string | undefined): number | undefined {
  if (value === undefined || value === '') return undefined
  const parsed = Number(value)
  return Number.isFinite(parsed) ? parsed : undefined
}

export function parseSettingValue(
  type: string,
  text: string,
  range: SettingRange | undefined,
): ParsedValue {
  switch (settingTypeName(type)) {
    case 'int': {
      if (!/^-?\d+$/.test(text.trim())) return { problem: 'Enter a whole number.' }
      const value = Number(text)
      const min = numberOf(range?.min)
      const max = numberOf(range?.max)
      if (min !== undefined && value < min)
        return { problem: `The smallest value is ${String(min)}.` }
      if (max !== undefined && value > max)
        return { problem: `The largest value is ${String(max)}.` }
      return { value }
    }
    case 'bool':
      if (text === 'true') return { value: true }
      if (text === 'false') return { value: false }
      return { problem: 'Choose true or false.' }
    case 'duration':
      return durationPattern.test(text.trim())
        ? { value: text.trim() }
        : { problem: 'Enter a duration such as 90s, 15m or 2h.' }
    case 'enum':
      return range?.allowed?.includes(text)
        ? { value: text }
        : { problem: 'Choose one of the allowed values.' }
    case 'string':
      if (text === '') return { problem: 'Enter a value.' }
      if (range?.max_length && new TextEncoder().encode(text).length > range.max_length) {
        return { problem: `At most ${String(range.max_length)} bytes.` }
      }
      return { value: text }
  }
}

/** Describes what a setting accepts, for the hint under the field. */
export function describeRange(setting: Setting): string {
  const range = setting.range
  switch (settingTypeName(setting.type)) {
    case 'int':
      return `A whole number${range?.min === undefined ? '' : ` from ${formatValue(range.min)}`}${range?.max === undefined ? '' : ` to ${formatValue(range.max)}`}.`
    case 'bool':
      return 'true or false.'
    case 'duration':
      return 'A duration such as 90s, 15m or 2h.'
    case 'enum':
      return `One of: ${(range?.allowed ?? []).join(', ')}.`
    case 'string':
      return 'Text.'
  }
}

/** The platform setting form has no catalog to read, so the value is typed by the person. */
export type PlatformValueKind = 'number' | 'boolean' | 'text' | 'remove'

export function parsePlatformValue(kind: PlatformValueKind, text: string): ParsedValue {
  switch (kind) {
    case 'remove':
      return { value: null }
    case 'number':
      return /^-?\d+(\.\d+)?$/.test(text.trim())
        ? { value: Number(text) }
        : { problem: 'Enter a number.' }
    case 'boolean':
      return text === 'true' || text === 'false'
        ? { value: text === 'true' }
        : { problem: 'Choose true or false.' }
    case 'text':
      return text === '' ? { problem: 'Enter a value.' } : { value: text }
  }
}

export const settingKeyPattern = /^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$/
