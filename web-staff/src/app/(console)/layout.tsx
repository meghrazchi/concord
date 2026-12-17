import type { ReactNode } from 'react'
import { StaffShell } from '@/components/shell'

export default function ConsoleLayout({ children }: { children: ReactNode }) {
  return <StaffShell>{children}</StaffShell>
}
