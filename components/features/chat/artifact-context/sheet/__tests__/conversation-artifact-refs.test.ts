import { describe, it, expect } from "vitest"
import { documentsFromRefs, sheetIdsFromRefs } from "../use-conversation-sheets"

describe("Sheets a conversation carried, as the server lists them", () => {
  it("keeps Sheets only, each once, in the server's order, and adds those opened here after them", () => {
    const page = { refs: [
      { page_id: "a", application: "gridcraft" }, { page_id: "w", application: "wordcraft" },
      { page_id: "a", application: "gridcraft" }, { page_id: "b" },
    ] }
    expect(sheetIdsFromRefs([page], ["c", "a"])).toEqual(["a", "b", "c"])
  })
  it("ignores what it does not understand", () => {
    expect(sheetIdsFromRefs([{ nope: 1 }, { refs: [{ page_id: 5 }, null] }], [])).toEqual([])
  })
})

it("keeps documents and Apps an agent made apart from Sheets", () => {
  const pages = [{ refs: [
    { page_id: "s", application: "gridcraft", source: "created", name: "Sheet" },
    { page_id: "w", application: "wordcraft", source: "created", name: "Letter" },
    { page_id: "w", application: "wordcraft", source: "message", name: "Letter" },
    { page_id: "a", source: "created", name: "Board" },
    { page_id: "old", source: "message", name: "Page" },
  ] }]
  expect(sheetIdsFromRefs(pages, [])).toEqual(["s", "old"])
  expect(documentsFromRefs(pages)).toEqual([{ id: "w", name: "Letter", application: "wordcraft" }, { id: "a", name: "Board" }])
})
