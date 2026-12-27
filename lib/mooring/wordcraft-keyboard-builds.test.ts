import { readFileSync } from "node:fs"
import { expect, it } from "vitest"
import { takesKeyboard, WORDCRAFT_KEYBOARD_PATCHES } from "./wordcraft-keyboard-builds"

it.each(["components.json", "candidate/components.json"])("the Word editor of %s is known to take the keyboard from the page", file => {
  const found: string[] = []
  JSON.parse(readFileSync(`tools/craft-components/${file}`, "utf8"), (key, value) => { if (value?.patch === "patches/wordcraft-wasi.patch" || value?.patch?.endsWith?.("/wordcraft-wasi.patch")) found.push(value.patch_sha256); return value })
  expect(found).toHaveLength(1)
  expect(WORDCRAFT_KEYBOARD_PATCHES, "a new patch that keeps keep_keyboard is added to the list").toContain(found[0])
})
it("no other build is", () => {
  expect(takesKeyboard(undefined)).toBe(false)
  expect(takesKeyboard(`0.11.0+b0fb5cb571b6 patch ${"0".repeat(64)}`)).toBe(false)
  expect(takesKeyboard(`0.11.0+b0fb5cb571b6 patch ${WORDCRAFT_KEYBOARD_PATCHES[0]}`)).toBe(true)
})
