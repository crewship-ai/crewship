"use client"

import * as React from "react"
import Link from "next/link"
import { useSearchParams } from "next/navigation"
import { useQuery } from "@tanstack/react-query"
import { UserSearch, Waypoints } from "lucide-react"
import { z } from "zod"

import { useWorkspace } from "@/hooks/use-workspace"
import { apiFetch } from "@/lib/api-fetch"
import { requireApiPathSegment } from "@/lib/api-path-segment"
import { Capability } from "@/lib/capabilities"
import { formatStatus } from "@/lib/format-status"
import { isAdminTier } from "@/lib/permissions/tiers"
import { fetchMemberCapabilities } from "@/components/admin/member-capabilities"
import { SettingsCard, SettingsRow, nativeSelect } from "@/components/features/settings/shared"
import { SettingsDrillPage } from "@/components/features/settings/settings-drill-page"
import { RolePill } from "@/components/features/settings/members/member-bits"
import { CAPABILITY_NAME, ROLE_LABEL, byRoleThenName, type Member } from "@/components/features/settings/members/members-model"
import { kindName, operationName } from "@/components/features/settings/members/resource-labels"
import { fetchWorkspaceMembers } from "@/components/features/settings/members/use-members"
import { DrillNavItem, DrillNavSection } from "@/components/layout/drill-page"
import { EmptyState } from "@/components/layout/empty-state"
import { PageError, PageLoading, PageNoAccess } from "@/components/layout/page-state"
import { SidebarSearch } from "@/components/layout/sidebar-kit"
import { StatusPill } from "@/components/ui/status-pill"
import { UserAvatar, personLabel } from "@/components/ui/user-avatar"

/** GET /workspaces/{workspaceId}/members/{memberId}/access/effective */
const effectiveSchema = z.object({
  membership_id: z.string(),
  mode: z.enum(["trusted", "restricted"]),
  account_restricted: z.boolean(),
  explanation: z.string(),
  decisions: z.array(z.object({
    kind: z.string(), id: z.string(), name: z.string().optional(),
    operation: z.string(), state: z.string(), reason: z.string(),
  })),
})
type EffectiveAccess = z.infer<typeof effectiveSchema>
type Decision = EffectiveAccess["decisions"][number]

const STATE_PILL: Record<string, { tone: "success" | "warn" | "muted"; label: string }> = {
  allowed: { tone: "success", label: "Allowed" },
  conditional: { tone: "warn", label: "With conditions" },
  denied: { tone: "muted", label: "Not allowed" },
  unavailable: { tone: "muted", label: "Unavailable" },
}

// Most reasons are sentences and are shown exactly as sent. Two are codes;
// they get the same meaning in words and nothing more.
const REASON_CODE: Record<string, string> = {
  explicit_resource_grant: "Shared with them directly.",
  resource_unavailable: "The server reports this share as unavailable.",
}

/**
 * Settings › Access overview: pick a person, read what they can do and why.
 *
 * Read-only, for OWNER and ADMIN; the server refuses everyone else. Every
 * reason on the page is the server's own. Where it sends none (abilities) or
 * does not cover something (crew membership, artifacts, secrets), the page
 * says so instead of working an answer out: a wrong explanation of access is
 * worse than none.
 */
export function AccessOverviewPage() {
  const { workspaceId, role, loading } = useWorkspace()
  const allowed = isAdminTier(role)
  if (loading) return <Shell><PageLoading delay={1000} /></Shell>
  if (!allowed) {
    return (
      <Shell>
        <PageNoAccess area="Access overview" role={role ? formatStatus(role).label : undefined} needed="Admin"
          primary={{ label: "Back to Settings", href: "/settings" }} />
      </Shell>
    )
  }
  // Keyed by workspace: a person picked in one is never carried into another.
  return workspaceId ? <Overview key={workspaceId} workspaceId={workspaceId} /> : null
}

function Shell({ children, ...panel }: { children: React.ReactNode } & Partial<Pick<React.ComponentProps<typeof SettingsDrillPage>, "toolbar" | "nav" | "mobileNav">>) {
  return (
    <SettingsDrillPage panelId="drill-access" title="Access overview" icon={Waypoints} headless
      description="What each person can do in this workspace, and why." {...panel}>
      <div className="flex flex-col gap-3 p-4 md:p-6">{children}</div>
    </SettingsDrillPage>
  )
}

function Overview({ workspaceId }: { workspaceId: string }) {
  const search = useSearchParams()
  const [selectedId, setSelectedId] = React.useState(() => search.get("member") ?? "")
  const [q, setQ] = React.useState("")

  // Publish one complete answer. A failed or pending refresh must hide
  // the previous role, capabilities and shares together.
  const { data, isError, fetchStatus, refetch } = useQuery({
    queryKey: ["access-overview", workspaceId, selectedId],
    retry: false, staleTime: 0, gcTime: 0,
    refetchOnMount: "always", refetchOnWindowFocus: "always",
    queryFn: async ({ signal }) => {
      const members = await fetchWorkspaceMembers(workspaceId, signal)
      const member = members.find(m => m.user.id === selectedId)
      if (!member) return { members }
      const [response, caps] = await Promise.all([
        apiFetch(`/api/v1/workspaces/${requireApiPathSegment(workspaceId)}/members/${requireApiPathSegment(member.id)}/access/effective?workspace_id=${encodeURIComponent(workspaceId)}`, { signal }),
        fetchMemberCapabilities(workspaceId, signal),
      ])
      if (!response.ok) throw new Error(`access ${response.status}`)
      const access = effectiveSchema.parse(await response.json())
      if (access.membership_id !== member.id) throw new Error("membership changed")
      const held = caps[member.user.id]
      if (!access.account_restricted && !held) throw new Error("member capabilities missing")
      return { members, selected: { member, access, held } }
    },
  })

  // React Query handles tab visibility. Switching windows can leave the tab visible.
  React.useEffect(() => {
    const refresh = () => { void refetch({ cancelRefetch: false }) }
    window.addEventListener("focus", refresh)
    return () => window.removeEventListener("focus", refresh)
  }, [refetch])

  const loading = fetchStatus !== "idle" || !data
  // Keep the roster mounted while refreshing, without showing stale roles.
  const people = React.useMemo(() => data ? [...data.members].sort(byRoleThenName) : [], [data])
  const needle = q.trim().toLowerCase()
  const shown = needle ? people.filter((m) => `${m.user.full_name ?? ""} ${m.user.email}`.toLowerCase().includes(needle)) : people
  const selected = data?.selected

  const pick = (userId: string) => {
    setSelectedId(userId)
    const url = new URL(window.location.href)
    if (userId) url.searchParams.set("member", userId)
    else url.searchParams.delete("member")
    window.history.replaceState(null, "", url.toString())
  }

  if (isError) {
    return <Shell><PageError title="Couldn’t check access in this workspace" onRetry={() => void refetch()} /></Shell>
  }

  return (
    <Shell
      toolbar={<SidebarSearch value={q} onValueChange={setQ} placeholder="Search name or email…" aria-label="Search people" />}
      nav={
        <DrillNavSection collapsible={false} label="People" count={data ? shown.length : undefined}>
          {shown.map((m, i) => (
            <DrillNavItem key={m.id} index={i} selected={m.user.id === selectedId} onSelect={() => pick(m.user.id)}
              icon={<UserAvatar name={m.user.full_name} email={m.user.email} src={m.user.avatar_url} />}
              label={personLabel(m.user.full_name, m.user.email)} meta={loading ? undefined : ROLE_LABEL[m.role] ?? m.role} />
          ))}
          {data && shown.length === 0 && <p className="px-2 py-1.5 text-label text-muted-foreground">Nobody matches.</p>}
        </DrillNavSection>
      }
      mobileNav={
        <select aria-label="Person" className={`${nativeSelect} w-full`} value={selected ? selectedId : ""} onChange={(e) => pick(e.target.value)}>
          <option value="">Choose a person</option>
          {people.map((m) => <option key={m.id} value={m.user.id}>{personLabel(m.user.full_name, m.user.email)}</option>)}
        </select>
      }
    >
      {loading ? <PageLoading delay={1000} />
        : selected ? <PersonAnswer {...selected} />
        : selectedId ? <EmptyState icon={UserSearch} title="This person is not in this workspace" description="They may have been removed. Choose someone from the list." />
        : <EmptyState icon={UserSearch} title="Choose a person" description="See what they can do in this workspace, and why." />}
    </Shell>
  )
}

function PersonAnswer({ member, access, held }: { member: Member; access: EffectiveAccess; held: string[] }) {
  const label = personLabel(member.user.full_name, member.user.email)
  const guest = access.mode === "restricted"
  return (
    <section aria-label={`Access of ${label}`} className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-3">
        <UserAvatar name={member.user.full_name} email={member.user.email} src={member.user.avatar_url} className="h-10 w-10" textClassName="text-sm" />
        <div className="min-w-0 flex-1">
          <h2 className="truncate text-title font-semibold">{label}</h2>
          <p className="truncate text-label text-muted-foreground">{member.user.email}</p>
        </div>
        <Link href={`/settings/members?member=${encodeURIComponent(member.user.id)}`} className="text-control font-medium text-primary-hover hover:underline">Open in Members</Link>
      </div>

      <SettingsCard title="Role and reach" description="From their membership in this workspace">
        <SettingsRow label="Role"><RolePill role={member.role} /></SettingsRow>
        <SettingsRow label="Reach" description={access.explanation}>
          <StatusPill tone="muted" label={guest ? "Guest" : access.account_restricted ? "Account restricted" : "Whole workspace"} />
        </SettingsRow>
      </SettingsCard>

      {/* Guest restrictions deny on top of the stored abilities, so listing
          them for a restricted account would promise more than it has. */}
      {!access.account_restricted && <Abilities held={held} />}

      <SettingsCard title="Shared with them" description="Individual shares, each with the server’s reason">
        {access.decisions.length === 0
          ? <p className="px-4 py-3 text-control text-muted-foreground">
              {guest ? "Nothing is shared with this Guest." : "No individual shares."}
            </p>
          : <ul aria-label="Individual shares">{access.decisions.map((d) => <DecisionRow key={`${d.kind}:${d.id}:${d.operation}`} decision={d} />)}</ul>}
      </SettingsCard>

      <p className="text-label text-muted-foreground">
        Not covered here: crew membership and crew roles, access to artifacts and to individual secrets, and whether the account is suspended.
      </p>
    </section>
  )
}

function Abilities({ held }: { held: string[] }) {
  return (
    <SettingsCard title="Abilities" description="What they may do themselves. The server does not say where each one came from.">
      <div className="px-4 py-3 text-control">
        {held.length > 0
          ? <ul aria-label="Abilities" className="flex flex-wrap gap-x-4 gap-y-1">{held.map((c) => <li key={c}>{c === Capability.Chat ? "Chat" : CAPABILITY_NAME[c] ?? c}</li>)}</ul>
          : <p className="text-muted-foreground">None.</p>}
      </div>
    </SettingsCard>
  )
}

function DecisionRow({ decision }: { decision: Decision }) {
  const pill = STATE_PILL[decision.state] ?? { tone: "muted" as const, label: decision.state }
  return (
    <li className="flex flex-wrap items-center gap-x-3 gap-y-1 border-b border-border px-4 py-2.5 last:border-b-0">
      <span className="min-w-0 flex-1 basis-48">
        <span className="block break-words text-control font-medium">{kindName(decision.kind)} · {decision.name || decision.id} · {operationName(decision.kind, decision.operation)}</span>
        <span className="mt-0.5 block text-label text-muted-foreground">{REASON_CODE[decision.reason] ?? decision.reason}</span>
      </span>
      <StatusPill tone={pill.tone} label={pill.label} />
    </li>
  )
}
