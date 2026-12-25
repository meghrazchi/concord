// Shapes of the templates, contacts, audiences, campaigns, credits and mail
// search responses (docs/API.md), as far as the console reads them.
import type { Campaign, Contact, Template, TemplatePreview } from './types'

export interface LintFinding {
  rule: string
  summary: string
  fix?: string
}

export interface LintResult {
  score: number
  verdict: string
  findings: LintFinding[]
}

export interface TemplateCheck extends TemplatePreview {
  required_variables?: string[]
  lint?: LintResult | null
}

export interface TemplateVersion {
  id: string
  number: number
  subject: string
  mjml?: string
  html?: string
  text?: string
  required_variables: string[]
  created_at: string | null
}

export interface TemplateDetail {
  template: Template
  version: TemplateVersion | null
}

export interface Audience {
  id: string
  name: string
  kind: string
  filter: Record<string, unknown> | null
}

export interface AudiencePreview {
  count: number
  sample: Contact[]
}

export interface ImportJob {
  id: string
  status: string
  total_rows: number
  created: number
  updated: number
  duplicates: number
  invalid: number
  suppressed: number
  errors: { row: number; field: string | null; code: string }[]
  failure_code: string | null
}

export interface CampaignDetail extends Campaign {
  domain_id: string
  audience_id: string | null
  from: string
  variables: Record<string, unknown>
  failure_reason: string | null
}

export interface CreditBalance {
  balance: number
  currency: string
  next_expiry_at: string | null
  next_expiry_amount: number
}

export interface CreditEntry {
  id: string
  kind: string
  amount: number
  balance_after: number
  currency: string
  reason: string
  created_at: string | null
}

export interface MailHit {
  mailbox_id: string
  message_id: string
  folder: string | null
  from_name: string | null
  from_address: string | null
  subject: string
  received_at: string | null
  unread: boolean
  has_attachment: boolean
}
