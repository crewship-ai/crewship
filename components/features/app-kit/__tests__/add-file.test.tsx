import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { checkApp } from "@/lib/pages/app-kit/check"
import { titleOf } from "@/lib/pages/app-kit/file-places"
import { PhotoQueue } from "@/lib/pages/app-kit/photo-queue"
import { useAddFile } from "../add-file"
import { AppFrame } from "../app-frame"
import type { AppKitSharing, AppSource } from "../context"
import { memberActions } from "../member-source"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: request }))

const answer = (status: number, body: object) => new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } })
const changed = vi.fn(), onScreen = vi.fn()
const heading = (id: string) => ({ id, type: "heading", text: id, level: 1 })
const file = (id: string) => ({ id, type: "file", title: id, file: `docs/${id}.pdf` })
const page = (id: string, ...blocks: object[]) => ({ id, title: `Obrazovka ${id}`, blocks })
const DOCUMENTS = [page("home", heading("top"), file("offer"), heading("end")), page("next", heading("other"))]
const PLAIN = [page("home", heading("top")), page("next", heading("other"))]

const client = new QueryClient()
interface Options { screens?: object[]; at?: string; mayChange?: boolean; version?: number; sharing?: AppKitSharing }
function Page({ screens = DOCUMENTS, at = "home", mayChange = true, version = 3, sharing }: Options) {
  const { app } = checkApp([{ path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "T", lang: "cs", screens }) }])
  const source = {
    place: "me/p1", version, edition: "", files: [], data: { state: "unavailable" }, viewer: null, answers: null,
    actions: memberActions({ user: "me", workspaceId: "w", pageId: "p1", version }, "@p1", async () => {}, new PhotoQueue(async photo => photo)),
  } as unknown as AppSource
  const shared = { app: app!, source, screen: at, onScreen, access: { forms: "open", remove: mayChange } as const, onChanged: changed, sharing }
  return <QueryClientProvider client={client}><AppFrame {...shared} adding={useAddFile(shared)} /></QueryClientProvider>
}
const button = (name: string) => screen.queryByRole("button", { name })
const choose = (name = "Nabídka_2027.pdf") => fireEvent.change(document.querySelector("input[type=file]")!, { target: { files: [new File(["%PDF-1.7"], name)] } })
const sent = (call = 0) => JSON.parse(request.mock.calls[call][1].body.get("change"))

beforeEach(() => { request.mockReset(); changed.mockReset(); onScreen.mockReset() })
afterEach(cleanup)

it("sits behind the last document of a screen", () => {
  render(<Page />)
  expect(button("Přidat soubor")!.closest("[data-app-block]")).toHaveAttribute("id", "app-offer")
  // The document of the block itself is missing here, and that is another button.
  expect(button("Doplnit chybějící soubor")).toBeInTheDocument()
  expect(screen.queryByRole("alert")).toBeNull()
  expect(screen.queryByRole("status")).toBeNull()
})

it("finds a document inside columns, sections and tabs", () => {
  render(<Page screens={[page("home", { id: "cols", type: "columns", columns: [{ blocks: [file("left")] }, { blocks: [{ id: "box", type: "section", blocks: [file("inner")] }] }] }, heading("end"))]} />)
  expect(button("Přidat soubor")!.closest("[data-app-block]")).toHaveAttribute("id", "app-inner")
})

it("is only on screens with documents, or at the end of an App that has none", () => {
  const { rerender } = render(<Page at="next" />)
  expect(button("Přidat soubor")).toBeNull()
  rerender(<Page screens={PLAIN} />)
  expect(button("Přidat soubor")).toBeNull()
  rerender(<Page screens={PLAIN} at="next" />)
  expect(button("Přidat soubor")).toBeInTheDocument()
  choose()
  expect(screen.getByText(/novou obrazovku Dokumenty/)).toBeInTheDocument()
})

it("is not there for readers", () => {
  render(<Page mayChange={false} />)
  expect(button("Přidat soubor")).toBeNull()
  expect(document.querySelector("input[type=file]")).toBeNull()
})

it("sends the file, its name and its place in one request, and leads to sharing", async () => {
  request.mockResolvedValue(answer(200, { version: 4, screen: "home", has_clients: true }))
  const ask = vi.fn()
  const { rerender } = render(<Page sharing={{ version: 3, ask }} />)
  choose()
  expect(screen.getByRole("textbox", { name: "Název v App" })).toHaveValue("Nabídka 2027")
  fireEvent.change(screen.getByRole("textbox"), { target: { value: " Cenová nabídka " } })
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Klienti soubor uvidí, až jim vlastník App znovu schválí."))
  expect(request.mock.calls[0][0]).toBe("/api/v1/pages/%40p1/artifact/files?workspace_id=w")
  expect(sent()).toEqual({ base_version: 3, message: "Přidat soubor: Cenová nabídka", add: [{ path: "Nabídka_2027.pdf" }], show: { title: "Cenová nabídka", after: "offer" } })
  expect([...request.mock.calls[0][1].body.keys()]).toEqual(["change", "file"])
  expect(changed).toHaveBeenCalledTimes(1)
  expect(button("Nasdílet novou verzi")).toBeNull()
  // The button moves behind the new document and still says how it ended.
  rerender(<Page version={4} sharing={{ version: 3, ask }} screens={[page("home", heading("top"), file("offer"), file("file"), heading("end"))]} />)
  expect(button("Přidat soubor")!.closest("[data-app-block]")).toHaveAttribute("id", "app-file")
  fireEvent.click(button("Nasdílet novou verzi")!)
  expect(ask).toHaveBeenCalledTimes(1)
  expect(onScreen).not.toHaveBeenCalled()
  // Sharing gives it to readers; clients still wait for the owner.
  rerender(<Page version={4} sharing={{ version: 4, ask }} screens={[page("home", heading("top"), file("offer"), file("file"), heading("end"))]} />)
  expect(screen.getByRole("status")).toHaveTextContent(/^Nasdíleno čtenářům\. Klienti tuto verzi uvidí, jakmile jim ji vlastník schválí\.$/)
  expect(button("Nasdílet novou verzi")).toBeNull()
})

it("has nothing more to say after sharing when the App has no clients", async () => {
  request.mockResolvedValue(answer(200, { version: 4, screen: "home" }))
  const { rerender } = render(<Page />)
  choose()
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Přidáno jako nová verze."))
  rerender(<Page version={4} sharing={{ version: 4 }} />)
  expect(screen.queryByRole("status")).toBeNull()
})

it("opens the new screen of a first document once it is there", async () => {
  request.mockResolvedValue(answer(200, { version: 4, screen: "documents" }))
  const { rerender } = render(<Page screens={PLAIN} at="next" />)
  choose()
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(changed).toHaveBeenCalledTimes(1))
  expect(sent().show).toEqual({ title: "Nabídka 2027" })
  expect(onScreen).not.toHaveBeenCalled()
  rerender(<Page version={4} screens={[...PLAIN, page("documents", file("file"))]} at="next" />)
  expect(onScreen.mock.calls).toEqual([["documents"]])
})

it("keeps the file and its name when the App has changed, and sends them on the new version", async () => {
  request.mockResolvedValueOnce(answer(409, { error: "English", code: "artifact_version_conflict" })).mockResolvedValueOnce(answer(200, { version: 5, screen: "home" }))
  const { rerender } = render(<Page />)
  choose()
  fireEvent.change(screen.getByRole("textbox"), { target: { value: "Nabídka" } })
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("App se od otevření změnila."))
  expect(changed).not.toHaveBeenCalled()
  // The page around may already know of the newer version.
  rerender(<Page mayChange={false} />)
  expect(button("Přidat")).toBeDisabled()
  fireEvent.click(button("Otevřít aktuální verzi")!)
  expect(changed).toHaveBeenCalledTimes(1)
  rerender(<Page version={4} screens={[page("home", file("another"))]} />)
  expect(screen.getByRole("textbox")).toHaveValue("Nabídka")
  expect(screen.getByRole("alert")).toBeEmptyDOMElement()
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(changed).toHaveBeenCalledTimes(2))
  expect(sent(1)).toMatchObject({ base_version: 4, show: { title: "Nabídka", after: "another" } })
})

it("repeats exactly what it sent when the answer was lost, even on the version that it made", async () => {
  request.mockRejectedValueOnce(new TypeError("network")).mockResolvedValueOnce(answer(200, { version: 4, screen: "home", replayed: true }))
  const { rerender } = render(<Page />)
  choose()
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Není jisté, že se soubor uložil."))
  rerender(<Page version={4} screens={[page("home", file("offer"), file("file"))]} />)
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(changed).toHaveBeenCalledTimes(1))
  expect(sent(1)).toEqual(sent(0))
})

it.each([
  [413, "artifact_files_limit", "Soubor je příliš velký"], [409, "app_blocks_full", "už není místo na další část"], [403, "", "Tuto App už nemůžete měnit."],
  [422, "file_type", "Tento soubor nebo jeho název tu nejde použít."], [400, "app_invalid", "Tento soubor nebo jeho název tu nejde použít."], [503, "", "Není jisté, že se soubor uložil."],
])("says what a refusal %i %s means", async (status, code, says) => {
  request.mockResolvedValue(answer(status, { error: "English", code }))
  render(<Page />)
  choose()
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent(says))
  expect(button("Přidat")).toBeEnabled()
  expect(changed).not.toHaveBeenCalled()
})

it("asks for a name before it sends anything", () => {
  render(<Page />)
  choose("_.pdf")
  fireEvent.click(button("Přidat")!)
  expect(screen.getByRole("alert")).toHaveTextContent("Napište název.")
  expect(request).not.toHaveBeenCalled()
})

it("stops when it is cancelled and reads the App again", async () => {
  request.mockReturnValue(new Promise(() => {}))
  render(<Page />)
  choose()
  fireEvent.click(button("Přidat")!)
  expect(screen.getByRole("status")).toHaveTextContent("Soubor se nahrává.")
  await waitFor(() => expect(request).toHaveBeenCalled())
  fireEvent.click(button("Zrušit")!)
  expect(request.mock.calls[0][1].signal.aborted).toBe(true)
  expect(changed).toHaveBeenCalledTimes(1)
  expect(button("Přidat soubor")).toBeInTheDocument()
})

it("makes a name of what the file is called", () => {
  expect(titleOf("Pu\u030adorys_1.NP.dxf")).toBe("Půdorys 1.NP")
  expect(titleOf("smlouva")).toBe("smlouva")
  expect([...titleOf("😀".repeat(200))]).toHaveLength(120)
})

it("asks for a description of a picture and adds it behind the gallery", async () => {
  request.mockResolvedValueOnce(answer(422, { error: "English", code: "photo_damaged" })).mockResolvedValueOnce(answer(200, { version: 4, screen: "home" }))
  render(<Page screens={[page("home", file("offer"), { id: "views", type: "gallery", images: [{ file: "photos/a.jpg", alt: "A" }] })]} />)
  choose("zahon_u_plotu.png")
  const alt = screen.getByRole("textbox", { name: "Popisek obrázku" })
  expect(alt).toHaveValue("zahon u plotu")
  expect(screen.getByText(/bez údaje o místě/)).toBeInTheDocument()
  fireEvent.change(alt, { target: { value: " " } })
  fireEvent.click(button("Přidat")!)
  expect(screen.getByRole("alert")).toHaveTextContent("Popište obrázek")
  fireEvent.change(alt, { target: { value: "Záhon u plotu" } })
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Fotka je poškozená nebo neúplná. Nic se neuložilo."))
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(changed).toHaveBeenCalledTimes(1))
  expect(sent(1).show).toEqual({ title: "Záhon u plotu", after: "views" })
})

it("sits behind a 3D model and says why a model became a file to download", async () => {
  request.mockResolvedValue(answer(200, { version: 4, screen: "home", model_problem: "compressed" }))
  const model = { id: "bench", type: "model", title: "Lavička", file: "models/bench.glb" }
  render(<Page screens={[page("home", file("offer"), model, heading("end"))]} />)
  expect(button("Přidat soubor")!.closest("[data-app-block]")).toHaveAttribute("id", "app-bench")
  choose("altan.glb")
  fireEvent.click(button("Přidat")!)
  await waitFor(() => expect(button("Přidat")).toBeNull())
  expect(screen.getByText(/proto je v App jako soubor ke stažení\. Je zmenšený způsobem/)).toHaveTextContent("Přidáno jako nová verze.")
})
