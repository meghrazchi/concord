// The segment filter the builder writes (docs/API.md "Contacts and
// audiences"): one "and" or "or" over conditions. A filter of another shape
// (nested, "not") is edited as JSON.

export type Combinator = 'and' | 'or'

export interface Condition {
  field: string
  op: string
  value: string
}

const textOps = ['eq', 'neq', 'in', 'contains', 'starts_with']
const timeOps = ['gt', 'gte', 'lt', 'lte']

export const fieldOps: Record<string, string[]> = {
  email: textOps,
  status: ['eq', 'neq', 'in'],
  timezone: ['eq', 'neq', 'in', 'exists', 'missing'],
  consent_source: ['eq', 'neq', 'in', 'starts_with'],
  consent_at: timeOps,
  created_at: timeOps,
  attribute: [...textOps, ...timeOps, 'exists', 'missing'],
}

export const opLabels: Record<string, string> = {
  eq: 'is',
  neq: 'is not',
  in: 'is one of',
  contains: 'contains',
  starts_with: 'starts with',
  gt: 'is after or greater than',
  gte: 'is from or at least',
  lt: 'is before or less than',
  lte: 'is until or at most',
  exists: 'is set',
  missing: 'is not set',
}

export const attributePrefix = 'attributes.'

/** The kind of a field as the builder shows it. */
export const fieldKey = (field: string) => (field.startsWith(attributePrefix) ? 'attribute' : field)

export const hasNoValue = (op: string) => op === 'exists' || op === 'missing'

const isTime = (field: string) => field === 'consent_at' || field === 'created_at'

function operand({ field, op, value }: Condition): unknown {
  if (op === 'in')
    return value
      .split(',')
      .map((v) => v.trim())
      .filter(Boolean)
  if (isTime(field) && /^\d{4}-\d{2}-\d{2}$/.test(value)) return `${value}T00:00:00Z`
  const numeric = fieldKey(field) === 'attribute' && timeOps.includes(op)
  return numeric && value.trim() !== '' && !Number.isNaN(Number(value)) ? Number(value) : value
}

export function toFilter(combinator: Combinator, conditions: readonly Condition[]) {
  return {
    [combinator]: conditions.map((c) =>
      hasNoValue(c.op)
        ? { field: c.field, op: c.op }
        : { field: c.field, op: c.op, value: operand(c) },
    ),
  }
}

function readCondition(node: unknown): Condition | undefined {
  if (typeof node !== 'object' || node === null) return undefined
  const { field, op, value } = node as Record<string, unknown>
  if (typeof field !== 'string' || typeof op !== 'string') return undefined
  if (!fieldOps[fieldKey(field)]?.includes(op)) return undefined
  if (hasNoValue(op)) return { field, op, value: '' }
  if (Array.isArray(value)) return { field, op, value: value.join(', ') }
  if (typeof value !== 'string' && typeof value !== 'number') return undefined
  return { field, op, value: String(value) }
}

/** The builder's view of a stored filter, or undefined when it cannot show it. */
export function fromFilter(
  filter: Record<string, unknown>,
): { combinator: Combinator; conditions: Condition[] } | undefined {
  const keys = Object.keys(filter)
  const combinator = keys[0]
  if (keys.length !== 1 || (combinator !== 'and' && combinator !== 'or')) return undefined
  const nodes = filter[combinator]
  if (!Array.isArray(nodes)) return undefined
  const conditions: Condition[] = []
  for (const node of nodes) {
    const condition = readCondition(node)
    if (!condition) return undefined
    conditions.push(condition)
  }
  return { combinator, conditions }
}
