import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, cleanup, waitFor } from "@testing-library/react"

import {
  CreateSurface,
  CreateSurfaceBody,
  CreateSurfacePill,
  CreateSurfaceRefusal,
  CreateSurfaceFooter,
  CreateSurfaceFrame,
  CreateSurfaceHeader,
  CreateSurfaceLoading,
  CreateSurfaceSteps,
} from "../create-surface"

// =============================================================================
// These assert the promises the shell makes on behalf of every surface that
// mounts it — the ones eleven hand-written dialogs each kept differently.
// =============================================================================

function Harness(props: {
  open?: boolean
  onOpenChange?: (o: boolean) => void
  onSubmit?: () => void
  onPrimary?: () => void
  onCancel?: () => void
  primaryDisabled?: boolean
  busy?: boolean
}) {
  return (
    <CreateSurface
      open={props.open ?? true}
      onOpenChange={props.onOpenChange ?? (() => {})}
      onSubmit={props.onSubmit}
      size="md"
    >
      <CreateSurfaceHeader
        context="Platform"
        title="New issue"
        onClose={() => props.onOpenChange?.(false)}
      />
      <CreateSurfaceBody>
        <input aria-label="Issue title" />
      </CreateSurfaceBody>
      <CreateSurfaceFooter
        onCancel={props.onCancel ?? (() => props.onOpenChange?.(false))}
        primaryLabel="Create issue"
        onPrimary={props.onPrimary ?? (() => {})}
        primaryDisabled={props.primaryDisabled}
        busy={props.busy}
      />
    </CreateSurface>
  )
}

describe("CreateSurface", () => {
  beforeEach(() => cleanup())

  it("names itself from context and title, as one path", () => {
    render(<Harness />)
    // Not two headings side by side: the accessible name has to read
    // "Platform › New issue", not "PlatformNew issue" or just "New issue".
    //
    // The first version of this test asserted each word separately and passed
    // while the real computed name was "SMONew issue" — the chevron is an icon
    // and contributes nothing, so the two spans ran together. Assert the
    // SEPARATION, which is the part that was actually broken.
    const heading = screen.getByRole("heading", { level: 2 })
    expect(heading.textContent).not.toMatch(/PlatformNew/)
    expect(heading.textContent?.replace(/\s+/g, " ").trim()).toBe("Platform › New issue")
  })

  it("renders exactly one primary and always a Cancel", () => {
    render(<Harness />)
    // Cancel is not optional and not conditional — its absence on four of the
    // audited surfaces is why Esc was the only way out of them.
    expect(screen.getByRole("button", { name: /cancel/i })).toBeInTheDocument()
    expect(screen.getByRole("button", { name: /create issue/i })).toBeInTheDocument()
  })

  it("submits on ⌘↵ and on Ctrl+↵", () => {
    const onSubmit = vi.fn()
    render(<Harness onSubmit={onSubmit} />)
    const dialog = screen.getByRole("dialog")

    fireEvent.keyDown(dialog, { key: "Enter", metaKey: true })
    fireEvent.keyDown(dialog, { key: "Enter", ctrlKey: true })
    expect(onSubmit).toHaveBeenCalledTimes(2)
  })

  it("does not submit on a bare Enter", () => {
    // A bare Enter belongs to the focused field — a textarea needs it for a
    // newline, and a surface that submits on it eats half-typed descriptions.
    const onSubmit = vi.fn()
    render(<Harness onSubmit={onSubmit} />)
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Enter" })
    expect(onSubmit).not.toHaveBeenCalled()
  })

  it("fires the footer handlers", () => {
    const onPrimary = vi.fn()
    const onCancel = vi.fn()
    render(<Harness onPrimary={onPrimary} onCancel={onCancel} />)
    fireEvent.click(screen.getByRole("button", { name: /create issue/i }))
    fireEvent.click(screen.getByRole("button", { name: /cancel/i }))
    expect(onPrimary).toHaveBeenCalledTimes(1)
    expect(onCancel).toHaveBeenCalledTimes(1)
  })

  it("locks Cancel as well as the primary while busy", () => {
    // Cancelling mid-write leaves the user unsure which side won.
    render(<Harness busy />)
    expect(screen.getByRole("button", { name: /create issue/i })).toBeDisabled()
    expect(screen.getByRole("button", { name: /cancel/i })).toBeDisabled()
  })

  it("closes from the header's close button", () => {
    const onOpenChange = vi.fn()
    render(<Harness onOpenChange={onOpenChange} />)
    fireEvent.click(screen.getByRole("button", { name: /close/i }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it("renders nothing when closed", () => {
    render(<Harness open={false} />)
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument()
  })
})

describe("CreateSurfaceSteps", () => {
  beforeEach(() => cleanup())

  const STEPS = [
    { id: "identity", label: "Identity" },
    { id: "lineup", label: "Lineup" },
    { id: "review", label: "Review" },
  ]

  // Both layouts are in the DOM at once — CSS decides which one is visible, so
  // a bare getByText("Review") matches the chip AND the phone header. Query by
  // role: only the pointer-device layout renders its steps as buttons.
  const chip = (label: string) => screen.getByRole("button", { name: new RegExp(label) })

  it("marks the current step and lets you jump back to a finished one", () => {
    const onJump = vi.fn()
    render(<CreateSurfaceSteps steps={STEPS} current={2} onJump={onJump} />)

    expect(chip("Review")).toHaveAttribute("aria-current", "step")

    fireEvent.click(chip("Identity"))
    expect(onJump).toHaveBeenCalledWith(0)
  })

  it("refuses to skip forward", () => {
    // A step strip that lets you jump to step 4 from step 1 is a nav bar
    // pretending to be a wizard: the later steps depend on the earlier answers.
    const onJump = vi.fn()
    render(<CreateSurfaceSteps steps={STEPS} current={0} onJump={onJump} />)

    expect(chip("Review")).toBeDisabled()
    fireEvent.click(chip("Review"))
    expect(onJump).not.toHaveBeenCalled()
  })

  it("allows independent editor sections to opt into jumping forward", () => {
    const onJump = vi.fn()
    render(<CreateSurfaceSteps steps={STEPS} current={0} onJump={onJump} allowJumpAhead />)
    expect(chip("Review")).toBeEnabled()
    fireEvent.click(chip("Review"))
    expect(onJump).toHaveBeenCalledWith(2)
  })

  it("also renders the phone layout, as a labelled progress bar", () => {
    // Five chips do not fit at 390px, and a strip that scrolls sideways hides
    // exactly the information it exists to give.
    render(<CreateSurfaceSteps steps={STEPS} current={1} />)

    const bar = screen.getByRole("progressbar")
    expect(bar).toHaveAttribute("aria-valuenow", "2")
    expect(bar).toHaveAttribute("aria-valuemax", "3")
    expect(screen.getByText("2 / 3")).toBeInTheDocument()
  })
})

describe("CreateSurfaceFrame", () => {
  beforeEach(() => cleanup())

  it("renders the same header outside a Dialog", () => {
    // Regression: the header used Radix's DialogTitle unconditionally, and
    // those primitives THROW outside a Dialog root. A handset preview frame
    // is exactly that — no Dialog — so every such render crashed into the
    // route's error boundary (docs/prd/create-surface-parity.md §6.13).
    expect(() =>
      render(
        <CreateSurfaceFrame mobile>
          <CreateSurfaceHeader concept="crews" context="platform" title="New agent" onClose={vi.fn()} />
          <CreateSurfaceBody>
            <input aria-label="Agent name" />
          </CreateSurfaceBody>
          <CreateSurfaceFooter onCancel={vi.fn()} primaryLabel="Create agent" onPrimary={vi.fn()} />
        </CreateSurfaceFrame>,
      ),
    ).not.toThrow()

    expect(screen.getByRole("heading", { name: /New agent/ })).toBeInTheDocument()
    expect(screen.getByRole("button", { name: /create agent/i })).toBeInTheDocument()
  })

  it("marks itself so the parts can take the phone layout at any width", () => {
    // The preview has to force the sheet layout at desktop width; the parts
    // key off this attribute via group-data-[mobile=true]/surface.
    const { container } = render(
      <CreateSurfaceFrame mobile>
        <CreateSurfaceBody>body</CreateSurfaceBody>
      </CreateSurfaceFrame>,
    )
    expect(container.firstElementChild).toHaveAttribute("data-mobile", "true")
  })

  it("does not claim to be mobile when it is not", () => {
    const { container } = render(
      <CreateSurfaceFrame>
        <CreateSurfaceBody>body</CreateSurfaceBody>
      </CreateSurfaceFrame>,
    )
    expect(container.firstElementChild).not.toHaveAttribute("data-mobile")
  })
})

describe("the discard guard", () => {
  beforeEach(() => cleanup())

  function Dirty({ dirty, onOpenChange }: { dirty: boolean; onOpenChange: (o: boolean) => void }) {
    return (
      <CreateSurface open onOpenChange={onOpenChange} dirty={dirty} discardLabel="this issue">
        <CreateSurfaceHeader title="New issue" onClose={() => onOpenChange(false)} />
        <CreateSurfaceBody>
          <input aria-label="Issue title" />
        </CreateSurfaceBody>
        <CreateSurfaceFooter onCancel={() => onOpenChange(false)} primaryLabel="Create" onPrimary={vi.fn()} />
      </CreateSurface>
    )
  }

  it("closes straight away when there is nothing to lose", () => {
    const onOpenChange = vi.fn()
    render(<Dirty dirty={false} onOpenChange={onOpenChange} />)
    fireEvent.click(screen.getByRole("button", { name: /close/i }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument()
  })

  it("asks before throwing away unsaved input", () => {
    const onOpenChange = vi.fn()
    render(<Dirty dirty onOpenChange={onOpenChange} />)

    fireEvent.click(screen.getByRole("button", { name: /close/i }))
    // Not closed yet — the guard intercepted.
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(screen.getByRole("alertdialog")).toHaveTextContent(/discard this issue/i)
  })

  it("keeps editing when you say so", () => {
    const onOpenChange = vi.fn()
    render(<Dirty dirty onOpenChange={onOpenChange} />)
    fireEvent.click(screen.getByRole("button", { name: /close/i }))
    fireEvent.click(screen.getByRole("button", { name: /keep editing/i }))
    expect(onOpenChange).not.toHaveBeenCalled()
  })

  it("closes once you confirm", () => {
    const onOpenChange = vi.fn()
    render(<Dirty dirty onOpenChange={onOpenChange} />)
    fireEvent.click(screen.getByRole("button", { name: /close/i }))
    fireEvent.click(screen.getByRole("button", { name: /^discard$/i }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  // Reported from a screenshot: the guard arrived in the primitive's own
  // clothes — bg-background, p-6, a 512px card and a blue confirm — on top of
  // the surface it belongs to, at the moment the user is deciding whether to
  // lose work. It is the same card as the surface now.
  it("wears the surface's chrome, not the primitive's defaults", () => {
    render(<Dirty dirty onOpenChange={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: /close/i }))

    const alert = screen.getByRole("alertdialog")
    expect(alert.className).toContain("bg-card")
    expect(alert.className).toContain("border-hairline")
    // The width override has to carry the primitive's own data-size variant,
    // or the two rules tie and source order leaves the card at max-w-lg.
    expect(alert.className).toContain("data-[size=default]:sm:max-w-[420px]")
    // Its own padding is zero: the header and footer bring the surface's.
    expect(alert.className).toContain("p-0")
  })

  it("makes the destructive answer look destructive", () => {
    render(<Dirty dirty onOpenChange={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: /close/i }))

    const discard = screen.getByRole("button", { name: /^discard$/i })
    expect(discard.className).toMatch(/destructive/)
    // And the way back out is not competing with it for attention.
    const keep = screen.getByRole("button", { name: /keep editing/i })
    expect(keep.className).not.toMatch(/bg-primary/)
  })
})

describe("CreateSurfaceRefusal", () => {
  beforeEach(() => cleanup())

  it("renders nothing until the server has said no", () => {
    const { container } = render(<CreateSurfaceRefusal message={null} />)
    expect(container).toBeEmptyDOMElement()
  })

  it("announces itself, because it appears while you are looking elsewhere", () => {
    render(<CreateSurfaceRefusal message="That slug is taken." />)
    const alert = screen.getByRole("alert")
    expect(alert).toHaveAttribute("aria-live", "assertive")
    expect(alert).toHaveTextContent("That slug is taken.")
  })

  it("renders a field list as rows, not as a sentence", () => {
    // A 400 naming three fields is a worklist. Prose makes you decode it.
    render(
      <CreateSurfaceRefusal
        message="Three fields were refused."
        fields={[
          { field: "slug", reason: "already in use" },
          { field: "container_cpus", reason: "must be between 0.01 and 512" },
        ]}
      />,
    )
    expect(screen.getByText("slug")).toBeInTheDocument()
    expect(screen.getByText(/already in use/)).toBeInTheDocument()
    expect(screen.getByText("container_cpus")).toBeInTheDocument()
  })

  it("offers retry only when it is given one", () => {
    const onRetry = vi.fn()
    const { rerender } = render(<CreateSurfaceRefusal message="Server error." onRetry={onRetry} />)
    fireEvent.click(screen.getByRole("button", { name: /try again/i }))
    expect(onRetry).toHaveBeenCalledTimes(1)

    // A 400 is not retryable — the caller omits onRetry and no button appears.
    rerender(<CreateSurfaceRefusal message="That slug is taken." />)
    expect(screen.queryByRole("button", { name: /try again/i })).not.toBeInTheDocument()
  })
})

describe("CreateSurfaceLoading", () => {
  beforeEach(() => cleanup())

  it("says it is busy to a screen reader, not just to the eye", () => {
    render(<CreateSurfaceLoading />)
    expect(screen.getByText("Loading")).toBeInTheDocument()
  })
})

// =============================================================================
// The four defects eleven parallel migrations found in this shell. Each of
// these fails on the version that shipped in the first commit.
// =============================================================================

describe("what the migrations caught", () => {
  beforeEach(() => cleanup())

  it("does not echo the title into the accessible tree", () => {
    // It used to render <DialogDescription className="sr-only">{title}</> to
    // silence Radix's warning. Screen readers said "New issue. New issue.",
    // and getByText(title) matched twice — two agents had to rewrite existing
    // assertions that were not wrong.
    render(
      <CreateSurface open onOpenChange={vi.fn()}>
        <CreateSurfaceHeader title="New issue" onClose={vi.fn()} />
        <CreateSurfaceBody>body</CreateSurfaceBody>
      </CreateSurface>,
    )
    expect(screen.getAllByText("New issue")).toHaveLength(1)
    expect(screen.getByRole("dialog")).not.toHaveAttribute("aria-describedby")
  })

  it("keeps an interactive context visible, because a phone still has to set it", () => {
    // New issue's `context` IS the crew selector and crew is required, so
    // hiding it below `sm` shipped a surface whose landing place could not be
    // chosen on a phone — and a child cannot un-hide itself under display:none.
    render(
      <CreateSurface open onOpenChange={vi.fn()}>
        <CreateSurfaceHeader
          keepContext
          context={<button type="button">Pick crew</button>}
          title="New issue"
          onClose={vi.fn()}
        />
        <CreateSurfaceBody>body</CreateSurfaceBody>
      </CreateSurface>,
    )
    const wrapper = screen.getByRole("button", { name: "Pick crew" }).parentElement
    expect(wrapper?.className ?? "").not.toContain("max-sm:hidden")
  })

  it("focuses itself on open so ⌘↵ is not dead before the first click", () => {
    // The shortcut moved from a window listener onto the content's onKeyDown,
    // and the shell suppresses Radix's auto-focus — so a surface with no
    // autofocused field left focus on the opener and the shortcut did nothing.
    const onSubmit = vi.fn()
    render(
      <CreateSurface open onOpenChange={vi.fn()} onSubmit={onSubmit}>
        <CreateSurfaceHeader title="Add integration" onClose={vi.fn()} />
        <CreateSurfaceBody>no fields here</CreateSurfaceBody>
      </CreateSurface>,
    )
    const dialog = screen.getByRole("dialog")
    expect(document.activeElement).toBe(dialog)

    fireEvent.keyDown(document.activeElement!, { key: "Enter", metaKey: true })
    expect(onSubmit).toHaveBeenCalledTimes(1)
  })

  it("returns focus to an external opener after the surface unmounts", async () => {
    const opener = document.createElement("button")
    opener.textContent = "Edit"
    document.body.append(opener)
    opener.focus()
    const { unmount } = render(
      <CreateSurface open restoreOpenerFocus onOpenChange={vi.fn()}>
        <CreateSurfaceHeader title="Edit routine" onClose={vi.fn()} />
      </CreateSurface>,
    )
    expect(document.activeElement).toBe(screen.getByRole("dialog"))
    unmount()
    await waitFor(() => expect(document.activeElement).toBe(opener))
    opener.remove()
  })

  it("names every step, which is how an e2e selector finds one", () => {
    // Naming chips by visible text alone broke e2e/create-crew-wizard.spec.ts
    // (getByLabel("Step 1: Identity")) and forced six unit edits.
    render(
      <CreateSurfaceSteps
        ariaLabel="Wizard progress"
        current={1}
        steps={[
          { id: "identity", label: "Identity" },
          { id: "lineup", label: "Lineup" },
        ]}
      />,
    )
    expect(screen.getByRole("navigation", { name: "Wizard progress" })).toBeInTheDocument()
    expect(screen.getByLabelText("Step 1: Identity")).toBeInTheDocument()
    expect(screen.getByLabelText("Step 2: Lineup")).toBeInTheDocument()
  })
})

describe("what the migrations asked for", () => {
  beforeEach(() => cleanup())

  it("renders a footer with no primary — and still a Cancel", () => {
    // A Pick surface whose action is the tile used to get no footer at all,
    // and therefore no Cancel, contradicting this shell's own rule.
    const onCancel = vi.fn()
    render(<CreateSurfaceFooter onCancel={onCancel} />)
    expect(screen.getByRole("button", { name: /cancel/i })).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /create/i })).not.toBeInTheDocument()
  })

  it("routes Cancel through the guard only when asked", () => {
    const onOpenChange = vi.fn()
    const onCancel = vi.fn()
    render(
      <CreateSurface open onOpenChange={onOpenChange} dirty>
        <CreateSurfaceHeader title="New crew" onClose={vi.fn()} />
        <CreateSurfaceBody>body</CreateSurfaceBody>
        <CreateSurfaceFooter guardCancel onCancel={onCancel} primaryLabel="Create" onPrimary={vi.fn()} />
      </CreateSurface>,
    )
    fireEvent.click(screen.getByRole("button", { name: /cancel/i }))
    expect(onCancel).not.toHaveBeenCalled()
    expect(screen.getByRole("alertdialog")).toBeInTheDocument()
  })

  it("carries a non-error band, because a dry run also passes", () => {
    render(<CreateSurfaceRefusal tone="ok" message="Dry run passed." />)
    const band = screen.getByRole("status")
    expect(band).toHaveTextContent("Dry run passed.")
    expect(band).toHaveAttribute("aria-live", "polite")
  })

  it("gives a field refusal a third rank instead of flattening it", () => {
    render(
      <CreateSurfaceRefusal
        message="One reference could not be bound."
        fields={[{ field: "routine:nightly-sweep", reason: "no routine of that slug", detail: "(used by 2 panels)" }]}
      />,
    )
    expect(screen.getByText("(used by 2 panels)")).toBeInTheDocument()
  })

  it("lets a pill carry a prop-driven glyph the icon slot cannot type", () => {
    render(
      <CreateSurfacePill leading={<span data-testid="swatch" />}>Urgent</CreateSurfacePill>,
    )
    expect(screen.getByTestId("swatch")).toBeInTheDocument()
  })

  it("lets a body opt out of being the scrollport", () => {
    const { container } = render(
      <CreateSurfaceBody padded={false} scroll={false}>
        editor
      </CreateSurfaceBody>,
    )
    const cls = container.firstElementChild?.className ?? ""
    expect(cls).not.toContain("overflow-y-auto")
    expect(cls).not.toContain("sm:px-5")
  })
})

// =============================================================================
// presentation="page" — the same room without the door (#2519).
//
// The routine editor outgrew an 800px card: a two-column step editor needs the
// content area. What must NOT change on the way out of the modal is the part
// the modal was enforcing: one header, one footer outside the scrollport, ⌘↵,
// and the discard guard on every exit.
// =============================================================================

describe("CreateSurface as a page", () => {
  beforeEach(() => cleanup())

  it("does not advertise Esc in its footer, because a page ignores it", () => {
    render(
      <CreateSurface open onOpenChange={vi.fn()} presentation="page" ariaLabel="Page">
        <CreateSurfaceHeader title="Page" onClose={vi.fn()} />
        <CreateSurfaceBody>body</CreateSurfaceBody>
        <CreateSurfaceFooter primaryLabel="Save" onPrimary={vi.fn()} onCancel={vi.fn()} />
      </CreateSurface>,
    )
    expect(screen.queryByText(/Esc/)).toBeNull()
    expect(screen.getByText(/to confirm/)).toBeInTheDocument()
  })

  function Page(props: {
    dirty?: boolean
    open?: boolean
    onOpenChange?: (o: boolean) => void
    onSubmit?: () => void
  }) {
    const onOpenChange = props.onOpenChange ?? vi.fn()
    return (
      <CreateSurface
        open={props.open ?? true}
        presentation="page"
        size="lg"
        dirty={props.dirty}
        discardLabel="this routine"
        onOpenChange={onOpenChange}
        onSubmit={props.onSubmit}
      >
        <CreateSurfaceHeader
          concept="routines"
          title="Edit recipe"
          description="Nothing here is live until you publish and confirm."
          onClose={() => onOpenChange(false)}
        />
        <CreateSurfaceBody>
          <input aria-label="Name" />
        </CreateSurfaceBody>
        <CreateSurfaceFooter
          onCancel={() => onOpenChange(false)}
          primaryLabel="Publish"
          onPrimary={vi.fn()}
        />
      </CreateSurface>
    )
  }

  it("renders no dialog, no overlay and no size class — a section that fills its parent", () => {
    const { container } = render(<Page />)
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument()
    expect(document.querySelector('[data-slot="dialog-overlay"]')).toBeNull()

    const section = container.querySelector('[data-slot="create-surface-page"]')!
    expect(section.tagName).toBe("SECTION")
    expect(section.className).toContain("h-full")
    expect(section.className).toContain("min-h-0")
    expect(section.className).toContain("flex-col")
    // `size` is the dialog's business; the parent decides a page's width.
    expect(section.className).not.toMatch(/max-w-\[/)
  })

  it("makes the title the page's h1 and keeps the description as plain text", () => {
    render(<Page />)
    const h1 = screen.getByRole("heading", { level: 1 })
    expect(h1.textContent?.trim()).toBe("Edit recipe")
    expect(screen.getByText("Nothing here is live until you publish and confirm.").tagName).toBe("P")
    // Radix's title/description primitives would throw outside a Dialog root;
    // the header has to pick the plain elements on its own.
    expect(screen.queryByRole("heading", { level: 2 })).not.toBeInTheDocument()
  })

  it("routes the footer Cancel through the discard guard when dirty", () => {
    const onOpenChange = vi.fn()
    render(<Page dirty onOpenChange={onOpenChange} />)
    fireEvent.click(screen.getByRole("button", { name: /cancel/i }))
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(screen.getByRole("alertdialog")).toHaveTextContent(/discard this routine/i)

    fireEvent.click(screen.getByRole("button", { name: /^discard$/i }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it("guards the header × the same way", () => {
    const onOpenChange = vi.fn()
    render(<Page dirty onOpenChange={onOpenChange} />)
    fireEvent.click(screen.getByRole("button", { name: /close/i }))
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(screen.getByRole("alertdialog")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /keep editing/i }))
    expect(onOpenChange).not.toHaveBeenCalled()
  })

  it("closes straight away when clean", () => {
    const onOpenChange = vi.fn()
    render(<Page dirty={false} onOpenChange={onOpenChange} />)
    fireEvent.click(screen.getByRole("button", { name: /cancel/i }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument()
  })

  it("submits on ⌘↵ but ignores Esc — a page is not dismissed", () => {
    const onSubmit = vi.fn()
    const onOpenChange = vi.fn()
    render(<Page onSubmit={onSubmit} onOpenChange={onOpenChange} />)
    const field = screen.getByLabelText("Name")
    fireEvent.keyDown(field, { key: "Enter", metaKey: true })
    fireEvent.keyDown(field, { key: "Enter", ctrlKey: true })
    expect(onSubmit).toHaveBeenCalledTimes(2)

    fireEvent.keyDown(field, { key: "Escape" })
    expect(onOpenChange).not.toHaveBeenCalled()
  })

  it("renders nothing when closed, like the dialog", () => {
    const { container } = render(<Page open={false} />)
    expect(container.querySelector('[data-slot="create-surface-page"]')).toBeNull()
  })
})

// =============================================================================
// The sheet's drag handle. It is aria-hidden by design (a pointer-only
// duplicate of the header's ×), so it is reached by its class here, not a role.
// =============================================================================

describe("the sheet grabber", () => {
  function grabber() {
    const el = document.querySelector<HTMLElement>('[data-slot="dialog-content"] .cursor-grab')
    expect(el, "no grabber rendered inside the dialog content").toBeTruthy()
    return el!
  }

  function withSheetHeight(px: number) {
    const sheet = document.querySelector<HTMLElement>('[data-slot="dialog-content"]')!
    sheet.getBoundingClientRect = () => ({ height: px } as DOMRect)
    return sheet
  }

  beforeEach(() => {
    cleanup()
    HTMLElement.prototype.setPointerCapture ??= () => {}
    HTMLElement.prototype.releasePointerCapture ??= () => {}
  })

  it("dismisses on a release past a third of the sheet", async () => {
    const onOpenChange = vi.fn()
    render(<Harness onOpenChange={onOpenChange} />)
    withSheetHeight(600)
    const g = grabber()
    fireEvent.pointerDown(g, { clientY: 100, pointerId: 1 })
    fireEvent.pointerMove(g, { clientY: 400, pointerId: 1 })
    fireEvent.pointerUp(g, { clientY: 400, pointerId: 1 })
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
  })

  it("springs back, and only that, when the browser cancels the gesture", () => {
    // A scroll or a system gesture claiming the pointer cancels the drag with
    // its coordinates wherever that happened. Reading the dismissal threshold
    // off that event closed a sheet nobody let go of.
    const onOpenChange = vi.fn()
    render(<Harness onOpenChange={onOpenChange} />)
    const sheet = withSheetHeight(600)
    const g = grabber()
    fireEvent.pointerDown(g, { clientY: 100, pointerId: 1 })
    fireEvent.pointerMove(g, { clientY: 400, pointerId: 1 })
    expect(sheet.style.transform, "sheet did not follow the drag").toBe("translateY(300px)")

    fireEvent.pointerCancel(g, { clientY: 400, pointerId: 1 })
    expect(sheet.style.transform, "sheet did not spring back").toBe("")
    expect(onOpenChange, "a cancelled drag dismissed the sheet").not.toHaveBeenCalled()
  })
})

describe("CreateSurfaceFooter inside a form", () => {
  beforeEach(() => cleanup())

  it("Cancel closes without submitting the form", () => {
    const onSubmit = vi.fn((e: { preventDefault: () => void }) => e.preventDefault())
    const onCancel = vi.fn()
    render(
      <form onSubmit={onSubmit}>
        <CreateSurfaceFooter onCancel={onCancel} guardCancel={false} primaryLabel="Save" onPrimary={vi.fn()} />
      </form>,
    )
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
    expect(onCancel).toHaveBeenCalledTimes(1)
    expect(onSubmit).not.toHaveBeenCalled()
  })
})

describe("CreateSurface — blocking, full-height phone sheet, header without ×, footer without Cancel", () => {
  it("a blocking surface ignores Esc and outside clicks, has no grabber and an opaque overlay", () => {
    const onOpenChange = vi.fn()
    render(
      <CreateSurface open onOpenChange={onOpenChange} blocking phoneHeight="full" size="sm">
        <CreateSurfaceHeader title="Acme is unavailable" />
        <CreateSurfaceFooter hint={null} primaryLabel="Retry" onPrimary={() => {}} />
      </CreateSurface>,
    )
    const dialog = screen.getByRole("dialog", { name: "Acme is unavailable" })
    fireEvent.keyDown(dialog, { key: "Escape" })
    fireEvent.pointerDown(document.body)
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(screen.getByRole("dialog")).toBeInTheDocument()
    expect(dialog).toHaveAttribute("data-blocking")
    expect(dialog.className).toMatch(/max-sm:h-dvh/)
    expect(dialog.querySelector(".cursor-grab")).toBeNull()
    expect(document.querySelector('[data-slot="dialog-overlay"]')?.className).toMatch(/\bbg-background\b/)
    // Header without onClose: no ×. Footer without onCancel: no Cancel.
    expect(screen.queryByRole("button", { name: "Close" })).toBeNull()
    expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull()
    expect(screen.getByRole("button", { name: "Retry" })).toBeInTheDocument()
  })

  it("on a phone the sheet stands on the keyboard while a field has focus", () => {
    render(<CreateSurface open onOpenChange={() => {}}><CreateSurfaceHeader title="New thing" /></CreateSurface>)
    const dialog = screen.getByRole("dialog", { name: "New thing" })
    expect(dialog.className).toContain("max-sm:in-data-typing:bottom-[var(--keyboard-inset,0px)]")
    expect(dialog.className).toContain("max-sm:in-data-typing:max-h-[calc(92dvh-var(--keyboard-inset,0px))]")
    // An animated height would leave the field behind the footer when it is brought back into view.
    expect(dialog.className).toContain("max-sm:in-data-typing:transition-none")
  })

  it("a full-height sheet stays full height above the keyboard while a field has focus", () => {
    render(<CreateSurface open onOpenChange={() => {}} phoneHeight="full"><CreateSurfaceHeader title="New thing" /></CreateSurface>)
    const { className } = screen.getByRole("dialog", { name: "New thing" })
    expect(className).toContain("max-sm:in-data-typing:h-[calc(100dvh-var(--keyboard-inset,0px))]")
    expect(className).toContain("max-sm:in-data-typing:max-h-[calc(100dvh-var(--keyboard-inset,0px))]")
    // The other sheets' cap would shrink it to 92% as soon as a field is tapped.
    expect(className).not.toContain("92dvh")
  })

  it("by default the surface is dismissible, keeps its grabber and grows with the content", () => {
    const onOpenChange = vi.fn()
    render(
      <CreateSurface open onOpenChange={onOpenChange}>
        <CreateSurfaceHeader title="New thing" onClose={() => onOpenChange(false)} />
      </CreateSurface>,
    )
    const dialog = screen.getByRole("dialog", { name: "New thing" })
    expect(dialog).not.toHaveAttribute("data-blocking")
    expect(dialog.className).not.toMatch(/max-sm:h-dvh/)
    expect(dialog.querySelector(".cursor-grab")).not.toBeNull()
    fireEvent.keyDown(dialog, { key: "Escape" })
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })
})
