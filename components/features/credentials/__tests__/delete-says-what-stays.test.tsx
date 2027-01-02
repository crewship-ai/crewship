import { expect, it, vi } from "vitest"
import { fireEvent, render, screen, within } from "@testing-library/react"

import { BulkDeleteDialog } from "../bulk-actions"
import { SecretSettings } from "../secret-settings"
import { SecretValueHistory } from "../secret-value-history"

const rotation = { id: "r1", grace_seconds: 86400, rotated_at: "2026-10-16T07:55:00Z", expires_at: "2099-10-17T07:55:00Z", rotated_by: "u1", status: "ACTIVE" }
vi.mock("@/lib/api-fetch", () => ({ apiFetch: async (url: string) => ({ ok: true, status: 200, json: async () => (url.includes("/rotations") ? [rotation] : { routines: [] }) }) }))
vi.mock("../brand-picker", () => ({ BrandPicker: () => null }))

const secret = {
  id: "c1", name: "Deploy key", description: "", type: "SECRET", provider: "NONE", scope: "WORKSPACE",
  tags: [], token_expires_at: null, username: null, created_at: "2026-01-01T00:00:00Z", agent_names: [],
}
const many = (n: number) => (
  <BulkDeleteDialog open onOpenChange={() => {}} workspaceId="ws" onDone={() => {}}
    targets={[secret, { ...secret, id: "c2", name: "Old key" }].slice(0, n)} />
)

it.each([
  ["one secret in its settings", null],
  ["one selected secret", many(1)],
  ["several selected secrets", many(2)],
])("deleting %s names older backups and revoking at the service", async (_what, dialog) => {
  render(dialog ?? (
    <SecretSettings workspaceId="ws" credential={secret} isLogin={false} canUpdate canDelete crewsById={{}} knownTags={[]}
      fields={[]} onRefresh={() => {}} onDeleted={() => {}} dependents={null} />
  ))
  if (!dialog) fireEvent.click(screen.getByRole("button", { name: /^Delete/ }))
  const asked = within(await screen.findByRole("alertdialog"))
  expect(asked.getByText(/^Older backups and upgrade snapshots may still contain the values?\. If (it|they) leaked, revoke (it|them) at the issuing service\.$/)).toBeInTheDocument()
  expect(asked.queryByText(/for good/)).not.toBeInTheDocument()
})

it("ending the grace period early says the same about the old value", async () => {
  render(<SecretValueHistory workspaceId="ws" credentialId="c1" canRotate onReplace={() => {}} />)
  fireEvent.click(await screen.findByRole("button", { name: "End grace early" }))
  const asked = within(await screen.findByRole("alertdialog"))
  expect(asked.getByText("Older backups and upgrade snapshots may still contain the old value. If it leaked, revoke it at the issuing service.")).toBeInTheDocument()
  expect(asked.getByText("Runs still using the old value may fail on their next request.")).toBeInTheDocument()
  expect(asked.queryByText(/stops working at once/)).not.toBeInTheDocument()
})
