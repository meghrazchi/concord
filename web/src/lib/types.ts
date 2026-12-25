// Hand-written shapes of the API responses the console reads (docs/API.md).
// Fields the console does not use are left out; enums that may grow are plain
// strings, as the API guide asks clients to treat unknown values as "other".

export type Role = 'owner' | 'admin' | 'developer' | 'marketer' | 'mailbox_user'

export interface Membership {
  org_id: string
  user_id: string
  email?: string
  role: Role
  created_at?: string
}

export interface User {
  id: string
  email: string
  email_verified: boolean
  totp_enabled: boolean
  passkey_enabled: boolean
}

export interface SessionInfo {
  id: string
  mfa: boolean
  ip?: string
  user_agent?: string
  created_at?: string
  last_seen_at?: string
  expires_at?: string
  current?: boolean
}

export interface SessionResponse {
  user: User
  session: SessionInfo
  memberships: Membership[]
  csrf_token: string
}

export interface Invitation {
  id: string
  org_id: string
  email: string
  role: Role
  created_at?: string
  expires_at?: string
}

export interface Organization {
  id: string
  slug: string
  name: string
  tx_body_purge_days: number
  suspended: boolean
}

export interface Passkey {
  id: string
  name: string
  created_at?: string
  last_used_at?: string
  clone_suspected_at?: string
}

export interface Domain {
  id: string
  name: string
  status: string
  dkim_mode: string
  verified_at: string | null
  paused_reason?: string
}

export interface DnsRecord {
  purpose: string
  type: string
  name: string
  value: string
  priority?: number
  ttl?: number
  required: boolean
}

export interface DnsPlan {
  records: DnsRecord[]
  bimi_notice?: string
}

export interface Mailbox {
  id: string
  address?: string
  local_part?: string
  status: string
  quota_bytes?: number
  active?: boolean
}

export interface Credential {
  id: string
  name: string
  kind: string
  key_prefix: string
  scopes: string[]
  last_used_at: string | null
  revoked_at: string | null
  created_at: string | null
}

export interface WebhookEndpoint {
  id: string
  url: string
  events: string[]
  active: boolean
  disabled_reason: string | null
  failing_since: string | null
}

export interface WebhookDelivery {
  id: string
  event_type?: string
  status: string
  attempts: number
  last_http_code?: number
  next_retry_at?: string | null
}

export interface Template {
  id: string
  slug: string
  name: string
  stream: string
  active_version: number
}

export interface TemplatePreview {
  subject?: string
  html?: string
  text?: string
  missing_variables?: string[]
}

export interface Contact {
  id: string
  email: string
  status: string
  timezone: string | null
  created_at: string | null
}

export interface Campaign {
  id: string
  name: string
  status: string
  template_slug: string
  scheduled_at: string | null
  counts?: { total: number; sent: number; suppressed: number; skipped: number }
}

export interface Suppression {
  id: string
  email: string
  stream: string
  reason: string
  created_at: string | null
}

export interface Setting {
  key: string
  category: string
  description: string
  type: string
  value: unknown
  source: string
  plan: string | null
  range?: { min?: unknown; max?: unknown; allowed?: unknown[]; max_length?: number }
  editable: boolean
  sensitive: boolean
}

export interface UsageCounters {
  messages: number
  accepted: number
  rejected: number
  suppressed: number
  sent: number
  delivered: number
  deferred: number
  bounced: number
  complained: number
}

export interface Usage {
  from: string
  to: string
  totals: UsageCounters
}

export interface Breaker {
  scope: string
  stream: string
  domain_name: string | null
  state: string
  cause: string | null
  review_required: boolean
}

export interface Reputation {
  breakers: Breaker[]
  hour_volume: number
  volume_limit: number
}

export interface AuditEvent {
  id: string
  actor_type: string
  actor_id: string
  action: string
  tool_name?: string
  result_reason: string
  occurred_at: string | null
}

export interface PrivacyExport {
  id: string
  subject: 'organization' | 'user'
  status: 'pending' | 'completed' | 'failed' | 'expired'
  size_bytes: number
  failure_code: string | null
  created_at: string | null
  expires_at: string | null
}
