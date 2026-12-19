// @vitest-environment node
import { expect, it } from "vitest"
import { documentBytes, readCraftResponse, workbookHeaders, WORKBOOK_MEDIA } from "./workbook-wire"
import { GRIDCRAFT_MAX_FILE_BYTES } from "./gridcraft-draft-file"

function packet(meta: object, bytes = Uint8Array.of(80, 75, 3, 4), length?: number) {
  const json = new TextEncoder().encode(JSON.stringify(meta))
  const prefix = new ArrayBuffer(4)
  new DataView(prefix).setUint32(0, length ?? json.length)
  return new Response(new Blob([prefix, json, bytes]), { headers: { "content-type": WORKBOOK_MEDIA } })
}

it("reads chunked workbook snapshots with UTF-8 metadata and no base64 copy", async () => {
  const meta = { applicationId: "gridcraft", format: "xlsm", name: "Část" }
  const value = await readCraftResponse(packet(meta)) as Record<string, unknown>
  expect(value).toMatchObject(meta)
  expect(documentBytes(value)).toEqual(Uint8Array.of(80, 75, 3, 4))
  expect(() => documentBytes({ ...value, applicationId: "wordcraft" })).toThrow()
  const header = workbookHeaders(meta)["X-Craft-Metadata"]
  expect(header).toMatch(/^[a-zA-Z0-9_-]+$/)
  expect(JSON.parse(Buffer.from(header, "base64url").toString())).toEqual(meta)
})

it("refuses ambiguous, oversized, malformed and empty frames", async () => {
  const large = packet({})
  large.headers.set("content-length", String(GRIDCRAFT_MAX_FILE_BYTES * 2))
  for (const response of [large, packet({ bytes: "AA==" }), packet({}, undefined, 0xffffffff), packet({}, new Uint8Array()), packet({}, Uint8Array.of(0))]) {
    await expect(readCraftResponse(response)).rejects.toThrow()
  }
})
