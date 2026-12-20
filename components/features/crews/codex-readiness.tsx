"use client"

import { useEffect, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"

interface Readiness {
  agent_id?: string
  state: "installed" | "offline_startup" | "shell_verified" | "blocked" | "unknown"
  path: string
  reasons?: string[]
  managed_requirements?: string[]
  next_steps?: string[]
}

export function useCodexReadiness(workspace: string, crew: string | null, adapter: string, profile: string, agentId?: string) {
  const enabled = adapter === "CODEX_CLI" && profile !== "MINIMAL"
  const url = enabled && crew ? `/api/v1/crews/${encodeURIComponent(crew)}?workspace_id=${encodeURIComponent(workspace)}&codex_readiness=1${agentId ? `&codex_agent=${encodeURIComponent(agentId)}` : ""}` : null
  const [result, setResult] = useState<{ url: string; report?: Readiness }>()
  if (result && result.url !== url) setResult(undefined)
  useEffect(() => {
    if (!url) return
    const controller = new AbortController()
    void apiFetch(url, { signal: controller.signal, cache: "no-store" })
      .then(res => res.ok ? res.json() : null)
      .then(data => {
        if (!controller.signal.aborted) setResult({ url, report: data?.codex_readiness })
      })
      .catch(() => {
        if (!controller.signal.aborted) setResult({ url })
      })
    return () => controller.abort()
  }, [url])
  if (!enabled) return null
  if (result && result.url === url && result.report) {
    const report = result.report
    if (report.agent_id === agentId && (agentId || report.state !== "shell_verified")) return report
  }
  return { state: "unknown", path: "unknown" } as const
}

const labels = {
  installed: "Codex installed. Shell unverified.",
  offline_startup: "Codex started offline. Shell unverified.",
  shell_verified: "Codex shell verified on this runtime.",
  blocked: "Codex shell blocked.",
  unknown: "Codex shell unverified. Saving prepares the agent. A nested run must pass a shell probe before the task starts.",
}

export function CodexReadinessNotice({ report }: { report: Readiness | null }) {
  if (!report) return null
  return (
    <div role="status" className={report.state === "shell_verified" ? "text-sm" : "text-sm text-warn"}>
      <p className="font-medium">{labels[report.state] ?? labels.unknown}</p>
      {report.reasons?.map(reason => <p key={reason}>{reason}</p>)}
      {!!report.managed_requirements?.length && (
        <details open={report.state === "blocked"}>
          <summary>Managed launch requirements</summary>
          <ul className="list-disc pl-5">{report.managed_requirements.map(reason => <li key={reason}>{reason}</li>)}</ul>
        </details>
      )}
      {report.next_steps?.map(step => <p key={step}>{step}</p>)}
    </div>
  )
}
