import { render } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import type { ConnectionRow } from "../connection-model"
import { ChannelMark, channelReason, channelTone } from "../channels-space"
import { accountReason, accountTone } from "../tools-space"
import { triggerTone } from "../triggers-space"
import type { AccountRow } from "../tools-model"
import type { TriggerRow } from "../triggers-model"

const row = (o: Partial<ConnectionRow> = {}): ConnectionRow => ({
  id: "c", kind: "webhook", name: "example.com/hook", detail: "", provider: "webhook", providerLabel: "Webhook", scope: "workspace",
  enabled: true, categories: [], status: "never_used", sent24h: null, lastDelivery: null, source: "channel", readOnly: false, ...o,
})

describe("Harbor 4 Integrations rows", () => {
  it("a webhook or email mark is a neutral glyph at every size, never a coloured tile", () => {
    for (const size of [16, 24, 52] as const) {
      for (const provider of ["webhook", "email"]) {
        const { container, unmount } = render(<ChannelMark row={row({ provider })} size={size} />)
        const styled = [...container.querySelectorAll<HTMLElement>("[style]")].filter((e) => /color|background/.test(e.getAttribute("style") ?? ""))
        expect(styled, `${provider} ${size}`).toEqual([])
        unmount()
      }
    }
  })

  it("the dot carries the state: failing is a problem, delivering is fine, the rest are quiet", () => {
    expect(channelTone(row({ status: "failing" }))).toBe("bad")
    expect(channelTone(row({ status: "delivering" }))).toBe("good")
    expect(channelTone(row({ status: "disabled", enabled: false }))).toBe("neutral")
    expect(channelReason(row({ status: "failing" }))).toBe("Last delivery failed")
    expect(channelReason(row({ status: "disabled", enabled: false }))).toBe("Paused · not sending")
  })

  it("a signed-out app is a problem, an unused one is quiet", () => {
    const base = { account: { id: "ca", user_id: "u", status: "ACTIVE", toolkit: { slug: "github" } }, slug: "github" }
    const out: AccountRow = { ...base, agents: [], signedOut: true }
    const idle: AccountRow = { ...base, agents: [], signedOut: false }
    const used: AccountRow = { ...base, agents: [{ agent: { id: "a", name: "Scout" } as AccountRow["agents"][number]["agent"], mode: "full" }], signedOut: false }
    expect([accountTone(out), accountTone(idle), accountTone(used)]).toEqual(["bad", "neutral", "good"])
    expect(accountReason(out)).toMatch(/Signed out/)
    expect(accountReason(idle)).toBe("Not given to any agent")
    expect(accountReason(used)).toBe("1 agent")
  })

  it("an off trigger is quiet even when its last call failed", () => {
    const t = (o: Partial<TriggerRow>) => ({ id: "t", name: "t", kind: "routine", target: { id: "r", slug: "r", name: "R", kind: "routine" }, checks: "", enabled: true, failing: false, calls: 0, last: null, ...o }) as TriggerRow
    expect(triggerTone(t({ enabled: false, failing: true }))).toBe("neutral")
    expect(triggerTone(t({ failing: true }))).toBe("bad")
    expect(triggerTone(t({}))).toBe("good")
  })
})
