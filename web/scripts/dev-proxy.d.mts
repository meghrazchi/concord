import type { IncomingMessage, ServerResponse } from 'node:http'

export function isApiPath(pathname: string): boolean
export function proxyToApi(apiUrl: URL, incoming: IncomingMessage, response: ServerResponse): void
