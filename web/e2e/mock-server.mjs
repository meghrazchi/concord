// A fake Concord origin for the end-to-end tests: it serves the static export
// in out/ with exactly the headers csp/headers.json holds (what the edge must
// send) and answers the console API (/console/v1), the organization API (/v1)
// and the JMAP proxy (/jmap) from memory, one origin like production. It
// checks what the real API checks: the session cookie, the CSRF header and a
// same-origin Origin on unsafe requests. Nothing here is real data.
import { createServer } from 'node:http'
import { randomBytes } from 'node:crypto'
import { existsSync, readFileSync, statSync } from 'node:fs'
import { extname, join, normalize } from 'node:path'

const root = new URL('..', import.meta.url).pathname
const outDir = join(root, 'out')
const headersByKind = JSON.parse(readFileSync(join(root, 'csp/headers.json'), 'utf8'))
const port = Number(process.env.PORT ?? 4173)
const cookieName = '__Host-concord_session'

const types = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.png': 'image/png',
  '.ico': 'image/x-icon',
  '.webmanifest': 'application/manifest+json',
  '.txt': 'text/plain; charset=utf-8',
  '.json': 'application/json',
}

const users = {
  'owner@example.test': { id: 'usr_owner', role: 'owner' },
  'dev@example.test': { id: 'usr_dev', role: 'developer' },
  'marketer@example.test': { id: 'usr_marketer', role: 'marketer' },
  'mailbox@example.test': { id: 'usr_mailbox', role: 'mailbox_user' },
}
const password = 'correct horse battery'
const mailAddress = 'mail@example.test'
const appPassword = 'app-pass-1234'

let state
function reset() {
  state = {
    sessions: new Map(),
    domains: [
      {
        id: 'dom_1',
        name: 'example.com',
        status: 'active',
        dkim_mode: 'direct',
        verified_at: '2026-12-01T10:00:00Z',
      },
      {
        id: 'dom_2',
        name: 'new.example',
        status: 'pending',
        dkim_mode: 'direct',
        verified_at: null,
      },
    ],
    credentials: [
      {
        id: 'crd_1',
        name: 'Production',
        kind: 'live',
        key_prefix: 'mock_live_1',
        scopes: ['send:tx'],
        last_used_at: null,
        revoked_at: null,
        created_at: '2026-12-01T10:00:00Z',
      },
    ],
    webhooks: [
      {
        id: 'whk_1',
        url: 'https://hooks.example.test/concord',
        events: ['email.delivered'],
        active: true,
        disabled_reason: null,
        failing_since: null,
      },
    ],
    suppressions: [
      {
        id: 'sup_1',
        email: 'gone@example.org',
        stream: 'all',
        reason: 'hard_bounce',
        created_at: '2026-12-02T10:00:00Z',
      },
    ],
    settings: [
      {
        key: 'security.mfa_required',
        category: 'security',
        description: 'Second factor required.',
        type: 'bool',
        value: true,
        source: 'default',
        plan: null,
        editable: true,
        sensitive: true,
      },
      {
        key: 'security.sso_required',
        category: 'security',
        description: 'Single sign-on required.',
        type: 'bool',
        value: false,
        source: 'default',
        plan: null,
        editable: true,
        sensitive: true,
      },
      {
        key: 'security.ip_allowlist',
        category: 'security',
        description: 'Allowed addresses.',
        type: 'string',
        value: 'any',
        source: 'default',
        plan: null,
        editable: true,
        sensitive: true,
      },
      {
        key: 'sending.daily_quota',
        category: 'sending',
        description: 'Recipients per day.',
        type: 'int',
        value: 1000,
        source: 'plan',
        plan: 'growth',
        range: { min: 1, max: 5000 },
        editable: true,
        sensitive: false,
      },
      {
        key: 'sending.mcp_hourly_budget',
        category: 'sending',
        description: 'Agent sends per hour.',
        type: 'int',
        value: 20,
        source: 'override',
        plan: 'growth',
        range: { min: 0, max: 100 },
        editable: false,
        sensitive: false,
      },
      {
        key: 'retention.max_body_days',
        category: 'retention',
        description: 'Days bodies are kept.',
        type: 'int',
        value: 30,
        source: 'default',
        plan: null,
        range: { min: 1, max: 90 },
        editable: true,
        sensitive: false,
      },
      {
        key: 'billing.payment_methods',
        category: 'billing',
        description: 'Allowed payment methods.',
        type: 'string',
        value: 'card',
        source: 'default',
        plan: null,
        editable: false,
        sensitive: false,
      },
    ],
    members: [
      {
        org_id: 'org_1',
        user_id: 'usr_owner',
        email: 'owner@example.test',
        role: 'owner',
        created_at: '2026-12-01T10:00:00Z',
      },
      {
        org_id: 'org_1',
        user_id: 'usr_dev',
        email: 'dev@example.test',
        role: 'developer',
        created_at: '2026-12-02T10:00:00Z',
      },
    ],
    invitations: [],
    passkeys: [],
    org: { id: 'org_1', slug: 'acme', name: 'Acme', tx_body_purge_days: 30, suspended: false },
    sent: [],
    // Accounts made by the sign-up flow and the "mail" the core would send them.
    accounts: {},
    joined: {},
    mail: [],
  }
}
reset()

const sessionJson = (s) => ({
  id: s.id,
  mfa: s.mfa,
  user_agent: 'Playwright',
  created_at: '2026-12-16T09:00:00Z',
  last_seen_at: '2026-12-16T09:30:00Z',
})
const problem = (res, status, reason, detail) =>
  json(
    res,
    status,
    { type: 'about:blank', title: reason, status, reason, detail, request_id: 'req_mock' },
    'application/problem+json',
  )

function json(res, status, body, type = 'application/json') {
  const text = body === undefined ? '' : JSON.stringify(body)
  res.writeHead(status, { 'Content-Type': type, 'Cache-Control': 'no-store' })
  res.end(text)
}

async function readBody(req) {
  const chunks = []
  for await (const chunk of req) chunks.push(chunk)
  const text = Buffer.concat(chunks).toString('utf8')
  return text ? JSON.parse(text) : {}
}

function cookieOf(req) {
  const match = new RegExp(`${cookieName}=([^;]+)`).exec(req.headers.cookie ?? '')
  return match?.[1]
}

function newSession(res, email) {
  const user = users[email] ?? state.accounts[email]
  const token = randomBytes(16).toString('hex')
  const session = {
    id: `ses_${token.slice(0, 6)}`,
    token,
    email,
    user,
    csrf: `csrf_${token.slice(0, 12)}`,
    mfa: true,
  }
  state.sessions.set(token, session)
  res.setHeader(
    'Set-Cookie',
    `${cookieName}=${token}; Path=/; Secure; HttpOnly; SameSite=Lax; Max-Age=3600`,
  )
  return session
}

function guard(req, res, needSession = true) {
  const unsafe = !['GET', 'HEAD'].includes(req.method)
  if (unsafe && req.headers.origin && req.headers.origin !== `http://${req.headers.host}`) {
    problem(res, 403, 'UNAUTHORIZED_SCOPE', 'Cross-site request refused.')
    return undefined
  }
  const session = state.sessions.get(cookieOf(req) ?? '')
  if (needSession && !session) {
    problem(res, 401, 'UNAUTHENTICATED', 'Sign in to the console.')
    return undefined
  }
  if (needSession && unsafe && req.headers['x-csrf-token'] !== session.csrf) {
    problem(res, 403, 'UNAUTHORIZED_SCOPE', 'Missing or invalid X-CSRF-Token.')
    return undefined
  }
  return session ?? null
}

// The mail the core would send: a token the tests read at /__mock/mail.
function mailTo(to, kind) {
  state.mail.push({ to, kind, token: `tok_${kind}_${base64url(8)}` })
}
function takeMail(token, kind) {
  const index = state.mail.findIndex((m) => m.token === token && m.kind === kind)
  return index < 0 ? undefined : state.mail.splice(index, 1)[0]
}

// A new account starts with no organization; accepting an invitation adds one.
function membershipsOf(session) {
  const { user, email } = session
  if (users[email]) return [{ org_id: 'org_1', user_id: user.id, email, role: user.role }]
  const joined = state.joined[email]
  return joined ? [{ ...joined, email }] : []
}

const page = (data) => ({ data, next_cursor: null })
const base64url = (n) => randomBytes(n).toString('base64url')

async function consoleApi(req, res, path) {
  const method = req.method
  if (method === 'POST' && path === '/login') {
    if (guard(req, res, false) === undefined) return
    const body = await readBody(req)
    const account = state.accounts[body.email]
    const known = users[body.email]
      ? body.password === password
      : account?.verified === true && account.password === body.password
    if (!known) return problem(res, 401, 'UNAUTHENTICATED', 'Invalid credentials.')
    const session = newSession(res, body.email)
    return json(res, 200, { mfa_required: false, csrf_token: session.csrf })
  }
  if (method === 'POST' && path === '/signup') {
    if (guard(req, res, false) === undefined) return
    const body = await readBody(req)
    if (
      typeof body.password !== 'string' ||
      body.password.length < 12 ||
      body.password.length > 128
    )
      return problem(res, 400, 'INVALID_ARGUMENT', 'The password must have 12 to 128 characters.')
    // 202 whether or not the address exists, like the real API.
    if (!users[body.email] && !state.accounts[body.email]) {
      state.accounts[body.email] = {
        id: `usr_new_${Object.keys(state.accounts).length + 1}`,
        role: 'owner',
        password: body.password,
        verified: false,
      }
      mailTo(body.email, 'verify-email')
    }
    return json(res, 202, { status: 'check your inbox' })
  }
  if (method === 'POST' && path === '/verify-email/resend') {
    if (guard(req, res, false) === undefined) return
    const body = await readBody(req)
    if (state.accounts[body.email] && !state.accounts[body.email].verified)
      mailTo(body.email, 'verify-email')
    return json(res, 202, { status: 'check your inbox' })
  }
  if (method === 'POST' && path === '/verify-email') {
    if (guard(req, res, false) === undefined) return
    const body = await readBody(req)
    const mail = takeMail(body.token, 'verify-email')
    if (!mail) return problem(res, 400, 'INVALID_ARGUMENT', 'The link is invalid or expired.')
    state.accounts[mail.to].verified = true
    res.writeHead(204)
    return res.end()
  }
  if (method === 'POST' && path === '/password-reset') {
    if (guard(req, res, false) === undefined) return
    const body = await readBody(req)
    if (users[body.email] || state.accounts[body.email]) mailTo(body.email, 'reset-password')
    return json(res, 202, { status: 'check your inbox' })
  }
  if (method === 'POST' && path === '/password-reset/complete') {
    if (guard(req, res, false) === undefined) return
    const body = await readBody(req)
    const mail = takeMail(body.token, 'reset-password')
    if (!mail) return problem(res, 400, 'INVALID_ARGUMENT', 'The link is invalid or expired.')
    const account = state.accounts[mail.to]
    if (account) {
      account.password = body.new_password
      account.verified = true
    }
    res.writeHead(204)
    return res.end()
  }
  if (method === 'POST' && path === '/login/passkey/begin') {
    if (guard(req, res, false) === undefined) return
    return json(res, 200, {
      challenge_token: 'cpkc_mock',
      options: {
        publicKey: {
          challenge: base64url(32),
          rpId: 'localhost',
          timeout: 60000,
          userVerification: 'required',
        },
      },
    })
  }
  if (method === 'POST' && path === '/login/passkey/finish') {
    if (guard(req, res, false) === undefined) return
    const body = await readBody(req)
    if (!body.credential?.id) return problem(res, 401, 'UNAUTHENTICATED', 'Invalid credentials.')
    const session = newSession(res, 'owner@example.test')
    return json(res, 200, { csrf_token: session.csrf })
  }
  const session = guard(req, res)
  if (!session) return
  if (method === 'POST' && path === '/invitations/accept') {
    const body = await readBody(req)
    const mail = takeMail(body.token, 'invitation')
    if (!mail) return problem(res, 400, 'INVALID_ARGUMENT', 'The invitation is invalid or expired.')
    if (mail.to !== session.email)
      return problem(res, 403, 'UNAUTHORIZED_SCOPE', 'The invitation is for another address.')
    state.joined[session.email] = { org_id: 'org_1', user_id: session.user.id, role: mail.role }
    return json(res, 200, state.joined[session.email])
  }
  if (method === 'GET' && path === '/session') {
    const { user } = session
    return json(res, 200, {
      user: {
        id: user.id,
        email: session.email,
        email_verified: true,
        totp_enabled: false,
        passkey_enabled: state.passkeys.length > 0,
      },
      session: sessionJson(session),
      memberships: membershipsOf(session),
      csrf_token: session.csrf,
    })
  }
  if (method === 'POST' && path === '/logout') {
    state.sessions.delete(session.token)
    res.setHeader('Set-Cookie', `${cookieName}=; Path=/; Max-Age=0; Secure; HttpOnly; SameSite=Lax`)
    res.writeHead(204)
    return res.end()
  }
  if (method === 'GET' && path === '/sessions')
    return json(res, 200, {
      data: [
        { ...sessionJson(session), current: true },
        {
          id: 'ses_other',
          mfa: false,
          user_agent: 'Other browser',
          last_seen_at: '2026-12-15T09:30:00Z',
        },
      ],
    })
  if (method === 'DELETE' && path.startsWith('/sessions/')) {
    res.writeHead(204)
    return res.end()
  }
  if (method === 'GET' && path === '/passkeys') return json(res, 200, { data: state.passkeys })
  if (method === 'POST' && path === '/passkeys/register/begin') {
    const body = await readBody(req)
    if (body.password !== password)
      return problem(res, 403, 'UNAUTHORIZED_SCOPE', 'The password is wrong.')
    return json(res, 200, {
      challenge_token: 'cpkc_reg',
      options: {
        publicKey: {
          challenge: base64url(32),
          rp: { id: 'localhost', name: 'Concord' },
          user: { id: base64url(8), name: session.email, displayName: session.email },
          pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
          authenticatorSelection: { residentKey: 'required', userVerification: 'required' },
          timeout: 60000,
        },
      },
    })
  }
  if (method === 'POST' && path === '/passkeys/register/finish') {
    const body = await readBody(req)
    const passkey = {
      id: `pk_${state.passkeys.length + 1}`,
      name: body.name,
      created_at: '2026-12-16T10:00:00Z',
    }
    state.passkeys.push(passkey)
    const fresh = newSession(res, session.email)
    state.sessions.delete(session.token)
    return json(res, 201, {
      passkey,
      csrf_token: fresh.csrf,
      recovery_codes: ['aaaa-bbbb', 'cccc-dddd'],
    })
  }
  if (method === 'POST' && /^\/passkeys\/[^/]+\/remove$/.test(path)) {
    const id = path.split('/')[2]
    state.passkeys = state.passkeys.filter((p) => p.id !== id)
    const fresh = newSession(res, session.email)
    state.sessions.delete(session.token)
    return json(res, 200, { csrf_token: fresh.csrf })
  }
  if (path === '/orgs/org_1' && method === 'GET') return json(res, 200, state.org)
  if (path === '/orgs/org_1' && method === 'PATCH') {
    Object.assign(state.org, await readBody(req))
    return json(res, 200, state.org)
  }
  if (path === '/orgs/org_1/members' && method === 'GET')
    return json(res, 200, { data: state.members })
  if (/^\/orgs\/org_1\/members\/[^/]+$/.test(path) && method === 'PATCH') {
    const m = state.members.find((x) => x.user_id === path.split('/')[4])
    Object.assign(m, await readBody(req))
    return json(res, 200, m)
  }
  if (/^\/orgs\/org_1\/members\/[^/]+$/.test(path) && method === 'DELETE') {
    state.members = state.members.filter((x) => x.user_id !== path.split('/')[4])
    res.writeHead(204)
    return res.end()
  }
  if (path === '/orgs/org_1/invitations' && method === 'GET')
    return json(res, 200, { data: state.invitations })
  if (path === '/orgs/org_1/invitations' && method === 'POST') {
    const body = await readBody(req)
    const invitation = {
      id: `inv_${state.invitations.length + 1}`,
      org_id: 'org_1',
      email: body.email,
      role: body.role,
      expires_at: '2026-12-23T10:00:00Z',
    }
    state.invitations.push(invitation)
    state.mail.push({
      to: body.email,
      kind: 'invitation',
      role: body.role,
      token: `tok_invitation_${base64url(8)}`,
    })
    return json(res, 201, invitation)
  }
  if (/^\/orgs\/org_1\/invitations\/[^/]+$/.test(path) && method === 'DELETE') {
    state.invitations = state.invitations.filter((i) => i.id !== path.split('/')[4])
    res.writeHead(204)
    return res.end()
  }
  if (method === 'GET' && path === '/orgs/org_1/sso') {
    return json(res, 200, {
      config: null,
      redirect_uri: 'https://console.example.test/console/v1/sso/callback',
    })
  }
  return problem(res, 404, 'NOT_FOUND', 'No such console route.')
}

const previewHtml =
  '<div style="font-family:Arial"><h1>Order 1042</h1><p>Thanks, Ana.</p><img src="https://tracker.example.test/pixel.gif"><script>window.parent.document.title="pwned"</script><a href="javascript:alert(1)">bad</a><a href="https://example.com/">good</a></div>'

async function v1Api(req, res, path, url) {
  const session = guard(req, res, false)
  if (session === undefined) return
  if (!session) return problem(res, 401, 'UNAUTHENTICATED', 'Use an API key.')
  // What the real API checks on the console host: the Origin and the CSRF
  // token of unsafe requests, and an organization the member belongs to.
  if (req.method !== 'GET') {
    if (req.headers.origin !== `http://${req.headers.host}`)
      return problem(res, 403, 'UNAUTHORIZED_SCOPE', 'Cross-site request refused.')
    if (req.headers['x-csrf-token'] !== session.csrf)
      return problem(res, 403, 'UNAUTHORIZED_SCOPE', 'Missing or invalid X-CSRF-Token.')
  }
  if (req.headers['x-concord-org'] !== 'org_1')
    return problem(res, 404, 'NOT_FOUND', 'No such organization.')
  const method = req.method
  const body = ['POST', 'PATCH', 'PUT'].includes(method) ? await readBody(req) : {}
  let m
  if (path === '/domains' && method === 'GET') return json(res, 200, page(state.domains))
  if (path === '/domains' && method === 'POST') {
    if (body.name === 'taken.example')
      return problem(
        res,
        409,
        'DOMAIN_ALREADY_VERIFIED',
        'The name is already verified by an organization.',
      )
    const domain = {
      id: `dom_${state.domains.length + 1}`,
      name: body.name,
      status: 'pending',
      dkim_mode: 'direct',
      verified_at: null,
    }
    state.domains.push(domain)
    return json(res, 201, domain)
  }
  if (path === '/domain-disputes' && method === 'POST')
    return json(res, 201, {
      id: 'dsp_1',
      name: body.name,
      status: 'open',
      record: { type: 'TXT', name: `_concord.${body.name}`, value: 'concord-ownership=abc' },
    })
  if ((m = /^\/domains\/([^/]+)\/dns-plan$/.exec(path)))
    return json(res, 200, {
      records: [
        {
          purpose: 'spf',
          type: 'TXT',
          name: 'example.com',
          value: 'v=spf1 include:_spf.concord.example ~all',
          required: true,
        },
        {
          purpose: 'dkim',
          type: 'TXT',
          name: 's1._domainkey.example.com',
          value: 'v=DKIM1; k=rsa; p=MIIB',
          required: true,
        },
        {
          purpose: 'mx',
          type: 'MX',
          name: 'example.com',
          value: 'mx.concord.example',
          priority: 10,
          required: false,
        },
      ],
      bimi_notice: 'BIMI needs an enforced DMARC policy.',
    })
  if ((m = /^\/domains\/([^/]+)\/verify$/.exec(path)) && method === 'POST') {
    const d = state.domains.find((x) => x.id === m[1])
    d.status = 'active'
    d.verified_at = '2026-12-16T10:00:00Z'
    return json(res, 200, { domain: d, checks: [] })
  }
  if ((m = /^\/domains\/([^/]+)$/.exec(path)) && method === 'PATCH') {
    const d = state.domains.find((x) => x.id === m[1])
    d.status = body.paused ? 'paused' : 'pending'
    return json(res, 200, d)
  }
  if ((m = /^\/domains\/([^/]+)$/.exec(path)) && method === 'DELETE') {
    state.domains = state.domains.filter((x) => x.id !== m[1])
    res.writeHead(204)
    return res.end()
  }
  if (/^\/domains\/[^/]+\/mailboxes$/.test(path) && method === 'GET')
    return json(
      res,
      200,
      page([
        {
          id: 'mbx_1',
          local_part: 'ana',
          address: 'ana@example.com',
          status: 'active',
          quota_bytes: 5368709120,
          active: true,
        },
      ]),
    )
  if (/^\/domains\/[^/]+\/mailboxes$/.test(path) && method === 'POST')
    return json(res, 201, { id: 'mbx_2', local_part: body.local_part, status: 'provisioning' })
  if (/app-passwords$/.test(path) && method === 'POST')
    return json(res, 201, { app_password: { id: 'app_1' }, secret: appPassword })
  if (path === '/credentials' && method === 'GET') return json(res, 200, page(state.credentials))
  if (path === '/credentials' && method === 'POST') {
    state.credentials.push({
      id: 'crd_2',
      name: body.name,
      kind: body.kind,
      key_prefix: 'mock_live_2',
      scopes: body.scopes,
      last_used_at: null,
      revoked_at: null,
      created_at: '2026-12-16T10:00:00Z',
    })
    return json(res, 201, {
      credential: state.credentials.at(-1),
      secret: 'concord_live_zz99_SECRETVALUE',
    })
  }
  if ((m = /^\/credentials\/([^/]+)$/.exec(path)) && method === 'DELETE') {
    state.credentials.find((c) => c.id === m[1]).revoked_at = '2026-12-16T10:00:00Z'
    res.writeHead(204)
    return res.end()
  }
  if (path === '/webhooks' && method === 'GET') return json(res, 200, page(state.webhooks))
  if (path === '/webhooks' && method === 'POST') {
    state.webhooks.push({
      id: 'whk_2',
      url: body.url,
      events: body.events,
      active: true,
      disabled_reason: null,
      failing_since: null,
    })
    return json(res, 201, { endpoint: state.webhooks.at(-1), signing_secret: 'whsec_SECRETVALUE' })
  }
  if (/^\/webhooks\/[^/]+\/deliveries$/.test(path))
    return json(
      res,
      200,
      page([
        {
          id: 'whd_1',
          event_type: 'email.delivered',
          status: 'delivered',
          attempts: 1,
          last_http_code: 200,
        },
      ]),
    )
  if (/^\/webhooks\/[^/]+$/.test(path) && method === 'DELETE') {
    res.writeHead(204)
    return res.end()
  }
  if (path === '/templates' && method === 'GET')
    return json(
      res,
      200,
      page([
        {
          id: 'tpl_1',
          slug: 'receipt',
          name: 'Receipt',
          stream: 'transactional',
          active_version: 2,
        },
      ]),
    )
  if (/^\/templates\/[^/]+\/preview$/.test(path))
    return json(res, 200, {
      subject: 'Order 1042',
      html: previewHtml,
      text: 'Order 1042',
      required_variables: [],
      missing_variables: ['name'],
    })
  if (path === '/contacts')
    return json(
      res,
      200,
      page([
        {
          id: 'cnt_1',
          email: 'sam@example.org',
          status: url.searchParams.get('status') || 'subscribed',
          timezone: 'Europe/Berlin',
          created_at: '2026-12-03T10:00:00Z',
        },
      ]),
    )
  if (path === '/campaigns')
    return json(
      res,
      200,
      page([
        {
          id: 'cmp_1',
          name: 'December news',
          status: 'scheduled',
          template_slug: 'news',
          scheduled_at: '2026-12-20T08:00:00Z',
          counts: { total: 100, sent: 0, suppressed: 0, skipped: 0 },
        },
      ]),
    )
  if (path === '/suppressions' && method === 'GET') return json(res, 200, page(state.suppressions))
  if (path === '/suppressions' && method === 'POST') {
    state.suppressions.push({
      id: 'sup_2',
      email: body.email,
      stream: 'all',
      reason: body.reason,
      created_at: '2026-12-16T10:00:00Z',
    })
    return json(res, 201, state.suppressions.at(-1))
  }
  if (/^\/suppressions\/.+/.test(path) && method === 'DELETE') {
    res.writeHead(204)
    return res.end()
  }
  if (path === '/reputation')
    return json(res, 200, {
      breakers: [],
      volume: {},
      hour_volume: 12,
      volume_limit: 1000,
      computed_at: '2026-12-16T10:00:00Z',
    })
  if (path === '/usage')
    return json(res, 200, {
      from: '2026-11-16',
      to: '2026-12-16',
      stream: '',
      data: [],
      totals: {
        messages: 120,
        accepted: 131,
        rejected: 2,
        suppressed: 1,
        sent: 131,
        delivered: 127,
        deferred: 6,
        bounced: 4,
        complained: 0,
      },
    })
  if (path === '/settings' && method === 'GET') return json(res, 200, page(state.settings))
  if ((m = /^\/settings\/(.+)$/.exec(path)) && method === 'PATCH') {
    const setting = state.settings.find((s) => s.key === m[1])
    if (body.value !== null && setting.range?.max !== undefined && body.value > setting.range.max)
      return problem(
        res,
        422,
        'SETTING_OUT_OF_RANGE',
        `The value must be at most ${setting.range.max}.`,
      )
    setting.value = body.value ?? setting.value
    setting.source = body.value === null ? 'plan' : 'organization'
    return json(res, 200, setting)
  }
  if (path === '/billing/portal')
    return json(res, 200, { url: 'https://billing.stripe.com/p/session/test_123' })
  if (path === '/billing/checkout')
    return json(res, 200, { url: 'https://checkout.stripe.com/c/pay/test_123' })
  if (path === '/dns-providers')
    return json(res, 200, page([{ name: 'cloudflare', title: 'Cloudflare', fields: [] }]))
  if (path === '/dns-connections') return json(res, 200, page([]))
  return problem(res, 404, 'NOT_FOUND', 'No such route.')
}

function basicAuth(req) {
  const header = req.headers.authorization ?? ''
  if (!header.startsWith('Basic ')) return false
  return Buffer.from(header.slice(6), 'base64').toString('utf8') === `${mailAddress}:${appPassword}`
}

const messages = [
  {
    id: 'eml_1',
    subject: 'Welcome to Concord',
    from: [{ name: 'Concord', email: 'hello@concord.example' }],
    to: [{ email: mailAddress }],
    receivedAt: '2026-12-16T08:00:00Z',
    preview: 'Your mailbox is ready.',
    keywords: {},
    mailboxIds: { mbx_inbox: true },
    text: 'Your mailbox is ready.\nHave a nice day.',
    html: '<p style="color:#333">Your mailbox is <b>ready</b>.</p><img src="https://tracker.example.test/p.gif"><script>alert(1)</script>',
  },
  {
    id: 'eml_2',
    subject: 'Plain note',
    from: [{ email: 'bob@example.org' }],
    to: [{ email: mailAddress }],
    receivedAt: '2026-12-15T08:00:00Z',
    preview: 'See you tomorrow',
    keywords: { $seen: true },
    mailboxIds: { mbx_inbox: true },
    text: 'See you tomorrow',
    html: undefined,
  },
]

async function jmapApi(req, res, path) {
  if (!basicAuth(req)) {
    res.setHeader('WWW-Authenticate', 'Basic realm="webmail"')
    return problem(
      res,
      401,
      'UNAUTHENTICATED',
      'Sign in with a mailbox address and an app password.',
    )
  }
  if (path === '/session')
    return json(res, 200, {
      primaryAccounts: { 'urn:ietf:params:jmap:mail': 'acc_1' },
      apiUrl: 'https://elsewhere.example/jmap/api',
    })
  if (path === '/api' && req.method === 'POST') {
    const { methodCalls } = await readBody(req)
    const out = []
    for (const [name, args, id] of methodCalls) {
      if (name === 'Mailbox/get')
        out.push([
          name,
          {
            list: [
              {
                id: 'mbx_inbox',
                name: 'Inbox',
                role: 'inbox',
                totalEmails: 2,
                unreadEmails: 1,
                sortOrder: 1,
              },
              {
                id: 'mbx_drafts',
                name: 'Drafts',
                role: 'drafts',
                totalEmails: 0,
                unreadEmails: 0,
                sortOrder: 3,
              },
            ],
          },
          id,
        ])
      else if (name === 'Email/query')
        out.push([name, { ids: messages.map((m) => m.id), total: messages.length }, id])
      else if (name === 'Email/get' && args['#ids'])
        out.push([
          name,
          {
            list: messages.map((m) => ({
              id: m.id,
              subject: m.subject,
              from: m.from,
              receivedAt: m.receivedAt,
              preview: m.preview,
              keywords: m.keywords,
            })),
          },
          id,
        ])
      else if (name === 'Email/get') {
        const m = messages.find((x) => x.id === args.ids[0])
        out.push([
          name,
          {
            list: [
              {
                ...m,
                textBody: [{ partId: 't', type: 'text/plain' }],
                htmlBody: m.html
                  ? [{ partId: 'h', type: 'text/html' }]
                  : [{ partId: 't', type: 'text/plain' }],
                bodyValues: {
                  t: { value: m.text, isTruncated: false },
                  ...(m.html ? { h: { value: m.html, isTruncated: false } } : {}),
                },
              },
            ],
          },
          id,
        ])
      } else if (name === 'Email/set' && args.update) out.push([name, { updated: {} }, id])
      else if (name === 'Email/set') {
        state.sent.push(args.create.d)
        out.push([name, { created: { d: { id: 'eml_new' } } }, id])
      } else if (name === 'Identity/get')
        out.push([name, { list: [{ id: 'idn_1', email: mailAddress }] }, id])
      else if (name === 'EmailSubmission/set')
        out.push([name, { created: { s: { id: 'sub_1' } } }, id])
      else out.push(['error', { type: 'unknownMethod' }, id])
    }
    return json(res, 200, { methodResponses: out, sessionState: 's' })
  }
  return problem(res, 404, 'NOT_FOUND', 'No such route.')
}

function serveStatic(req, res, pathname) {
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
  const kind =
    { '/message-viewer.html': 'viewer', '/message-viewer.js': 'viewerScript' }[pathname] ??
    'console'
  const headers = {
    'Content-Type': types[extname(file)] ?? 'application/octet-stream',
    ...headersByKind[kind],
  }
  headers['Cache-Control'] = pathname.startsWith('/_next/static/')
    ? 'public, max-age=31536000, immutable'
    : 'no-cache'
  for (const [name, value] of Object.entries(headers)) res.setHeader(name, value)
  res.end(readFileSync(file))
}

createServer(async (req, res) => {
  const url = new URL(req.url, `http://${req.headers.host}`)
  try {
    if (url.pathname === '/__mock/reset' && req.method === 'POST') {
      reset()
      res.writeHead(204)
      return res.end()
    }
    if (url.pathname === '/__mock/mail') return json(res, 200, state.mail)
    if (url.pathname === '/__mock/sent') return json(res, 200, state.sent)
    if (url.pathname.startsWith('/console/v1/'))
      return await consoleApi(req, res, url.pathname.slice('/console/v1'.length))
    if (url.pathname.startsWith('/v1/'))
      return await v1Api(req, res, url.pathname.slice('/v1'.length), url)
    if (url.pathname.startsWith('/jmap/'))
      return await jmapApi(req, res, url.pathname.slice('/jmap'.length))
    return serveStatic(req, res, url.pathname)
  } catch (error) {
    console.error(error)
    res.writeHead(500)
    res.end('mock server error')
  }
}).listen(port, '127.0.0.1', () => {
  console.log(`mock concord origin on http://localhost:${String(port)}`)
})
