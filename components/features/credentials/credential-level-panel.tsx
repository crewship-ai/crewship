"use client"

/**
 * The open credential as a level of the Vault's panel (Harbor 4, rule 3, the
 * pattern of Issues, Artifacts and Skills): "‹ <list it came from>" with the
 * service mark and the name in one row, the credential's sections (Overview,
 * Access or Pays for, Value history, Activity, Settings), then the other
 * credentials of that same list in the same order, so the next one is one
 * click away.
 *
 * The sections follow the server's answer for this credential (`access/me`):
 * Activity is listed only for someone who may read the audit, exactly as the
 * page's own tabs.
 */

import * as React from "react"
import type { LucideIcon } from "lucide-react"
import { Activity, Bot, History, LayoutGrid, Settings, Users } from "lucide-react"

import { PanelLevelHeaderWithToggle } from "@/components/layout/panel-level"
import { SidebarRow, SidebarSection } from "@/components/layout/sidebar-kit"
import type { QuietTone } from "@/components/layout/quiet-row"
import { useAccessMe } from "@/hooks/use-access-me"
import { getBrand } from "@/lib/credential-providers/registry"
import { secretTabsFor, type SecretTab } from "@/lib/credentials/vault-url-state"
import { cn } from "@/lib/utils"

const SIBLINGS_MAX = 50

const DOT: Record<QuietTone, string> = {
  neutral: "bg-muted-foreground-soft",
  attention: "bg-warn",
  running: "bg-primary",
  bad: "bg-destructive",
  good: "bg-success",
}

export interface CredentialLevelSibling {
  id: string
  name: string
  provider: string
  tone: QuietTone
}

export interface CredentialLevel {
  credential: { id: string; name: string; provider: string }
  /** True for an AI provider account (Pays for instead of Access, no value history). */
  seat: boolean
  /** The list it was opened from ("All secrets", "Needs attention", a folder). */
  listLabel: string
  /** That list, in its order. */
  siblings: CredentialLevelSibling[]
  tab: SecretTab
  onTab: (t: SecretTab) => void
  onBack: () => void
  onOpen: (id: string) => void
}

function ServiceMark({ provider, size = 16 }: { provider: string; size?: 16 | 20 }) {
  const Icon = getBrand(provider).Icon
  return <Icon className={cn("shrink-0 text-muted-foreground", size === 20 ? "size-4" : "size-3.5")} aria-hidden />
}

export function CredentialLevelPanel({
  level,
  workspaceId,
  onPicked,
}: {
  level: CredentialLevel
  workspaceId: string
  /** Closes the panel's sheet on a phone after a pick. */
  onPicked?: () => void
}) {
  const { credential, listLabel, siblings, tab, seat } = level
  const { access } = useAccessMe(
    `/api/v1/credentials/${encodeURIComponent(credential.id)}/access/me?workspace_id=${encodeURIComponent(workspaceId)}`,
  )
  const st = access?.actions.edit?.state
  const canUpdate = st === "allowed" || st === "conditional"
  const tabs = secretTabsFor(seat, canUpdate)
  const icon: Record<SecretTab, LucideIcon> = { overview: LayoutGrid, access: seat ? Bot : Users, history: History, activity: Activity, settings: Settings }
  const shown = siblings.slice(0, SIBLINGS_MAX)
  if (!shown.some((s) => s.id === credential.id) && siblings.some((s) => s.id === credential.id)) {
    shown.push(siblings.find((s) => s.id === credential.id)!)
  }

  return (
    <div className="flex h-full min-h-0 flex-col overflow-hidden" data-slot="vault-level">
      <PanelLevelHeaderWithToggle
        parent={listLabel}
        onBack={() => {
          level.onBack()
          onPicked?.()
        }}
        leading={<ServiceMark provider={credential.provider} size={20} />}
        title={credential.name}
      />
      <div className="min-h-0 flex-1 overflow-y-auto pb-4">
        <div role="group" aria-label={`${credential.name} sections`} className="py-1.5">
          {tabs.map((t) => {
            const Icon = icon[t.id]
            return (
              <SidebarRow
                key={t.id}
                selected={tab === t.id}
                aria-current={tab === t.id ? "page" : undefined}
                data-testid={`vault-level-${t.id}`}
                onSelect={() => {
                  level.onTab(t.id)
                  onPicked?.()
                }}
              >
                <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                <span className="min-w-0 flex-1 truncate text-foreground/85">{t.label}</span>
              </SidebarRow>
            )
          })}
        </div>
        {shown.length > 1 && (
          <SidebarSection label={listLabel} count={siblings.length}>
            <nav aria-label={`In ${listLabel}`}>
              {shown.map((s) => (
                <SidebarRow
                  key={s.id}
                  selected={s.id === credential.id}
                  aria-current={s.id === credential.id ? "page" : undefined}
                  onSelect={() => {
                    level.onOpen(s.id)
                    onPicked?.()
                  }}
                >
                  <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full", DOT[s.tone])} />
                  <span className="min-w-0 flex-1 truncate text-foreground/85">{s.name}</span>
                </SidebarRow>
              ))}
              {siblings.length > shown.length && (
                <button
                  type="button"
                  onClick={() => {
                    level.onBack()
                    onPicked?.()
                  }}
                  className="kit-tap mx-1.5 px-2 py-1 text-left text-label text-primary-hover hover:underline"
                >
                  All {siblings.length} in {listLabel} ›
                </button>
              )}
            </nav>
          </SidebarSection>
        )}
      </div>
    </div>
  )
}
