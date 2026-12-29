import { expect, type APIRequestContext, type Page } from "@playwright/test"
import * as N from "../acceptance/prd/outage-lostack/native"

/** Turns version history on for the gate's workspace. No release defines the flag, so it is off until somebody does. */
export async function enableHistory(api: APIRequestContext, workspace: string) {
  const query = `workspace_id=${encodeURIComponent(workspace)}`
  const key = "craft_version_history"
  const defined = await api.post(`/api/v1/feature-flags?${query}`, { data: { key, description: "Version history of Craft documents", enabled: false } })
  expect([201, 409], `define ${key}: ${await defined.text()}`).toContain(defined.status())
  const on = await api.put(`/api/v1/feature-flags/${key}/override?${query}`, { data: { enabled: true } })
  expect(on.status(), `turn ${key} on: ${await on.text()}`).toBe(200)
}

/** In the open editor, restores `target` from the History panel. Returns the new version, which the editor then shows. */
export async function restoreFromHistory(api: APIRequestContext, page: Page, ref: N.NativeRef, format: "dxf" | "figcraft" | "pdf", target: { version: string; raw: Buffer }) {
  const before = await N.readDocument(api, ref, format)
  // Craft puts History on the version button once the editor has shown the saved head.
  await page.getByRole("button", { name: `v${before.version}, latest. Version history`, exact: true }).click({ timeout: 60_000 })
  const history = page.getByRole("region", { name: "Version history" })
  const row = history.getByRole("listitem").filter({ has: page.getByRole("button", { name: `Download version ${target.version}`, exact: true }) })
  await row.getByRole("button", { name: "Restore", exact: true }).click()
  await row.getByRole("button", { name: "Restore as a new version", exact: true }).click()
  const version = String(BigInt(before.version) + 1n)
  await expect(page.getByTestId("file-craft-editor"), "the editor shows the restored version").toHaveAttribute("data-shown-version", version, { timeout: 60_000 })
  const restored = await N.readDocument(api, ref, format)
  expect(restored.version, "a restore adds one version").toBe(version)
  expect(restored.raw.equals(target.raw), `the document is version ${target.version} again, byte for byte`).toBe(true)
  return restored
}
