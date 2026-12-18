import { afterEach, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { apiFetch } from "@/lib/api-fetch"
import { DiagnosticsCard } from "../diagnostics-card"

vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn() }))
const fetcher = vi.mocked(apiFetch)
const url = "/api/v1/admin/instance/diagnostics"
const off = { configured: true, consent: "reconfirm", active: false }

afterEach(() => {
  vi.restoreAllMocks()
  fetcher.mockReset()
})

it("requires an explicit action to enable or revoke customer-only reporting", async () => {
  fetcher.mockResolvedValueOnce(Response.json(off))
    .mockResolvedValueOnce(Response.json({ configured: true, consent: "confirmed", active: true }))
    .mockResolvedValueOnce(Response.json({ configured: true, consent: "off", active: false }))
  render(<DiagnosticsCard />)
  await screen.findByText(/Legacy consent/)
  expect(fetcher).toHaveBeenCalledTimes(1)
  fireEvent.click(screen.getByText("Enable server reports"))
  await screen.findByText(/Reporting active/)
  expect(fetcher).toHaveBeenCalledWith(url, expect.objectContaining({ method: "PUT", body: '{"enabled":true}' }))
  fireEvent.click(screen.getByText("Disable server reports"))
  await screen.findByText(/Consent off/)
  expect(fetcher).toHaveBeenCalledWith(url, expect.objectContaining({ method: "PUT", body: '{"enabled":false}' }))
})

it("downloads exactly the visible snapshot without another request", async () => {
  const preview = '{\n  "schema": 1\n}\n'
  fetcher.mockResolvedValueOnce(Response.json({ ...off, configured: false }))
    .mockResolvedValueOnce(Response.json({ preview }))
  const create = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:test")
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
  render(<DiagnosticsCard />)
  expect(screen.queryByText("Download preview")).toBeNull()
  expect(await screen.findByText("Enable server reports")).toBeDisabled()
  fireEvent.click(screen.getByText("Preview JSON"))
  const button = await screen.findByText("Download preview")
  expect(screen.getByLabelText("Support file preview").textContent).toBe(preview)
  fireEvent.click(button)
  expect(click).toHaveBeenCalledOnce()
  expect(await (create.mock.calls[0][0] as Blob).text()).toBe(preview)
  expect(fetcher).toHaveBeenCalledTimes(2)
})

it("never displays a failed read as disabled", async () => {
  fetcher.mockResolvedValueOnce(new Response("", { status: 403 }))
  render(<DiagnosticsCard />)
  await waitFor(() => expect(screen.getByRole("alert")).toBeInTheDocument())
  expect(screen.getByText("Preview JSON")).toBeDisabled()
  expect(screen.queryByText("Enable server reports")).toBeNull()
})
