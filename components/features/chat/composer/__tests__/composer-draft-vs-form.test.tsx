import { describe, it, expect, vi, beforeEach } from "vitest"
import { act, render, screen, fireEvent, waitFor } from "@testing-library/react"

// =============================================================================
// The composer and the ask sheet are two ways to send, and only ONE of them
// owns the textarea.
//
// The sheet grows ABOVE the composer inside the same column (PRD §5.2) rather
// than over it, so while a form is being filled in the textarea is still live,
// still visible, and still holding whatever was typed into it. A form submit
// sends the rendered template and nothing else — the typed note was never part
// of it — so clearing the composer on the form's behalf silently deletes a
// message the user had not sent yet.
// =============================================================================

const { identity } = vi.hoisted(() => ({ identity: { id: "user-a" as string | null } }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: identity.id ? { user: { id: identity.id } } : null }) }))
const draftKey = JSON.stringify(["user", "user-a", "sess-1"])

vi.mock("@/hooks/use-workspace", () => ({
  useWorkspace: () => ({ workspaceId: "ws-test", loading: false }),
}))

vi.mock("../mention-autocomplete", () => ({
  MentionAutocomplete: () => null,
}))

vi.mock("sonner", () => ({
  toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() },
}))

import { ChatComposer } from "../chat-composer"
import { useComposerStore } from "@/stores/composer-store"
import { attachmentScopePrefix } from "@/hooks/use-attachment-scope"
import type { AskForm, AskValues } from "../../asks/types"

/** Stand-in for lib/ask-template.ts — see asks/__tests__/ask-form-sheet.test.tsx. */
const renderAskTemplate = (form: AskForm, values: AskValues) =>
  form.template.replace(/\{\{(\w+)\}\}/g, (_m, k) => {
    const v = values[k]
    return Array.isArray(v) ? v.join(", ") : v == null ? "" : `${v}`
  })

const receipt: AskForm = {
  id: "receipt",
  label: "Add a receipt",
  template: "Zaúčtuj fakturu od {{supplier}}",
  attachment: "optional",
  fields: [{ name: "supplier", label: "Supplier", type: "text", required: true }],
}

const sendMessage = vi.fn()
const ensureSession = vi.fn(async () => true)
const onCloseAskForm = vi.fn()

const baseProps = {
  agentId: "agent-1",
  sessionId: "sess-1",
  agentName: "Riley",
  variant: "desktop" as const,
  isStreaming: false,
  connectionStatus: "connected",
  stopGeneration: vi.fn(),
  ensureSession,
  sendMessage,
}

const TYPED = "also, this is urgent"

describe("a form submit leaves the composer's own draft alone", () => {
  beforeEach(() => {
    identity.id = "user-a"
    useComposerStore.setState({ attachments: {}, drafts: {} })
    sendMessage.mockClear()
    ensureSession.mockClear()
    onCloseAskForm.mockClear()
  })

  it("restores unsent text when returning to a conversation without leaking it into another session", () => {
    const first = render(<ChatComposer {...baseProps} />)
    fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: TYPED } })
    first.unmount()
    const second = render(<ChatComposer {...baseProps} sessionId="other-session" />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("")
    second.unmount()
    render(<ChatComposer {...baseProps} />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue(TYPED)
    expect(sendMessage).not.toHaveBeenCalled()
  })

  it("appends selected file context visibly once, preserving the draft and requiring explicit send", () => {
    const applied = vi.fn()
    const view = render(<ChatComposer {...baseProps} />)
    fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: "Please compare these" } })
    const context = { id: 1, text: "[File selection]sha256:v1 A2:B2[/File selection]" }
    view.rerender(<ChatComposer {...baseProps} contextRequest={context} onContextApplied={applied} />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("Please compare these\n\n" + context.text)
    expect(applied).toHaveBeenCalledTimes(1)
    view.rerender(<ChatComposer {...baseProps} contextRequest={context} onContextApplied={applied} />)
    expect(applied).toHaveBeenCalledTimes(1)
    expect(sendMessage).not.toHaveBeenCalled()
  })

  it("keeps an existing draft when a new handoff prefill arrives", () => {
    const key = JSON.stringify(["user", "user-a", "sess-1"])
    useComposerStore.getState().setDraft(key, "My unfinished message")
    const view = render(<ChatComposer {...baseProps} initialInput="Handoff suggestion" />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("My unfinished message")
    view.rerender(<ChatComposer {...baseProps} initialInput="A later suggestion" />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("My unfinished message")
    expect(sendMessage).not.toHaveBeenCalled()
  })

  it("does not replace text typed before a delayed handoff arrives", () => {
    const view = render(<ChatComposer {...baseProps} />)
    fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: "Typed before link resolved" } })
    view.rerender(<ChatComposer {...baseProps} initialInput="Suggested text" />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("Typed before link resolved")
  })

  it("isolates drafts across account switches, including without a remount", () => {
    useComposerStore.getState().setDraft("sess-1", "legacy private text")
    const view = render(<ChatComposer {...baseProps} />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("")
    fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: TYPED } })
    identity.id = "user-b"
    view.rerender(<ChatComposer {...baseProps} />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("")
    fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: "B's draft" } })
    view.unmount()
    identity.id = "user-a"
    render(<ChatComposer {...baseProps} />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue(TYPED)
  })

  it("does not persist anonymous text or carry it into an authenticated session", () => {
    identity.id = null
    const view = render(<ChatComposer {...baseProps} />)
    fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: "anonymous note" } })
    expect(useComposerStore.getState().drafts).toEqual({})
    identity.id = "user-a"
    view.rerender(<ChatComposer {...baseProps} />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("")
  })

  it.each([true, false])("clears a late document draft only if unchanged (edited: %s)", edited => {
    const draft = { current: null as null | (() => () => boolean) }
    const view = render(<ChatComposer {...baseProps} documentDraftRef={draft} />)
    const textarea = screen.getByPlaceholderText("Message Riley...")
    fireEvent.change(textarea, { target: { value: TYPED } })
    const clear = draft.current!()
    view.rerender(<ChatComposer {...baseProps} documentDraftRef={draft} isStreaming />)
    if (edited) fireEvent.change(textarea, { target: { value: "New message" } })
    act(() => { expect(clear()).toBe(!edited) })
    expect(textarea).toHaveValue(edited ? "New message" : "")
    expect(useComposerStore.getState().drafts[draftKey]).toBe(edited ? "New message" : undefined)
  })

  it("keeps what was typed in the textarea when the sheet sends", async () => {
    useComposerStore.getState().setDraft(draftKey, TYPED)
    render(
      <ChatComposer
        {...baseProps}
        askForm={receipt}
        onCloseAskForm={onCloseAskForm}
        renderAskTemplate={renderAskTemplate}
      />,
    )

    const textarea = screen.getByPlaceholderText("Message Riley...")
    fireEvent.change(textarea, { target: { value: TYPED } })
    fireEvent.change(screen.getByLabelText(/Supplier/), { target: { value: "Vodafone" } })

    fireEvent.click(screen.getByTestId("ask-submit"))

    // The form's message goes out — and carries only the form.
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0][0]).toBe("Zaúčtuj fakturu od Vodafone")
    await waitFor(() => expect(onCloseAskForm).toHaveBeenCalled())

    // …and the note the user was still writing is untouched, in the box and in
    // the store that survives a reload.
    expect((textarea as HTMLTextAreaElement).value).toBe(TYPED)
    expect(useComposerStore.getState().drafts[draftKey]).toBe(TYPED)
  })

  it("keeps text and attachments added after a send while awaiting its receipt", async () => {
    let accept!: (saved: boolean) => void
    sendMessage.mockImplementationOnce(() => new Promise<boolean>(resolve => { accept = resolve }))
    const key = attachmentScopePrefix("user-a", "ws-test") + "sess-1"
    const onSent = vi.fn()
    const attachment = (id: string, name: string) => ({
      id, name, size: 1234, type: "application/pdf", status: "ready" as const,
      path: `attachments/sess-1/${name}`,
    })
    useComposerStore.getState().addAttachments(key, [attachment("sent-file", "first.pdf")])
    const view = render(<ChatComposer {...baseProps} onSent={onSent} />)
    fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: "First message" } })
    fireEvent.submit(document.querySelector("form")!)
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0][0]).toContain("first.pdf")

    fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: "New draft" } })
    act(() => useComposerStore.getState().addAttachments(key, [attachment("new-file", "next.pdf")]))
    await act(async () => { accept(true) })
    await waitFor(() => expect(onSent).toHaveBeenCalledTimes(1))
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("New draft")
    expect(useComposerStore.getState().drafts[draftKey]).toBe("New draft")
    expect(useComposerStore.getState().attachments[key]?.map(a => a.id)).toEqual(["new-file"])
    expect(sendMessage.mock.calls[0][0]).not.toContain("next.pdf")

    view.unmount()
    render(<ChatComposer {...baseProps} />)
    expect(screen.getByPlaceholderText("Message Riley...")).toHaveValue("New draft")
    expect(useComposerStore.getState().attachments[key]?.map(a => a.id)).toEqual(["new-file"])
  })

  it("still clears the composer when the typed message is the one sent", async () => {
    useComposerStore.getState().setDraft(draftKey, TYPED)
    render(<ChatComposer {...baseProps} />)

    const textarea = screen.getByPlaceholderText("Message Riley...")
    fireEvent.change(textarea, { target: { value: TYPED } })
    fireEvent.submit(document.querySelector("form")!)

    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0][0]).toBe(TYPED)
    await waitFor(() => expect((textarea as HTMLTextAreaElement).value).toBe(""))
    expect(useComposerStore.getState().drafts[draftKey]).toBeUndefined()
  })
})
