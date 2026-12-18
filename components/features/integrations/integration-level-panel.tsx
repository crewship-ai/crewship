"use client"

/**
 * The open integration as a level of the Integrations panel (Harbor 4, rule 3,
 * the pattern of Vault, Skills and Crews): "‹ <list it came from>" with the
 * app's or service's mark and the name in one row, the object's sections
 * (an app: Overview, Access, Tools, Triggers, Settings; a channel or webhook:
 * Overview, Events, Deliveries, Settings; a trigger: Overview, Mapping, Calls,
 * Settings), then the other rows of that same list in the same order, so the
 * next one is one click away.
 *
 * Third-party logos stay (they name the service); every other icon is neutral
 * and colour is only on the state dots.
 */

import * as React from "react"

import { PanelLevelHeaderWithToggle } from "@/components/layout/panel-level"
import { SidebarRow, SidebarSection } from "@/components/layout/sidebar-kit"
import type { QuietTone } from "@/components/layout/quiet-row"
import { cn } from "@/lib/utils"

const SIBLINGS_MAX = 50

const DOT: Record<QuietTone, string> = {
  neutral: "bg-muted-foreground-soft",
  attention: "bg-warn",
  running: "bg-primary",
  bad: "bg-destructive",
  good: "bg-success",
}

export interface IntegrationLevelSibling {
  id: string
  name: string
  tone: QuietTone
}

export interface IntegrationLevel {
  id: string
  name: string
  /** The app's logo or the service's mark. */
  mark?: React.ReactNode
  /** The list it was opened from ("Connected", "Failing", "Chat apps"). */
  listLabel: string
  sections: { id: string; label: string }[]
  section: string
  onSection: (id: string) => void
  /** That list, in its order. Empty = no sibling list (the catalog). */
  siblings: IntegrationLevelSibling[]
  onBack: () => void
  onOpen: (id: string) => void
}

export function IntegrationLevelPanel({ level, onPicked }: { level: IntegrationLevel; onPicked?: () => void }) {
  const { id, name, listLabel, siblings, sections, section } = level
  const pick = (fn: () => void) => () => {
    fn()
    onPicked?.()
  }
  const shown = siblings.slice(0, SIBLINGS_MAX)
  const self = siblings.find((s) => s.id === id)
  if (self && !shown.includes(self)) shown.push(self)

  return (
    <div className="flex h-full min-h-0 flex-col overflow-hidden" data-slot="integrations-level">
      <PanelLevelHeaderWithToggle parent={listLabel} onBack={pick(level.onBack)} leading={level.mark} title={name} />
      <div className="min-h-0 flex-1 overflow-y-auto pb-4">
        <div role="group" aria-label={`${name} sections`} className="py-1.5">
          {sections.map((s) => (
            <SidebarRow
              key={s.id}
              selected={section === s.id}
              aria-current={section === s.id ? "page" : undefined}
              data-testid={`integrations-level-${s.id}`}
              onSelect={pick(() => level.onSection(s.id))}
            >
              <span className="min-w-0 flex-1 truncate text-foreground/85">{s.label}</span>
            </SidebarRow>
          ))}
        </div>
        {shown.length > 1 && (
          <SidebarSection label={listLabel} count={siblings.length}>
            <nav aria-label={`In ${listLabel}`}>
              {shown.map((s) => (
                <SidebarRow
                  key={s.id}
                  selected={s.id === id}
                  aria-current={s.id === id ? "page" : undefined}
                  onSelect={pick(() => level.onOpen(s.id))}
                >
                  <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full", DOT[s.tone])} />
                  <span className="min-w-0 flex-1 truncate text-foreground/85">{s.name}</span>
                </SidebarRow>
              ))}
              {siblings.length > shown.length && (
                <button
                  type="button"
                  onClick={pick(level.onBack)}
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
