import { act, renderHook } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { newWordSubmissionId, useWordMessage, wordMessageMetadata } from "../use-word-message"

describe("wordMessageMetadata", () => {
  it("lets the agent only read the document without the person's choice", () => {
    expect(wordMessageMetadata({ pageId: "pg_1", version: "3", allowed: false, submissionId: "wsub_x" })).toEqual({ artifact_refs: [{ page_id: "pg_1" }] })
  })
  it("names the version the person saw and the submission when they allow edits", () => {
    expect(wordMessageMetadata({ pageId: "pg_1", version: "3", allowed: true, submissionId: "wsub_abcdef12" }))
      .toEqual({ artifact_refs: [{ page_id: "pg_1", word_write_version: "3" }], word_write_submission_id: "wsub_abcdef12" })
  })
  it("never sends a consent without a valid version", () => {
    expect(wordMessageMetadata({ pageId: "pg_1", version: "0", allowed: true, submissionId: "wsub_x" })).toEqual({ artifact_refs: [{ page_id: "pg_1" }] })
    expect(wordMessageMetadata({ pageId: "pg_1", allowed: true, submissionId: "wsub_x" })).toEqual({ artifact_refs: [{ page_id: "pg_1" }] })
  })
  it("carries nothing without a document", () => {
    expect(wordMessageMetadata({ pageId: null, version: "3", allowed: true, submissionId: "wsub_x" })).toBeUndefined()
  })
})

it("makes submission ids the server accepts, each one new", () => {
  const a = newWordSubmissionId(), b = newWordSubmissionId()
  expect(a).toMatch(/^[A-Za-z0-9_-]{8,}$/)
  expect(a).not.toBe(b)
})

describe("useWordMessage", () => {
  const props = { scope: "u|w|c", pageId: "pg_1", blocked: null as string | null, version: "2", ownSave: undefined as string | undefined }

  it("keeps the submission id for the same message and makes a new one once it is sent", () => {
    const { result } = renderHook(p => useWordMessage(p), { initialProps: props })
    act(() => result.current.setAllowed(true))
    const first = result.current.metadata()
    expect(first?.artifact_refs).toEqual([{ page_id: "pg_1", word_write_version: "2" }])
    // Asked again before sending (a retry of the same message): the same id.
    expect(result.current.metadata()?.word_write_submission_id).toBe(first?.word_write_submission_id)
    act(() => result.current.sent())
    expect(result.current.allowed).toBe(false)
    act(() => result.current.setAllowed(true))
    expect(result.current.metadata()?.word_write_submission_id).not.toBe(first?.word_write_submission_id)
  })

  it("turns the choice off and asks again when someone else changed the document", () => {
    const { result, rerender } = renderHook(p => useWordMessage(p), { initialProps: props })
    act(() => result.current.setAllowed(true))
    rerender({ ...props, version: "3" })
    expect(result.current.allowed).toBe(false)
    expect(result.current.stale).toBe(true)
    expect(result.current.metadata()).toBeUndefined()
  })

  it("follows the person's own save", () => {
    const { result, rerender } = renderHook(p => useWordMessage(p), { initialProps: props })
    act(() => result.current.setAllowed(true))
    rerender({ ...props, version: "3", ownSave: "3" })
    expect(result.current.allowed).toBe(true)
    expect(result.current.metadata()?.artifact_refs).toEqual([{ page_id: "pg_1", word_write_version: "3" }])
  })

  it("starts over for another document", () => {
    const { result, rerender } = renderHook(p => useWordMessage(p), { initialProps: props })
    act(() => result.current.setAllowed(true))
    rerender({ ...props, pageId: "pg_2" })
    expect(result.current.allowed).toBe(false)
    expect(result.current.metadata()).toEqual({ artifact_refs: [{ page_id: "pg_2" }] })
  })

  it("carries nothing while something else blocks the document", () => {
    const { result } = renderHook(p => useWordMessage(p), { initialProps: { ...props, blocked: "This message carries a Page." } })
    expect(result.current.metadata()).toBeUndefined()
  })

  it("asks again when the server says the document changed", () => {
    const { result } = renderHook(p => useWordMessage(p), { initialProps: props })
    act(() => result.current.setAllowed(true))
    act(() => result.current.requireConsent())
    expect(result.current.stale).toBe(true)
    expect(result.current.allowed).toBe(false)
  })
})
