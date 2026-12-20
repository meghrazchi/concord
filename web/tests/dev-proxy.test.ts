// @vitest-environment node
import { readFileSync } from 'node:fs'
import { createServer, request, type RequestListener, type Server } from 'node:http'
import type { AddressInfo } from 'node:net'
import { afterEach, describe, expect, it } from 'vitest'
import { isApiPath, proxyToApi } from '../scripts/dev-proxy.mjs'

const servers: Server[] = []

async function listen(handler: RequestListener): Promise<URL> {
  const server = createServer(handler)
  servers.push(server)
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve))
  return new URL(`http://127.0.0.1:${String((server.address() as AddressInfo).port)}`)
}

function postThrough(proxyUrl: URL, headers: Record<string, string>, body: string) {
  return new Promise<{ status: number | undefined; body: string }>((resolve, reject) => {
    const outgoing = request(
      new URL('/v1/domains?limit=2', proxyUrl),
      { method: 'POST', headers },
      (answer) => {
        let text = ''
        answer.on('data', (chunk: Buffer) => (text += chunk.toString()))
        answer.on('end', () => {
          resolve({ status: answer.statusCode, body: text })
        })
      },
    )
    outgoing.on('error', reject)
    outgoing.end(body)
  })
}

afterEach(() => {
  for (const server of servers.splice(0)) server.close()
})

describe('development API proxy', () => {
  it('forwards the browser Host and Origin, which the console session needs', async () => {
    const api = await listen((incoming, response) => {
      let body = ''
      incoming.on('data', (chunk: Buffer) => (body += chunk.toString()))
      incoming.on('end', () => {
        const { host, origin } = incoming.headers
        response.writeHead(201).end(JSON.stringify({ host, origin, url: incoming.url, body }))
      })
    })
    const proxy = await listen((incoming, response) => {
      proxyToApi(api, incoming, response)
    })

    const answer = await postThrough(
      proxy,
      { Host: 'localhost:5173', Origin: 'http://localhost:5173' },
      'name=acme',
    )

    expect(answer.status).toBe(201)
    expect(JSON.parse(answer.body)).toEqual({
      host: 'localhost:5173',
      origin: 'http://localhost:5173',
      url: '/v1/domains?limit=2',
      body: 'name=acme',
    })
  })

  it('answers 502 when the API is down', async () => {
    const api = await listen(() => undefined)
    await new Promise((resolve) => servers.pop()?.close(resolve))
    const proxy = await listen((incoming, response) => {
      proxyToApi(api, incoming, response)
    })

    expect((await postThrough(proxy, {}, '')).status).toBe(502)
  })

  it.each([
    ['/v1/domains', true],
    ['/console/v1/login', true],
    ['/jmap/session', true],
    ['/oauth/authorize', true],
    ['/.well-known/oauth-authorization-server', true],
    ['/', false],
    ['/domains/', false],
    ['/v10/domains', false],
  ])('routes %s to the API: %s', (pathname, expected) => {
    expect(isApiPath(pathname)).toBe(expected)
  })

  it('has the address the local stack expects the console at', () => {
    const compose = readFileSync(
      new URL('../../deploy/compose/compose.yaml', import.meta.url),
      'utf8',
    )
    const devServer = readFileSync(new URL('../scripts/dev-server.mjs', import.meta.url), 'utf8')
    const port = /process\.env\.PORT \?\? (\d+)/.exec(devServer)?.[1]

    expect(compose).toContain(
      `CONCORD_CONSOLE_URL: &console-origin http://localhost:${String(port)}\n`,
    )
    expect(compose).toContain('CONCORD_CONSOLE_ORIGIN: *console-origin\n')
    expect(compose).toContain('CONCORD_MCP_AUTHORIZATION_SERVER: *console-origin\n')
  })
})
