import { useSyncExternalStore } from 'react'
import { api, setCsrfToken, userError } from './api'

// WebAuthn through the console API (docs/API.md "Passkeys"). The core builds
// the options and verifies the answer; the browser only runs the ceremony.

interface Ceremony {
  challenge_token: string
  options: { publicKey: unknown }
}

export function passkeysSupported(): boolean {
  return (
    typeof PublicKeyCredential !== 'undefined' &&
    'parseRequestOptionsFromJSON' in PublicKeyCredential
  )
}

const neverChanges = () => () => undefined

/** False while the page is built and hydrated, then the browser's answer (no hydration mismatch). */
export function usePasskeysSupported(): boolean {
  return useSyncExternalStore(neverChanges, passkeysSupported, () => false)
}

/** Signs in with a passkey: usernameless, or as the second step after the password. */
export async function signInWithPasskey(mfaToken?: string): Promise<void> {
  const begin = await api<Ceremony>('POST', '/console/v1/login/passkey/begin', {
    body: mfaToken ? { mfa_token: mfaToken } : {},
  })
  const publicKey = PublicKeyCredential.parseRequestOptionsFromJSON(
    begin.options.publicKey as PublicKeyCredentialRequestOptionsJSON,
  )
  const credential = await navigator.credentials.get({ publicKey })
  if (!(credential instanceof PublicKeyCredential)) throw userError('No passkey was chosen.')
  const finish = await api<{ csrf_token: string }>('POST', '/console/v1/login/passkey/finish', {
    body: {
      challenge_token: begin.challenge_token,
      mfa_token: mfaToken ?? '',
      credential: credential.toJSON() as unknown,
    },
  })
  setCsrfToken(finish.csrf_token)
}

export interface RegisteredPasskey {
  csrf_token: string
  recovery_codes?: string[]
}

/** Adds a passkey; the API asks for the password and ends the other sessions. */
export async function registerPasskey(password: string, name: string): Promise<RegisteredPasskey> {
  const begin = await api<Ceremony>('POST', '/console/v1/passkeys/register/begin', {
    body: { password },
  })
  const publicKey = PublicKeyCredential.parseCreationOptionsFromJSON(
    begin.options.publicKey as PublicKeyCredentialCreationOptionsJSON,
  )
  const credential = await navigator.credentials.create({ publicKey })
  if (!(credential instanceof PublicKeyCredential)) throw userError('No passkey was created.')
  const finish = await api<RegisteredPasskey>('POST', '/console/v1/passkeys/register/finish', {
    body: {
      challenge_token: begin.challenge_token,
      name,
      credential: credential.toJSON() as unknown,
    },
  })
  setCsrfToken(finish.csrf_token)
  return finish
}
