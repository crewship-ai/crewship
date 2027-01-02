// A workbook of the chat on its way to the Sheet panel, where another Sheet is still being left.
import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"

vi.mock("@/lib/api-fetch", async original => ({ ...await original<typeof import("@/lib/api-fetch")>(), apiFetch: vi.fn(async () => new Response(JSON.stringify({ page_id: "page-1", application: "gridcraft" }))) }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: {} }) }))
vi.mock("@/components/features/pages/workbook-editor-host", () => ({ editorFrameSupported: () => true }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({ ArtifactNativeEditor: () => <div data-testid="native-editor" /> }))
vi.mock("../readable-document", () => ({ hasReadableView: () => false, ReadableDocument: () => null }))

import { SheetPanelProvider } from "@/components/features/chat/artifact-context/sheet/sheet-panel-context"
import { ChatAttachmentOpen } from "../chat-attachment-open"
import { forgetOpenedChatDocuments } from "@/lib/crew-files/chat-document"

const file = { id: "one", chatId: "chat-1", filename: "Budget.xlsx", size: 10, contentType: "application/octet-stream", createdAt: "2026-12-17T10:00:00Z", storage: "blob" as const, path: "" }
afterEach(() => { cleanup(); forgetOpenedChatDocuments() })

it.each([["close", 1, null], ["superseded", 0, "This file didn’t open. Close it and open it again."]] as const)("promises no opening while it waits, nor after the switch ended (%s)", async (result, handed, said) => {
  let end = (_: "close" | "superseded") => {}
  const openFile = vi.fn(() => new Promise<"close" | "superseded">(resolve => { end = resolve })), onHandedOver = vi.fn()
  render(<SheetPanelProvider value={{ open: () => {}, noteChanged: () => {}, activePageId: "other", chatId: "chat-1", realtimeFiles: true, openFile }}>
    <ChatAttachmentOpen att={file} workspaceId="w" agentId="a" onClose={() => {}} onHandedOver={onHandedOver} />
  </SheetPanelProvider>)
  await vi.waitFor(() => expect(openFile).toHaveBeenCalledOnce())
  expect(await screen.findByText("Saving changes. Typing is paused.")).toBeInTheDocument()
  expect(screen.queryByText(/^Opening in/)).toBeNull()
  await act(async () => end(result))
  expect(onHandedOver).toHaveBeenCalledTimes(handed)
  if (said) { expect(screen.getByText(said)).toBeInTheDocument(); expect(screen.queryByText("Saving changes. Typing is paused.")).toBeNull() }
  expect(screen.queryByText(/^Opening in/)).toBeNull()
})
