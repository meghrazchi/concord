import { describe, expect, it } from 'vitest'
import { type Block, fromMjml, newBlock, toMjml } from '@/lib/blocks'
import { parseJsonObject } from '@/lib/json-object'
import { formatMoney, toMinorUnits } from '@/lib/money'
import { fromFilter, toFilter } from '@/lib/segment'

const block = (kind: Block['kind'], text = '', url = ''): Block => ({ kind, text, url })

describe('block editor MJML', () => {
  const blocks = [
    block('heading', 'Tom & "Jerry" <3'),
    block('text', 'first\nsecond {{ name | default: "there" }} {% if a > 1 %}x{% endif %}'),
    block('button', 'Go', 'https://example.com/?a=1&b="2"'),
    block('image', 'A logo', '{{ logo_url }}'),
    newBlock('divider'),
    newBlock('spacer'),
  ]

  it('reads back every block it wrote', () => {
    expect(fromMjml(toMjml(blocks))).toEqual(blocks)
  })

  it('escapes text but leaves Liquid as written', () => {
    const source = toMjml(blocks)

    expect(source).toContain('Tom &amp; "Jerry" &lt;3')
    expect(source).toContain('{{ name | default: "there" }} {% if a > 1 %}')
    expect(source).toContain('href="https://example.com/?a=1&amp;b=&quot;2&quot;"')
  })

  it.each([
    ['nothing', ''],
    ['hand-written MJML', '<mjml><mj-body></mj-body></mjml>'],
    ['an unknown element', toMjml([]).replace('<mj-column>', '<mj-column>\n        <mj-raw/>')],
    ['an edited attribute', toMjml(blocks).replace('24px', '30px')],
  ])('does not open %s', (_name, source) => {
    expect(fromMjml(source)).toBeUndefined()
  })
})

describe('segment filter', () => {
  it('writes operands by field and operator', () => {
    const filter = toFilter('or', [
      { field: 'status', op: 'in', value: 'pending, subscribed,' },
      { field: 'created_at', op: 'gte', value: '2026-01-02' },
      { field: 'attributes.age', op: 'gt', value: '30' },
      { field: 'attributes.city', op: 'eq', value: '30' },
      { field: 'timezone', op: 'missing', value: 'ignored' },
    ])

    expect(filter).toEqual({
      or: [
        { field: 'status', op: 'in', value: ['pending', 'subscribed'] },
        { field: 'created_at', op: 'gte', value: '2026-01-02T00:00:00Z' },
        { field: 'attributes.age', op: 'gt', value: 30 },
        { field: 'attributes.city', op: 'eq', value: '30' },
        { field: 'timezone', op: 'missing' },
      ],
    })
  })

  it('shows a filter it can build and keeps the values', () => {
    expect(fromFilter({ and: [{ field: 'status', op: 'in', value: ['a', 'b'] }] })).toEqual({
      combinator: 'and',
      conditions: [{ field: 'status', op: 'in', value: 'a, b' }],
    })
  })

  it.each([
    ['a negation', { not: { field: 'email', op: 'eq', value: 'a' } }],
    ['a nested group', { and: [{ or: [] }] }],
    ['an operator the field has not', { and: [{ field: 'status', op: 'gt', value: 'a' }] }],
    ['an object value', { and: [{ field: 'email', op: 'eq', value: {} }] }],
    ['a group that is not a list', { and: 'x' }],
    ['a condition that is not an object', { and: [null] }],
  ])('leaves %s to the JSON editor', (_name, filter) => {
    expect(fromFilter(filter)).toBeUndefined()
  })
})

describe('typed input', () => {
  it('reads a JSON object and treats empty text as one', () => {
    expect(parseJsonObject(' ', 'Variables')).toEqual({})
    expect(parseJsonObject('{"a":1}', 'Variables')).toEqual({ a: 1 })
  })

  it.each(['{', '[1]', 'null', '3'])('refuses %s', (text) => {
    expect(() => parseJsonObject(text, 'Variables')).toThrow(/^Variables must be/)
  })

  it('converts money without float drift', () => {
    expect(toMinorUnits('19.99')).toBe(1999)
    expect(formatMoney(1999, 'usd')).toContain('19.99')
  })
})
