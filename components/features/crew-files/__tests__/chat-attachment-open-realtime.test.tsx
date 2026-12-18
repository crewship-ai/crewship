import { render, screen, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import { SheetPanelProvider, type SheetPanelValue } from "@/components/features/chat/artifact-context/sheet/sheet-panel-context"

vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: { cadcraft: true } }) }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: vi.fn(async () => ({ pageId: "page-1" })) }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode }) => <a>{p.children}</a> }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({ ArtifactNativeEditor: (p: { realtimeChatId?: string }) => <div data-testid="native-editor" data-realtime={p.realtimeChatId ?? ""} /> }))

import { ChatAttachmentOpen, sheetPanelFor } from "../chat-attachment-open"

const xlsx = { id: "att-1", chatId: "chat-1", filename: "Budget.xlsx", size: 10, contentType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", createdAt: "2026-12-17T10:00:00Z", storage: "blob", path: "" }
const panel = (over: Partial<SheetPanelValue> = {}): SheetPanelValue => ({ open: vi.fn(), noteChanged: vi.fn(), activePageId: null, chatId: "chat-1", mountedPageId: null, realtimeFiles: true, openFile: vi.fn(), ...over })

function show(value: SheetPanelValue | null, file = xlsx, onClose = vi.fn()) {
  render(<SheetPanelProvider value={value}><ChatAttachmentOpen att={file} workspaceId="w" agentId="agent-1" onClose={onClose} /></SheetPanelProvider>)
  return onClose
}

describe("a workbook opened from the chat's Files", () => {
  beforeEach(() => vi.clearAllMocks())

  it("in the person's own private chat opens in the Sheet panel, the realtime Sheet, and Files closes", async () => {
    const value = panel()
    const onClose = show(value)
    await waitFor(() => expect(value.openFile).toHaveBeenCalledOnce())
    expect(value.openFile).toHaveBeenCalledWith("page-1", { chatId: "chat-1", attachmentId: "att-1", filename: "Budget.xlsx", agentId: "agent-1", edited: false })
    expect(onClose).toHaveBeenCalledOnce()
    expect(screen.queryByTestId("native-editor")).toBeNull()
  })

  it("in a group chat (no realtime) keeps Files' own single-editor document", async () => {
    const value = panel({ realtimeFiles: false })
    show(value)
    const editor = await screen.findByTestId("native-editor")
    expect(editor).toHaveAttribute("data-realtime", "")
    expect(value.openFile).not.toHaveBeenCalled()
  })

  it("without a Sheet panel (a phone) keeps Files' own document", async () => {
    show(null)
    expect(await screen.findByTestId("native-editor")).toBeInTheDocument()
  })

  it("never opens a second editor of a Sheet the panel already holds, in any chat", async () => {
    const value = panel({ realtimeFiles: false, mountedPageId: "page-1" })
    const onClose = show(value)
    await waitFor(() => expect(value.openFile).toHaveBeenCalledOnce())
    expect(onClose).toHaveBeenCalledOnce()
    expect(screen.queryByTestId("native-editor")).toBeNull()
  })

  it("leaves other Craft documents and another chat's panel alone", () => {
    expect(sheetPanelFor(panel(), { id: "wordcraft", label: "Word", opens: true } as never, "chat-1", "page-1")).toBeNull()
    expect(sheetPanelFor(panel(), { id: "gridcraft", label: "Sheet", opens: true } as never, "chat-2", "page-1")).toBeNull()
    expect(sheetPanelFor(panel(), { id: "gridcraft", label: "Sheet", opens: true } as never, "chat-1", undefined)).toBeNull()
    expect(sheetPanelFor(panel({ openFile: undefined }), { id: "gridcraft", label: "Sheet", opens: true } as never, "chat-1", "page-1")).toBeNull()
  })
})
