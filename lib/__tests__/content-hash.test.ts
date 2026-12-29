import { afterEach, expect, it, vi } from "vitest"
import { contentHash } from "../content-hash"

afterEach(() => vi.unstubAllGlobals())

it.each([["https", true], ["plain http, where the browser has no crypto.subtle", false]])("computes SHA-256 over %s", async (_address, secure) => {
  if (!secure) vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) })
  expect(await contentHash(new TextEncoder().encode("abc"))).toBe("ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")
  expect(await contentHash(new Uint8Array())).toBe("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
})
