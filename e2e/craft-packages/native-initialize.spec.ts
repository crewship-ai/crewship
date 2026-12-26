import { expect, test, type APIRequestContext } from "@playwright/test"
import { createNative } from "../acceptance/prd/outage-lostack/native"

function fixture(refusal: string) {
  const calls: string[] = []
  const api = {
    async post(url: string) {
      const path = url.split("?")[0]
      calls.push(path)
      const cold = path.endsWith("/initialize") && calls.length === 2
      const body = cold ? { code: refusal } : { id: "doc", generation: "1", version: "1", session_token: "fixture" }
      return {
        status: () => cold ? 503 : path.endsWith("/release") ? 200 : 201,
        headers: () => ({ "retry-after": "1" }),
        text: async () => JSON.stringify(body),
        json: async () => body,
      }
    },
  } as unknown as APIRequestContext
  return { calls, create: () => createNative(api, "ws", "wordcraft", "Sample", new Uint8Array([1])) }
}

test("a cold Word engine initializes the same page after preparation", async () => {
  const { calls, create } = fixture("craft_engine_preparing")
  expect((await create()).initVersion).toBe("1")
  const base = "/api/v1/pages/%40doc/craft/"
  expect(calls).toEqual(["/api/v1/pages", base + "initialize", base + "initialize", base + "lease/release"])
})

test("another 503 does not repeat the initialization", async () => {
  const { calls, create } = fixture("word_profile_unavailable")
  await expect(create()).rejects.toThrow("word_profile_unavailable")
  expect(calls).toHaveLength(2)
})
