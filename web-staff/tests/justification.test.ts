import { describe, expect, it } from 'vitest'
import { justificationProblem, organizationIdProblem } from '@/lib/justification'

describe('the reason and ticket of a write', () => {
  it.each([
    ['Customer reported a stuck quota', 'SUP-1234'],
    ["Opener's proof (see #12): verified; ok!", 'abuse.5/a_b#1'],
    ['x', 'T'],
    ['a'.repeat(200), 'a'.repeat(64)],
  ])('accepts %j with ticket %j', (reason, ticket) => {
    expect(justificationProblem({ reason, ticket })).toBeUndefined()
  })

  it.each([
    ['empty', ''],
    ['only spaces', '   '],
    ['an email address', 'Mail ada@example.test'],
    ['201 characters', 'a'.repeat(201)],
    ['a newline', 'line one\nline two'],
    ['markup', 'see <b>this</b>'],
  ])('refuses a reason that is %s', (_name, reason) => {
    expect(justificationProblem({ reason, ticket: 'SUP-1' })?.startsWith('The reason')).toBe(true)
  })

  it.each([
    ['empty', ''],
    ['starting with a dash', '-1'],
    ['with a space', 'SUP 1'],
    ['65 characters', 'a'.repeat(65)],
  ])('refuses a ticket that is %s', (_name, ticket) => {
    expect(justificationProblem({ reason: 'ok', ticket })?.startsWith('The ticket')).toBe(true)
  })

  it('checks organization IDs', () => {
    expect(organizationIdProblem('org_abc-123')).toBeUndefined()
    expect(organizationIdProblem('abc')).toBeDefined()
    expect(organizationIdProblem('org_')).toBeDefined()
    expect(organizationIdProblem('org_a/b')).toBeDefined()
  })
})
