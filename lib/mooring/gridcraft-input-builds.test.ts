import { readFileSync } from "node:fs"
import { expect, it } from "vitest"
import { countsInput, GRIDCRAFT_INPUT_PATCHES } from "./gridcraft-input-builds"

it.each(["components.json", "candidate/components.json"])("the Sheet editor of %s is known to count typed input", file => {
  const found: string[] = []
  JSON.parse(readFileSync(`tools/craft-components/${file}`, "utf8"), (key, value) => { if (value?.patch === "patches/gridcraft-wasi.patch" || value?.patch?.endsWith?.("/gridcraft-wasi.patch")) found.push(value.patch_sha256); return value })
  expect(found).toHaveLength(1)
  expect(GRIDCRAFT_INPUT_PATCHES, "a new patch that keeps follow-input and copy-request is added to the list").toContain(found[0])
})
it("no other build is", () => {
  expect(countsInput(undefined)).toBe(false)
  expect(countsInput(`1.0.0+59f6b6c14a37 patch ${"0".repeat(64)}`)).toBe(false)
  expect(countsInput(`1.0.0+59f6b6c14a37 patch ${GRIDCRAFT_INPUT_PATCHES[0]}`)).toBe(true)
})
