import type { Metadata, Viewport } from 'next'
import type { ReactNode } from 'react'
import './globals.css'

export const metadata: Metadata = {
  title: { default: 'Concord staff console', template: '%s · Concord staff' },
  description: 'The Concord staff console.',
  referrer: 'no-referrer',
  robots: { index: false, follow: false },
}

export const viewport: Viewport = { themeColor: '#000000', width: 'device-width', initialScale: 1 }

export default function RootLayout({ children }: { children: ReactNode }) {
  return (
    <html lang="en">
      <body className="bg-neutral-50 font-sans text-neutral-950 antialiased">{children}</body>
    </html>
  )
}
