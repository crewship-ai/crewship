import { beforeEach, describe, expect, it, vi } from "vitest"
import { downloadWord, wordDownloadedText, wordDownloadRefusal, WordDownloadError } from "@/lib/word-download"

const m = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: m.fetch }))

const token = "a".repeat(64)
const admitted = () => new Response(JSON.stringify({ session_token: token }), { status: 201 })
const file = (headers: Record<string, string> = {}) => new Response("PK", { headers: { "X-Craft-Version": "7", "Content-Disposition": `attachment; filename="Rozpo_et.docx"; filename*=UTF-8''Rozpo%C4%8Det.docx`, ...headers } })
const get = () => downloadWord({ workspaceId: "w 1", pageId: "p/1", signal: new AbortController().signal })
beforeEach(() => { m.fetch.mockReset() })

describe("downloadWord", () => {
  it("opens a session of its own, takes no lease and asks for the last saved version", async () => {
    m.fetch.mockResolvedValueOnce(admitted()).mockResolvedValueOnce(file())
    const got = await get()
    expect(got).toMatchObject({ filename: "Rozpočet.docx", version: "7", loss: [] })
    expect(await got.blob.text()).toBe("PK")
    expect(m.fetch.mock.calls.map(([url, init]) => [init.method ?? "GET", url])).toEqual([
      ["POST", "/api/v1/pages/%40p%2F1/craft/sessions?workspace_id=w+1"],
      ["GET", "/api/v1/pages/%40p%2F1/craft/document/export.docx?workspace_id=w+1"],
    ])
    expect(m.fetch.mock.calls[1][1]).toMatchObject({ headers: { "X-Craft-Session": token }, redirect: "error", cache: "no-store" })
  })

  it.each([[401, "forbidden"], [403, "forbidden"], [404, "not_found"], [413, "too_large"], [500, "failed"], [503, "busy"]] as const)("a refusal %i of the file or of the session is %s", async (status, reason) => {
    m.fetch.mockResolvedValueOnce(admitted()).mockResolvedValueOnce(new Response("{}", { status }))
    await expect(get()).rejects.toMatchObject({ reason })
    m.fetch.mockResolvedValueOnce(new Response("{}", { status }))
    await expect(get()).rejects.toMatchObject({ reason })
  })

  it("tells a Word that is still starting from a busy server", async () => {
    m.fetch.mockResolvedValueOnce(admitted()).mockResolvedValueOnce(new Response(JSON.stringify({ code: "craft_engine_preparing" }), { status: 503 }))
    await expect(get()).rejects.toMatchObject({ reason: "preparing" })
  })

  it("takes no answer without a session or a version for a file", async () => {
    m.fetch.mockResolvedValueOnce(new Response("{}", { status: 201 }))
    await expect(get()).rejects.toMatchObject({ reason: "failed" })
    m.fetch.mockResolvedValueOnce(admitted()).mockResolvedValueOnce(new Response("PK"))
    await expect(get()).rejects.toMatchObject({ reason: "failed" })
  })

  it("names a file without a usable name", async () => {
    m.fetch.mockResolvedValueOnce(admitted()).mockResolvedValueOnce(file({ "Content-Disposition": "attachment" }))
    expect((await get()).filename).toBe("Document.docx")
  })

  it("reads what the import left out", async () => {
    m.fetch.mockResolvedValueOnce(admitted()).mockResolvedValueOnce(file({ "X-Craft-Import-Loss": "table-changes, unchecked" }))
    expect((await get()).loss).toEqual(["table-changes", "unchecked"])
  })
})

describe("what the person reads", () => {
  it("says only the version when nothing is missing", () => {
    expect(wordDownloadedText({ version: "7", loss: [] })).toBe("Downloaded version 7 as .docx.")
  })
  it("says that unsaved changes are not in the file", () => {
    expect(wordDownloadedText({ version: "7", loss: [] }, true)).toContain("Your unsaved changes are not in it.")
  })
  it.each([["table-changes", /Tracked changes that insert, delete or merge table rows or cells are not in this file/], ["extension", /Extension markup from the original file is not in this file/],
    ["unchecked", /We couldn't check the whole original file/], ["unknown", /may be missing something the original file had/], ["something-newer", /may be missing something the original file had/]])("says what %s means", (kind, text) => {
    expect(wordDownloadedText({ version: "7", loss: [kind] })).toMatch(text)
  })
  it("never calls another failure a loss of access", () => {
    expect(wordDownloadRefusal(new WordDownloadError("forbidden"))).toMatch(/can no longer read/)
    expect(wordDownloadRefusal(new TypeError("network"))).toBe("The document could not be downloaded. The document itself did not change.")
  })
})
