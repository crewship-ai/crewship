import { readFileSync } from "node:fs"
import { expect, it } from "vitest"
import { announcesInput, takesKeyboard, WORDCRAFT_KEYBOARD_BUILDS } from "./wordcraft-keyboard-builds"

it("the Word of this release is known to confirm the keyboard", () => {
  const pin = readFileSync("tools/craft-components/catalog.txt", "utf8").trim().split(",").find(entry => entry.startsWith("wordcraft="))?.split("=")[2]
  expect(readFileSync("tools/craft-components/patches/wordcraft-wasi.patch", "utf8"), "a package that does not answer does not belong on the list").toContain('+                self.send(&[("type", "wordcraft:keyboard".into())')
  expect(WORDCRAFT_KEYBOARD_BUILDS.map(build => build.pin), "a new package that answers is added with its editor bundle").toContain(pin)
})
it("only a Word whose patch announces input is asked for it", () => {
  const announces = readFileSync("tools/craft-components/patches/wordcraft-wasi.patch", "utf8").includes('"wordcraft:input-done"')
  expect(WORDCRAFT_KEYBOARD_BUILDS.some(build => build.input)).toBe(announces)
  for (const build of WORDCRAFT_KEYBOARD_BUILDS) expect(announcesInput(build.bundle)).toBe(build.input === true)
  expect(announcesInput(undefined)).toBe(false)
})
it("no other one is, the kept older Word included", () => {
  const kept = JSON.parse(readFileSync("tools/craft-components/retained-word-source.json", "utf8")) as { editor_bundle: string }
  expect(takesKeyboard(kept.editor_bundle)).toBe(false)
  expect(takesKeyboard(undefined)).toBe(false)
  expect(takesKeyboard("")).toBe(false)
  // It takes the focus, but cannot say when: 0.21.0 before the answer was added.
  expect(takesKeyboard("0f01f3f83c25a48493b8d853e5bc731c8086188582c747d1d173f97b305f99ec")).toBe(false)
  for (const build of WORDCRAFT_KEYBOARD_BUILDS) expect(takesKeyboard(build.bundle)).toBe(true)
})
