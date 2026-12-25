"use client"

import { useEffect, useState } from "react"
import { serverFetch } from "@/lib/server-base"

type Status = { needs_bootstrap: boolean; allow_signup?: boolean }

export function useSetupStatus() {
  const [attempt, setAttempt] = useState(0)
  const [status, setStatus] = useState<Status | "failed" | null>(null)
  useEffect(() => {
    const controller = new AbortController()
    const timer = setTimeout(() => {
      controller.abort()
      setStatus("failed")
    }, 10_000)
    void serverFetch("/api/v1/system/setup-status", { signal: controller.signal, cache: "no-store" })
      .then(async response => {
        if (!response.ok) throw Error("setup_status_unavailable")
        const data = await response.json()
        if (typeof data?.needs_bootstrap !== "boolean") throw Error("invalid_setup_status")
        if (!controller.signal.aborted) setStatus(data)
      })
      .catch(() => { if (!controller.signal.aborted) setStatus("failed") })
      .finally(() => clearTimeout(timer))
    return () => { clearTimeout(timer); controller.abort() }
  }, [attempt])
  return { status, retry: () => { setStatus(null); setAttempt(n => n + 1) } }
}
