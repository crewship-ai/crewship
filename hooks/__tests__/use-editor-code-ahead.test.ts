import { renderHook } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { CraftApplicationId } from "@/hooks/use-documents-availability"

const prepare = vi.hoisted(() => vi.fn((_paths: readonly string[]) => () => {}))
vi.mock("@/lib/mooring/editor-code", () => ({ prepareEditorCode: prepare }))
import { useEditorCodeAhead } from "../use-editor-code-ahead"

const code = { wordcraft: "/word.wasm", cadcraft: "/cad.wasm" }
// vitest.setup.ts declares the frames of Chromium; a test of another browser takes them away and gives them back.
const kept = Object.getOwnPropertyDescriptor(HTMLIFrameElement.prototype, "credentialless")!
beforeEach(() => { prepare.mockClear() })
afterEach(() => { Object.defineProperty(HTMLIFrameElement.prototype, "credentialless", kept) })

it("downloads what the list needs, then only the opened document's editor", () => {
  const { result, rerender } = renderHook(({ apps }: { apps: CraftApplicationId[] | null }) => useEditorCodeAhead(code, apps), { initialProps: { apps: ["wordcraft", "cadcraft"] as CraftApplicationId[] | null } })
  expect(prepare).toHaveBeenLastCalledWith(["/word.wasm", "/cad.wasm"])
  result.current("cadcraft")
  expect(prepare).toHaveBeenLastCalledWith(["/cad.wasm"])
  // The opened document is not known yet: nothing is stopped or started.
  rerender({ apps: null })
  expect(prepare).toHaveBeenCalledTimes(2)
  rerender({ apps: ["cadcraft"] })
  expect(prepare).toHaveBeenLastCalledWith(["/cad.wasm"])
})

it("downloads nothing in a browser that cannot show an editor", () => {
  delete (HTMLIFrameElement.prototype as { credentialless?: boolean }).credentialless
  expect("credentialless" in HTMLIFrameElement.prototype).toBe(false)
  const { result } = renderHook(() => useEditorCodeAhead(code, ["wordcraft"]))
  result.current("wordcraft")
  expect(prepare).not.toHaveBeenCalled()
})
