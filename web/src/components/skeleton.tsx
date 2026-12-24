import type { ReactNode } from 'react'

/** A full-screen page outside the console's navigation. */
export function Skeleton({ children }: { children: ReactNode }) {
  return (
    <main id="main" className="grid min-h-screen place-items-center p-6">
      {children}
    </main>
  )
}
