import { useEffect, useState } from "react"
import { Activity, Download } from "lucide-react"
import { SettingsCard } from "@/components/features/settings/shared"
import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api-fetch"

const endpoint = "/api/v1/admin/instance/diagnostics"

type Reporting = {
  configured: boolean
  consent: "off" | "confirmed" | "reconfirm"
  active: boolean
}

async function reporting(enabled?: boolean): Promise<Reporting> {
  const response = await apiFetch(endpoint, enabled === undefined ? { cache: "no-store" } : {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ enabled }),
  })
  if (!response.ok) throw new Error("Cannot read reporting settings")
  return response.json()
}

function download(preview: string) {
  const file = new Blob([preview], { type: "application/json" })
  const link = document.createElement("a")
  link.href = URL.createObjectURL(file)
  link.download = "crewship-diagnostics.json"
  link.click()
  setTimeout(() => URL.revokeObjectURL(link.href), 1000)
}

export function DiagnosticsCard() {
  const [status, setStatus] = useState<Reporting | null>(null)
  const [busy, setBusy] = useState(true)
  const [error, setError] = useState("")
  const [preview, setPreview] = useState("")

  useEffect(() => {
    let cancelled = false
    reporting()
      .then((result) => { if (!cancelled) setStatus(result) })
      .catch(() => { if (!cancelled) setError("Reporting status unavailable. Check your instance permissions.") })
      .finally(() => { if (!cancelled) setBusy(false) })
    return () => { cancelled = true }
  }, [])

  async function change(enabled?: boolean) {
    setBusy(true)
    setError("")
    try {
      setStatus(await reporting(enabled))
    } catch {
      setStatus(null)
      setError("Could not verify reporting status. Refresh to check the running server.")
    } finally {
      setBusy(false)
    }
  }

  async function inspect() {
    setBusy(true)
    setError("")
    setPreview("")
    try {
      const result = await apiFetch(endpoint + "/preview", { cache: "no-store" })
      if (!result.ok) throw new Error("Preview unavailable")
      const data = await result.json()
      if (typeof data.preview !== "string" || !data.preview) throw new Error("Empty preview")
      setPreview(data.preview)
    } catch {
      setError("Could not prepare the support file. Try again.")
    } finally {
      setBusy(false)
    }
  }

  return (
    <SettingsCard icon={Activity} tint="var(--info)" title="Diagnostics"
      description="Panic counts stay in server memory until restart. Crewship sends no usage analytics or reports to the maintainer.">
      <div className="min-w-0 space-y-3 px-4 py-4 text-sm">
        <h3 className="font-medium">Local support file</h3>
        <p className="text-muted-foreground">
          Review the version, platform, service status and error codes before saving. No logs, credentials,
          conversations or customer files. Share the file yourself through a private channel.
        </p>
        <div className="flex flex-wrap gap-2">
          <Button size="sm" variant="outline" disabled={busy || !status} onClick={inspect}>Preview JSON</Button>
          {preview && <Button size="sm" onClick={() => download(preview)}>
            <Download aria-hidden="true" />Download preview
          </Button>}
        </div>
        {preview && <pre tabIndex={0} aria-label="Support file preview"
          className="max-h-80 overflow-auto whitespace-pre-wrap break-words rounded-md bg-muted p-3 text-xs">{preview}</pre>}
        <h3 className="border-t pt-4 font-medium">Your Sentry project</h3>
        <p role="status">{status
          ? `Destination ${status.configured ? "configured" : "missing or invalid"} · Consent ${status.consent} · Reporting ${status.active ? "active" : "inactive"}`
          : busy ? "Checking reporting status…" : "Status unknown"}</p>
        <p className="text-muted-foreground">
          Only future recovered server panics send a code, area, release, time and random event reference to your Sentry.
          It also sees the server’s network address. No browser reports or history.
          Set <code className="break-all">CREWSHIP_SENTRY_DSN</code> on the server and restart before enabling.
        </p>
        {status?.consent === "reconfirm" && <p>Legacy consent or a changed destination requires fresh approval.</p>}
        <div className="flex flex-wrap gap-2">
          {status && !status.active && <Button size="sm" variant="outline" disabled={busy || !status.configured}
            onClick={() => change(true)}>Enable server reports</Button>}
          {status && (status.active || status.consent !== "off") && <Button size="sm" variant="outline"
            disabled={busy} onClick={() => change(false)}>Disable server reports</Button>}
          <Button size="sm" variant="ghost" disabled={busy} onClick={() => change()}>Refresh status</Button>
        </div>
        {error && <p role="alert" className="text-destructive">{error}</p>}
      </div>
    </SettingsCard>
  )
}
