import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { WORDS } from "@/lib/pages/app-kit/language"
import { PhotoQueue } from "@/lib/pages/app-kit/photo-queue"
import { AppKitProvider, type AppKitScope } from "../context"
import { memberActions } from "../member-source"
import { ReplaceFile } from "../replace-file"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: request }))

const answer = (status: number, body: object) => new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } })
const changed = vi.fn()
function tree({ path = "docs/offer.pdf", mayChange = true, attached = [path], version = 3, sharing }: { path?: string; mayChange?: boolean; attached?: string[]; version?: number; sharing?: AppKitScope["sharing"] } = {}) {
  const scope = {
    access: { forms: "open", remove: mayChange }, words: WORDS.cs, lang: "cs", onChanged: changed, sharing,
    source: { version, actions: memberActions({ user: "me", workspaceId: "w", pageId: "p1", version }, "@p1", async () => {}, new PhotoQueue(async file => file)) }, files: new Map(attached.map(name => [name, {}])),
  } as unknown as AppKitScope
  return <AppKitProvider value={scope}><ReplaceFile path={path} title="Cenová nabídka" /></AppKitProvider>
}
const open = (options?: Parameters<typeof tree>[0]) => render(tree(options))
const choose = (name: string) => {
  fireEvent.click(screen.getByRole("button", { name: "Vyměnit soubor: Cenová nabídka" }))
  send(name)
}
const send = (name: string) => fireEvent.change(document.querySelector("input[type=file]")!, { target: { files: [new File(["%PDF-1.7"], name)] } })

beforeEach(() => { request.mockReset(); changed.mockReset() })
afterEach(cleanup)

it("sends the file to the path of the block, on the version it was opened with", async () => {
  request.mockResolvedValue(answer(200, { version: 4, added: 1 }))
  open()
  choose("Nabídka 2027.PDF")
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Uloženo jako nová verze."))
  const [url, init] = request.mock.calls[0]
  expect(url).toBe("/api/v1/pages/%40p1/artifact/files?workspace_id=w")
  expect(init.headers).toBeUndefined()
  expect(JSON.parse(init.body.get("change"))).toEqual({ base_version: 3, message: "Vyměnit soubor: Cenová nabídka", add: [{ path: "docs/offer.pdf" }] })
  // The change comes first, so that the server can refuse before the file arrives.
  expect([...init.body.keys()]).toEqual(["change", "file"])
  expect(changed).toHaveBeenCalledTimes(1)
})

it("is not there for readers, nor for pictures an App cannot show", () => {
  expect(open({ mayChange: false }).container).toBeEmptyDOMElement()
  cleanup()
  expect(open({ path: "photos/house.SVG" }).container).toBeEmptyDOMElement()
})

it("says nothing until there is something to say", () => {
  open()
  expect(screen.queryByRole("alert")).toBeNull()
  expect(screen.queryByRole("status")).toBeNull()
})

it("offers a missing file to be added", () => {
  open({ attached: [] })
  expect(screen.getByRole("button", { name: "Doplnit chybějící soubor" })).toBeInTheDocument()
})

it("refuses another type before it sends anything", () => {
  open()
  choose("nabidka.docx")
  expect(screen.getByRole("alert")).toHaveTextContent("Vyberte soubor typu .pdf.")
  expect(request).not.toHaveBeenCalled()
})

it.each([
  [409, "artifact_version_conflict", "App se od otevření změnila."], [413, "artifact_files_limit", "Soubor je příliš velký"],
  [403, "forbidden", "Tuto App už nemůžete měnit."], [422, "file_type", "Tohle není celý soubor správného typu."], [503, "unavailable", "Není jisté, že se soubor uložil."],
])("says what a refusal %i means and lets the person try again", async (status, code, says) => {
  request.mockResolvedValueOnce(answer(status, { error: "English", code })).mockResolvedValueOnce(answer(200, { version: 4 }))
  open()
  choose("a.pdf")
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent(says))
  expect(changed).not.toHaveBeenCalled()
  send("a.pdf")
  await waitFor(() => expect(changed).toHaveBeenCalledTimes(1))
  expect(screen.queryByRole("alert")).toBeNull()
})

it("stops the upload when it is cancelled and reads the App again", async () => {
  request.mockReturnValue(new Promise(() => {}))
  open()
  choose("a.pdf")
  expect(screen.getByRole("status")).toHaveTextContent("Soubor se nahrává.")
  await waitFor(() => expect(request).toHaveBeenCalled())
  fireEvent.click(screen.getByRole("button", { name: "Zrušit" }))
  expect(request.mock.calls[0][1].signal.aborted).toBe(true)
  expect(changed).toHaveBeenCalledTimes(1)
})

it("leads to sharing once the new version is on screen, and is quiet when readers have it", async () => {
  request.mockResolvedValue(answer(200, { version: 4 }))
  const ask = vi.fn(), share = () => screen.queryByRole("button", { name: "Nasdílet novou verzi" })
  const { rerender } = open({ sharing: { version: 2, ask } })
  choose("a.pdf")
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Uloženo jako nová verze."))
  expect(share()).toBeNull()
  rerender(tree({ version: 4, sharing: { version: 2, ask } }))
  fireEvent.click(share()!)
  expect(ask).toHaveBeenCalledTimes(1)
  // Somebody who may not share is only told.
  rerender(tree({ version: 4, sharing: { version: 2 } }))
  expect(share()).toBeNull()
  rerender(tree({ version: 4, sharing: { version: 4 } }))
  expect(screen.queryByText(/Uloženo jako nová verze/)).toBeNull()
})

it("still says after sharing that clients wait for the owner", async () => {
  request.mockResolvedValue(answer(200, { version: 4, has_clients: true }))
  const { rerender } = open({ sharing: { version: 2 } })
  choose("a.pdf")
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Klienti soubor uvidí, až jim vlastník App znovu schválí."))
  rerender(tree({ version: 4, sharing: { version: 4 } }))
  expect(screen.getByRole("status")).toHaveTextContent(/^Nasdíleno čtenářům\. Klienti tuto verzi uvidí/)
})

it("replaces a picture with one of another type and says what the server found wrong with it", async () => {
  request.mockResolvedValueOnce(answer(422, { error: "English", code: "photo_heic" })).mockResolvedValueOnce(answer(503, { error: "English", code: "photo_busy" })).mockResolvedValueOnce(answer(200, { version: 4 }))
  open({ path: "photos/house.jpg" })
  choose("nabidka.pdf")
  expect(screen.getByRole("alert")).toHaveTextContent("Tohle není fotka ve formátu JPEG, PNG ani WebP. Nic se neuložilo.")
  expect(request).not.toHaveBeenCalled()
  expect(screen.getByText(/bez údaje o místě/)).toBeInTheDocument()
  send("a.heic")
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Tuto fotku prohlížeč neumí převést. Uložte ji jako JPEG. Nic se neuložilo."))
  send("a.png")
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Server teď zpracovává jiné obrázky."))
  send("a.png")
  await waitFor(() => expect(changed).toHaveBeenCalledTimes(1))
  expect(JSON.parse(request.mock.calls[2][1].body.get("change")).add).toEqual([{ path: "photos/house.jpg" }])
})
