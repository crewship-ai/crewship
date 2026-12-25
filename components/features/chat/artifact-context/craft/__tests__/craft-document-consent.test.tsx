import { act, renderHook } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { useCraftDocumentConsent } from "../craft-document-consent"
import { craftConfirmationOfTool } from "../craft-confirmation-card"
import type { TurnPart } from "@/hooks/use-chat"

describe("Allow agent edits for an open Craft document", () => {
  it("forgets an unsent grant when the document closes and reopens at the same version", () => {
    const doc = { page_id: "page-1", version: 3, view: "editing" as const }
    const { result, rerender } = renderHook(({ open }) => useCraftDocumentConsent({ scope: "s", doc: open ? doc : null }), { initialProps: { open: true } })
    act(() => result.current.setAllowed(true))
    expect(result.current.allowed).toBe(true)
    rerender({ open: false })
    rerender({ open: true })
    expect(result.current.allowed).toBe(false)
    expect(result.current.metadata()).toBeUndefined()
  })

  it("is off by default, sends the version seen, and starts over on another version or after a send", () => {
    const doc = { page_id: "page-1", version: 3, view: "editing" as const }
    const { result, rerender } = renderHook(({ d }) => useCraftDocumentConsent({ scope: "s", doc: d }), { initialProps: { d: doc } })
    expect(result.current.allowed).toBe(false)
    expect(result.current.metadata()).toBeUndefined()
    act(() => result.current.setAllowed(true))
    expect(result.current.metadata()).toEqual({ artifact_refs: [{ page_id: "page-1", version: "3" }] })
    rerender({ d: { ...doc, version: 4 } })
    expect(result.current.allowed).toBe(false)
    act(() => result.current.setAllowed(true))
    act(() => result.current.sent())
    expect(result.current.metadata()).toBeUndefined()
  })
  it("drops the choice when access closes and requires another choice on reopening", () => {
    const doc = { page_id: "word", version: 1, view: "editing" as const }
    const { result, rerender } = renderHook((blocked: boolean) => useCraftDocumentConsent({ scope: "chat", doc, blocked }), { initialProps: false })
    act(() => result.current.setAllowed(true))
    expect(result.current.metadata()).toEqual({ artifact_refs: [{ page_id: "word", version: "1" }] })
    rerender(true)
    expect(result.current.metadata()).toBeUndefined()
    rerender(false)
    expect(result.current.allowed).toBe(false)
  })
  it("follows the server's choice for a document the agent created, and sends no consent of its own", () => {
    const doc = { page_id: "word", version: 1, view: "editing" as const }
    const { result, rerender } = renderHook((stored: boolean) => useCraftDocumentConsent({ scope: "chat", doc, stored }), { initialProps: true })
    expect(result.current.allowed).toBe(true)
    expect(result.current.metadata()).toBeUndefined()
    act(() => result.current.sent())
    expect(result.current.allowed).toBe(true)
    rerender(false)
    act(() => result.current.setAllowed(true))
    expect(result.current.allowed).toBe(false)
  })
  it("offers nothing without a page and version, or for the page the Sheet chip has", () => {
    expect(renderHook(() => useCraftDocumentConsent({ scope: "s", doc: { attachment_id: "a1", view: "viewing" } })).result.current.pageId).toBeNull()
    expect(renderHook(() => useCraftDocumentConsent({ scope: "s", doc: { page_id: "p", version: 1, view: "viewing" }, exclude: "p" })).result.current.pageId).toBeNull()
  })
})

describe("craft_call confirmation card source", () => {
  const result = (content: string) => ({ id: "r", type: "tool_result", content } as unknown as TurnPart)
  const call = (name: string) => ({ id: "c", type: "tool_call", content: name, metadata: { tool_name: name } } as unknown as TurnPart)
  const outcome = JSON.stringify({ status: "needs_confirmation", confirmation: { id: "cfm_0123abcd", summary: "Delete pages 3-5", tool: "delete_pages", page_id: "page-1", base_version: 2, expires_at: "2026-12-17T22:00:00Z" } })
  it("finds the question only on a craft_call result", () => {
    expect(craftConfirmationOfTool(call("mcp__crewship-routines__craft_call"), result(outcome))?.id).toBe("cfm_0123abcd")
    expect(craftConfirmationOfTool(call("craft_documents"), result(outcome))).toBeUndefined()
  })
})
