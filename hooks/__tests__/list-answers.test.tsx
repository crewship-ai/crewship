import type { ReactNode } from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, renderHook, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import { useAgentPreferences } from "@/hooks/use-feedback-preferences"
import { useAgentReach } from "@/hooks/use-agent-reach"
import { useCalendarEvents } from "@/hooks/use-calendar-events"
import { useCredentialReadiness } from "@/hooks/use-credential-readiness"
import { useInbox } from "@/hooks/use-inbox"
import { useInboxPages } from "@/hooks/use-inbox-pages"
import { useNotificationChannels } from "@/hooks/use-notification-channels"
import { useNotificationDeliveries } from "@/hooks/use-notification-deliveries"
import { useNotificationPrefs } from "@/hooks/use-notification-prefs"
import { usePageFolders } from "@/hooks/use-page-folders"
import { usePageGrants, usePageVersions } from "@/hooks/use-page-grants"
import { usePagePublicLinks, usePageWebhooks } from "@/hooks/use-page-sharing"
import { usePagedList } from "@/hooks/use-paged-list"
import { usePageCatalogWindow, usePages } from "@/hooks/use-pages"
import { usePendingStarts } from "@/hooks/use-pending-starts"
import { usePipelineSchedules } from "@/hooks/use-pipeline-schedules"
import { usePipelineWebhooks } from "@/hooks/use-pipeline-webhooks"
import { usePipelines } from "@/hooks/use-pipelines"
import { useIssuesList } from "@/hooks/use-issues-list"
import { useSkillsAgents, useSkillsCrews, useSkillsList } from "@/hooks/use-skills"
import { useRunExecutions } from "@/hooks/use-run-executions"

// A 200 without a list is a failed read: each of these feeds a page that says
// there is nothing when the list is empty and shows an error when it failed.

const answer = vi.hoisted(() => ({ body: {} as unknown, gaps: {} as unknown }))
vi.mock("@/lib/api-fetch", async (original) => ({
  ...(await original<typeof import("@/lib/api-fetch")>()),
  apiFetch: vi.fn(async (url: string) => new Response(JSON.stringify(url.includes("/credential-readiness") ? answer.gaps : answer.body))),
}))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {}, useRealtimeEventSafe: () => {}, useRealtimeChannelSafe: () => {} }))
vi.mock("@/hooks/use-auth", async (original) => ({ ...(await original<typeof import("@/hooks/use-auth")>()), useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "human" } } }) }))

const from = new Date("2026-12-01T00:00:00Z"), to = new Date("2026-12-08T00:00:00Z")
const catalog = new URLSearchParams()
type Read = { error?: unknown }
const READS: [name: string, use: () => Read, key: string | null][] = [
  ["inbox", () => useInbox("ws", "active"), "rows"],
  ["complete inbox", () => useInbox("ws", "all", { loadAll: true }), "rows"],
  ["inbox pages", () => useInboxPages("ws", { space: "history" }), "rows"],
  ["scheduled starts", () => usePendingStarts("ws"), null],
  ["preferences", () => useAgentPreferences("ws", "human", "agent").entries, "preferences"],
  ["deliveries", () => useNotificationDeliveries("ws"), "deliveries"],
  ["notification channels", () => useNotificationChannels("ws"), "channels"],
  ["notification prefs", () => useNotificationPrefs("ws"), "cells"],
  ["routines", () => usePipelines("ws"), null],
  ["schedules", () => usePipelineSchedules("ws"), null],
  ["routine webhooks", () => usePipelineWebhooks("ws"), null],
  ["run steps", () => useRunExecutions("ws", "run", false), "rows"],
  ["calendar", () => useCalendarEvents("ws", from, to), "events"],
  ["public links", () => usePagePublicLinks("ws", "page"), "tokens"],
  ["page webhooks", () => usePageWebhooks("ws", "page"), "webhooks"],
  ["pages", () => usePages("ws"), "pages"],
  ["page catalog", () => usePageCatalogWindow("ws", catalog, 0, 20), "pages"],
  ["folders", () => usePageFolders("ws"), "folders"],
  ["grants", () => usePageGrants("ws", "page"), "grants"],
  ["versions", () => usePageVersions("ws", "page"), "versions"],
  ["issues", () => useIssuesList("ws"), null],
  ["skills", () => useSkillsList("ws"), null],
  ["agents a skill can go to", () => useSkillsAgents("ws"), null],
  ["crews of the skills", () => useSkillsCrews("ws"), null],
  ["paged list", () => usePagedList({ url: "/api/v1/agents" }), "data"],
]

const settle = () => new Promise((resolve) => setTimeout(resolve, 20))
function read<T>(use: () => T) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return renderHook(use, { wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> }).result
}

beforeEach(() => { answer.body = {} })
afterEach(cleanup)

// Their endpoints answer with a bare list, though an older one wrapped it.
const BARE_TOO = new Set(["pages", "page catalog", "paged list"])

describe.each(READS)("%s", (name, use, key) => {
  it("reports an answer without a list as an error", async () => {
    const result = read(use)
    await waitFor(() => expect(result.current.error).toBeTruthy())
  })
  it.runIf(key && !BARE_TOO.has(name))("reports a bare null as an error: the list sits under a key", async () => {
    answer.body = null
    const result = read(use)
    await waitFor(() => expect(result.current.error).toBeTruthy())
  })
  it.each([[[]], [null]])("takes %j as an answer", async (list) => {
    answer.body = key ? { [key]: list } : list
    const result = read(use)
    await waitFor(settle)
    expect(result.current.error).toBeFalsy()
  })
})

it("tools and channels of an agent: an answer without a list is an error", async () => {
  const result = read(() => useAgentReach("ws", "agent"))
  await waitFor(() => expect(result.current.error).toBe("Some tools or channels could not be loaded."))
})

it.each([[{}, 0], [null, 0], [{ gaps: null }, 1], [{ gaps: [] }, 1]])("credential readiness answered %j: crews checked %i", async (gaps, checked) => {
  answer.body = [{ id: "crew", name: "Crew" }]
  answer.gaps = gaps
  const result = read(() => useCredentialReadiness("ws"))
  await waitFor(() => expect(result.current.loading).toBe(false))
  expect(result.current.crewsById).toHaveProperty("crew")
  expect(result.current.crewsChecked).toBe(checked)
})
