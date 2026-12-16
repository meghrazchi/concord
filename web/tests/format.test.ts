import { describe, expect, it } from 'vitest'
import { daysAgoUtc, formatBytes, formatDateTime, formatValue } from '@/lib/format'
import { stripeUrl } from '@/lib/stripe'

describe('format', () => {
  it('formats bytes in binary units', () => {
    expect(formatBytes(0)).toBe('0 B')
    expect(formatBytes(1023)).toBe('1023 B')
    expect(formatBytes(1536)).toBe('1.5 KiB')
    expect(formatBytes(5 * 1024 ** 3)).toBe('5.0 GiB')
    expect(formatBytes(2 * 1024 ** 5)).toBe('2048 TiB')
  })

  it('shows missing and invalid dates in words', () => {
    expect(formatDateTime(null)).toBe('never')
    expect(formatDateTime('not a date')).toBe('not a date')
    expect(formatDateTime('2026-12-16T10:00:00Z')).not.toBe('never')
  })

  it('shows any setting value as text', () => {
    expect(formatValue(null)).toBe('not set')
    expect(formatValue(5)).toBe('5')
    expect(formatValue(false)).toBe('false')
    expect(formatValue(['a'])).toBe('["a"]')
  })

  it('computes the start of a range in UTC', () => {
    expect(daysAgoUtc(30, new Date('2026-12-16T23:59:59Z'))).toBe('2026-11-16')
  })
})

describe('stripeUrl', () => {
  it('follows https Stripe pages only', () => {
    expect(stripeUrl('https://billing.stripe.com/p/session/x')).toBe(
      'https://billing.stripe.com/p/session/x',
    )
    expect(stripeUrl('https://stripe.com/x')).toBeDefined()
    for (const bad of [
      'http://billing.stripe.com/x',
      'https://stripe.com.evil.example/x',
      'https://evilstripe.com/x',
      'javascript:alert(1)',
      'not a url',
      '',
    ]) {
      expect(stripeUrl(bad)).toBeUndefined()
    }
  })
})
