import Link from 'next/link'
import type { ReactNode } from 'react'

/** The frame of the pages outside the console (no session): wordmark, heading, content. */
export function AuthCard({ title, children }: { title: string; children: ReactNode }) {
  return (
    <main id="main" className="grid min-h-screen place-items-center bg-black p-6">
      <div className="w-full max-w-md rounded-lg bg-white p-6">
        <div className="mb-4 rounded bg-black p-3">
          <img
            src="/icons/wordmark.png"
            alt="Concord"
            width={200}
            height={76}
            className="mx-auto"
          />
        </div>
        <h1 className="mb-4 text-xl font-bold">{title}</h1>
        {children}
      </div>
    </main>
  )
}

export function AuthLink({ href, children }: { href: string; children: ReactNode }) {
  return (
    <Link href={href} className="font-medium text-blue-800 underline">
      {children}
    </Link>
  )
}
