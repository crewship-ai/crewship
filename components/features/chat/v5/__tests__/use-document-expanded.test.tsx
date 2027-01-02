import { act, renderHook } from "@testing-library/react"
import { expect, it } from "vitest"
import type { V5AttachmentTarget } from "../panel/attachment-preview"
import { useDocumentExpanded } from "../panel/use-document-expanded"

const file = (name: string): V5AttachmentTarget => ({ path: name, name, contentType: "", src: "",
  craft: { id: name, chatId: "c", filename: name, size: 1, contentType: "", path: name, createdAt: "2026-12-26T00:00:00Z", storage: "blob" } })
const page: V5AttachmentTarget = { path: "p", name: "Plan", contentType: "", src: "", page: { id: "p", chatId: "c" } }

it.each([["plan.docx", true], ["budget.xlsx", true], ["scan.pdf", false], ["photo.png", false]])("opens %s over the whole phone: %s", (name, whole) => {
  const target = file(name)
  expect(renderHook(() => useDocumentExpanded(target, true)).result.current[0]).toBe(whole)
  expect(renderHook(() => useDocumentExpanded(target, false)).result.current[0]).toBe(false)
})

it("opens the agent's document over the whole phone", () => {
  expect(renderHook(() => useDocumentExpanded(page, true)).result.current[0]).toBe(true)
})

it("keeps the person's choice for that opening only", () => {
  const first = file("plan.docx"), second = file("budget.xlsx")
  const { result, rerender } = renderHook(({ target }) => useDocumentExpanded(target, true), { initialProps: { target: first } })
  act(() => result.current[1](false))
  expect(result.current[0]).toBe(false)
  rerender({ target: second })
  expect(result.current[0]).toBe(true)
})
