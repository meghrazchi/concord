// A fake staff origin for the end-to-end tests: it serves the static export in
// out/ with exactly the headers csp/headers.json holds (what the edge must
// send) and answers /admin/v1 from memory, one origin like production. It
// checks what the real backend checks (docs/API.md §6i): an identity from the
// "access proxy" (set with POST /__mock/identity), the signed session cookie,
// the Origin and the X-Concord-CSRF header on unsafe requests, the role's
// permission, and a reason and ticket on every write. Nothing here is real data.
import { createServer } from 'node:http'
import { randomBytes } from 'node:crypto'
import { existsSync, readFileSync, statSync } from 'node:fs'
import { extname, join, normalize } from 'node:path'

const root = new URL('..', import.meta.url).pathname
const outDir = join(root, 'out')
const headers = JSON.parse(readFileSync(join(root, 'csp/headers.json'), 'utf8')).console
const port = Number(process.env.PORT ?? 4273)
const cookieName = 'concord_staff_session'

const types = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.ico': 'image/x-icon',
  '.txt': 'text/x-component',
  '.json': 'application/json',
}

// The role table of internal/staff/role.go and the menus of internal/staffapi.
const allPermissions = [
  'admin:read',
  'admin:settings.write',
  'admin:platform_settings.write',
  'admin:org.suspend',
  'admin:org.lifecycle',
  'admin:org.plan',
  'admin:disputes.read',
  'admin:disputes.resolve',
  'admin:credits.write',
  'admin:billing.sync',
  'admin:audit.read',
]
const rolePermissions = {
  support: ['admin:read'],
  sre: ['admin:read', 'admin:audit.read'],
  abuse: ['admin:read', 'admin:org.suspend', 'admin:disputes.read', 'admin:disputes.resolve'],
  admin: allPermissions,
}
const menus = [
  ['dashboard', 'none', ['admin', 'sre']],
  ['tenants', 'partial', ['admin', 'abuse', 'support']],
  ['signup_review', 'none', ['admin', 'abuse']],
  ['abuse_cases', 'none', ['admin', 'abuse']],
  ['domains_disputes', 'full', ['admin', 'abuse']],
  ['ip_pools', 'none', ['admin', 'sre']],
  ['plans_pricing', 'partial', ['admin']],
  ['platform_defaults', 'partial', ['admin', 'sre']],
  ['staff_access', 'none', ['admin', 'support']],
  ['audit', 'full', ['admin', 'sre']],
]

const reasonPattern = /^[\p{L}\p{N} .,;:!?()/_#+'-]{1,200}$/u
const ticketPattern = /^[A-Za-z0-9][A-Za-z0-9._#/-]{0,63}$/

const hostileContact = 'Reach us at <img src=x onerror=alert(1)> or <script>alert(2)</script>'

function freshState() {
  return {
    identity: undefined,
    sessions: new Map(),
    writes: [],
    organization: { id: 'org_1', slug: 'acme', suspended: false, plan: 'growth' },
    settings: [
      staffSetting('sending.daily_quota', 'SETTING_TYPE_INT', 1000, 'SETTING_SOURCE_PLAN', {
        min: 1,
        max: 5000,
      }),
      staffSetting('sending.mcp_enabled', 'SETTING_TYPE_BOOL', true, 'SETTING_SOURCE_DEFAULT', {}),
      staffSetting('retention.max_body_days', 'SETTING_TYPE_INT', 30, 'SETTING_SOURCE_OVERRIDE', {
        min: 0,
        max: 90,
      }),
    ],
    ledger: [
      {
        id: 'cre_gift1',
        kind: 'gift',
        amount: '2500',
        balance_after: '2500',
        currency: 'usd',
        actor_type: 'staff',
        reason: 'Goodwill for an outage',
        create_time: '2026-12-10T09:00:00Z',
      },
    ],
    disputes: [
      {
        dispute: {
          id: 'dsp_1',
          name: 'example.com',
          status: 'DOMAIN_DISPUTE_STATUS_OPEN',
          create_time: '2026-12-15T10:00:00Z',
        },
        org_id: 'org_2',
        contact: hostileContact,
      },
      {
        dispute: {
          id: 'dsp_2',
          name: 'old.example',
          status: 'DOMAIN_DISPUTE_STATUS_REJECTED',
          create_time: '2026-12-01T10:00:00Z',
          resolve_time: '2026-12-02T10:00:00Z',
        },
        org_id: 'org_3',
        contact: 'ops@old.example',
        resolved_by: 'stf-ada',
        reason: 'Evidence missing',
        ticket: 'SUP-9',
      },
    ],
    syncApplied: false,
  }
}

function staffSetting(key, type, value, source, range) {
  return {
    setting: {
      key,
      category: key.split('.')[0],
      description: `The ${key} setting.`,
      type,
      value,
      source,
      range,
      editable: true,
    },
    ...(source === 'SETTING_SOURCE_OVERRIDE'
      ? {
          override: {
            value,
            reason: 'Customer exception',
            ticket: 'SUP-1',
            created_by: 'stf-ada',
            create_time: '2026-12-01T10:00:00Z',
          },
        }
      : {}),
  }
}

let state = freshState()

function json(res, status, body, extra = {}) {
  res.writeHead(status, {
    'Content-Type': 'application/json',
    'Cache-Control': 'no-store',
    ...extra,
  })
  res.end(JSON.stringify(body))
}
function problem(res, status, reason, detail, field) {
  res.writeHead(status, { 'Content-Type': 'application/problem+json', 'Cache-Control': 'no-store' })
  res.end(
    JSON.stringify({
      type: 'about:blank',
      title: reason,
      status,
      reason,
      detail,
      field,
      request_id: 'req_mock',
    }),
  )
}
async function readBody(req) {
  const chunks = []
  for await (const chunk of req) chunks.push(chunk)
  const text = Buffer.concat(chunks).toString('utf8')
  return text ? JSON.parse(text) : {}
}
const cookieOf = (req) =>
  /(?:^|;\s*)concord_staff_session=([^;]+)/.exec(req.headers.cookie ?? '')?.[1]

function sessionView(session) {
  const role = session.role
  return {
    staff_id: session.staffId,
    role,
    permissions: rolePermissions[role],
    menus: menus
      .filter(([, , roles]) => roles.includes(role))
      .map(([id, backing]) => ({ id, backing })),
    csrf_token: session.csrf,
    expires_at: '2099-01-01T00:00:00Z',
  }
}

function justificationProblem(body) {
  if (
    typeof body.reason !== 'string' ||
    !reasonPattern.test(body.reason) ||
    body.reason.trim() === ''
  )
    return ['reason', 'is required: 1 to 200 characters of the allowed set']
  if (typeof body.ticket !== 'string' || !ticketPattern.test(body.ticket))
    return ['ticket', 'is required: a ticket reference']
  return undefined
}

// The audit log of internal/staffapi: newest first, one page per token.
const auditEvents = [
  auditEvent('aud_3', 'staff', 'stf-ada', 'org.suspend', '2026-12-17T10:00:00Z'),
  auditEvent('aud_2', 'staff', 'stf-ada', 'settings.override', '2026-12-16T10:00:00Z'),
  auditEvent('aud_1', 'user', 'usr_1', 'privacy.export_request', '2026-12-15T10:00:00Z'),
]

function auditEvent(id, actorType, actorId, action, occurTime) {
  return {
    id,
    organization_id: 'org_1',
    actor_type: actorType,
    actor_id: actorId,
    action,
    result_reason: 'OK',
    request_id: `req_${id}`,
    occur_time: occurTime,
  }
}

function auditPage(params) {
  const actorType = params.get('actor_type')
  const action = params.get('action')
  const matching = auditEvents.filter(
    (event) =>
      (!actorType || event.actor_type === actorType) &&
      (!action ||
        event.action === action ||
        (action.endsWith('.') && event.action.startsWith(action))),
  )
  const start = Number(params.get('page_token') ?? 0)
  const next = start + 1 < matching.length ? String(start + 1) : ''
  return { events: matching.slice(start, start + 1), page: { next_page_token: next } }
}

const routes = [
  ['GET', /^\/audit$/, 'admin:audit.read', false, (m, body, url) => auditPage(url.searchParams)],
  [
    'GET',
    /^\/organizations\/(org_[\w-]+)\/settings$/,
    'admin:read',
    false,
    () => ({ settings: state.settings }),
  ],
  [
    'PUT',
    /^\/organizations\/(org_[\w-]+)\/settings\/([\w.]+)\/override$/,
    'admin:settings.write',
    true,
    (m, body) => {
      const row = state.settings.find((s) => s.setting.key === m[2])
      if (!row) return [404, 'NOT_FOUND', 'No such setting.']
      row.override = {
        value: body.value,
        reason: body.reason,
        ticket: body.ticket,
        created_by: 'stf-ada',
        create_time: '2026-12-17T10:00:00Z',
        expire_time: body.expires_at,
      }
      row.setting.value = body.value
      row.setting.source = 'SETTING_SOURCE_OVERRIDE'
      return { setting: row }
    },
  ],
  [
    'POST',
    /^\/organizations\/(org_[\w-]+)\/settings\/([\w.]+)\/override\/clear$/,
    'admin:settings.write',
    true,
    (m) => {
      const row = state.settings.find((s) => s.setting.key === m[2])
      if (!row) return [404, 'NOT_FOUND', 'No such setting.']
      delete row.override
      row.setting.source = 'SETTING_SOURCE_DEFAULT'
      return { setting: row }
    },
  ],
  [
    'PUT',
    /^\/platform\/settings\/([\w.]+)$/,
    'admin:platform_settings.write',
    true,
    (m, body) => ({
      key: m[1],
      value: body.value,
      platform_value_set: body.value !== null,
    }),
  ],
  [
    'POST',
    /^\/organizations\/(org_[\w-]+)\/suspend$/,
    'admin:org.suspend',
    true,
    (m, body) => {
      if (!['abuse', 'payment', 'legal', 'security', 'customer_request'].includes(body.code))
        return [
          400,
          'INVALID_ARGUMENT',
          'must be abuse, payment, legal, security or customer_request',
          'code',
        ]
      state.organization.suspended = true
      return { organization: state.organization }
    },
  ],
  [
    'POST',
    /^\/organizations\/(org_[\w-]+)\/resume$/,
    'admin:org.lifecycle',
    true,
    () => {
      state.organization.suspended = false
      return { organization: state.organization }
    },
  ],
  [
    'POST',
    /^\/organizations\/(org_[\w-]+)\/restore$/,
    'admin:org.lifecycle',
    true,
    () => ({ organization: state.organization }),
  ],
  [
    'POST',
    /^\/organizations\/(org_[\w-]+)\/plan$/,
    'admin:org.plan',
    true,
    (m, body) => {
      state.organization.plan = body.plan
      return { organization: state.organization }
    },
  ],
  [
    'GET',
    /^\/organizations\/(org_[\w-]+)\/credits$/,
    'admin:read',
    false,
    () => {
      const entries = [...state.ledger].reverse()
      return { balance: entries[0]?.balance_after ?? '0', currency: 'usd', entries }
    },
  ],
  [
    'POST',
    /^\/organizations\/(org_[\w-]+)\/credits\/grants$/,
    'admin:credits.write',
    true,
    (m, body) => {
      if (typeof body.amount !== 'number' || body.amount <= 0 || !body.idempotency_key)
        return [400, 'INVALID_ARGUMENT', 'amount must be positive', 'amount']
      const balance = Number(state.ledger.at(-1)?.balance_after ?? 0) + body.amount
      const entry = {
        id: `cre_gift${state.ledger.length + 1}`,
        kind: 'gift',
        amount: String(body.amount),
        balance_after: String(balance),
        currency: 'usd',
        actor_type: 'staff',
        reason: body.reason,
        create_time: '2026-12-17T10:00:00Z',
      }
      state.ledger.push(entry)
      return [201, { entry, created: true }]
    },
  ],
  [
    'POST',
    /^\/organizations\/(org_[\w-]+)\/credits\/(cre_[\w-]+)\/reverse$/,
    'admin:credits.write',
    true,
    (m, body) => {
      const original = state.ledger.find((e) => e.id === m[2])
      if (!original) return [404, 'NOT_FOUND', 'No such entry.']
      if (!body.idempotency_key)
        return [400, 'INVALID_ARGUMENT', 'idempotency_key is required', 'idempotency_key']
      const balance = Number(state.ledger.at(-1).balance_after) - Number(original.amount)
      const entry = {
        id: `cre_rev${state.ledger.length + 1}`,
        kind: 'reversal',
        amount: String(-Number(original.amount)),
        balance_after: String(balance),
        currency: 'usd',
        actor_type: 'staff',
        reason: body.reason,
        reverses: original.id,
        create_time: '2026-12-17T10:05:00Z',
      }
      state.ledger.push(entry)
      return [201, { entry, created: true }]
    },
  ],
  [
    'GET',
    /^\/domain-disputes$/,
    'admin:disputes.read',
    false,
    (m, body, url) => {
      const status = url.searchParams.get('status')
      return {
        disputes: state.disputes.filter(
          (d) => !status || d.dispute.status === `DOMAIN_DISPUTE_STATUS_${status.toUpperCase()}`,
        ),
      }
    },
  ],
  [
    'GET',
    /^\/domain-disputes\/(dsp_[\w-]+)$/,
    'admin:disputes.read',
    false,
    (m) => {
      const dispute = state.disputes.find((d) => d.dispute.id === m[1])
      if (!dispute) return [404, 'NOT_FOUND', 'No such dispute.']
      return {
        dispute,
        domain_exists: true,
        domain_status: 'DOMAIN_STATUS_ACTIVE',
        domain_verified: true,
        owner_org_id: 'org_1',
        opener_evidence: 'DISPUTE_EVIDENCE_VERIFIED',
        owner_evidence: 'DISPUTE_EVIDENCE_MISSING',
      }
    },
  ],
  [
    'POST',
    /^\/domain-disputes\/(dsp_[\w-]+)\/resolve$/,
    'admin:disputes.resolve',
    true,
    (m, body) => {
      const dispute = state.disputes.find((d) => d.dispute.id === m[1])
      if (!dispute) return [404, 'NOT_FOUND', 'No such dispute.']
      if (!['transfer', 'reject'].includes(body.decision))
        return [400, 'INVALID_ARGUMENT', 'must be transfer or reject', 'decision']
      dispute.dispute.status =
        body.decision === 'transfer'
          ? 'DOMAIN_DISPUTE_STATUS_TRANSFERRED'
          : 'DOMAIN_DISPUTE_STATUS_REJECTED'
      dispute.resolved_by = 'stf-ada'
      dispute.reason = body.reason
      dispute.ticket = body.ticket
      return { dispute }
    },
  ],
  [
    'POST',
    /^\/billing\/payment-methods\/sync$/,
    'admin:billing.sync',
    'unless-dry-run',
    (m, body) => {
      const drift = state.syncApplied
        ? []
        : [
            {
              plan: 'growth',
              kind: 'missing',
              detail: 'card and sepa_debit are not enabled at the provider',
            },
          ]
      const price_drift = state.syncApplied
        ? []
        : [{ plan: 'scale', kind: 'changed', detail: 'monthly amount 9900 differs from 9500' }]
      if (!body.dry_run) state.syncApplied = true
      return { drift, price_drift, applied: !body.dry_run }
    },
  ],
]

async function staffApi(req, res, path, url) {
  const unsafe = !['GET', 'HEAD'].includes(req.method)
  // Gate 1: identity, asserted by the access proxy.
  if (!state.identity)
    return problem(res, 401, 'UNAUTHENTICATED', 'No staff identity was asserted.')
  const identity = state.identity
  // Gate 3 (first part): the Origin of an unsafe request.
  if (unsafe && req.headers.origin !== `http://${req.headers.host}`) {
    state.refused = (state.refused ?? 0) + 1
    return problem(
      res,
      403,
      'UNAUTHORIZED_SCOPE',
      'The request does not come from the staff console origin.',
    )
  }
  if (path === '/session' && req.method === 'POST') {
    const token = randomBytes(16).toString('hex')
    const session = {
      staffId: identity.staffId,
      role: identity.role,
      csrf: `csrf_${token.slice(0, 12)}`,
    }
    state.sessions.set(token, session)
    return json(res, 201, sessionView(session), {
      'Set-Cookie': `${cookieName}=${token}; Path=/admin/v1; HttpOnly; Secure; SameSite=Strict; Max-Age=7200`,
    })
  }
  // Gate 2: the session cookie, issued to this identity.
  const token = cookieOf(req)
  const session = token ? state.sessions.get(token) : undefined
  if (!session || session.staffId !== identity.staffId)
    return problem(
      res,
      401,
      'UNAUTHENTICATED',
      'Sign in again: the staff session is missing or expired.',
    )
  if (path === '/session' && req.method === 'GET') return json(res, 200, sessionView(session))
  // Gate 3: the CSRF header.
  if (unsafe && req.headers['x-concord-csrf'] !== session.csrf) {
    state.refused = (state.refused ?? 0) + 1
    return problem(res, 403, 'UNAUTHORIZED_SCOPE', 'The CSRF token is missing or wrong.')
  }
  if (path === '/session' && req.method === 'DELETE') {
    state.sessions.delete(token)
    res.writeHead(204, {
      'Set-Cookie': `${cookieName}=; Path=/admin/v1; Max-Age=0; HttpOnly; Secure; SameSite=Strict`,
    })
    return res.end()
  }
  for (const [method, pattern, permission, write, handler] of routes) {
    const match = pattern.exec(path)
    if (method !== req.method || !match) continue
    // Gate 4: the role's permission.
    if (!rolePermissions[session.role].includes(permission))
      return problem(res, 403, 'UNAUTHORIZED_SCOPE', 'Your staff role does not allow this action.')
    const body = unsafe ? await readBody(req) : {}
    if (write === true || (write === 'unless-dry-run' && !body.dry_run)) {
      const bad = justificationProblem(body)
      if (bad) return problem(res, 400, 'INVALID_ARGUMENT', `${bad[0]} ${bad[1]}`, bad[0])
    }
    const result = handler(match, body, url)
    if (Array.isArray(result) && typeof result[0] === 'number') {
      if (result.length === 2) {
        state.writes.push({ path, method, body })
        return json(res, result[0], result[1])
      }
      return problem(res, result[0], result[1], result[2], result[3])
    }
    if (unsafe) state.writes.push({ path, method, body })
    return json(res, 200, result)
  }
  return problem(res, 404, 'NOT_FOUND', 'No such route.')
}

function serveStatic(res, pathname) {
  let file = normalize(join(outDir, decodeURIComponent(pathname)))
  if (!file.startsWith(outDir)) {
    res.writeHead(400)
    return res.end()
  }
  if (existsSync(file) && statSync(file).isDirectory()) file = join(file, 'index.html')
  if (!existsSync(file)) {
    file = join(outDir, '404.html')
    res.statusCode = 404
  } else res.statusCode = 200
  const all = {
    'Content-Type': types[extname(file)] ?? 'application/octet-stream',
    ...headers,
    'Cache-Control': pathname.startsWith('/_next/static/')
      ? 'public, max-age=31536000, immutable'
      : 'no-cache',
  }
  for (const [name, value] of Object.entries(all)) res.setHeader(name, value)
  res.end(readFileSync(file))
}

createServer(async (req, res) => {
  const url = new URL(req.url, `http://${req.headers.host}`)
  try {
    if (url.pathname === '/__mock/reset' && req.method === 'POST') {
      state = freshState()
      res.writeHead(204)
      return res.end()
    }
    // The access proxy: who it asserts (none, or a role).
    if (url.pathname === '/__mock/identity' && req.method === 'POST') {
      const body = await readBody(req)
      state.identity = body.role ? { role: body.role, staffId: `stf-${body.role}` } : undefined
      res.writeHead(204)
      return res.end()
    }
    if (url.pathname === '/__mock/expire' && req.method === 'POST') {
      state.sessions.clear()
      res.writeHead(204)
      return res.end()
    }
    if (url.pathname === '/__mock/writes')
      return json(res, 200, { writes: state.writes, refused: state.refused ?? 0 })
    if (url.pathname.startsWith('/admin/v1/'))
      return await staffApi(req, res, url.pathname.slice('/admin/v1'.length), url)
    return serveStatic(res, url.pathname)
  } catch (error) {
    console.error(error)
    res.writeHead(500)
    res.end('mock server error')
  }
}).listen(port, '127.0.0.1', () => {
  console.log(`mock staff origin on http://localhost:${String(port)}`)
})
