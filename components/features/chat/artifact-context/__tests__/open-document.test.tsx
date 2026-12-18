import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, cleanup, act } from "@testing-library/react"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"

let reportStatus: (status: NativeCraftHostStatus) => void = () => {}
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: (props: { onStatus?: (s: NativeCraftHostStatus) => void }) => { reportStatus = props.onStatus ?? (() => {}); return <div data-testid="editor" /> },
}))
vi.mock("@/hooks/use-pages", () => ({ usePage: () => ({ page: { id: "pg_1", name: "Sales" } }) }))
vi.mock("../sheet/confirm-unsaved-sheet", () => ({ confirmLeaveUnsavedSheet: () => true }))

import { SheetSidePanel } from "../sheet/sheet-side-panel"
import {
  currentOpenDocument, hasSendMetadata, openDocumentPayload, resetOpenDocumentsForTest, useReportOpenDocument,
  versionNumber, withOpenDocument, type OpenDocument,
} from "../open-document"

const status = (over: Partial<NativeCraftHostStatus> = {}): NativeCraftHostStatus =>
  ({ ready: true, dirty: false, canEdit: true, editing: false, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, ...over })

const panel = (hidden = false, chat = "chat-1") =>
  <SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={hidden} expanded={false} onExpandedChange={() => {}} onClose={() => {}} realtimeChatId={chat} />

/** Stands for the Files document view (#5909): it reports the chat file it shows through the same hook. */
function FilesDocumentView({ chatId, doc }: { chatId: string; doc: OpenDocument | null }) {
  useReportOpenDocument(chatId, doc)
  return null
}

describe("open_document (P1b)", () => {
  beforeEach(() => { cleanup(); resetOpenDocumentsForTest() })

  it("sends the Sheet open in the side panel: its page, version and view, once it is ready", () => {
    const { rerender } = render(panel())
    expect(withOpenDocument("chat-1", undefined), "not ready: nothing rides along").toBeUndefined()
    act(() => reportStatus(status({ version: "7" })))
    expect(withOpenDocument("chat-1", { page_context: { slug: "p" } })).toEqual({
      page_context: { slug: "p" },
      open_document: { page_id: "pg_1", version: 7, format: "xlsx", view: "viewing" },
    })
    act(() => reportStatus(status({ editing: true, version: "8", savedVersion: "8" })))
    expect(currentOpenDocument("chat-1")).toEqual({ page_id: "pg_1", version: 8, format: "xlsx", view: "editing" })
    // Another chat never gets it.
    expect(withOpenDocument("chat-2", undefined)).toBeUndefined()
    // Hidden behind another pane: not open beside the chat.
    rerender(panel(true))
    expect(currentOpenDocument("chat-1")).toBeNull()
    rerender(panel(false))
    expect(currentOpenDocument("chat-1")?.page_id).toBe("pg_1")
  })

  it("forgets the Sheet when the panel closes", () => {
    const { unmount } = render(panel())
    act(() => reportStatus(status({ version: "2" })))
    expect(currentOpenDocument("chat-1")).not.toBeNull()
    unmount()
    expect(currentOpenDocument("chat-1")).toBeNull()
    expect(withOpenDocument("chat-1", { a: 1 })).toEqual({ a: 1 })
  })

  it("sends the file open in the Files document view by its attachment id, for any Craft format", () => {
    for (const format of ["docx", "dxf", "figcraft", "pdf", "xlsx"]) {
      resetOpenDocumentsForTest()
      const { unmount } = render(<FilesDocumentView chatId="chat-1" doc={{ attachment_id: "att_9", version: 3, format, view: "editing" }} />)
      expect(withOpenDocument("chat-1", undefined)).toEqual({ open_document: { attachment_id: "att_9", version: 3, format, view: "editing" } })
      unmount()
      expect(withOpenDocument("chat-1", undefined)).toBeUndefined()
    }
  })

  it("the view opened last is the open one; closing it shows the earlier one again", () => {
    render(panel())
    act(() => reportStatus(status({ version: "1" })))
    const { unmount } = render(<FilesDocumentView chatId="chat-1" doc={{ attachment_id: "att_9", view: "viewing" }} />)
    expect(currentOpenDocument("chat-1")?.attachment_id).toBe("att_9")
    unmount()
    expect(currentOpenDocument("chat-1")?.page_id).toBe("pg_1")
  })

  it("keeps a send's own open_document and sends nothing malformed", () => {
    render(<FilesDocumentView chatId="chat-1" doc={{ attachment_id: "att_9", view: "viewing" }} />)
    const own = { open_document: { attachment_id: "att_1", view: "viewing" } }
    expect(withOpenDocument("chat-1", own)).toBe(own)
    expect(openDocumentPayload({ attachment_id: "../x", view: "viewing" })).toBeNull()
    expect(openDocumentPayload({ attachment_id: "a", version: 1.5, format: "X Y", view: "owner" as never })).toEqual({ attachment_id: "a", view: "viewing" })
    expect(versionNumber("07")).toBeUndefined()
    expect(versionNumber("12")).toBe(12)
    expect(versionNumber(0)).toBeUndefined()
  })

  it("the open document alone keeps a send a plain one (queueable); other metadata does not", () => {
    expect(hasSendMetadata(undefined)).toBe(false)
    expect(hasSendMetadata({ open_document: { attachment_id: "a", view: "viewing" } })).toBe(false)
    expect(hasSendMetadata({ open_document: {}, page_context: { slug: "p" } })).toBe(true)
  })
})
