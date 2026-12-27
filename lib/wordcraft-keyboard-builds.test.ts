import { readFileSync } from "node:fs"
import { expect, it } from "vitest"
import { takesKeyboard, WORDCRAFT_KEYBOARD_BUILDS } from "./wordcraft-keyboard-builds"

it("the Word of this release is known to take the keyboard from the page", () => {
  const pin = readFileSync("tools/craft-components/catalog.txt", "utf8").trim().split(",").find(entry => entry.startsWith("wordcraft="))?.split("=")[2]
  expect(readFileSync("tools/craft-components/patches/wordcraft-wasi.patch", "utf8"), "without keep_keyboard the new package does not belong on the list").toContain("+fn keep_keyboard(")
  expect(WORDCRAFT_KEYBOARD_BUILDS.map(build => build.pin), "a new package that keeps keep_keyboard is added with its editor bundle").toContain(pin)
})
it("no other one is, the kept older Word included", () => {
  const kept = JSON.parse(readFileSync("tools/craft-components/retained-word-source.json", "utf8")) as { editor_bundle: string }
  expect(takesKeyboard(kept.editor_bundle)).toBe(false)
  expect(takesKeyboard(undefined)).toBe(false)
  expect(takesKeyboard("")).toBe(false)
  expect(takesKeyboard(WORDCRAFT_KEYBOARD_BUILDS[0].bundle)).toBe(true)
})
