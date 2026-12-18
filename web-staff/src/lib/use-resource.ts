'use client'

import { useCallback, useEffect, useRef, useState } from 'react'

export interface Resource<T> {
  data: T | undefined
  error: Error | undefined
  loading: boolean
  reload: () => void
}

interface Outcome<T> {
  key: string
  tag: string
  data?: T
  error?: Error
}

/**
 * Loads data when `key` changes (or reload is called). `key` names what is
 * loaded: put every input of `load` into it.
 */
export function useResource<T>(
  key: string,
  load: (signal: AbortSignal) => Promise<T>,
): Resource<T> {
  const [nonce, setNonce] = useState(0)
  const [outcome, setOutcome] = useState<Outcome<T>>()
  const loadRef = useRef(load)
  useEffect(() => {
    loadRef.current = load
  })
  const tag = `${key}#${String(nonce)}`
  useEffect(() => {
    const controller = new AbortController()
    loadRef.current(controller.signal).then(
      (data) => {
        if (!controller.signal.aborted) setOutcome({ key, tag, data })
      },
      (error: unknown) => {
        if (controller.signal.aborted) return
        setOutcome({ key, tag, error: error instanceof Error ? error : new Error(String(error)) })
      },
    )
    return () => {
      controller.abort()
    }
  }, [key, tag])
  const reload = useCallback(() => {
    setNonce((n) => n + 1)
  }, [])
  // After a reload the previous data stays on screen until the new data
  // arrives (a different key shows nothing, so one page never shows another's).
  const sameKey = outcome?.key === key ? outcome : undefined
  const settled = outcome?.tag === tag
  return {
    data: sameKey?.data,
    error: settled ? outcome.error : undefined,
    loading: !settled,
    reload,
  }
}
