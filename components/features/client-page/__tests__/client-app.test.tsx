import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

vi.mock("@/components/features/chat/files/pdf-canvas", () => ({ PdfCanvas: ({ bytes, assets }: { bytes: Uint8Array; assets: string }) => <p data-testid="pdf" data-assets={assets}>{new TextDecoder().decode(bytes)}</p> }))

import type { ClientAppInfo } from "../api"
import ClientApp from "../client-app"
import { ClientSession } from "../session"

const digest = (letter: string) => letter.repeat(64)
const approved = { path: "drawings/plan.dxf", sha256: digest("c"), size: 9, pages: 1, missing: { image: 1 }, unchecked_dimensions: 3, url: "/given/plan-pdf" }
const DXF = { path: "drawings/plan.dxf", sha256: digest("d"), size: 2048, media_type: "application/octet-stream", inline: false, url: "/given/plan" }
const APP = JSON.stringify({ schema_version: 1, title: "Zahrada", lang: "cs", screens: [{ id: "s", title: "S", blocks: [
  { id: "plan", type: "drawing", title: "Půdorys", file: DXF.path },
  { id: "diary", type: "cards", source: { collection: "diary" }, fields: { title: "title" }, photos: true },
] }] })
const info = (drawing?: typeof approved, original = true): ClientAppInfo => ({
  name: "Zahrada", shared_by: "Acme", release: 1, version: 1, forms: [], viewer: { kind: "client", name: "Jana", can_answer: true }, expires_at: "2027-01-21T00:00:00Z",
  files: [{ path: "app.json", content: APP, media_type: "application/json" }, { path: "dashboard.json", content: `{"schema_version":1,"collections":["diary"]}`, media_type: "application/json" }],
  attachments: original ? [DXF] : [], drawings: drawing ? [drawing] : [],
})
const copy = (letter: string) => ({ sha256: digest(letter), width: 4, height: 3, url: `/given/photo-${letter}` })
const photos = [{ alt: "Dvě břízy", media_type: "image/jpeg", large: copy("a"), small: copy("b") }]
const asked = () => vi.mocked(fetch).mock.calls.map(([url]) => String(url))
let missing = ""

function open(drawing?: typeof approved, original?: boolean) {
  const session = new ClientSession("c1", info(drawing, original), vi.fn())
  render(<ClientApp session={session} onSignOut={() => {}} />)
}
beforeEach(() => {
  missing = ""
  vi.stubGlobal("IntersectionObserver", undefined)
  vi.stubGlobal("matchMedia", vi.fn(() => ({ matches: false, addEventListener: () => {}, removeEventListener: () => {} })))
  vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: vi.fn(() => "blob:photo"), revokeObjectURL: vi.fn() }))
  vi.stubGlobal("fetch", vi.fn(async (url: string) => url === missing ? new Response("{}", { status: 404 }) : new Response(url.endsWith("/data")
    ? JSON.stringify({ release: 1, collections: [{ collection: "diary", documents: [{ id: "#1", value: { title: "Výsadba" }, photos }] }] }) : `bytes of ${url}`)))
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })

it("opens the approved PDF of a drawing from the address in the answer", async () => {
  open(approved)
  fireEvent.click(await screen.findByRole("button", { name: /Otevřít výkres/ }))
  expect(await screen.findByTestId("pdf")).toHaveTextContent("bytes of /given/plan-pdf")
  expect(screen.getByTestId("pdf")).toHaveAttribute("data-assets", "/c/pdfjs/")
  expect(screen.getByText("V náhledu chybí: vložené obrázky (1).")).toBeInTheDocument()
  expect(screen.getByText("Počet kót, u kterých nešlo ověřit číslo: 3. Nechte si je potvrdit.")).toBeInTheDocument()
  expect(asked().filter(url => !url.startsWith("/given/") && !url.startsWith("/api/v1/client/c1/"))).toEqual([])
})

it("offers only the file when the owner approved no PDF", async () => {
  open()
  expect(await screen.findByText("Výkres tu zatím nejde zobrazit. Soubor pro CAD si můžete stáhnout.")).toBeInTheDocument()
  const link = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
  fireEvent.click(screen.getByRole("button", { name: "Stáhnout soubor pro CAD (DXF)" }))
  await waitFor(() => expect(link).toHaveBeenCalledTimes(1))
  expect(asked()).toContain("/given/plan")
  link.mockRestore()
})

it("shows the approved PDF without the file the owner keeps back", async () => {
  open(approved, false)
  fireEvent.click(await screen.findByRole("button", { name: /Otevřít výkres/ }))
  expect(await screen.findByTestId("pdf")).toHaveTextContent("bytes of /given/plan-pdf")
  expect(screen.queryByText("Stáhnout soubor pro CAD (DXF)")).toBeNull()
})

it("says only that a drawing is not there yet when the owner gave neither", async () => {
  open(undefined, false)
  expect(await screen.findByText("Tento výkres tu zatím není k dispozici.")).toBeInTheDocument()
  expect(screen.queryByText("Stáhnout soubor pro CAD (DXF)")).toBeNull()
  expect(document.querySelector(".app-problem")).toBeNull()
})

it("shows photos with no way to change what others see", async () => {
  open(approved)
  fireEvent.click(await screen.findByRole("button", { name: "Zvětšit: Dvě břízy" }))
  expect(asked()).toContain("/given/photo-b")
  expect(await screen.findByRole("dialog", { name: "Výsadba" })).toBeInTheDocument()
  await waitFor(() => expect(asked()).toContain("/given/photo-a"))
  expect(document.body.textContent).not.toMatch(/klientovi|Klient|Vyměnit/)
})

it("reads the rows again when a photo is gone", async () => {
  missing = "/given/photo-b"
  open(approved)
  expect(await screen.findByText("Fotku se nepodařilo načíst.")).toBeInTheDocument()
  await waitFor(() => expect(asked().filter(url => url.endsWith("/data"))).toHaveLength(2))
  expect(asked().filter(url => url === missing)).toHaveLength(1)
})
