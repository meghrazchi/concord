// Trusted Types: the CSP says `require-trusted-types-for 'script'`, so the few
// places that hand a URL to a script sink go through a named policy that only
// passes known, same-origin paths.

interface TrustedTypesApi {
  createPolicy: (
    name: string,
    rules: { createScriptURL: (input: string) => string },
  ) => { createScriptURL: (input: string) => unknown }
}

let workerPolicy: ReturnType<TrustedTypesApi['createPolicy']> | undefined

export function serviceWorkerUrl(path: string): string {
  const scope = globalThis as unknown as { trustedTypes?: TrustedTypesApi }
  const api = scope.trustedTypes
  if (!api) return path
  workerPolicy ??= api.createPolicy('concord-sw', {
    createScriptURL: (input) => {
      if (input !== '/sw.js') throw new TypeError('only /sw.js may be registered')
      return input
    },
  })
  return workerPolicy.createScriptURL(path) as string
}
