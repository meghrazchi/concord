'use client'

import { createContext, useContext } from 'react'
import { type Access, accessFor } from './menu'
import type { Membership, Organization, SessionResponse } from './types'

export interface ConsoleSession {
  session: SessionResponse
  membership: Membership
  memberships: Membership[]
  selectOrg: (orgId: string) => void
  refresh: () => void
  signOut: () => Promise<void>
}

export const SessionContext = createContext<ConsoleSession | undefined>(undefined)

export function useSession(): ConsoleSession {
  const value = useContext(SessionContext)
  // eslint-disable-next-line no-restricted-syntax -- a programming error, never shown
  if (!value) throw new Error('useSession outside the console shell')
  return value
}

/** The member's access to a menu (hiding is convenience; the API enforces). */
export function useAccess(menuId: string): Access {
  return accessFor(menuId, useSession().membership.role)
}

export type { Organization }
