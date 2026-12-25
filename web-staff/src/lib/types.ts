// Shapes of the staff API's JSON (docs/API.md §6i). Core messages are
// protobuf JSON with proto field names: an int64 is a string, a field that
// holds its zero value is left out, and an enum is its full name.

export type StaffRole = 'support' | 'abuse' | 'sre' | 'admin'

export type Backing = 'full' | 'partial' | 'none'

export interface MenuView {
  id: string
  backing: Backing
}

export interface SessionView {
  staff_id: string
  role: StaffRole
  permissions: string[]
  menus: MenuView[]
  csrf_token: string
  expires_at: string
}

export interface SettingRange {
  min?: number | string
  max?: number | string
  allowed?: string[]
  max_length?: number
}

export interface Setting {
  key: string
  category: string
  description: string
  type: string
  value: unknown
  source: string
  plan?: string
  range?: SettingRange
  editable?: boolean
  sensitive?: boolean
}

export interface SettingOverride {
  value: unknown
  reason: string
  ticket: string
  created_by: string
  create_time?: string
  expire_time?: string
  expired?: boolean
}

export interface StaffSetting {
  setting: Setting
  organization_value?: unknown
  override?: SettingOverride
}

export interface OrganizationSettings {
  settings?: StaffSetting[]
}

export interface OrganizationResult {
  organization: {
    id: string
    slug?: string
    name?: string
    suspended?: boolean
    plan?: string
    purge_time?: string
  }
}

export interface CreditEntry {
  id: string
  kind: string
  amount: string
  balance_after: string
  currency: string
  actor_type: string
  reason?: string
  reverses?: string
  expire_time?: string
  create_time?: string
}

export interface CreditLedger {
  balance?: string
  currency?: string
  next_expiry_time?: string
  next_expiry_amount?: string
  entries?: CreditEntry[]
  next_page_token?: string
}

export interface CreditEntryResult {
  entry: CreditEntry
  created?: boolean
}

export interface DomainDispute {
  id: string
  name: string
  status: string
  create_time?: string
  resolve_time?: string
}

export interface StaffDomainDispute {
  dispute: DomainDispute
  org_id: string
  /** Free text the opening organization wrote: render as plain text only. */
  contact?: string
  resolved_by?: string
  reason?: string
  ticket?: string
}

export interface DisputeList {
  disputes?: StaffDomainDispute[]
  next_page_token?: string
}

export interface DisputeDetail {
  dispute: StaffDomainDispute
  domain_exists?: boolean
  domain_status?: string
  domain_verified?: boolean
  owner_org_id?: string
  opener_evidence?: string
  owner_evidence?: string
}

export interface BillingDrift {
  plan: string
  kind: string
  detail: string
}

export interface BillingSyncResult {
  drift?: BillingDrift[]
  price_drift?: BillingDrift[]
  applied?: boolean
}

export interface PlatformSettingResult {
  key: string
  value: unknown
  platform_value_set?: boolean
}

/** One entry of the audit log: opaque IDs and action names, never content. */
export interface AuditEvent {
  id: string
  organization_id?: string
  actor_type?: string
  actor_id?: string
  action?: string
  result_reason?: string
  request_id?: string
  occur_time?: string
}

export interface AuditEventList {
  events?: AuditEvent[]
  page?: { next_page_token?: string }
}
