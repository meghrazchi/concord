// The routes of the mock origin behind templates, contacts, audiences,
// campaigns, credits, TOTP and mail search. Their data hangs off the mock's
// state object, so resetting the mock resets it too.

const at = '2026-12-03T10:00:00Z'
const features = new WeakMap()

function seed() {
  const version = (number, extra) => ({
    id: `tpv_${number}`,
    number,
    subject: 'Order {{ order_id }}',
    html: '<p>Total {{ total }}</p>',
    required_variables: ['order_id'],
    created_at: at,
    ...extra,
  })
  return {
    templates: [
      {
        id: 'tpl_1',
        slug: 'receipt',
        name: 'Receipt',
        stream: 'transactional',
        active_version: 2,
      },
      { id: 'tpl_2', slug: 'news', name: 'News', stream: 'marketing', active_version: 1 },
    ],
    versions: {
      tpl_1: [version(1), version(2)],
      tpl_2: [version(1, { subject: 'News' })],
    },
    contacts: [
      {
        id: 'cnt_1',
        email: 'sam@example.org',
        status: 'subscribed',
        timezone: 'Europe/Berlin',
        created_at: at,
      },
      {
        id: 'cnt_2',
        email: 'kim@example.org',
        status: 'pending',
        timezone: null,
        created_at: at,
      },
    ],
    audiences: [{ id: 'aud_1', name: 'Readers', kind: 'static', filter: null }],
    members: { aud_1: ['cnt_1'] },
    campaigns: [
      {
        id: 'cmp_1',
        name: 'December news',
        status: 'scheduled',
        template_slug: 'news',
        domain_id: 'dom_1',
        audience_id: 'aud_1',
        from: 'news@example.com',
        variables: {},
        failure_reason: null,
        scheduled_at: '2026-12-20T08:00:00Z',
        counts: { total: 100, sent: 0, suppressed: 0, skipped: 0 },
      },
    ],
    importPolls: 0,
    balance: 2500,
  }
}

function dataOf(state) {
  if (!features.has(state)) features.set(state, seed())
  return features.get(state)
}

const rendered = (source, subject) => ({
  subject,
  html: '<h1>Rendered message</h1><p>Hello</p>',
  text: 'Hello',
  required_variables: [],
  missing_variables: /{{\s*name/.test(source ?? '') ? ['name'] : [],
  lint: {
    score: 1,
    verdict: 'pass',
    findings: [{ rule: 'NO_TEXT', summary: 'Add more text.', fix: '' }],
  },
})

/** Answers an organization API route, or returns false. */
export async function featureRoutes(req, res, path, url, mock) {
  const { state, json, problem, page, readBody, readText } = mock
  const data = dataOf(state)
  const method = req.method
  const body = async () => (method === 'GET' || method === 'DELETE' ? {} : await readBody(req))
  const ok = (value, status = 200) => {
    json(res, status, value)
    return true
  }
  const empty = () => {
    res.writeHead(204)
    res.end()
    return true
  }
  const refuse = (status, reason, detail) => {
    problem(res, status, reason, detail)
    return true
  }
  let m

  if (path === '/templates' && method === 'GET') return ok(page(data.templates))
  if (path === '/templates/validate') {
    const input = await body()
    if ((input.mjml ?? input.html ?? '').includes('{% include'))
      return refuse(422, 'TEMPLATE_INVALID', 'The tag include is not allowed.')
    return ok(rendered(input.mjml ?? input.html, input.subject))
  }
  if (path === '/templates' && method === 'POST') {
    const input = await body()
    let template = data.templates.find((t) => t.slug === input.slug)
    if (!template) {
      template = {
        id: `tpl_${data.templates.length + 1}`,
        slug: input.slug,
        name: input.name,
        stream: input.stream,
        active_version: 0,
      }
      data.templates.push(template)
      data.versions[template.id] = []
    }
    const versions = data.versions[template.id]
    const version = {
      id: `tpv_${template.id}_${versions.length + 1}`,
      number: versions.length + 1,
      subject: input.subject,
      ...(input.mjml ? { mjml: input.mjml } : { html: input.html }),
      text: input.text,
      required_variables: [],
      created_at: at,
    }
    versions.push(version)
    if (input.publish) template.active_version = version.number
    return ok({ template, version, lint: null }, 201)
  }
  if ((m = /^\/templates\/([^/]+)(\/.*)?$/.exec(path))) {
    const template = data.templates.find((t) => t.id === m[1])
    if (!template) return refuse(404, 'NOT_FOUND', 'No such template.')
    const versions = data.versions[template.id]
    if (!m[2] && method === 'GET') {
      const number = Number(url.searchParams.get('version') || template.active_version)
      return ok({ template, version: versions.find((v) => v.number === number) ?? versions.at(-1) })
    }
    if (!m[2] && method === 'DELETE') {
      data.templates = data.templates.filter((t) => t !== template)
      return empty()
    }
    if (m[2] === '/versions') return ok(page(versions.toReversed()))
    if (m[2] === '/preview') {
      return ok({
        subject: 'Order 1042',
        html: mock.previewHtml,
        text: 'Order 1042',
        required_variables: [],
        missing_variables: ['name'],
      })
    }
    const publish = /^\/versions\/(\d+)\/publish$/.exec(m[2])
    if (publish) {
      template.active_version = Number(publish[1])
      return ok({ template })
    }
  }

  if (path === '/contacts' && method === 'GET') {
    const audience = url.searchParams.get('audience_id')
    const status = url.searchParams.get('status')
    return ok(
      page(
        data.contacts.filter(
          (c) =>
            (!audience || data.members[audience]?.includes(c.id)) &&
            (!status || c.status === status),
        ),
      ),
    )
  }
  if (path === '/contacts' && method === 'POST') {
    const input = await body()
    const contact = {
      id: `cnt_${data.contacts.length + 1}`,
      email: input.email,
      status: input.provenance === 'known' ? 'subscribed' : 'pending',
      timezone: input.timezone || null,
      created_at: at,
    }
    data.contacts.push(contact)
    return ok(contact, 201)
  }
  const job = (status) => ({
    id: 'imp_1',
    status,
    total_rows: 2,
    created: status === 'succeeded' ? 1 : 0,
    updated: 0,
    duplicates: 0,
    invalid: status === 'succeeded' ? 1 : 0,
    suppressed: 0,
    errors: status === 'succeeded' ? [{ row: 3, field: 'email', code: 'INVALID_EMAIL' }] : [],
    failure_code: null,
  })
  if (path === '/contacts:import') {
    if (req.headers['content-type'] !== 'text/csv')
      return refuse(400, 'INVALID_ARGUMENT', 'The body must be text/csv.')
    state.sent.push({ csv: await readText(req) })
    return ok(job('queued'), 202)
  }
  if (path === '/contacts/imports/imp_1') return ok(job('succeeded'))
  if ((m = /^\/contacts\/([^/]+)\/(export|erase|confirmation)$/.exec(path))) {
    const contact = data.contacts.find((c) => c.id === m[1])
    if (!contact) return refuse(404, 'NOT_FOUND', 'No such contact.')
    if (m[2] === 'export') return ok({ contact })
    if (m[2] === 'confirmation') return ok({ message_id: 'msg_1', expires_at: at }, 202)
    data.contacts = data.contacts.filter((c) => c !== contact)
    return empty()
  }

  if (path === '/audiences' && method === 'GET') return ok(page(data.audiences))
  if (path === '/audiences/preview') return ok({ count: 1, sample: [data.contacts[0]] })
  if (path === '/audiences' && method === 'POST') {
    const input = await body()
    const audience = {
      id: `aud_${data.audiences.length + 1}`,
      name: input.name,
      kind: input.kind,
      filter: input.filter ?? null,
    }
    data.audiences.push(audience)
    data.members[audience.id] = []
    return ok(audience, 201)
  }
  if ((m = /^\/audiences\/([^/]+)(\/members|\/members\/remove)?$/.exec(path))) {
    const audience = data.audiences.find((a) => a.id === m[1])
    if (!audience) return refuse(404, 'NOT_FOUND', 'No such audience.')
    if (m[2] === '/members') {
      const { contact_ids: ids } = await body()
      data.members[audience.id].push(...ids)
      return ok({ added: ids.length })
    }
    if (m[2] === '/members/remove') {
      const { contact_ids: ids } = await body()
      data.members[audience.id] = data.members[audience.id].filter((id) => !ids.includes(id))
      return ok({ removed: ids.length })
    }
    if (method === 'PATCH') return ok(Object.assign(audience, await body()))
    if (method === 'DELETE') {
      data.audiences = data.audiences.filter((a) => a !== audience)
      return empty()
    }
    return ok(audience)
  }

  if (path === '/campaigns' && method === 'GET') return ok(page(data.campaigns))
  if (path === '/campaigns' && method === 'POST') {
    const campaign = {
      ...(await body()),
      id: `cmp_${data.campaigns.length + 1}`,
      status: 'draft',
      failure_reason: null,
      scheduled_at: null,
      counts: { total: 0, sent: 0, suppressed: 0, skipped: 0 },
    }
    data.campaigns.unshift(campaign)
    return ok(campaign, 201)
  }
  if ((m = /^\/campaigns\/([^/]+)(?:\/(schedule|pause|resume|cancel))?$/.exec(path))) {
    const campaign = data.campaigns.find((c) => c.id === m[1])
    if (!campaign) return refuse(404, 'NOT_FOUND', 'No such campaign.')
    if (m[2] === 'schedule') {
      const { send_at: sendAt } = await body()
      campaign.scheduled_at = sendAt ?? at
    }
    if (m[2]) {
      campaign.status = {
        schedule: 'scheduled',
        pause: 'paused',
        resume: 'fanning_out',
        cancel: 'canceled',
      }[m[2]]
      return ok(campaign)
    }
    if (method === 'PATCH') return ok(Object.assign(campaign, await body()))
    return ok(campaign)
  }

  if (path === '/credits')
    return ok({
      balance: data.balance,
      currency: 'usd',
      next_expiry_at: '2026-12-31T00:00:00Z',
      next_expiry_amount: 500,
    })
  if (path === '/credits/ledger')
    return ok(
      page([
        {
          id: 'cle_1',
          kind: 'gift',
          amount: 2500,
          balance_after: 2500,
          currency: 'usd',
          reason: 'Welcome credit',
          created_at: at,
        },
      ]),
    )
  if (path === '/billing/credits/checkout') {
    const { amount } = await body()
    if (amount > 100000) return refuse(400, 'INVALID_ARGUMENT', 'The amount is above the maximum.')
    return ok({ url: `https://checkout.stripe.com/c/pay/cs_test_${amount}` })
  }

  if (path === '/mail/search') {
    const q = url.searchParams.get('q') ?? ''
    if (q.includes('nosuchfield:'))
      return refuse(400, 'INVALID_ARGUMENT', 'Unknown field "nosuchfield" at position 1.')
    const hits = q.includes('invoice')
      ? [
          {
            mailbox_id: 'mbx_1',
            message_id: 'm1',
            folder: 'inbox',
            from_name: 'Billing',
            from_address: 'billing@example.org',
            subject: 'Invoice 42',
            received_at: at,
            unread: true,
            has_attachment: true,
          },
        ]
      : []
    return ok({ data: hits, next_cursor: null, estimated_total: hits.length })
  }
  return false
}

/** Answers a TOTP route of the console API, or returns false. */
export async function totpRoutes(req, res, path, session, mock) {
  const { state, json, problem, readBody } = mock
  if (!path.startsWith('/totp/') || req.method !== 'POST') return false
  const input = await readBody(req)
  const rotate = (extra) => {
    json(res, 200, { csrf_token: session.csrf, ...extra })
    return true
  }
  const refuse = (detail) => {
    problem(res, 401, 'UNAUTHENTICATED', detail)
    return true
  }
  if (path === '/totp/enroll') {
    if (input.password !== mock.password) {
      problem(res, 400, 'INVALID_ARGUMENT', 'The password is not correct.')
      return true
    }
    json(res, 200, {
      secret: 'JBSWY3DPEHPK3PXP',
      otpauth_uri: 'otpauth://totp/Concord:owner@example.test?secret=JBSWY3DPEHPK3PXP',
    })
    return true
  }
  if (path === '/totp/confirm') {
    if (input.code !== '123456') return refuse('The code is not correct.')
    state.totpEnabled = true
    return rotate({ recovery_codes: ['aaaa-bbbb', 'cccc-dddd'] })
  }
  state.totpEnabled = false
  return rotate({})
}
