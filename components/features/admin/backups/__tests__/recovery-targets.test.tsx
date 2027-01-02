import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"

// The server restores a workspace or crew archive only into the workspace it was
// made of, so the wizard offers nothing else: every other way would end in a
// refusal. The result is the server's verdict, and a restore that leaves crew
// files to add ends with what is left to finish, not with "Restore finished".

const h = vi.hoisted(() => ({ api: vi.fn(), runs: [] as unknown[], toast: { success: vi.fn(), error: vi.fn(), message: vi.fn(), info: vi.fn() } }))
vi.mock("sonner", () => ({ toast: h.toast }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => h.api(...a) }))
vi.mock("../use-backup-runs", async (orig) => ({
  ...(await orig<typeof import("../use-backup-runs")>()),
  useBackupRuns: () => ({ data: h.runs, status: "ready", source: "runs", reload: vi.fn() }),
}))
vi.mock("../use-backup-settings", () => ({
  useVaultKeys: () => ({ data: null }),
  useBackupSettings: () => ({ status: "unavailable", data: null }),
  useDestinations: () => ({ status: "ready", data: [] }),
  saveBackupSettings: vi.fn(),
}))
vi.mock("next/link", () => ({ default: ({ href, children }: { href: string; children: React.ReactNode }) => <a href={href}>{children}</a> }))

import { BackupsRecovery, RestoreWizard } from "../backups-recovery"
import type { SectionCtx } from "../backups-scope"
import type { BackupRun } from "../backups-model"

const json = (b: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(b), { status }))
const run = (over: Partial<BackupRun>): BackupRun => ({
  id: "r1", plan_id: null, plan_name: null, trigger: "manual", note: null, scope: "workspaces", workspace_id: "ws-b", workspace_name: "B",
  kind: "full", status: "done", phases: [], bundle_path: "/b.tar.zst", size_bytes: 1, incomplete: [], started_at: "2026-09-30T00:00:00Z",
  ended_at: null, proof_level: 0, pinned: false, recipients: [], format_version: 3, restorable: null, ...over,
})
const ctx = (over: Partial<SectionCtx> = {}): SectionCtx => ({
  scope: "workspaces", selected: new Set(["ws-b"]), workspaces: [], currentWorkspaceId: "ws-a", demo: false, go: vi.fn(),
  focusRun: null, focusPath: "/b.tar.zst", backUpNow: vi.fn(), newPlanSignal: 0, ...over,
})
const targets = () => screen.getAllByRole("radio").map((r) => r.getAttribute("aria-label") ?? r.textContent)

beforeEach(() => {
  h.api.mockReset()
  h.api.mockImplementation(() => Promise.resolve(new Response("404 page not found", { status: 404 })))
})
afterEach(cleanup)

describe("targets follow the archive", () => {
  it.each(["full", "custom"] as const)("a %s workspace archive goes only where it was made", (kind) => {
    h.runs = [run({ kind })]
    render(<RestoreWizard ctx={ctx()} />)
    expect(targets()).toEqual(["The workspace it was made of"])
    expect(screen.getByText("Going back, a deleted workspace or another server")).toBeInTheDocument()
  })

  it("a crew archive goes back as that crew, never as a workspace", () => {
    h.runs = [run({ legacy: true, workspace_name: "B · crew" })]
    render(<RestoreWizard ctx={ctx()} />)
    expect(targets()).toEqual(["The crew where it was"])
  })

  it("an instance archive restores offline or as an isolated drill", () => {
    h.runs = [run({ scope: "instance", workspace_id: null, workspace_name: null })]
    render(<RestoreWizard ctx={ctx({ scope: "instance" })} />)
    expect(targets()).toEqual(["Empty server", "Isolated instance"])
  })
})

describe("the result is the server's", () => {
  async function restoreHere(body: Record<string, unknown>) {
    h.runs = [run({})]
    h.api.mockImplementation((url: string, init?: RequestInit) => {
      if (url.endsWith("/restore/checks")) return Promise.resolve(new Response("404 page not found", { status: 404 }))
      const b = JSON.parse(String(init?.body ?? "{}"))
      if (b.files_only) return json({ result: "ok" })
      return json(b.dry_run ? { result: "ok", dry_run: true } : body)
    })
    render(<RestoreWizard ctx={ctx()} />)
    fireEvent.click(screen.getByRole("button", { name: "Next" }))
    fireEvent.change(screen.getByLabelText("AGE identity"), { target: { value: "AGE-SECRET-KEY-1TEST" } })
    fireEvent.click(screen.getByRole("button", { name: "Run the checks" }))
    fireEvent.click(await screen.findByRole("button", { name: "Run the dry run" }))
    fireEvent.click(await screen.findByRole("button", { name: "Restore…" }))
    const dialog = await screen.findByTestId("confirm-dialog")
    // A workspace restore holds nothing; only the offline instance one does.
    expect(dialog).not.toHaveTextContent(/stay held/)
    fireEvent.click(within(dialog).getByRole("button", { name: "Restore" }))
  }

  it("a restore with crew files left says what is left to finish", async () => {
    await restoreHere({ result: "partial", attachments_missing: 2, dropped_crew_filesystems: ["ops"], restored_workspace_id: "ws-b" })
    expect(await screen.findByText("Data restored · environments still to finish")).toBeInTheDocument()
    expect(screen.getByText("partial")).toBeInTheDocument()
    expect(screen.getByText("2 attachment files missing")).toBeInTheDocument()
    expect(screen.getByText("Start each crew once")).toBeInTheDocument()
  })

  it("Bring back crew files sends files_only for the restored workspace", async () => {
    await restoreHere({ result: "partial", dropped_crew_filesystems: ["ops"], restored_workspace_id: "ws-b" })
    fireEvent.click(await screen.findByRole("button", { name: "Bring back crew files" }))
    await waitFor(() => expect(h.api.mock.calls.some(([u, i]) => String(u).includes("workspace_id=ws-b") && JSON.parse(String((i as RequestInit).body)).files_only)).toBe(true))
    const call = h.api.mock.calls.find(([u, i]) => String(u).includes("workspace_id=ws-b") && JSON.parse(String((i as RequestInit).body)).files_only)
    expect(JSON.parse(String((call![1] as RequestInit).body))).toMatchObject({ path: "/b.tar.zst", files_only: true, identity: "AGE-SECRET-KEY-1TEST" })
  })

  it("a clean restore with nothing left reads as finished", async () => {
    await restoreHere({ result: "ok", restored_workspace_id: "ws-b" })
    expect(await screen.findByText("Restore finished")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Bring back crew files" })).toBeNull()
  })
})

describe("people in the archive who match accounts here", () => {
  it("are listed before the restore, and confirmed with the code of the dry run", async () => {
    h.runs = [run({})]
    h.api.mockImplementation((url: string, init?: RequestInit) => {
      if (url.endsWith("/restore/checks")) return Promise.resolve(new Response("404 page not found", { status: 404 }))
      return json(JSON.parse(String(init?.body ?? "{}")).dry_run
        ? { result: "ok", confirm_people: "code-1", people_to_confirm: [{ bundle_id: "u-old", bundle_email: "ann@example.com", server_id: "u-new", server_email: "ann@example.com", roles: ["ADMIN"] }] }
        : { result: "ok" })
    })
    render(<RestoreWizard ctx={ctx()} />)
    fireEvent.click(screen.getByRole("button", { name: "Next" }))
    fireEvent.change(screen.getByLabelText("AGE identity"), { target: { value: "AGE-SECRET-KEY-1TEST" } })
    fireEvent.click(screen.getByRole("button", { name: "Run the checks" }))
    fireEvent.click(await screen.findByRole("button", { name: "Run the dry run" }))
    expect(await screen.findByText("Are these the same people?")).toBeInTheDocument()
    expect(screen.getByText("ann@example.com (u-old) in the backup")).toBeInTheDocument()
    expect(screen.getByText("ann@example.com (u-new) here")).toBeInTheDocument()
    expect(screen.getByText("Not restored: ADMIN")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Restore…" }))
    const dialog = await screen.findByTestId("confirm-dialog")
    expect(dialog).toHaveTextContent("the 1 listed people are the same as the accounts here")
    fireEvent.click(within(dialog).getByRole("button", { name: "Restore" }))
    await screen.findByText("Restore finished")
    const sent = h.api.mock.calls.map(([, i]) => JSON.parse(String((i as RequestInit)?.body ?? "{}")))
    expect(sent.filter((b) => b.dry_run === true).every((b) => b.confirm_people === undefined)).toBe(true)
    expect(sent.find((b) => b.dry_run === false)).toMatchObject({ confirm_people: "code-1" })
  })
})

describe("on the nested page", () => {
  it("the side panel picks the tab; the page draws no tabs of its own", async () => {
    h.api.mockImplementation((url: string) => String(url).includes("/restores") ? json([]) : Promise.resolve(new Response("{}", { status: 404 })))
    render(<BackupsRecovery ctx={ctx({ inDrill: true, recoveryView: "history" })} />)
    expect(screen.queryByRole("group", { name: "Restore" })).toBeNull()
    expect(await screen.findByText("No restore yet.")).toBeInTheDocument()
  })
})
