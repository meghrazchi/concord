'use client'

import { useEffect, useState } from 'react'

// E-mailed links carry their token in the URL fragment (`#token=...`), which
// the browser never sends to a server or in a Referer header. The pages read
// it once and clear it from the address bar, so the token does not linger in
// the history entry, a screenshot or a shared link. It is kept in memory only.

/** Reads `name` from the fragment and removes the whole fragment from the address bar. */
export function takeFragmentParam(name: string): string {
  const fragment = window.location.hash.replace(/^#/, '')
  const value = new URLSearchParams(fragment).get(name) ?? ''
  if (fragment) {
    window.history.replaceState(
      window.history.state,
      '',
      window.location.pathname + window.location.search,
    )
  }
  return value
}

/** The fragment value of `name`: undefined until read, then the value or an empty string. */
export function useFragmentParam(name: string): string | undefined {
  const [value, setValue] = useState<string>()
  useEffect(() => {
    // React Strict Mode runs this effect twice; the second run finds the
    // fragment already cleared and must keep what the first one read.
    const found = takeFragmentParam(name)
    // eslint-disable-next-line react-hooks/set-state-in-effect -- the URL is an external system only an effect may read (it is not there while the page is prerendered)
    setValue((previous) => (found === '' ? (previous ?? '') : found))
  }, [name])
  return value
}

/** A path with the invitation token in its fragment, for links that keep it across sign-in. */
export function withInvitation(path: string, invitation: string | undefined): string {
  return invitation ? `${path}#invitation=${encodeURIComponent(invitation)}` : path
}
