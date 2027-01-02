"use client"

import * as React from "react"
import {
  Bot,
  Check,
  ExternalLink,
  Globe,
  KeyRound,
  Plus,
  Settings2,
  Terminal,
  Trash2,
  Users,
} from "lucide-react"
import { Spinner } from "@/components/ui/spinner"
import { toast } from "@/lib/toast"

import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { SectionCard } from "@/components/ui/section-card"
import { StatusPill } from "@/components/ui/status-pill"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { CredentialPicker } from "@/components/features/mcp/components/credential-picker"
import { useCredentials } from "@/components/features/mcp/hooks/use-credentials"
import { apiFetch } from "@/lib/api-fetch"
import { cn } from "@/lib/utils"
import { usePageSave } from "@/components/ui/page-save-bar"

import { BindingApprovals } from "./binding-approvals"
import { OAuthAutoConnect } from "./oauth-auto-connect"
import { TestConnectionButton } from "./test-connection-button"
import { parseArgs, parseEnv, serializeArgs, serializeEnv } from "./helpers"
import type { AgentBinding, AgentInfo, CrewInfo, CrewIntegration } from "./types"

// Endpoint-based MCP transports — the server side (oauth/discover +
// mcp/test) treats all three as URL+HTTP-ish flows, so the UI must
// gate OAuth/auto-connect on the same set. Previously the gates were
// hard-coded to "streamable-http" alone, which silently hid the OAuth
// flow from http/sse integrations.
const ENDPOINT_TRANSPORTS = new Set(["streamable-http", "http", "sse"])

// normalizeTransport collapses the three endpoint variants into the
// single canonical value the editor UI exposes as a <Select> option
// (`"streamable-http"`). Without this, a DB row carrying legacy
// `transport: "http"` or `"sse"` renders the Select with a value that
// has no matching item and the dropdown goes blank. The raw
// server.transport is still consulted for mount-time auto-discover
// (via ENDPOINT_TRANSPORTS.has) so behaviour is preserved.
function normalizeTransport(t: string): string {
  return ENDPOINT_TRANSPORTS.has(t) ? "streamable-http" : t
}

interface ExpandedPanelProps {
  server: CrewIntegration
  crews: CrewInfo[]
  agents: AgentInfo[]
  agentBindings: Record<string, Set<string>>
  bindingIds: Record<string, Record<string, string>>
  /** This server's agent bindings, with the agent's name (credential approvals). */
  bindingRows?: (AgentBinding & { agent_name: string })[]
  /** OWNER or ADMIN: may approve a binding's credential. */
  canApproveBindings?: boolean
  confirmDeleteId: string | null
  canManage: boolean
  workspaceId: string | null
  onPatch: (fields: Record<string, unknown>) => Promise<void>
  onCrewMove: (newCrewId: string) => Promise<void>
  onAgentToggle: (agent: AgentInfo, hasAccess: boolean, hasAny: boolean) => Promise<void>
  onDelete: () => Promise<void>
  onConfirmDeleteChange: (v: boolean) => void
  onRefresh: () => void
}

/**
 * Expanded row content for a single integration entry — splits into
 * Scope & Assignment, Server Configuration, OAuth, Environment
 * Variables, Test Connection, and Actions. All handlers flow up via
 * props so the parent list component stays the single source of truth
 * for the integration collection.
 */
export function ExpandedPanel({
  server,
  crews,
  agents,
  agentBindings,
  bindingIds,
  bindingRows = [],
  canApproveBindings = false,
  confirmDeleteId,
  onRefresh,
  canManage,
  workspaceId,
  onPatch,
  onCrewMove,
  onAgentToggle,
  onDelete,
  onConfirmDeleteChange,
}: ExpandedPanelProps) {
  const { credentials, loading: credLoading, fetchCredentials, addCredential } = useCredentials(
    canManage ? (workspaceId ?? undefined) : undefined,
  )

  // The server's configuration as saved: what the draft is measured against.
  // The env is compared serialized, so a blank row being typed is not a change
  // until it has a key.
  const saved = React.useMemo(() => ({
    name: server.name,
    display_name: server.display_name || "",
    command: server.command ?? "",
    args: parseArgs(server.args_json),
    endpoint: server.endpoint ?? "",
    transport: normalizeTransport(server.transport),
    env_json: serializeEnv(parseEnv(server.env_json)),
  }), [server.name, server.display_name, server.command, server.args_json, server.endpoint, server.transport, server.env_json])

  // A draft, not a save per field: command, URL and env decide what runs in
  // the crew's containers, so nothing is written until the page's Save bar
  // commits it (components/ui/page-save-bar). Blur used to PATCH on the spot.
  const [name, setName] = React.useState(saved.name)
  const [displayName, setDisplayName] = React.useState(saved.display_name)
  const [command, setCommand] = React.useState(saved.command)
  const [args, setArgs] = React.useState(saved.args)
  const [url, setUrl] = React.useState(saved.endpoint)
  const [transport, setTransport] = React.useState(saved.transport)
  const [envVars, setEnvVars] = React.useState(parseEnv(server.env_json))
  const [saving, setSaving] = React.useState(false)

  const changes: Record<string, unknown> = {}
  if (name !== saved.name) changes.name = name
  if (displayName !== saved.display_name) changes.display_name = displayName
  if (command !== saved.command) changes.command = command
  if (args !== saved.args) changes.args_json = serializeArgs(args)
  if (url !== saved.endpoint) changes.endpoint = url
  if (transport !== saved.transport) changes.transport = transport
  const envJson = serializeEnv(envVars)
  if (envJson !== saved.env_json) changes.env_json = envJson
  const count = Object.keys(changes).length

  const discard = React.useCallback(() => {
    setName(saved.name)
    setDisplayName(saved.display_name)
    setCommand(saved.command)
    setArgs(saved.args)
    setUrl(saved.endpoint)
    setTransport(saved.transport)
    setEnvVars(parseEnv(server.env_json))
  }, [saved, server.env_json])

  // A refetch adopts the server's values only while nothing is being edited:
  // a background refresh must never eat what someone typed.
  const dirtyRef = React.useRef(count > 0)
  dirtyRef.current = count > 0
  React.useEffect(() => {
    if (!dirtyRef.current) discard()
  }, [discard])

  usePageSave({
    label: server.name,
    count,
    saving,
    save: async () => {
      setSaving(true)
      try {
        await onPatch(changes)
      } finally {
        setSaving(false)
      }
    },
    discard,
  })

  const hasAnyBindings = (agentBindings[server.id]?.size ?? 0) > 0

  function addEnvVar() {
    setEnvVars((prev) => [...prev, { key: "", value: "" }])
  }

  function removeEnvVar(idx: number) {
    setEnvVars((prev) => prev.filter((_, i) => i !== idx))
  }

  function updateEnvVar(idx: number, field: "key" | "value", val: string) {
    setEnvVars((prev) => prev.map((e, i) => (i === idx ? { ...e, [field]: val } : e)))
  }

  // OAuth discovery state
  const [oauthDiscovered, setOauthDiscovered] = React.useState(false)
  const [discovering, setDiscovering] = React.useState(false)
  // Sequence token guarding against stale discovery responses — when
  // the user types several URLs in quick succession only the last
  // fetch may mutate state, otherwise an older response could flip
  // the OAuth badge back after a newer one already resolved.
  const oauthDiscoverySeq = React.useRef(0)

  async function discoverOAuth(mcpUrl: string) {
    if (!workspaceId || !ENDPOINT_TRANSPORTS.has(transport)) return
    const seq = ++oauthDiscoverySeq.current
    try {
      const parsed = new URL(mcpUrl)
      if (parsed.protocol !== "https:" && parsed.protocol !== "http:") {
        // `new URL()` accepts ftp:, ws:, file:, etc. If the previous
        // check-ed URL was HTTP(S) and discovered OAuth, that stale
        // badge would otherwise stick around for the non-HTTP value.
        // Clear it explicitly so the UI matches the current endpoint.
        if (seq === oauthDiscoverySeq.current) {
          setOauthDiscovered(false)
          setDiscovering(false)
        }
        return
      }
    } catch {
      if (seq === oauthDiscoverySeq.current) setOauthDiscovered(false)
      return
    }
    setDiscovering(true)
    try {
      const res = await apiFetch(
        `/api/v1/oauth/discover?workspace_id=${workspaceId}`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ mcp_url: mcpUrl }),
        },
      )
      if (seq !== oauthDiscoverySeq.current) return
      setOauthDiscovered(res.ok)
    } catch {
      if (seq === oauthDiscoverySeq.current) setOauthDiscovered(false)
    } finally {
      if (seq === oauthDiscoverySeq.current) setDiscovering(false)
    }
  }

  // Auto-discover on mount if URL is already set
  React.useEffect(() => {
    if (ENDPOINT_TRANSPORTS.has(server.transport) && server.endpoint && server.auth_status === "none") {
      discoverOAuth(server.endpoint)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [server.id])

  const isConfirming = confirmDeleteId === server.id

  return (
    <div className="bg-surface-subtle border-t border-border px-6 py-5 space-y-4">
      {/* Section 1: Scope & Assignment */}
      <SectionCard surface="subtle" className="p-4 space-y-4">
        <div className="flex items-center gap-2 text-body font-medium">
          <Users className="h-4 w-4 text-muted-foreground" />
          Scope & Assignment
        </div>

        <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
          <div className="space-y-1.5">
            <Label htmlFor={`crew-${server.id}`} className="text-label">
              Assigned to crew
            </Label>
            <Select
              value={server.crew_id}
              onValueChange={(v) => onCrewMove(v)}
              disabled={!canManage}
            >
              <SelectTrigger id={`crew-${server.id}`} className="h-8 text-label">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {crews.map((c) => (
                  <SelectItem key={c.id} value={c.id}>
                    {c.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        </div>

        {/* Agent assignment */}
        {agents.length > 0 && (
          <div className="space-y-2">
            <Label className="text-label">Agent access</Label>
            <div className="flex flex-wrap gap-1.5">
              {agents.map((a) => {
                const bound = agentBindings[server.id]?.has(a.id) ?? false
                const hasAccess = hasAnyBindings ? bound : false
                return (
                  <button
                    key={a.id}
                    type="button"
                    aria-pressed={hasAccess}
                    className={cn(
                      "inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-label transition-colors",
                      hasAccess
                        ? "bg-primary/10 border-primary/30 text-primary"
                        : "bg-muted/30 border-border text-muted-foreground"
                    )}
                    onClick={() => onAgentToggle(a, hasAccess, hasAnyBindings)}
                    disabled={!canManage}
                    title={hasAccess ? `Remove ${a.name} access` : `Grant ${a.name} access`}
                  >
                    {hasAccess && <Check className="h-3 w-3" />}
                    <Bot className="h-3 w-3" />
                    {a.name}
                  </button>
                )
              })}
            </div>
            <p className="text-label text-muted-foreground">
              {hasAnyBindings
                ? "Only selected agents have access. Click to toggle."
                : "No agents have access yet. Click an agent to grant access."}
            </p>
          </div>
        )}
        <BindingApprovals
          workspaceId={workspaceId}
          bindings={bindingRows}
          canApprove={canApproveBindings}
          onChanged={onRefresh}
        />
      </SectionCard>

      {/* Section 2: Server Configuration */}
      <SectionCard surface="subtle" className="p-4 space-y-4">
        <div className="flex items-center gap-2 text-body font-medium">
          <Settings2 className="h-4 w-4 text-muted-foreground" />
          Server Configuration
        </div>

        <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
          <div className="space-y-1.5">
            <Label htmlFor={`name-${server.id}`} className="text-label">
              Server name
            </Label>
            <Input
              id={`name-${server.id}`}
              className="h-8 text-label"
              value={name}
              onChange={(e) => setName(e.target.value)}
              readOnly={!canManage}
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor={`display-${server.id}`} className="text-label">
              Display name
            </Label>
            <Input
              id={`display-${server.id}`}
              className="h-8 text-label"
              value={displayName}
              onChange={(e) => setDisplayName(e.target.value)}
              readOnly={!canManage}
            />
          </div>
        </div>

        <div className="space-y-1.5">
          <Label htmlFor={`transport-${server.id}`} className="text-label">
            Transport
          </Label>
          <Select
            value={transport}
            onValueChange={setTransport}
            disabled={!canManage}
          >
            <SelectTrigger id={`transport-${server.id}`} className="h-8 text-label w-40">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="stdio">
                <span className="flex items-center gap-1.5">
                  <Terminal className="h-3 w-3" /> Stdio
                </span>
              </SelectItem>
              <SelectItem value="streamable-http">
                <span className="flex items-center gap-1.5">
                  <Globe className="h-3 w-3" /> HTTP
                </span>
              </SelectItem>
            </SelectContent>
          </Select>
        </div>

        {transport === "stdio" ? (
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div className="space-y-1.5">
              <Label htmlFor={`cmd-${server.id}`} className="text-label">
                Command
              </Label>
              <Input
                id={`cmd-${server.id}`}
                className="h-8 text-label font-mono"
                placeholder="npx"
                value={command}
                onChange={(e) => setCommand(e.target.value)}
                readOnly={!canManage}
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor={`args-${server.id}`} className="text-label">
                Arguments
              </Label>
              <Input
                id={`args-${server.id}`}
                className="h-8 text-label font-mono"
                placeholder="-y @modelcontextprotocol/server-github"
                value={args}
                onChange={(e) => setArgs(e.target.value)}
                readOnly={!canManage}
              />
            </div>
          </div>
        ) : (
          <div className="space-y-1.5">
            <div className="flex items-center gap-2">
              <Label htmlFor={`url-${server.id}`} className="text-label">
                URL
              </Label>
              {discovering && (
                <span className="inline-flex items-center gap-1 text-micro text-muted-foreground">
                  <Spinner className="h-3 w-3" />
                  Checking...
                </span>
              )}
              {!discovering && oauthDiscovered && (
                <StatusPill status="IN_PROGRESS" icon={<ExternalLink className="h-2.5 w-2.5" />} label="OAuth detected" />
              )}
            </div>
            <Input
              id={`url-${server.id}`}
              className="h-8 text-label font-mono"
              placeholder="https://example.com/mcp"
              value={url}
              onChange={(e) => setUrl(e.target.value)}
              onBlur={() => {
                // Blur only looks the new endpoint up; Save writes it.
                if (url && url !== (server.endpoint ?? "")) {
                  discoverOAuth(url)
                }
              }}
              readOnly={!canManage}
            />
          </div>
        )}
      </SectionCard>

      {/* Section 3: OAuth Auto-Connect (HTTP servers only) */}
      {canManage && ENDPOINT_TRANSPORTS.has(transport) && (url || server.endpoint) && (server.auth_status !== "none" || oauthDiscovered) && (
        <OAuthAutoConnect
          serverName={server.name}
          serverId={server.id}
          mcpURL={url || server.endpoint || ""}
          workspaceId={workspaceId}
          authStatus={server.auth_status}
          onCredentialCreated={async (credId: string) => {
            if (!workspaceId) return
            const failures: string[] = []
            // Update existing bindings with credential
            const bindingsForServer = agentBindings[server.id]
            if (bindingsForServer && bindingsForServer.size > 0) {
              for (const agentId of Array.from(bindingsForServer)) {
                const bId = bindingIds[server.id]?.[agentId]
                if (bId) {
                  try {
                    const res = await apiFetch(`/api/v1/agents/${agentId}/integrations/${bId}?workspace_id=${workspaceId}`, {
                      method: "PATCH",
                      headers: { "Content-Type": "application/json" },
                      body: JSON.stringify({ credential_id: credId, cred_type: "bearer" }),
                    })
                    if (!res.ok) failures.push(`patch agent ${agentId}: HTTP ${res.status}`)
                  } catch (e) {
                    failures.push(`patch agent ${agentId}: ${String(e)}`)
                  }
                }
              }
            } else {
              // No bindings yet — auto-grant access to ALL agents in the crew with credential
              for (const agent of agents) {
                try {
                  const res = await apiFetch(`/api/v1/agents/${agent.id}/integrations?workspace_id=${workspaceId}`, {
                    method: "POST",
                    headers: { "Content-Type": "application/json" },
                    body: JSON.stringify({
                      mcp_server_id: server.id,
                      mcp_server_scope: "crew",
                      credential_id: credId,
                      cred_type: "bearer",
                      enabled: true,
                    }),
                  })
                  if (!res.ok) failures.push(`grant agent ${agent.id}: HTTP ${res.status}`)
                } catch (e) {
                  failures.push(`grant agent ${agent.id}: ${String(e)}`)
                }
              }
            }
            onRefresh()
            if (failures.length > 0) {
              toast.error(`OAuth connected but ${failures.length} binding(s) failed — check logs`)
              console.error("agent binding failures after OAuth connect", failures)
            } else {
              toast.success("OAuth connected! All agents have access.")
            }
          }}
        />
      )}

      {/* Section 4: Environment Variables
          Hidden only for HTTP servers that actually use OAuth. Non-OAuth
          endpoint-transport servers still need API keys or other env-based auth.
          `transport` is already normalised to "streamable-http" for http/sse
          values, but we use the full set here so a future DB row with a new
          endpoint-like transport keeps the OAuth exemption intact. */}
      {!(ENDPOINT_TRANSPORTS.has(transport) && (server.auth_status !== "none" || oauthDiscovered)) && <SectionCard surface="subtle" className="p-4 space-y-4">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-2 text-body font-medium">
            <KeyRound className="h-4 w-4 text-muted-foreground" />
            Environment Variables
          </div>
          {canManage && (
            <Button
              variant="outline"
              size="sm"
              className="h-7 text-label"
              onClick={addEnvVar}
            >
              <Plus className="mr-1 h-3 w-3" />
              Add Variable
            </Button>
          )}
        </div>

        {envVars.length === 0 ? (
          <p className="text-label text-muted-foreground">No environment variables configured.</p>
        ) : (
          <div className="space-y-2">
            {envVars.map((env, idx) => (
              <div key={idx} className="flex items-center gap-2">
                <Input
                  className="h-8 text-label font-mono flex-1"
                  placeholder="KEY"
                  value={env.key}
                  onChange={(e) => updateEnvVar(idx, "key", e.target.value)}
                  readOnly={!canManage}
                  aria-label={`Environment variable key ${idx + 1}`}
                />
                <span className="text-label text-muted-foreground">=</span>
                {canManage && workspaceId ? (
                  <div className="flex-1">
                    <CredentialPicker
                      envKey={env.key}
                      envValue={env.value}
                      credentials={credentials}
                      credLoading={credLoading}
                      workspaceId={workspaceId}
                      onFetchCredentials={fetchCredentials}
                      onAddCredential={addCredential}
                      onChangeValue={(val) => updateEnvVar(idx, "value", val)}
                    />
                  </div>
                ) : (
                  <Input
                    className="h-8 text-label font-mono flex-1"
                    placeholder="value"
                    value={env.value ? "••••••••" : ""}
                    readOnly
                    tabIndex={-1}
                    aria-label={`Environment variable value ${idx + 1} (redacted)`}
                  />
                )}
                {canManage && (
                  <Button
                    variant="ghost"
                    size="sm"
                    className="h-8 w-8 p-0 text-muted-foreground hover:text-destructive"
                    onClick={() => removeEnvVar(idx)}
                    aria-label={`Remove environment variable ${env.key || idx + 1}`}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </Button>
                )}
              </div>
            ))}
          </div>
        )}
      </SectionCard>}

      {/* Section 5: Test Connection */}
      {canManage && <TestConnectionButton
        serverId={server.id}
        crewId={server.crew_id}
        workspaceId={workspaceId}
      />}

      {/* Section 6: Actions */}
      {canManage && (
        <div className="flex justify-end">
          {isConfirming ? (
            <div className="flex items-center gap-2">
              <span className="text-body text-muted-foreground">Delete this integration?</span>
              <Button
                variant="destructive"
                size="sm"
                onClick={onDelete}
              >
                Confirm Delete
              </Button>
              <Button
                variant="outline"
                size="sm"
                onClick={() => onConfirmDeleteChange(false)}
              >
                Cancel
              </Button>
            </div>
          ) : (
            <Button
              variant="outline"
              size="sm"
              className="text-destructive hover:text-destructive hover:bg-destructive/10"
              onClick={() => onConfirmDeleteChange(true)}
            >
              <Trash2 className="mr-1.5 h-3.5 w-3.5" />
              Delete Integration
            </Button>
          )}
        </div>
      )}
    </div>
  )
}
