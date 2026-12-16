'use client'

import { useEffect, useRef, useState } from 'react'

/**
 * Shows an HTML message body in a sandboxed iframe (never in this document's
 * DOM). The viewer page strips active content and has a CSP that blocks every
 * remote load; the frame has an opaque origin (no allow-same-origin).
 */
export function MessageFrame({ html, title }: { html: string; title: string }) {
  const frame = useRef<HTMLIFrameElement>(null)
  const [height, setHeight] = useState(160)
  useEffect(() => {
    const send = () => {
      frame.current?.contentWindow?.postMessage({ type: 'concord-viewer-render', html }, '*')
    }
    const onMessage = (event: MessageEvent) => {
      if (event.source !== frame.current?.contentWindow) return
      const data = event.data as { type?: string; height?: number } | null
      if (data?.type === 'concord-viewer-ready') send()
      if (data?.type === 'concord-viewer-height' && typeof data.height === 'number') {
        setHeight(Math.min(Math.max(data.height + 8, 80), 4000))
      }
    }
    window.addEventListener('message', onMessage)
    send()
    return () => {
      window.removeEventListener('message', onMessage)
    }
  }, [html])
  return (
    <iframe
      ref={frame}
      src="/message-viewer.html"
      title={title}
      sandbox="allow-scripts allow-popups allow-popups-to-escape-sandbox"
      referrerPolicy="no-referrer"
      className="w-full rounded border border-neutral-300 bg-white"
      style={{ height }}
    />
  )
}
