import { fireEvent, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { describe, expect, it, vi } from "vitest"

vi.mock("@/hooks/use-pages", () => ({ usePage: () => ({ page: { id: "page-1", name: "Costs" }, notFound: false }) }))
vi.mock("@/components/features/artifacts-library/library-items", () => ({ libraryItems: (pages: { name: string }[]) => pages }))
vi.mock("@/components/features/artifacts-library/sharing/share-dialog", () => ({
  ShareDialog: ({ item, onOpenChange }: { item: { name: string }; onOpenChange: (open: boolean) => void }) =>
    <div role="dialog" aria-label={`Share ${item.name}`}><button onClick={() => onOpenChange(false)}>Done</button></div>,
}))

import { SheetMessageChip } from "../../sheet/sheet-message-chip"
import { CraftDocumentChip } from "../craft-document-consent"

const refusal = "This agent can't change this document yet. Open Share and give it Edit."
const chips = {
  document: (shareLifts: boolean) => <CraftDocumentChip workspaceId="ws" pageId="page-1" version="1" allowed={false} sending={false} checking={false} refusal={refusal} shareLifts={shareLifts} sentWithConsent={false} onAllowedChange={vi.fn()} />,
  Sheet: (shareLifts: boolean) => <SheetMessageChip workspaceId="ws" pageId="page-1" allowed={false} blocked={null} warning={null} sending={false} checking={false} refusal={refusal} shareLifts={shareLifts} onAllowedChange={vi.fn()} onRemove={vi.fn()} />,
}

describe.each(["document", "Sheet"] as const)("Allow agent edits refused for a %s", kind => {
  it("gives the reason, opens Share from the chat and asks the server again once it closes", () => {
    const client = new QueryClient()
    const again = vi.spyOn(client, "invalidateQueries")
    render(<QueryClientProvider client={client}>{chips[kind](true)}</QueryClientProvider>)
    expect(screen.getByText(refusal, { exact: false })).toBeVisible()
    fireEvent.click(screen.getByRole("button", { name: "Share" }))
    expect(screen.getByRole("dialog", { name: "Share Costs" })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Done" }))
    expect(screen.queryByRole("dialog")).toBeNull()
    expect(again).toHaveBeenCalledWith({ queryKey: ["sheet-agent-access", "ws", "page-1"] })
  })
  it("offers no Share where it would not help", () => {
    render(<QueryClientProvider client={new QueryClient()}>{chips[kind](false)}</QueryClientProvider>)
    expect(screen.queryByRole("button", { name: "Share" })).toBeNull()
  })
})
