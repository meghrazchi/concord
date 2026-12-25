'use client'

import { Button, Field, SelectField } from '@/components/ui'
import {
  type Combinator,
  type Condition,
  attributePrefix,
  fieldKey,
  fieldOps,
  hasNoValue,
  opLabels,
} from '@/lib/segment'

const fields = [
  { value: 'email', label: 'Email' },
  { value: 'status', label: 'Status' },
  { value: 'timezone', label: 'Time zone' },
  { value: 'consent_source', label: 'Consent source' },
  { value: 'consent_at', label: 'Consent date' },
  { value: 'created_at', label: 'Date added' },
  { value: 'attribute', label: 'Attribute' },
]

export interface KeyedCondition extends Condition {
  key: number
}

let lastKey = 0
export const keyedCondition = (
  condition: Condition = { field: 'status', op: 'eq', value: 'subscribed' },
): KeyedCondition => ({ ...condition, key: (lastKey += 1) })

export function SegmentBuilder({
  combinator,
  conditions,
  onCombinator,
  onChange,
}: {
  combinator: Combinator
  conditions: readonly KeyedCondition[]
  onCombinator: (combinator: Combinator) => void
  onChange: (conditions: KeyedCondition[]) => void
}) {
  const update = (key: number, change: Partial<Condition>) => {
    onChange(conditions.map((c) => (c.key === key ? { ...c, ...change } : c)))
  }
  return (
    <fieldset className="mb-3">
      <legend className="mb-2 text-sm font-medium text-neutral-900">Segment conditions</legend>
      <SelectField
        label="Match"
        value={combinator}
        onChange={(e) => {
          onCombinator(e.target.value as Combinator)
        }}
        options={[
          { value: 'and', label: 'All conditions' },
          { value: 'or', label: 'Any condition' },
        ]}
      />
      <ol className="space-y-3">
        {conditions.map((condition, index) => {
          const name = `Condition ${String(index + 1)}`
          const kind = fieldKey(condition.field)
          return (
            <li key={condition.key} className="rounded-md border border-neutral-300 p-3">
              <SelectField
                label={`${name} field`}
                value={kind}
                options={fields}
                onChange={(e) => {
                  const next = e.target.value
                  update(condition.key, {
                    field: next === 'attribute' ? attributePrefix : next,
                    op: fieldOps[next]?.[0] ?? 'eq',
                    value: '',
                  })
                }}
              />
              {kind === 'attribute' ? (
                <Field
                  label={`${name} attribute name`}
                  value={condition.field.slice(attributePrefix.length)}
                  required
                  onChange={(e) => {
                    update(condition.key, { field: attributePrefix + e.target.value })
                  }}
                />
              ) : null}
              <SelectField
                label={`${name} comparison`}
                value={condition.op}
                options={(fieldOps[kind] ?? []).map((op) => ({
                  value: op,
                  label: opLabels[op] ?? op,
                }))}
                onChange={(e) => {
                  update(condition.key, { op: e.target.value })
                }}
              />
              {hasNoValue(condition.op) ? null : (
                <Field
                  label={`${name} value`}
                  value={condition.value}
                  required
                  hint={
                    condition.op === 'in'
                      ? 'Separate values with commas.'
                      : kind === 'consent_at' || kind === 'created_at'
                        ? 'A date such as 2026-12-31.'
                        : undefined
                  }
                  onChange={(e) => {
                    update(condition.key, { value: e.target.value })
                  }}
                />
              )}
              <Button
                disabled={conditions.length === 1}
                onClick={() => {
                  onChange(conditions.filter((c) => c.key !== condition.key))
                }}
              >
                Remove<span className="sr-only"> {name.toLowerCase()}</span>
              </Button>
            </li>
          )
        })}
      </ol>
      <Button
        className="mt-3"
        onClick={() => {
          onChange([...conditions, keyedCondition()])
        }}
      >
        Add condition
      </Button>
    </fieldset>
  )
}
