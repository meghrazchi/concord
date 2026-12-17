'use client'

import { useCallback, useEffect, useRef, useState } from 'react'
import { type Page, type Query, get } from './api'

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

export interface PagedList<T> extends Resource<T[]> {
  hasMore: boolean
  loadMore: () => void
}

/** A cursor-paginated list (`limit`, `cursor`, `next_cursor`) with "load more". */
export function usePagedList<T>(path: string, query: Query = {}, limit = 50): PagedList<T> {
  const queryKey = JSON.stringify(query)
  const first = useResource<Page<T>>(`${path}?${queryKey}`, (signal) =>
    get<Page<T>>(path, { ...query, limit }, signal),
  )
  const [extra, setExtra] = useState<{
    base: Page<T> | undefined
    rows: T[]
    next: string | null
  }>()
  const [loadingMore, setLoadingMore] = useState(false)
  const [moreError, setMoreError] = useState<Error>()
  const extension = extra?.base === first.data ? extra : undefined
  const next = extension ? extension.next : (first.data?.next_cursor ?? null)
  const loadMore = useCallback(() => {
    if (!next || !first.data) return
    setLoadingMore(true)
    get<Page<T>>(path, { ...query, limit, cursor: next })
      .then((page) => {
        setExtra((previous) => ({
          base: first.data,
          rows: [...(previous && previous.base === first.data ? previous.rows : []), ...page.data],
          next: page.next_cursor,
        }))
      })
      .catch((error: unknown) => {
        setMoreError(error instanceof Error ? error : new Error(String(error)))
      })
      .finally(() => {
        setLoadingMore(false)
      })
    // eslint-disable-next-line react-hooks/exhaustive-deps -- query is covered by queryKey
  }, [next, first.data, path, queryKey, limit])
  return {
    data: first.data ? [...first.data.data, ...(extension?.rows ?? [])] : undefined,
    error: first.error ?? moreError,
    loading: first.loading || loadingMore,
    reload: first.reload,
    hasMore: next !== null,
    loadMore,
  }
}
