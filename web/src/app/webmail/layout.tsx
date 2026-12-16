import type { Metadata } from 'next'
import type { ReactNode } from 'react'

export const metadata: Metadata = { title: 'Webmail' }

export default function WebmailLayout({ children }: { children: ReactNode }) {
  return children
}
