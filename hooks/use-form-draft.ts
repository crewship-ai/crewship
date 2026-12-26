"use client"

import { useMemo, useState } from "react"
import { useQueryClient, type QueryClient } from "@tanstack/react-query"
import { createStore, useStore } from "zustand"
import { useSessionSafe } from "@/hooks/use-auth"

const makeDrafts = () => createStore<Record<string, unknown>>(() => ({}))
const drafts = new WeakMap<QueryClient, ReturnType<typeof makeDrafts>>()

// Keep unfinished fields across panel remounts in this tab, outside persisted query data.
export function useFormDraft<T>(scope: readonly unknown[], empty: T) {
  const client = useQueryClient()
  const user = useSessionSafe().data?.user?.id
  const [local] = useState(makeDrafts)
  const shared = useMemo(() => {
    const existing = drafts.get(client)
    if (existing) return existing
    const created = makeDrafts()
    drafts.set(client, created)
    return created
  }, [client])
  const store = user ? shared : local
  const key = JSON.stringify([user, ...scope])
  const read = (state: Record<string, unknown>) => (state[key] as T | undefined) ?? empty
  const value = useStore(store, read)
  const pendingKey = key + ":pending"
  const busy = useStore(store, state => !!state[pendingKey])
  const submit = async (send: () => Promise<void>) => {
    // Check synchronously too: a second submit can precede React's next render.
    if (store.getState()[pendingKey]) return
    store.setState({ [pendingKey]: true })
    try {
      await send()
    } finally {
      const fields = { ...store.getState() }
      delete fields[pendingKey]
      store.setState(fields, true)
    }
  }
  const change = (next: T) => {
    const fields = { ...store.getState() }
    if (next === empty) delete fields[key]
    else fields[key] = next
    store.setState(fields, true)
  }
  // An old callback must compare against the field as it is now, even after reopening.
  const clearIfSent = (sent: T) => {
    if (read(store.getState()) !== sent) return false
    change(empty)
    return true
  }
  return { value, change, busy, submit, clearIfSent, current: () => read(store.getState()) }
}
