import { createHash } from "node:crypto"
import { readFileSync } from "node:fs"
import { strToU8, zipSync } from "fflate"
import { describe, expect, it } from "vitest"
import { craftApp, craftFileAppFor, craftFileKind } from "../craft-apps"

const TYPE = "application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"
const types = (type: string) => strToU8(`<Types><Override PartName="/ppt/presentation.xml" ContentType="${type}"/></Types>`)
const deck = craftApp("deckcraft")!

describe("a presentation among the file applications", () => {
  it("is told from every other ZIP by its main part", () => {
    expect(craftFileAppFor("Review.PPTX")?.id).toBe("deckcraft")
    expect(craftFileKind(deck, zipSync({ "[Content_Types].xml": types(TYPE), "ppt/presentation.xml": strToU8("<p/>") }))?.extension).toBe("pptx")
    for (const bytes of [
      zipSync({ a: strToU8("b") }),
      zipSync({ "[Content_Types].xml": types("application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml") }),
      zipSync({ "[Content_Types].xml": types("application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml") }),
      strToU8('{"slides":[]}'),
      zipSync({ "[Content_Types].xml": types("application/vnd.ms-powerpoint.presentation.macroEnabled.main+xml") }),
      zipSync({ "[Content_Types].xml": types(TYPE), "ppt/vbaProject.bin": strToU8("x") }),
      strToU8("PK\x03\x04 broken"), strToU8("%PDF-1.7"), new Uint8Array(),
    ]) expect(craftFileKind(deck, bytes)).toBeUndefined()
  })

  it("starts blank from a presentation the editor recognises as its own empty file", () => {
    const bytes = new Uint8Array(readFileSync("public/craft-samples/blank.pptx"))
    expect(craftFileKind(deck, bytes)?.extension).toBe("pptx")
    expect(deck.firstSave?.blank).toBe("sha256:" + createHash("sha256").update(bytes).digest("hex"))
  })

  it("leaves the other applications as they were", () => {
    expect(craftFileKind(craftApp("figcraft")!, strToU8("PK\x03\x04x"))?.extension).toBe("figcraft")
    expect(craftFileKind(craftApp("cadcraft")!, strToU8("0\nSECTION\n"))?.extension).toBe("dxf")
  })
})
