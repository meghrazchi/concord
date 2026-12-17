'use client'

import { useEffect } from 'react'
import { serviceWorkerUrl } from '@/lib/trusted'

/** Registers the static-asset service worker (it never caches API or mail). */
export function ServiceWorkerRegistration() {
  useEffect(() => {
    if (!('serviceWorker' in navigator)) return
    navigator.serviceWorker.register(serviceWorkerUrl('/sw.js'), { scope: '/' }).catch(() => {
      // The console works without it; the PWA install and offline shell do not.
    })
  }, [])
  return null
}
