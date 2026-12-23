import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: request }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data", () => ({ useArtifactDashboardData: () => ({ collections: [], pending: false }) }))
vi.mock("@/components/features/chat/files/file-preview", () => ({ FilePreview: ({ url, name }: { url: string; name: string }) => <p data-testid="preview">{name} {url}</p> }))

import { checkApp } from "@/lib/pages/app-kit/check"
import AppKitView from "../app-kit-view"

const PLAN = { path: "drawings/plan.dxf", sha256: "a".repeat(64), size: 2048, media_type: "application/octet-stream", inline: false }
const PDF = "b".repeat(64)
const answer = (body: object, status = 200) => new Response(JSON.stringify({ version: 3, path: PLAN.path, ...body }), { status, headers: { "content-type": "application/json" } })
const ready = { state: "ready", pdf: { sha256: PDF, size: 10, pages: 1 } }

function open({ mayChange = false, files = [PLAN] } = {}) {
  const block = { id: "plan", type: "drawing", title: "Půdorys", file: PLAN.path }
  const sources = [{ path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "T", lang: "cs", screens: [{ id: "s", title: "S", blocks: [block] }] }) }]
  return render(<QueryClientProvider client={new QueryClient()}>
    <AppKitView check={checkApp(sources)} pageId="p1" files={sources} screen="" onScreen={() => {}} access={{ forms: "closed", remove: mayChange }} source={{ workspaceId: "w", slug: "@p1", version: 3, files }} />
  </QueryClientProvider>)
}

beforeEach(() => { request.mockReset() })
afterEach(() => { cleanup(); vi.useRealTimers() })

it("opens the PDF of the drawing and says what it lacks", async () => {
  request.mockResolvedValue(answer({ ...ready, missing: { image: 2, news: 1, solid: 0 }, unchecked_dimensions: 4 }))
  open()
  fireEvent.click(await screen.findByRole("button", { name: /Otevřít výkres/ }))
  const shown = await screen.findByTestId("preview")
  expect(shown).toHaveTextContent(`plan.pdf /api/v1/pages/%40p1/artifact/drawing?workspace_id=w&version=3&path=drawings%2Fplan.dxf&pdf=${PDF}`)
  expect(screen.getByText("V náhledu chybí: vložené obrázky (2), jiné prvky (1).")).toBeInTheDocument()
  expect(screen.getByText("Toto je náhled. Než podle něj začnete stavět nebo objednávat, nechte si rozměry potvrdit.")).toBeInTheDocument()
  // Only a person who may change the App is asked to compare the numbers in a CAD.
  expect(screen.getByText("Počet kót, u kterých nešlo ověřit číslo: 4. Nechte si je potvrdit.")).toBeInTheDocument()
  expect(screen.queryByText(/v CADu/)).toBeNull()
})

it("asks who may change the App to compare numbers nobody could check", async () => {
  request.mockResolvedValue(answer({ ...ready, unchecked_dimensions: 4 }))
  open({ mayChange: true })
  expect(await screen.findByText(/nešlo ověřit číslo: 4\. Než verzi nasdílíte/)).toBeInTheDocument()
})

it("asks again while the PDF is being made", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  request.mockResolvedValueOnce(answer({ state: "pending", retry_after_ms: 2000 })).mockResolvedValue(answer(ready))
  open()
  expect(await screen.findByText("Připravuje se náhled výkresu.")).toBeInTheDocument()
  await vi.advanceTimersByTimeAsync(4000)
  expect(await screen.findByRole("button", { name: /Otevřít výkres/ })).toBeInTheDocument()
  await vi.advanceTimersByTimeAsync(60_000)
  expect(request).toHaveBeenCalledTimes(2)
})

const wrong = { state: "refused", reason: "dimension", dimensions: [{ kind: "radius", value: "15", layer: "KOTY" }] }
it("tells who may change the App which dimension is wrong and what to do", async () => {
  request.mockResolvedValue(answer(wrong))
  open({ mayChange: true })
  expect(await screen.findByText(/Přiložte PDF ze svého CADu.* Kóty: poloměr 15 \(vrstva KOTY\)\.$/)).toBeInTheDocument()
})

it("says that the server is why, and shows the drawing once it is made", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  request.mockResolvedValueOnce(answer({ state: "refused", reason: "server" })).mockResolvedValue(answer(ready))
  open({ mayChange: true })
  expect(await screen.findByText(/^Server teď nedokáže výkresy připravit\./)).toBeInTheDocument()
  await vi.advanceTimersByTimeAsync(4000)
  expect(await screen.findByRole("button", { name: /Otevřít výkres/ })).toBeInTheDocument()
})

it.each([["a refused drawing", answer(wrong)], ["a server without CAD", answer({ state: "unavailable" })], ["an unknown answer", answer({ state: "new" })]])("gives a reader the original of %s and no reason", async (_, response) => {
  request.mockImplementation(async () => response.clone())
  open()
  expect(await screen.findByText("Výkres tu zatím nejde zobrazit. Soubor pro CAD si můžete stáhnout.", undefined, { timeout: 4000 })).toBeInTheDocument()
  expect(document.querySelector(".app-problem")).toBeNull()
  request.mockResolvedValue(new Response("0"))
  const link = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
  vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: vi.fn(() => "blob:dxf"), revokeObjectURL: vi.fn() }))
  fireEvent.click(screen.getByRole("button", { name: "Stáhnout soubor pro CAD (DXF)" }))
  await waitFor(() => expect(link).toHaveBeenCalledTimes(1))
  expect(request.mock.lastCall![0]).toBe(`/api/v1/pages/%40p1/artifact/files/${PLAN.sha256}?workspace_id=w&version=3`)
  link.mockRestore(); vi.unstubAllGlobals()
})

it("asks for nothing when the file is not attached", async () => {
  open({ files: [] })
  expect(await screen.findByText("Tento výkres tu zatím není k dispozici.")).toBeInTheDocument()
  expect(screen.queryByRole("button")).toBeNull()
  expect(request).not.toHaveBeenCalled()
})
