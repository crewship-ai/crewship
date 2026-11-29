// A Word document started in the person's own private chat names that chat when it is initialized
// (X-Craft-Chat), so the server keeps it private to them and ties it to the chat from version 1.
import { act, renderHook } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import type { ReactNode } from "react"
import { beforeEach, expect, it, vi } from "vitest"

const m = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ wordcraftNative: true }) }))
vi.mock("@/hooks/use-page-creation-access", () => ({ usePageCreationAccess: () => true }))
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/api-fetch")>(), apiFetch: m.apiFetch }))
vi.mock("@/lib/mooring/wordcraft-native-create", () => ({ createEmptyNativeWord: () => new Uint8Array([1, 2, 3]) }))

import { useWordDocumentCreation } from "../use-word-document-creation"

const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>

beforeEach(() => {
  m.apiFetch.mockReset().mockImplementation(async (url: string) => {
    if (url.startsWith("/api/v1/pages?")) return Response.json({ id: "pg_word" }, { status: 201 })
    // The initialization answer is not confirmable here; the request itself is what this test reads.
    return new Response("{}", { status: 500 })
  })
})

const initializeHeaders = () => {
  const call = m.apiFetch.mock.calls.find(([url]) => String(url).includes("/craft/initialize"))
  return (call?.[1] as RequestInit | undefined)?.headers as Record<string, string> | undefined
}

it("names the private chat when a Word document starts there", async () => {
  const { result } = renderHook(() => useWordDocumentCreation("w1"), { wrapper })
  await act(async () => { await result.current.create.mutateAsync({ name: "Notes", slug: "notes", format: "native", chatId: "chat_1" }).catch(() => {}) })
  const headers = initializeHeaders()
  expect(headers?.["X-Craft-Chat"]).toBe("chat_1")
  const body = JSON.parse(String((m.apiFetch.mock.calls.find(([url]) => String(url).includes("/craft/initialize"))?.[1] as RequestInit).body))
  expect(body.application_id).toBe("wordcraft")
})

it("names no chat for a Word document started in Artifacts", async () => {
  const { result } = renderHook(() => useWordDocumentCreation("w1"), { wrapper })
  await act(async () => { await result.current.create.mutateAsync({ name: "Notes", slug: "notes", format: "native" }).catch(() => {}) })
  expect(initializeHeaders()).not.toHaveProperty("X-Craft-Chat")
})

it("never sends a malformed chat id as a header", async () => {
  const { result } = renderHook(() => useWordDocumentCreation("w1"), { wrapper })
  await act(async () => { await result.current.create.mutateAsync({ name: "Notes", slug: "notes", format: "native", chatId: "bad id\n" }).catch(() => {}) })
  expect(initializeHeaders()).not.toHaveProperty("X-Craft-Chat")
})
