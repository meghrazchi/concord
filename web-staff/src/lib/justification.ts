// What the staff API requires of every write (docs/API.md §6i): a reason and a
// ticket. These mirror the backend's patterns (internal/staff/validate.go) so
// a mistake is shown before the confirmation step; the backend still decides.

export interface Justification {
  reason: string
  ticket: string
}

const reasonPattern = /^[\p{L}\p{N} .,;:!?()/_#+'-]{1,200}$/u
const ticketPattern = /^[A-Za-z0-9][A-Za-z0-9._#/-]{0,63}$/
const organizationIdPattern = /^org_[A-Za-z0-9_-]{1,64}$/

export const reasonHint =
  "Why you are doing this: 1 to 200 characters of letters, digits, spaces and . , ; : ! ? ( ) / _ # + - ' only. No personal data."
export const ticketHint = 'The support ticket reference: letters, digits and . _ # / - (up to 64).'

/** The first problem with a justification, or undefined when it is acceptable. */
export function justificationProblem({ reason, ticket }: Justification): string | undefined {
  if (reason.trim() === '' || !reasonPattern.test(reason)) {
    return "The reason is required: 1 to 200 characters of letters, digits, spaces and . , ; : ! ? ( ) / _ # + - ' only."
  }
  if (!ticketPattern.test(ticket)) {
    return 'The ticket is required: letters, digits and . _ # / - only, up to 64 characters.'
  }
  return undefined
}

export function organizationIdProblem(id: string): string | undefined {
  return organizationIdPattern.test(id) ? undefined : 'An organization ID looks like org_abc123.'
}
