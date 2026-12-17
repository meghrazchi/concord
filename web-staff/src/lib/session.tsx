'use client'

import { createContext, useContext } from 'react'
import type { VisibleMenu } from './menu'
import type { SessionView } from './types'

export interface StaffSession {
  session: SessionView
  menus: VisibleMenu[]
  can: (permission: string) => boolean
  signOut: () => Promise<void>
}

export const SessionContext = createContext<StaffSession | undefined>(undefined)

export function useSession(): StaffSession {
  const value = useContext(SessionContext)
  if (!value) throw new Error('useSession outside the staff shell')
  return value
}
