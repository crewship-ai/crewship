import { LayoutDashboard, Users, Server, Shield, Database, History, Bell, Gauge, PackageOpen, type LucideIcon } from "lucide-react"
import type { TabKey } from "./types"

/** The pages of Admin › Backups (/admin/backups?section=). */
export type BackupsSection = "overview" | "history" | "coverage" | "schedules" | "storage" | "recovery" | "keys"

export const BACKUP_SECTIONS: { key: BackupsSection; label: string }[] = [
  { key: "overview", label: "Overview" },
  { key: "history", label: "Runs" },
  { key: "coverage", label: "Coverage" },
  { key: "schedules", label: "Plans" },
  { key: "storage", label: "Storage" },
  { key: "recovery", label: "Restore" },
  { key: "keys", label: "Keys & alerts" },
]

export interface NavItem {
  key: TabKey | "people" | "security-page" | "backups-page"
  label: string
  icon: LucideIcon
  /** A nested page of its own (DrillPage), opened with a chevron like
   *  Settings › Crew links; the rest are sections here. */
  href?: string
  /** The sentence under the section head: what the section is for. */
  about?: string
}

interface NavSection {
  label: string
  items: NavItem[]
}

export const sections: NavSection[] = [
  {
    label: "Platform",
    items: [
      { key: "overview", label: "Overview", icon: LayoutDashboard },
    ],
  },
  {
    label: "Organizations",
    items: [
      { key: "people", label: "People & workspaces", icon: Users, href: "/admin/people" },
    ],
  },
  {
    label: "Infrastructure",
    items: [
      { key: "providers", label: "Runtime", icon: Server, about: "What the server runs agents on, and how much it logs" },
      { key: "notifications", label: "Notifications", icon: Bell, about: "Which notification services workspaces may use" },
      { key: "ratelimits", label: "Limits", icon: Gauge, about: "Upload sizes and rate limits for the whole instance" },
    ],
  },
  {
    label: "Security",
    items: [
      { key: "security-page", label: "Security", icon: Shield, href: "/admin/security" },
    ],
  },
  {
    label: "Data",
    items: [
      { key: "artifacts", label: "Artifacts", icon: PackageOpen, about: "Manage Word, Sheet, and agent access to their documents" },
      { key: "backups-page", label: "Backups", icon: Database, href: "/admin/backups" },
      { key: "retention", label: "Data retention", icon: History, about: "How long each kind of data is kept" },
    ],
  },
]

export const ALL_TABS: TabKey[] = sections.flatMap((s) => s.items.filter((i) => !i.href).map((i) => i.key as TabKey))

/** Tabs that moved to a nested page, and where they went. */
const MOVED: Record<string, string> = {
  users: "/admin/people",
  workspaces: "/admin/people?view=workspaces",
  posture: "/admin/security",
  security: "/admin/security",
  reviews: "/admin/security?section=activity",
}

/** Where an old ?tab= link now lives, or null when it is still a section here. */
export function movedAdminTabHref(search: string): string | null {
  const p = new URLSearchParams(search)
  const t = p.get("tab")
  if (t === "backups") {
    // Backups moved to its own page; the link keeps what it pointed at.
    const keep = new URLSearchParams()
    for (const k of ["section", "scope", "ws", "run", "demo"]) {
      const v = p.get(k)
      if (v !== null) keep.set(k, v)
    }
    const q = keep.toString()
    return q ? `/admin/backups?${q}` : "/admin/backups"
  }
  return t ? MOVED[t] ?? null : null
}

/**
 * Resolve the section from `?tab=`, falling back to Overview.
 *
 * Exported so the deep-link contract is testable on its own — the same reason
 * initialSettingsTab is.
 */
export function initialAdminTab(search: string): TabKey {
  const t = new URLSearchParams(search).get("tab")
  return t && (ALL_TABS as string[]).includes(t) ? (t as TabKey) : "overview"
}

export function isBackupsSection(v: string | null | undefined): v is BackupsSection {
  return BACKUP_SECTIONS.some((s) => s.key === v)
}

/** The Backups page from `?section=`; an unknown or absent one is Overview. */
export function initialBackupsSection(search: string): BackupsSection {
  const s = new URLSearchParams(search).get("section")
  return isBackupsSection(s) ? s : "overview"
}

/** What the sub-bar names after "Admin Console". */
export function adminSectionLabel(tab: TabKey): string | undefined {
  return sections.flatMap((s) => s.items).find((i) => !i.href && i.key === tab)?.label
}

/** The section's nav item: its icon and the sentence for the section head. */
export function adminSectionItem(tab: TabKey): NavItem | undefined {
  return sections.flatMap((s) => s.items).find((i) => !i.href && i.key === tab)
}

/** The sidebar filtered by the search box. */
export function filterNav(q: string): NavSection[] {
  const needle = q.trim().toLowerCase()
  if (!needle) return sections
  return sections
    .map((s) => ({ ...s, items: s.items.filter((i) => i.label.toLowerCase().includes(needle)) }))
    .filter((s) => s.items.length > 0)
}
