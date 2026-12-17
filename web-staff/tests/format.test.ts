import { describe, expect, it } from 'vitest'
import {
  enumName,
  formatMinorUnits,
  formatTime,
  formatValue,
  orElse,
  toInteger,
  utcTimeOf,
} from '@/lib/format'

describe('display helpers', () => {
  it('reads an int64 sent as a string', () => {
    expect(toInteger('2500')).toBe(2500)
    expect(toInteger('-300')).toBe(-300)
    expect(toInteger(7)).toBe(7)
    expect(toInteger(undefined)).toBe(0)
    expect(toInteger('')).toBe(0)
    expect(toInteger('not a number')).toBe(0)
    expect(toInteger('9007199254740993')).toBe(0)
  })

  it('formats amounts in the smallest unit of their currency', () => {
    expect(formatMinorUnits(2500, 'usd')).toBe('$25.00')
    expect(formatMinorUnits(-1250, 'usd')).toBe('-$12.50')
    expect(formatMinorUnits(500, 'jpy')).toBe('¥500')
    expect(formatMinorUnits(5, 'not-a-currency')).toBe('5 not-a-currency')
  })

  it('formats times in UTC and names a missing or broken one', () => {
    expect(formatTime('2026-12-15T10:30:00Z')).toBe('2026-12-15 10:30 UTC')
    expect(formatTime(undefined)).toBe('none')
    expect(formatTime('yesterday')).toBe('unknown')
  })

  it('shortens enum names', () => {
    expect(enumName('SETTING_SOURCE_OVERRIDE', 'SETTING_SOURCE_')).toBe('override')
    expect(enumName('open', 'DOMAIN_DISPUTE_STATUS_')).toBe('open')
    expect(enumName(undefined, 'X_')).toBe('unspecified')
  })

  it('shows values so that empty and absent differ', () => {
    expect(formatValue('')).toBe('""')
    expect(formatValue(null)).toBe('not set')
    expect(formatValue(false)).toBe('false')
    expect(formatValue(12)).toBe('12')
    expect(formatValue({ a: 1 })).toBe('{"a":1}')
  })

  it('reads a datetime-local value as UTC', () => {
    expect(utcTimeOf('2027-01-31T00:00')).toBe('2027-01-31T00:00:00Z')
    expect(utcTimeOf('')).toBeUndefined()
    expect(utcTimeOf('garbage')).toBeUndefined()
  })

  it('falls back on empty text', () => {
    expect(orElse('', 'none')).toBe('none')
    expect(orElse(undefined, 'none')).toBe('none')
    expect(orElse('x', 'none')).toBe('x')
  })
})
