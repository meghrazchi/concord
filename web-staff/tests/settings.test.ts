import { describe, expect, it } from 'vitest'
import {
  parsePlatformValue,
  parseSettingValue,
  settingKeyPattern,
  settingTypeName,
} from '@/lib/settings'

describe('setting values typed by staff', () => {
  const intRange = { min: 1, max: 5000 }

  it('parses a whole number inside the range, including a range sent as strings', () => {
    expect(parseSettingValue('SETTING_TYPE_INT', '2500', intRange)).toEqual({ value: 2500 })
    expect(parseSettingValue('SETTING_TYPE_INT', '1', intRange)).toEqual({ value: 1 })
    expect(parseSettingValue('SETTING_TYPE_INT', '5000', { min: '1', max: '5000' })).toEqual({
      value: 5000,
    })
  })

  it.each([
    ['0', 'smallest'],
    ['5001', 'largest'],
    ['12.5', 'whole'],
    ['', 'whole'],
    ['1e3', 'whole'],
    ['abc', 'whole'],
  ])('refuses the int %j (%s)', (text, word) => {
    const parsed = parseSettingValue('SETTING_TYPE_INT', text, intRange)
    expect('problem' in parsed && parsed.problem).toContain(word)
  })

  it('parses booleans, durations, enums and text', () => {
    expect(parseSettingValue('SETTING_TYPE_BOOL', 'false', undefined)).toEqual({ value: false })
    expect(parseSettingValue('SETTING_TYPE_BOOL', 'yes', undefined)).toHaveProperty('problem')
    expect(parseSettingValue('SETTING_TYPE_DURATION', '90s', undefined)).toEqual({ value: '90s' })
    expect(parseSettingValue('SETTING_TYPE_DURATION', '2 hours', undefined)).toHaveProperty(
      'problem',
    )
    expect(parseSettingValue('SETTING_TYPE_ENUM', 'a', { allowed: ['a', 'b'] })).toEqual({
      value: 'a',
    })
    expect(parseSettingValue('SETTING_TYPE_ENUM', 'c', { allowed: ['a', 'b'] })).toHaveProperty(
      'problem',
    )
    expect(parseSettingValue('SETTING_TYPE_STRING', 'hi', { max_length: 5 })).toEqual({
      value: 'hi',
    })
    expect(parseSettingValue('SETTING_TYPE_STRING', 'toolong', { max_length: 5 })).toHaveProperty(
      'problem',
    )
    expect(parseSettingValue('SETTING_TYPE_STRING', '', undefined)).toHaveProperty('problem')
  })

  it('treats an unknown type as text', () => {
    expect(settingTypeName('SETTING_TYPE_SOMETHING_NEW')).toBe('string')
  })

  it('parses the platform value kinds, and "remove" is null', () => {
    expect(parsePlatformValue('number', '800')).toEqual({ value: 800 })
    expect(parsePlatformValue('number', '-1.5')).toEqual({ value: -1.5 })
    expect(parsePlatformValue('number', 'x')).toHaveProperty('problem')
    expect(parsePlatformValue('boolean', 'true')).toEqual({ value: true })
    expect(parsePlatformValue('boolean', '')).toHaveProperty('problem')
    expect(parsePlatformValue('text', 'hello')).toEqual({ value: 'hello' })
    expect(parsePlatformValue('text', '')).toHaveProperty('problem')
    expect(parsePlatformValue('remove', 'ignored')).toEqual({ value: null })
  })

  it('accepts dotted catalog keys only', () => {
    expect(settingKeyPattern.test('sending.daily_quota')).toBe(true)
    expect(settingKeyPattern.test('nodot')).toBe(false)
    expect(settingKeyPattern.test('Sending.Quota')).toBe(false)
    expect(settingKeyPattern.test('a/b.c')).toBe(false)
  })
})
