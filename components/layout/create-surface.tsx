"use client"

import * as React from "react"
import { ArrowLeft, Check, ChevronDown, ChevronRight, Search, TriangleAlert, X } from "lucide-react"

import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"
import { Spinner } from "@/components/ui/spinner"
import { ConceptIcon, type SurfaceIconComponent } from "@/components/ui/concept-icon"
import type { AccentName } from "@/lib/concept-accents"
import { Dialog, DialogContent, DialogDescription, DialogTitle } from "@/components/ui/dialog"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"

/**
 * CreateSurface — the canonical shell for everything a SubBar action opens.
 *
 * SubBar already unified the DOORS (`New issue`, `Import`, `Add secret`…): one
 * row, one primary, one ghost, identical sizing on every page. What sits BEHIND
 * those doors never got the same treatment, and the audit in
 * docs/prd/create-surface-parity.md §2 counts the result: three different modal shells (Radix Dialog, a hand-rolled
 * `fixed inset-0` with `bg-black/50`, and another with
 * `bg-background/70 backdrop-blur-md`), eleven widths, two corner radii, four
 * title sizes and eight ways of drawing the confirm button, across twelve entry
 * points. The blur is the one people name without prompting — two doors out of
 * twelve frost the page behind them, so those two feel like a different
 * application.
 *
 * This is that treatment. Every create/import surface mounts the same Radix
 * Dialog, so overlay, focus trap, Esc, scroll lock and the accessible name are
 * one implementation rather than twelve; the parts below fix the geometry the
 * twelve had each chosen for themselves.
 *
 *   ┌─────────────────────────────────────────────┐
 *   │ ▣ context › Title                       [×] │  Header  — coloured icon
 *   ├─────────────────────────────────────────────┤
 *   │ ① ─── ② ─── ③ ─── ④                        │  Steps   — optional
 *   ├─────────────────────────────────────────────┤
 *   │                                             │
 *   │  Body — the ONLY scrollport                 │  Body
 *   │   · Section / Grid / Field / Choice         │
 *   │   · Disclosure for everything advanced      │
 *   │                                             │
 *   ├─────────────────────────────────────────────┤
 *   │ [pill] [pill] [pill]                        │  Pills   — optional
 *   ├─────────────────────────────────────────────┤
 *   │ ⌘↵ to create · Esc      Cancel   [ Create ] │  Footer  — never scrolls
 *   └─────────────────────────────────────────────┘
 *
 * Rules the shell enforces rather than documents:
 *
 *  · ONE overlay. `bg-black/50`, from the shared DialogOverlay. No blur, ever —
 *    a surface that frosts the page reads as a different product.
 *  · FOUR widths (sm/md/lg/xl), picked once per surface and constant for its
 *    whole life. `New crew` currently grows 680 → 940px between step 1 and
 *    step 2, which moves the footer out from under the cursor mid-flow.
 *  · The FOOTER IS OUTSIDE THE SCROLLPORT. The body scrolls; the primary
 *    action is always reachable without scrolling to find it.
 *  · EXACTLY ONE primary. Everything else is `ghost`, and Cancel is always
 *    present, always leftmost of the action group, always in the same place.
 *  · ⌘↵ submits and Esc cancels on every surface, wired here — not re-added by
 *    hand in each dialog, where nine of twelve forgot it.
 *
 * ── The phone is a second shell, not a narrower first one ────────────────
 *
 * Below `sm` the surface stops being a centred card and becomes a BOTTOM
 * SHEET: anchored to the bottom edge, rounded on top only, capped at 92dvh,
 * entering by sliding up rather than zooming in. That is not decoration. A
 * centred dialog on a phone puts its primary action in the middle of the
 * screen — the hardest place on the device to reach one-handed — and a
 * full-screen takeover throws away the context you were looking at. A sheet
 * puts the action at the thumb and keeps the page visible above it.
 *
 * Three consequences the parts below implement, and which the twelve surfaces
 * being replaced get wrong in eleven cases:
 *
 *  1. `dvh`, not `vh`. Mobile Safari's `vh` counts the collapsed toolbar, so a
 *     `85vh` sheet is taller than the visible viewport and its footer sits
 *     under the browser chrome.
 *  2. 44px touch targets. Every control that is `h-7`/`h-8` on a pointer
 *     device grows on a phone — below ~44px the tap-target guidance in every
 *     platform HIG stops being met, and an `h-8` button here is 29px.
 *
 *     Read that last number twice: this project sets `--spacing: 0.23rem`
 *     (globals.css), not Tailwind's default 0.25rem, so the WHOLE spacing
 *     scale is 92% of what its name suggests. `h-11` is 40.5px, not 44 — it
 *     was measured at 40.4688px on an iPhone 13 viewport before this comment
 *     existed. **`h-12` (44.16px) is the touch-target class in this repo.**
 *     Anyone porting a `h-11` recipe from Tailwind's own docs will land 8%
 *     short and never notice, because 40px still looks fine.
 *
 *  3. `env(safe-area-inset-bottom)`. The footer pads itself past the home
 *     indicator instead of tucking the primary action underneath it.
 *
 * ── Why every mobile class is written twice ──────────────────────────────
 *
 * Once as `max-sm:` (the real breakpoint) and once under
 * `data-[mobile=true]` / `group-data-[mobile=true]/surface` (a preview frame
 * that forces the phone layout at desktop width — see `CreateSurfaceFrame`,
 * which is how the two versions are rendered side by side; §6.13). The pair
 * cannot be
 * generated at runtime: Tailwind's scanner reads source text, so a composed
 * class name is never emitted. Verbose, and the only version that works.
 *
 * ── A surface that has outgrown the modal ────────────────────────────────
 *
 * `presentation="page"` mounts the same header/body/footer in a plain
 * `<section>` filling its parent instead of a Dialog — no overlay, no focus
 * trap, no Esc, no size class. The routine editor is the first user (#2519):
 * a two-column step editor does not fit an 800px card. The discard guard
 * and ⌘↵ come along unchanged; the title becomes the page's `<h1>`.
 *
 * Pair it with `sub-bar.tsx`: SubBarPrimary/SubBarSecondary are the door,
 * CreateSurface is the room. Neither should be re-implemented per page.
 */

export type CreateSurfaceSize = "sm" | "md" | "lg" | "xl"

/** Re-exported so a caller writes one import, not three. */
export type { SurfaceIconComponent as SurfaceIcon }

/**
 * Fixed widths. Not a free-form `max-w-*` per caller, which is how the product
 * arrived at 448 / 512 / 560 / 576 / 640 / 672 / 680 / 720 / 768 / 940 / 1100px
 * for what is conceptually the same object.
 *
 *   sm  480  one question — a file to pick, a provider to choose
 *   md  640  a form — the New-issue shape, the default
 *   lg  800  a form beside a preview, or a browsable list
 *   xl  960  a catalogue with tiles; the widest anything is allowed to be
 */
const SIZE_CLASS: Record<CreateSurfaceSize, string> = {
  sm: "sm:max-w-[480px]",
  md: "sm:max-w-[640px]",
  lg: "sm:max-w-[800px]",
  xl: "sm:max-w-[960px]",
}

/**
 * Whether the surface is inside a Radix Dialog.
 *
 * The header wants `DialogTitle`/`DialogDescription` so the modal gets a
 * correct accessible name and Radix stops warning about a missing
 * description — but those primitives THROW outside a `Dialog` root, which is
 * exactly what `CreateSurfaceFrame` is. Rendering plain heading elements there
 * keeps one header component for both shells; the alternative (a second
 * header for previews) is how the twelve surfaces got here in the first place.
 */
const InDialog = React.createContext(true)

/**
 * Which element the header's title renders as.
 *
 * `h2` inside a dialog and inside a preview frame — both sit on a page that
 * already has its own `h1`. A surface mounted as the PAGE (`presentation=
 * "page"`) is that page's main content, so its title is the `h1`.
 */
const HeadingTag = React.createContext<"h1" | "h2">("h2")

/**
 * Wraps a dismissal so the guard sees it.
 *
 * The first cut of the guard only covered Esc and the overlay click, because
 * those are the two the shell owns. The header's × and the footer's Cancel are
 * wired by the CALLER, so they went straight past it — which is precisely the
 * defect the guard exists to prevent, inverted. A test caught it before this
 * shipped, and the lesson is in the shape of the fix: the shell cannot guard a
 * route it does not own, so it has to hand the callers a wrapper.
 *
 * Default is the identity function: outside a CreateSurface, and inside one
 * that is not dirty, `guard(fn)` is exactly `fn()`.
 */
const CloseGuard = React.createContext<(run: () => void) => void>((run) => run())

/**
 * The guarded-dismissal wrapper for a surface's own controls.
 *
 * `CreateSurfaceHeader` uses it for its × already. Reach for it directly when
 * a surface has another way out — a "Cancel" that really means close, a
 * "Discard" link. The footer's Cancel is deliberately NOT guarded on your
 * behalf: half the surfaces overload it as "back out of this panel", and
 * prompting someone about unsaved work for closing a colour picker is worse
 * than not prompting at all.
 */
export function useCreateSurfaceClose() {
  return React.useContext(CloseGuard)
}

/** Geometry shared by the real dialog and the preview frame. */
const SHELL_BASE = "group/surface flex flex-col gap-0 overflow-hidden bg-card"

/** Bottom-sheet geometry, at the phone breakpoint and under a forcing frame. */
const SHELL_SHEET = [
  "max-sm:inset-x-0 max-sm:bottom-0 max-sm:top-auto max-sm:w-full max-sm:max-w-none",
  "max-sm:translate-x-0 max-sm:translate-y-0",
  "max-sm:max-h-[92dvh] max-sm:rounded-b-none max-sm:rounded-t-2xl max-sm:border-x-0 max-sm:border-b-0",
  // While a field has focus the sheet stands on the on-screen keyboard (layout/phone-keyboard), so its footer stays in reach.
  "max-sm:in-data-typing:bottom-[var(--keyboard-inset,0px)] max-sm:in-data-typing:max-h-[calc(92dvh-var(--keyboard-inset,0px))] max-sm:in-data-typing:transition-none",
  // Slide up rather than zoom in; cancel the base card's zoom so the two
  // animations do not fight.
  "max-sm:data-[state=open]:slide-in-from-bottom max-sm:data-[state=closed]:slide-out-to-bottom",
  "max-sm:data-[state=open]:zoom-in-100 max-sm:data-[state=closed]:zoom-out-100",
].join(" ")

export interface CreateSurfaceProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  /**
   * The surface has unsaved input.
   *
   * When true, Esc and an overlay click ask before throwing it away. This
   * belongs to the SHELL and not to the caller for the same reason ⌘↵ does:
   * the shell owns those two dismissals, so a per-page guard can only cover
   * the close BUTTON and will be silently bypassed by the two routes people
   * actually use. `page-editor.tsx` is the one surface that got this right
   * today, and it had to hand-roll its whole modal to do it.
   */
  dirty?: boolean
  /** What the confirm says. Default is generic; name the thing when you can. */
  discardLabel?: React.ReactNode
  /** Explain what closing loses when this surface also has durable drafts. */
  discardDescription?: React.ReactNode
  /** Fixed for the surface's whole life — do not vary it per step. */
  size?: CreateSurfaceSize
  /**
   * ⌘↵ / Ctrl↵. Wired once here so no surface has to remember it. No-op when
   * the form is not submittable — guard inside the handler.
   */
  onSubmit?: () => void
  /** Accessible name when the header title is not the whole story. */
  ariaLabel?: string
  /** Restore the opener when the caller does not use a Radix DialogTrigger. */
  restoreOpenerFocus?: boolean
  /** A stable opener when a transient menu item disappears after opening. */
  restoreFocusTo?: HTMLElement | null
  /**
   * How the surface is mounted.
   *
   * `"dialog"` (the default) is the Radix modal described above: overlay,
   * focus trap, Esc, scroll lock. `"page"` renders the SAME header, body and
   * footer chrome in a plain `<section>` that fills its parent — for a
   * surface that has outgrown a modal and lives in a route's content area
   * (the routine editor, #2519). No overlay, no focus trap, no Esc; ⌘↵ still
   * submits, the discard guard still covers the header × and the footer
   * Cancel (both reach `onOpenChange(false)`), and `size` does not apply —
   * the parent decides the width. The header's title becomes the page's
   * `<h1>`; the layout, not the surface, owns the breadcrumb.
   */
  presentation?: "dialog" | "page"
  /**
   * A state the person cannot dismiss, only resolve (the unavailable
   * workspace): Esc, an overlay click and the phone sheet's drag do nothing,
   * there is no grabber, and the overlay is the opaque page ground — nothing
   * behind it shows through. Pair it with a header without `onClose`.
   */
  blocking?: boolean
  /**
   * Phone sheet height. `"auto"` (default) grows with the content up to 92 %
   * of the viewport; `"full"` fills it, for a surface whose body is a list or
   * a blocking state that should own the screen.
   */
  phoneHeight?: "auto" | "full"
  className?: string
  children: React.ReactNode
}

/** Phone sheet that fills the viewport (CreateSurface `phoneHeight="full"`). */
const SHELL_SHEET_FULL = "max-sm:h-dvh max-sm:max-h-dvh max-sm:rounded-none max-sm:in-data-typing:h-[calc(100dvh-var(--keyboard-inset,0px))] max-sm:in-data-typing:max-h-[calc(100dvh-var(--keyboard-inset,0px))]"

export function CreateSurface({
  open,
  onOpenChange,
  dirty = false,
  discardLabel,
  discardDescription,
  size = "md",
  onSubmit,
  ariaLabel,
  restoreOpenerFocus = false,
  restoreFocusTo,
  presentation = "dialog",
  blocking = false,
  phoneHeight = "auto",
  className,
  children,
}: CreateSurfaceProps) {
  const contentRef = React.useRef<HTMLDivElement>(null)
  const openerRef = React.useRef<HTMLElement | null>(null)
  const [confirmingDiscard, setConfirmingDiscard] = React.useState(false)
  // What to run once the person confirms. Held in a ref rather than state so
  // confirming does not depend on a render landing first.
  const pendingRef = React.useRef<(() => void) | null>(null)

  // A save that lands while the question is up closes the surface: the question
  // goes with it instead of staying behind on its own.
  React.useEffect(() => {
    if (open) return
    pendingRef.current = null
    setConfirmingDiscard(false)
  }, [open])

  const guard = React.useCallback(
    (run: () => void) => {
      if (!dirty) {
        run()
        return
      }
      pendingRef.current = run
      setConfirmingDiscard(true)
    },
    [dirty],
  )

  // Only intercept CLOSING, and only while there is something to lose.
  const requestOpenChange = React.useCallback(
    (next: boolean) => {
      if (next) {
        onOpenChange(true)
        return
      }
      guard(() => onOpenChange(false))
    },
    [guard, onOpenChange],
  )

  const handleKeyDown = React.useCallback(
    (e: React.KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
        e.preventDefault()
        onSubmit?.()
      }
    },
    [onSubmit],
  )

  /* An AlertDialog, not a second CreateSurface: this is a decision with two
     answers and no form, which is what AlertDialog is for. Keeping the
     distinction is half of why there were three modal shells.

     It wears the surface's chrome all the same. Left on the primitive's
     defaults it was a bg-background card with p-6, a 512px width and a
     blue confirm — a different dialog language arriving on top of the one
     the user is looking at, at the moment they are deciding whether to
     lose work. Same card, same hairline header and footer, same paddings,
     and the destructive answer is red because it destroys something.

     Shared by both presentations: a page loses unsaved input exactly the
     way a dialog does. */
  const discardGuard = (
    <AlertDialog open={confirmingDiscard} onOpenChange={setConfirmingDiscard}>
      {/* The width override carries the primitive's own `data-[size=default]`
          variant. Without it the two rules tie on specificity and source order
          decides, which left the card at max-w-lg. */}
      <AlertDialogContent className="gap-0 overflow-hidden border-hairline bg-card p-0 data-[size=default]:sm:max-w-[420px]">
        <AlertDialogHeader className="shrink-0 space-y-0 border-b border-hairline px-4 py-2.5 text-left sm:px-5 sm:py-3">
          <div className="flex items-center gap-2">
            <span className="flex h-6 w-6 shrink-0 items-center justify-center rounded-md bg-destructive/15 text-destructive">
              <TriangleAlert className="h-3.5 w-3.5" />
            </span>
            <AlertDialogTitle className="min-w-0 truncate text-sm font-semibold text-foreground">
              Discard {discardLabel ?? "this"}?
            </AlertDialogTitle>
          </div>
        </AlertDialogHeader>
        <AlertDialogDescription className="px-4 py-3.5 text-xs leading-relaxed text-muted-foreground sm:px-5 sm:py-4">
          {discardDescription ?? "You have unsaved input. Closing throws it away — there is no draft."}
        </AlertDialogDescription>
        <AlertDialogFooter className="shrink-0 gap-2 border-t border-hairline px-4 py-2.5 sm:space-x-0 sm:px-5 sm:py-3">
          <AlertDialogCancel
            variant="ghost"
            size="sm"
            onClick={() => { pendingRef.current = null }}
            className="mt-0 text-xs text-muted-foreground hover:text-foreground coarse:h-[44px] coarse:text-sm"
          >
            Keep editing
          </AlertDialogCancel>
          <AlertDialogAction
            variant="destructive"
            size="sm"
            onClick={() => {
              setConfirmingDiscard(false)
              const run = pendingRef.current
              pendingRef.current = null
              run?.()
            }}
            className="text-xs coarse:h-[44px] coarse:text-sm"
          >
            Discard
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )

  if (presentation === "page") {
    // Same open/closed contract as the dialog: closed renders nothing, so a
    // caller can keep one `open` flag for both presentations.
    if (!open) return null
    return (
      <>
        <section
          aria-label={ariaLabel}
          data-slot="create-surface-page"
          // Focusable so ⌘↵ has somewhere to land when no field has focus,
          // but not auto-focused: a page does not steal focus on mount.
          tabIndex={-1}
          onKeyDown={handleKeyDown}
          className={cn(SHELL_BASE, "h-full min-h-0 w-full outline-none", className)}
        >
          <InDialog.Provider value={false}>
            <HeadingTag.Provider value="h1">
              <CloseGuard.Provider value={guard}>{children}</CloseGuard.Provider>
            </HeadingTag.Provider>
          </InDialog.Provider>
        </section>
        {discardGuard}
      </>
    )
  }

  return (
    <>
    <Dialog open={open} onOpenChange={blocking ? undefined : requestOpenChange}>
      <DialogContent
        ref={contentRef}
        aria-label={ariaLabel}
        data-blocking={blocking || undefined}
        overlayClassName={blocking ? "bg-background" : undefined}
        onEscapeKeyDown={blocking ? (e) => e.preventDefault() : undefined}
        onInteractOutside={blocking ? (e) => e.preventDefault() : undefined}
        // Radix's own opt-out for the missing-description warning. The header
        // renders a description when it has one and nothing when it does not;
        // echoing the title into an sr-only node to silence the warning is what
        // made screen readers say "New project. New project.".
        aria-describedby={undefined}
        showCloseButton={false}
        onKeyDown={handleKeyDown}
        tabIndex={-1}
        // Focus goes to the first real field, not to the close button, so the
        // surface opens ready to type — but if the caller has no field to
        // focus, focus must still land INSIDE the surface, or ⌘↵ never reaches
        // the handler above and the shell's headline promise is silently false
        // until the user clicks. A field's own autoFocus runs after this and
        // wins, so this is a floor, not an override.
        onOpenAutoFocus={(e) => {
          e.preventDefault()
          openerRef.current = document.activeElement instanceof HTMLElement
            ? document.activeElement
            : null
          contentRef.current?.focus({ preventScroll: true })
        }}
        onCloseAutoFocus={(e) => {
          const opener = restoreFocusTo ?? openerRef.current
          if (restoreOpenerFocus && opener?.isConnected) {
            e.preventDefault()
            opener.focus({ preventScroll: true })
          }
        }}
        className={cn(SHELL_BASE, "p-0", "sm:max-h-[min(85vh,720px)]", SIZE_CLASS[size], SHELL_SHEET, phoneHeight === "full" && SHELL_SHEET_FULL, className)}
      >
        {/* A sheet that cannot be dismissed has nothing to drag. */}
        {!blocking && <SheetGrabber />}
        <CloseGuard.Provider value={guard}>{children}</CloseGuard.Provider>
      </DialogContent>
    </Dialog>

    {discardGuard}
    </>
  )
}

/**
 * The same chrome without a Dialog around it.
 *
 * Two uses. A review surface can render the phone version inside a handset
 * frame at desktop width, which a portalled dialog cannot do — the retired
 * proposal page was the first user, see docs/prd/create-surface-parity.md
 * §6.13; and a create flow that has outgrown a modal (the page editor is the
 * standing candidate) can be embedded in a route with its geometry intact
 * rather than forked.
 *
 * `mobile` forces the phone layout regardless of viewport — that is what makes
 * a desktop/phone side-by-side honest, because both columns are this component.
 */
export function CreateSurfaceFrame({
  size = "md",
  mobile = false,
  className,
  children,
}: {
  size?: CreateSurfaceSize
  mobile?: boolean
  className?: string
  children: React.ReactNode
}) {
  return (
    <div
      data-mobile={mobile || undefined}
      className={cn(
        SHELL_BASE,
        "w-full border border-hairline shadow-lg",
        mobile ? "h-full rounded-none" : cn("rounded-lg", SIZE_CLASS[size]),
        className,
      )}
    >
      {/* No grabber here: this frame is the chrome without a Dialog around
          it, so there is nothing for the drag to move and nothing to dismiss.
          A bar that cannot be dragged is the affordance this stopped being. */}
      <InDialog.Provider value={false}>{children}</InDialog.Provider>
    </div>
  )
}

/**
 * The sheet's drag affordance. Phone only — a card does not need a handle.
 *
 * It used to be decoration: an `aria-hidden` bar with no handler on it, so
 * every bottom sheet in the app advertised a gesture that did not exist
 * anywhere in the codebase (#2483). It drags now.
 *
 * The gesture starts on the handle only, never on the body, so it cannot
 * steal a scroll from the content — which is the usual way a hand-rolled
 * sheet drag goes wrong. Release past a third of the sheet's height, or with
 * enough speed to mean it, dismisses; anything less springs back.
 *
 * It dismisses by asking Radix to close rather than by calling a close
 * function: the grabber is rendered outside the surface's own CloseGuard
 * provider, and `Dialog`'s `onOpenChange` is guarded anyway — so Escape is the
 * one route that already carries the unsaved-work prompt, and the one the back
 * button uses too.
 */
const DISMISS_FRACTION = 0.33
const DISMISS_VELOCITY = 0.5 // px per ms

function SheetGrabber() {
  const drag = React.useRef<{ startY: number; startedAt: number; sheet: HTMLElement } | null>(null)

  const setOffset = (sheet: HTMLElement, dy: number | null) => {
    if (dy === null) {
      // Spring back, then hand styling back to the class: an inline transition
      // left behind would override it on every later state change.
      sheet.style.transition = "transform 180ms ease-out"
      sheet.style.transform = ""
      window.setTimeout(() => {
        sheet.style.transition = ""
      }, 200)
      return
    }
    sheet.style.transition = "none"
    sheet.style.transform = `translateY(${dy}px)`
  }

  const onPointerDown = (e: React.PointerEvent<HTMLDivElement>) => {
    const sheet = e.currentTarget.closest<HTMLElement>('[data-slot="dialog-content"]')
    if (!sheet) return
    drag.current = { startY: e.clientY, startedAt: performance.now(), sheet }
    e.currentTarget.setPointerCapture(e.pointerId)
  }

  const onPointerMove = (e: React.PointerEvent<HTMLDivElement>) => {
    if (!drag.current) return
    // Downward only: dragging a bottom sheet up is not a gesture, and letting
    // it follow would lift the sheet off the bottom edge it is anchored to.
    setOffset(drag.current.sheet, Math.max(0, e.clientY - drag.current.startY))
  }

  const onPointerUp = (e: React.PointerEvent<HTMLDivElement>) => {
    const d = drag.current
    if (!d) return
    drag.current = null
    const dy = Math.max(0, e.clientY - d.startY)
    const velocity = dy / Math.max(1, performance.now() - d.startedAt)
    const far = dy > d.sheet.getBoundingClientRect().height * DISMISS_FRACTION
    setOffset(d.sheet, null)
    if (far || velocity > DISMISS_VELOCITY) {
      document.dispatchEvent(
        new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
      )
    }
  }

  // A cancelled gesture is not a release. The browser cancels when something
  // else claims the pointer — a scroll, a system gesture, the tab losing
  // focus — and the event's coordinates are wherever that happened, so
  // reading the threshold off it dismissed a sheet nobody let go of. The
  // sheet springs back and nothing else.
  const onPointerCancel = () => {
    const d = drag.current
    if (!d) return
    drag.current = null
    setOffset(d.sheet, null)
  }

  return (
    <div
      // Still aria-hidden, deliberately. It is a pointer-only convenience that
      // duplicates the header's ×, and giving it a button role while leaving
      // it out of the tab order would announce a control nobody can reach by
      // keyboard. Assistive technology gets the labelled × instead.
      aria-hidden
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerUp={onPointerUp}
      onPointerCancel={onPointerCancel}
      className="hidden shrink-0 cursor-grab touch-none justify-center pt-2 pb-0.5 active:cursor-grabbing max-sm:flex group-data-[mobile=true]/surface:flex"
    >
      <span className="h-1 w-9 rounded-full bg-foreground/20" />
    </div>
  )
}

/* --------------------------------------------------------------------------
 * Header — `context › Title`, a coloured icon, optional back arrow, one close.
 * ------------------------------------------------------------------------ */

export interface CreateSurfaceHeaderProps {
  /**
   * What this is being created INSIDE — a crew, a workspace, a page. Rendered
   * demoted before the title with a chevron, which is the New-issue idiom and
   * the only one of the twelve that answers "where will this land?" before you
   * have filled anything in. Hidden on a phone, where the row has no width to
   * spare and the title is the thing that has to survive.
   */
  context?: React.ReactNode
  title: React.ReactNode
  /** One line under the title. Keep it to what the title cannot say. */
  description?: React.ReactNode
  /** A CONCEPT_ICON key — supplies the glyph AND its colour. */
  concept?: string
  /** An explicit glyph for things that are not product concepts. */
  icon?: SurfaceIconComponent
  /** Override the icon's colour. */
  accent?: AccentName
  /** Renders the back arrow. Absent = no arrow, not a disabled one. */
  onBack?: () => void
  /**
   * The ×. Omit it only for a surface that cannot be dismissed (a blocking
   * state); then no close button renders at all, rather than one that does
   * nothing.
   */
  onClose?: () => void
  /** The name of the ×, for a surface that speaks another language. */
  closeLabel?: string
  /** Right of the title, left of the close — step counters, a mode switch. */
  meta?: React.ReactNode
  /**
   * Keep `context` visible on a phone.
   *
   * `context` is hidden below `sm` because it is normally a breadcrumb and the
   * row has no width to spare. On New issue it is the CREW SELECTOR, and crew
   * is required — so hiding it shipped a surface whose landing place could not
   * be chosen on a phone, with no caller-side workaround (a child cannot
   * un-hide itself under a `display:none` parent). Set this whenever `context`
   * is interactive.
   */
  keepContext?: boolean
}

export function CreateSurfaceHeader({
  context,
  title,
  description,
  concept,
  icon,
  accent,
  onBack,
  onClose,
  closeLabel = "Close",
  meta,
  keepContext = false,
}: CreateSurfaceHeaderProps) {
  const inDialog = React.useContext(InDialog)
  const guard = React.useContext(CloseGuard)
  const Heading = React.useContext(HeadingTag)
  const Title = inDialog ? DialogTitle : React.Fragment
  const titleProps = inDialog ? { asChild: true as const } : {}

  return (
    <div className="shrink-0 border-b border-hairline px-4 py-3 sm:px-5 sm:py-3.5">
      <div className="flex items-start gap-3">
        {onBack && (
          <Button
            variant="ghost"
            size="icon-xs"
            onClick={onBack}
            aria-label="Back"
            className="-ml-1 shrink-0 text-muted-foreground hover:text-foreground coarse:h-[44px] coarse:w-[44px] group-data-[mobile=true]/surface:h-[44px] group-data-[mobile=true]/surface:w-[44px]"
          >
            <ArrowLeft className="h-4 w-4" />
          </Button>
        )}

        {/* v67: a 32 px tile, a 15 px bold title and one line under it. */}
        {(concept || icon) && (
          <ConceptIcon concept={concept} icon={icon} accent={accent} variant="chip" size="md" />
        )}

        <div className="min-w-0 flex-1">
          {/* One title element spanning the whole path. Two headings side by
              side would make the accessible name "IssuesNew issue". A plain
              context is no longer drawn (v67 has no breadcrumb) but stays in
              the name for assistive technology; an interactive one (New
              issue's crew picker) is still shown. */}
          <Title {...titleProps}>
            <Heading className="flex min-w-0 items-center gap-1.5">
              {context != null && (
                <>
                  <span
                    className={cn(
                      "truncate font-normal text-muted-foreground",
                      keepContext ? "" : "sr-only",
                    )}
                  >
                    {context}
                  </span>
                  <ChevronRight
                    aria-hidden
                    className={cn("h-3 w-3 shrink-0 text-muted-foreground-soft", !keepContext && "hidden")}
                  />
                  {/* A real text node, or the accessible name concatenates:
                   * the chevron is an icon and contributes nothing, so
                   * without this the computed name was "SMONew issue". */}
                  <span className="sr-only"> › </span>
                </>
              )}
              <span className="type-dialog-title truncate text-foreground">{title}</span>
            </Heading>
          </Title>

          {/* No description means NO node.
           *
           * This used to render `<DialogDescription className="sr-only">{title}`
           * to silence Radix's missing-description warning. The cost was a
           * screen reader reading "New project. New project." and
           * `getByText(title)` matching twice. The warning is silenced
           * properly instead — `CreateSurface` passes
           * `aria-describedby={undefined}` to DialogContent. */}
          {description != null &&
            (inDialog ? (
              <DialogDescription className="mt-0.5 truncate text-label text-muted-foreground">
                {description}
              </DialogDescription>
            ) : (
              <p className="mt-0.5 truncate text-label text-muted-foreground">{description}</p>
            ))}
        </div>

        {meta && (
          <div className="flex shrink-0 items-center gap-2 text-xs tabular-nums text-muted-foreground">
            {meta}
          </div>
        )}

        {onClose && (
          <Button
            variant="ghost"
            size="icon-xs"
            onClick={() => guard(onClose)}
            aria-label={closeLabel}
            className="-mr-1 shrink-0 text-muted-foreground hover:text-foreground coarse:h-[44px] coarse:w-[44px] group-data-[mobile=true]/surface:h-[44px] group-data-[mobile=true]/surface:w-[44px]"
          >
            <X className="h-4 w-4" />
          </Button>
        )}
      </div>
    </div>
  )
}

/* --------------------------------------------------------------------------
 * Steps — chips on a pointer device, a progress bar on a phone.
 * ------------------------------------------------------------------------ */

export interface CreateSurfaceStep {
  id: string
  label: string
}

export function CreateSurfaceSteps({
  steps,
  current,
  onJump,
  ariaLabel = "Steps",
  allowJumpAhead = false,
}: {
  steps: CreateSurfaceStep[]
  /** Index into `steps`, 0-based. */
  current: number
  /** Called for completed steps, or any step when allowJumpAhead is enabled. */
  onJump?: (index: number) => void
  /** Independent editor sections can opt into free navigation. Wizards stay gated. */
  allowJumpAhead?: boolean
  /** Names the landmark. "Add credential steps", "Wizard progress". */
  ariaLabel?: string
}) {
  const pct = steps.length > 1 ? ((current + 1) / steps.length) * 100 : 100

  // A <nav>, because two migrations wrapped this in one by hand to keep an
  // existing landmark test green — and every chip carries "Step N: Label",
  // because naming them by visible text alone broke
  // e2e/create-crew-wizard.spec.ts and forced six unit assertions to change
  // that were not wrong.
  return (
    <nav aria-label={ariaLabel} className="shrink-0 border-b border-hairline px-4 py-2 sm:px-5">
      {/* Pointer device: the whole path, so you can see what is still coming
          and click back into what you already answered. */}
      <div className="flex items-center gap-1 overflow-x-auto max-sm:hidden group-data-[mobile=true]/surface:hidden [&::-webkit-scrollbar]:hidden [-ms-overflow-style:none] [scrollbar-width:none]">
        {steps.map((step, i) => {
          const done = i < current
          const active = i === current
          return (
            <React.Fragment key={step.id}>
              {i > 0 && <span className="h-px w-3 shrink-0 bg-border" aria-hidden />}
              <button
                type="button"
                aria-label={`Step ${i + 1}: ${step.label}`}
                aria-current={active ? "step" : undefined}
                disabled={(!done && !allowJumpAhead) || !onJump}
                onClick={() => (done || allowJumpAhead) && onJump?.(i)}
                className={cn(
                  "flex shrink-0 items-center gap-1.5 rounded-full px-2 py-1 text-xs transition-colors",
                  active && "bg-primary/15 font-medium text-primary-hover",
                  done && "cursor-pointer text-muted-foreground hover:text-foreground",
                  !active && !done && (allowJumpAhead ? "cursor-pointer text-muted-foreground hover:text-foreground" : "cursor-default text-muted-foreground-soft"),
                )}
              >
                <span
                  className={cn(
                    "flex h-4 w-4 shrink-0 items-center justify-center rounded-full text-[10px] font-medium tabular-nums",
                    active ? "bg-primary/25 text-primary-hover" : "bg-muted text-muted-foreground",
                  )}
                >
                  {i + 1}
                </span>
                <span className="whitespace-nowrap">{step.label}</span>
              </button>
            </React.Fragment>
          )
        })}
      </div>

      {/* Phone: five chips do not fit, and a strip that scrolls sideways hides
          exactly the information it exists to give. A bar plus the count says
          the same thing in one line. */}
      <div className="hidden max-sm:block group-data-[mobile=true]/surface:block">
        <div className="flex items-baseline justify-between gap-2">
          <span className="truncate text-xs font-medium text-foreground">{steps[current]?.label}</span>
          <span className="shrink-0 text-[11px] tabular-nums text-muted-foreground">
            {current + 1} / {steps.length}
          </span>
        </div>
        <div
          role="progressbar"
          aria-valuemin={1}
          aria-valuemax={steps.length}
          aria-valuenow={current + 1}
          className="mt-1.5 h-1 w-full overflow-hidden rounded-full bg-muted"
        >
          <span
            className="block h-full rounded-full bg-primary transition-[width] duration-200"
            style={{ width: `${pct}%` }}
          />
        </div>
      </div>
    </nav>
  )
}

/* --------------------------------------------------------------------------
 * Body — the one scrollport.
 * ------------------------------------------------------------------------ */

export interface CreateSurfaceBodyProps extends React.ComponentProps<"div"> {
  /**
   * Off for a body that brings its own padding, or that IS a full-bleed
   * editor. Do not reach for `className="p-0"` — the padding is declared at
   * two breakpoints, so an unprefixed `p-0` loses to `sm:px-5 sm:py-4` in
   * tailwind-merge and you need the `sm:` twin as well. Three separate
   * migrations landed on that trap before this prop existed.
   */
  padded?: boolean
  /**
   * Off for a body that manages its own inner scrollports — a two-pane editor,
   * a virtualised list. The body stays the flex child that shrinks; it just
   * stops being the thing that scrolls.
   */
  scroll?: boolean
}

export function CreateSurfaceBody({
  padded = true,
  scroll = true,
  className,
  children,
  ...props
}: CreateSurfaceBodyProps) {
  return (
    <div
      // The scrollport, nameable. Tests asserting "the primary is NOT in the
      // scrollport" were reaching for it as the surface's first direct <div>,
      // which is SheetGrabber — so the assertion held no matter where the
      // button was. Declared before the spread so a caller can still override.
      data-slot="create-surface-body"
      className={cn(
        // min-h-0 is what actually lets this shrink inside the flex column;
        // without it the body pushes the footer off a short viewport.
        "min-h-0 flex-1",
        scroll ? "overflow-y-auto overscroll-contain" : "overflow-hidden",
        padded && "px-4 py-3.5 sm:px-5 sm:py-4",
        className,
      )}
      {...props}
    >
      {children}
    </div>
  )
}

/**
 * The touch-target class for a caller's own `<input>` / `<select>`.
 *
 * The shell grows its OWN controls at the phone breakpoint, but a body full of
 * bare inputs belongs to the surface, and four migrations each re-derived
 * 44.16px by hand — one of them landed on `h-11` (40.5px) doing it, which is
 * exactly the `--spacing: 0.23rem` trap this file warns about at the top.
 */
export const CREATE_SURFACE_INPUT = "h-8 text-xs coarse:h-[44px] coarse:text-base"

/* --------------------------------------------------------------------------
 * Structure inside the body — Section, Grid, Field, Choice, ToggleRow,
 * Disclosure. Enough to lay out the product's largest create form (New agent,
 * twenty fields) without a single bespoke wrapper.
 * ------------------------------------------------------------------------ */

/** A titled group of fields. The rule the twelve surfaces lacked: fields that
 *  belong together say so, instead of being separated by a bare `space-y-4`. */
export function CreateSurfaceSection({
  title,
  hint,
  concept,
  icon,
  accent,
  className,
  children,
  ...props
}: Omit<React.ComponentProps<"section">, "title"> & {
  title?: React.ReactNode
  hint?: React.ReactNode
  concept?: string
  icon?: SurfaceIconComponent
  accent?: AccentName
  className?: string
  children: React.ReactNode
}) {
  return (
    <section className={cn("flex flex-col gap-2.5", className)} {...props}>
      {title != null && (
        <div className="flex items-center gap-1.5">
          {(concept || icon) && <ConceptIcon concept={concept} icon={icon} accent={accent} size="sm" />}
          <h3 className="text-[12px] font-semibold text-foreground/75">{title}</h3>
          {/* A hint that truncates to "— a template fills the persona, model and t…"
              is worse than no hint. The section title survives; this does not. */}
          {hint != null && (
            <span className="truncate text-[11px] text-muted-foreground-soft max-sm:hidden group-data-[mobile=true]/surface:hidden">
              — {hint}
            </span>
          )}
        </div>
      )}
      {children}
    </section>
  )
}

/** Two columns on a pointer device, one on a phone. Side-by-side fields at
 *  360px are two half-width fields, which is worse than one full-width one. */
export function CreateSurfaceGrid({
  cols = 2,
  className,
  children,
}: {
  cols?: 2 | 3
  className?: string
  children: React.ReactNode
}) {
  return (
    <div
      className={cn(
        "grid gap-3",
        cols === 2
          ? "sm:grid-cols-2 group-data-[mobile=true]/surface:grid-cols-1"
          : "sm:grid-cols-3 group-data-[mobile=true]/surface:grid-cols-1",
        className,
      )}
    >
      {children}
    </div>
  )
}

/** A labelled field for everything that is not the title. */
export function CreateSurfaceField({
  label,
  hint,
  error,
  htmlFor,
  required = false,
  className,
  children,
}: {
  label: React.ReactNode
  hint?: React.ReactNode
  /** A refusal that belongs to this field (e.g. a server `field: "slug"`
   *  conflict). Shown in place of the hint; give the control
   *  `aria-describedby={`${htmlFor}-error`}` so it is announced with it. */
  error?: React.ReactNode
  htmlFor?: string
  /** Renders the marker. The FORM still validates — this only says so early. */
  required?: boolean
  className?: string
  children: React.ReactNode
}) {
  return (
    <div className={cn("flex min-w-0 flex-col gap-1.5", className)}>
      <label
        htmlFor={htmlFor}
        className="flex items-center gap-1 text-[12px] font-semibold text-muted-foreground"
      >
        {label}
        {required && (
          <span className="text-destructive" aria-hidden>
            *
          </span>
        )}
      </label>
      {children}
      {error != null ? (
        <span role="alert" id={htmlFor ? `${htmlFor}-error` : undefined} className="text-[11px] leading-relaxed text-destructive">
          {error}
        </span>
      ) : (
        hint != null && <span className="text-[11px] leading-relaxed text-muted-foreground-soft">{hint}</span>
      )}
    </div>
  )
}

/** A row of mutually exclusive chips — role, tool profile, lead mode. Beats a
 *  `<select>` for three or four short options: every option is visible, and on
 *  a phone the tap target is the whole chip rather than a 16px caret. */
export function CreateSurfaceChoice<T extends string>({
  value,
  options,
  onChange,
  ariaLabel,
}: {
  value: T
  options: { value: T; label: React.ReactNode; hint?: string }[]
  onChange: (value: T) => void
  ariaLabel?: string
}) {
  return (
    <div role="radiogroup" aria-label={ariaLabel} className="flex flex-wrap gap-1.5">
      {options.map((o) => {
        const active = o.value === value
        return (
          <button
            key={o.value}
            type="button"
            role="radio"
            aria-checked={active}
            title={o.hint}
            onClick={() => onChange(o.value)}
            className={cn(
              "h-8 rounded-md border px-2.5 text-xs font-medium transition-colors",
              "coarse:h-[44px] max-sm:flex-1 coarse:px-3 group-data-[mobile=true]/surface:h-[44px] group-data-[mobile=true]/surface:flex-1",
              active
                ? "border-primary/40 bg-primary/15 text-primary-hover"
                : "border-hairline bg-foreground/[0.03] text-muted-foreground hover:bg-foreground/[0.07] hover:text-foreground",
            )}
          >
            {o.label}
          </button>
        )
      })}
    </div>
  )
}

/** Label + explanation + a control on the right. The shape every boolean
 *  setting wants, and which four surfaces each drew differently. */
export function CreateSurfaceToggleRow({
  label,
  hint,
  concept,
  icon,
  accent,
  control,
}: {
  label: React.ReactNode
  hint?: React.ReactNode
  concept?: string
  icon?: SurfaceIconComponent
  accent?: AccentName
  control: React.ReactNode
}) {
  return (
    <div className="flex items-center gap-3 rounded-lg border border-hairline bg-foreground/[0.02] px-3 py-2.5">
      {(concept || icon) && <ConceptIcon concept={concept} icon={icon} accent={accent} size="sm" />}
      <div className="min-w-0 flex-1">
        <div className="text-[13px] font-medium text-foreground">{label}</div>
        {hint != null && <div className="mt-0.5 text-[11px] leading-relaxed text-muted-foreground">{hint}</div>}
      </div>
      <div className="shrink-0">{control}</div>
    </div>
  )
}

/**
 * Everything that has a right answer already.
 *
 * The alternative the product currently ships is worse in both directions: New
 * agent hides five real settings behind an "Advanced" that looks like a link,
 * and New crew promotes container internals to a step of their own, so a
 * four-question flow reads as five. A disclosure that names what is inside it
 * and says what the defaults currently are is the honest middle.
 */
export function CreateSurfaceDisclosure({
  label,
  summary,
  defaultOpen = false,
  concept,
  icon,
  accent,
  children,
}: {
  label: React.ReactNode
  /** What is inside, and what it currently says. Shown while collapsed. */
  summary?: React.ReactNode
  defaultOpen?: boolean
  concept?: string
  icon?: SurfaceIconComponent
  accent?: AccentName
  children: React.ReactNode
}) {
  const [open, setOpen] = React.useState(defaultOpen)

  return (
    <div className="overflow-hidden rounded-lg border border-hairline bg-foreground/[0.02]">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
        // min-h-12, not py-3. The padding put this at 41.6px on a phone —
        // 2.4 under the floor, and invisible as a bug because it LOOKS
        // generous. `--spacing: 0.23rem` is why: py-3 is 11px a side, not 12,
        // and it is added to a 19px line rather than to 44. Callers cannot
        // patch it either; this component takes no className.
        className="flex w-full items-center gap-2 px-3 py-2.5 text-left transition-colors hover:bg-foreground/[0.03] coarse:min-h-[44px] max-sm:py-3 group-data-[mobile=true]/surface:min-h-[44px] group-data-[mobile=true]/surface:py-3"
      >
        {(concept || icon) && <ConceptIcon concept={concept} icon={icon} accent={accent} size="sm" />}
        <span className="shrink-0 text-[13px] font-medium text-foreground">{label}</span>
        {summary != null && !open && (
          <span className="min-w-0 flex-1 truncate text-[11px] text-muted-foreground-soft">{summary}</span>
        )}
        <ChevronDown
          className={cn(
            "ml-auto h-4 w-4 shrink-0 text-muted-foreground transition-transform duration-150",
            open && "rotate-180",
          )}
        />
      </button>
      {open && <div className="flex flex-col gap-3 border-t border-hairline px-3 py-3">{children}</div>}
    </div>
  )
}

/* --------------------------------------------------------------------------
 * Fields — the borderless title/description pair from New issue, which is the
 * one input treatment in the product that does not look like a form.
 * ------------------------------------------------------------------------ */

export function CreateSurfaceTitleInput({ className, ...props }: React.ComponentProps<"input">) {
  return (
    <input
      type="text"
      className={cn(
        "w-full bg-transparent text-base font-medium text-foreground outline-none placeholder:text-muted-foreground/50",
        // The box is as tall as its line on a desktop, which is the look. On a
        // phone that is a 24px target for the first thing you are asked to
        // type, so it gets padding rather than a border it should not have.
        "max-sm:py-2.5 group-data-[mobile=true]/surface:py-2.5",
        className,
      )}
      {...props}
    />
  )
}

export function CreateSurfaceDescriptionInput({ className, ...props }: React.ComponentProps<"textarea">) {
  return (
    <textarea
      rows={3}
      className={cn(
        "w-full resize-none bg-transparent text-sm text-foreground/90 outline-none placeholder:text-muted-foreground/40",
        className,
      )}
      {...props}
    />
  )
}

/* --------------------------------------------------------------------------
 * Pills — the metadata row. One height, one radius, one hover.
 * ------------------------------------------------------------------------ */

export function CreateSurfacePills({ className, children }: React.ComponentProps<"div">) {
  return (
    <div
      className={cn(
        "shrink-0 flex items-center gap-1.5 border-t border-hairline px-4 py-2 sm:flex-wrap sm:px-5",
        // A phone wraps six pills onto three rows and eats a third of the
        // sheet. One scrolling row keeps the body where it was.
        "max-sm:flex-nowrap max-sm:overflow-x-auto group-data-[mobile=true]/surface:flex-nowrap group-data-[mobile=true]/surface:overflow-x-auto",
        "[&::-webkit-scrollbar]:hidden [-ms-overflow-style:none] [scrollbar-width:none]",
        className,
      )}
    >
      {children}
    </div>
  )
}

export interface CreateSurfacePillProps extends React.ComponentProps<"button"> {
  icon?: SurfaceIconComponent
  concept?: string
  accent?: AccentName
  /**
   * An arbitrary node before the label, winning over `icon`/`concept`.
   *
   * `SurfaceIconComponent` takes className and style only, so a prop-driven
   * glyph (`<PriorityIcon priority=… />`, `<StatusIcon status=… />`) or a
   * coloured swatch cannot be an icon at all. Three migrations put those in as
   * children and lost the pill's sizing contract; this is where they go.
   */
  leading?: React.ReactNode
  /** Set = the pill carries a value, so it renders at full strength. */
  set?: boolean
  /** Read-only facts (a status the surface does not let you change). */
  readOnly?: boolean
}

export function CreateSurfacePill({
  icon,
  concept,
  accent,
  leading,
  set = false,
  readOnly = false,
  className,
  children,
  ...props
}: CreateSurfacePillProps) {
  return (
    <button
      type="button"
      {...props}
      // AFTER the spread, not before. `disabled` is not destructured, so it
      // rides along in `props`; with the spread applied last a caller passing
      // an explicit `disabled={false}` overwrote this and a read-only pill —
      // the surface's statement of a fact it will not let you change — became
      // clickable.
      disabled={readOnly || props.disabled}
      className={cn(
        "flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap rounded-md border border-hairline bg-foreground/[0.04] px-2.5 text-xs transition-colors",
        // h-12, not h-10. The phone twin was here all along and it was short:
        // `--spacing: 0.23rem` makes h-10 36.8px, measured on an iPhone 13,
        // against the 44 every platform guideline asks for. h-11 does not
        // reach it either (40.5) — h-12 is the touch-target class in this
        // repo, and this is the control New issue and New project are made of.
        "coarse:px-3 coarse:text-sm group-data-[mobile=true]/surface:px-3",
        "coarse:h-[44px] group-data-[mobile=true]/surface:h-[44px]",
        !readOnly && "hover:bg-foreground/[0.08]",
        readOnly && "cursor-default",
        set ? "text-foreground/85" : "text-muted-foreground",
        className,
      )}
    >
      {leading ?? (
        (icon || concept) && (
          <ConceptIcon
            concept={concept}
            icon={icon}
            accent={accent ?? (set ? undefined : "slate")}
            size="sm"
            className="h-3.5 w-3.5"
          />
        )
      )}
      {children}
    </button>
  )
}

/* --------------------------------------------------------------------------
 * Tiles — the "pick one of these" grid. Add integration, Add secret's shape
 * step and New routine's three doors each drew their own; this is the one.
 * ------------------------------------------------------------------------ */

export interface CreateSurfaceTileProps extends Omit<React.ComponentProps<"button">, "title"> {
  icon?: SurfaceIconComponent
  concept?: string
  accent?: AccentName
  /**
   * An arbitrary node in the icon slot, winning over `icon`/`concept`.
   *
   * A brand mark that already carries its own tinted tile (ProviderMark, a
   * CrewIcon with a status ring) renders a tile inside a tile in the wrong
   * colour when forced through ConceptIcon. Two catalogues hand-rolled a copy
   * of this component's class list rather than accept that.
   */
  leading?: React.ReactNode
  title: React.ReactNode
  description?: React.ReactNode
  /** Right-hand annotation — a count, a tier badge, "recommended". */
  meta?: React.ReactNode
  selected?: boolean
}

export function CreateSurfaceTile({
  icon,
  concept,
  accent,
  leading,
  title,
  description,
  meta,
  selected = false,
  className,
  ...props
}: CreateSurfaceTileProps) {
  return (
    <button
      type="button"
      aria-pressed={selected}
      className={cn(
        "group/tile flex w-full items-start gap-3 rounded-lg border p-3 text-left transition-colors",
        "max-sm:p-3.5 group-data-[mobile=true]/surface:p-3.5",
        // A tile that cannot be picked has to look it. Without this a
        // `disabled` tile keeps the hover border and the full-strength label,
        // so the only feedback is the click doing nothing.
        "disabled:pointer-events-none disabled:opacity-45",
        selected
          ? "border-primary/40 bg-primary/[0.08]"
          : "border-hairline bg-foreground/[0.02] hover:border-border hover:bg-foreground/[0.05]",
        className,
      )}
      {...props}
    >
      {leading ?? (
        (icon || concept) && (
          <ConceptIcon concept={concept} icon={icon} accent={accent} variant="chip" size="md" />
        )
      )}
      <span className="min-w-0 flex-1">
        <span className="flex items-center gap-2">
          <span className="truncate text-[13px] font-medium text-foreground">{title}</span>
          {meta != null && <span className="ml-auto shrink-0 text-[11px] text-muted-foreground">{meta}</span>}
        </span>
        {description != null && (
          <span className="mt-0.5 block text-xs leading-relaxed text-muted-foreground">{description}</span>
        )}
      </span>
    </button>
  )
}

/* --------------------------------------------------------------------------
 * Picker — the avatar / icon / brand chooser.
 *
 * Four of these exist today and all four are liked: the agent avatar picker
 * (style grid + quick-pick faces + seed), the crew icon picker (colour row +
 * searchable grid of 345 icons), the project icon picker (the same grid, plus
 * category chips) and the credential brand picker. They are good, and none of
 * this changes what they contain.
 *
 * What it changes is that they were four components with four containers: two
 * nested Radix dialogs, one popover anchored to a field, and one inline panel.
 * A nested dialog over a create dialog is two overlays deep — on a phone that
 * is a sheet on top of a sheet, and the back gesture dismisses the wrong one.
 *
 * So the picker is a PANEL INSIDE the surface, not a second modal over it. The
 * surface swaps its body, the header grows its back arrow (which the shell
 * already has), and the footer's primary becomes "Use this". One overlay, one
 * Esc, one back affordance, and it works unchanged on a phone.
 *
 * The parts are optional because the four differ in what they need, not in how
 * they look:
 *
 *   preview     ✓ ✓ ✓ ✓   the big live sample, always first
 *   inherit       ✓   ✓   "Follow the crew" / "Use the brand default"
 *   palette       ✓ ✓     the colour row
 *   categories        ✓   the chips above the search
 *   search        ✓ ✓ ✓   with a live count
 *   grid        ✓ ✓ ✓ ✓   the choices
 *   extra       ✓         quick-pick faces + the seed field
 * ------------------------------------------------------------------------ */

export interface CreateSurfacePickerOption {
  id: string
  /** Accessible name for the cell — the grid is icons, so this is not optional. */
  label: string
  /** What the cell draws. */
  render: React.ReactNode
}

export interface CreateSurfacePickerProps {
  /** The big live sample of the current choice. */
  preview: React.ReactNode
  /** One line under the preview saying what the choice affects. */
  previewHint?: React.ReactNode
  /**
   * The "don't choose" row. Present on the two pickers that inherit — an agent
   * follows its crew, a credential follows its brand — because "inherit" is a
   * real answer and a grid with no selected cell cannot express it.
   */
  inherit?: {
    label: React.ReactNode
    hint?: React.ReactNode
    preview?: React.ReactNode
    active: boolean
    onSelect: () => void
  }
  palette?: {
    value: string
    options: { id: string; dot: string }[]
    onChange: (id: string) => void
    label?: React.ReactNode
  }
  categories?: {
    value: string | null
    options: string[]
    onChange: (value: string | null) => void
  }
  search?: {
    value: string
    onChange: (value: string) => void
    placeholder?: string
  }
  options: CreateSurfacePickerOption[]
  value: string | null
  onChange: (id: string) => void
  /** Under the grid — the avatar picker's quick-pick row and seed field. */
  extra?: React.ReactNode
  /** Cells per row on a pointer device. A phone always gets 5. */
  columns?: 5 | 6 | 8
  /**
   * Caption each cell with its label.
   *
   * On for the avatar picker, off for the icon ones, and that asymmetry is
   * the content's, not a preference: twenty-five DiceBear styles are told
   * apart by NAME ("Adventurer" vs "Adventurer Neutral" render nearly the
   * same face at 28px), while 345 icons are told apart by SHAPE and a caption
   * under each would be four screens of six-point text.
   */
  captions?: boolean
}

export function CreateSurfacePicker({
  preview,
  previewHint,
  inherit,
  palette,
  categories,
  search,
  options,
  value,
  onChange,
  extra,
  columns = 6,
  captions = false,
}: CreateSurfacePickerProps) {
  return (
    <div className="flex flex-col gap-4">
      {/* ── Preview ─────────────────────────────────────────────────────── */}
      <div className="flex flex-col items-center gap-1.5 rounded-lg border border-hairline bg-foreground/[0.02] py-4">
        {preview}
        {previewHint != null && (
          <span className="px-4 text-center text-[11px] text-muted-foreground-soft">{previewHint}</span>
        )}
      </div>

      {/* ── Inherit ─────────────────────────────────────────────────────── */}
      {inherit && (
        <button
          type="button"
          aria-pressed={inherit.active}
          onClick={inherit.onSelect}
          className={cn(
            "flex items-center gap-3 rounded-lg border p-2.5 text-left transition-colors",
            inherit.active
              ? "border-primary/40 bg-primary/[0.08]"
              : "border-hairline bg-foreground/[0.02] hover:bg-foreground/[0.05]",
          )}
        >
          {inherit.preview}
          <span className="min-w-0 flex-1">
            <span className="block text-[13px] font-medium text-foreground">{inherit.label}</span>
            {inherit.hint != null && (
              <span className="mt-0.5 block text-[11px] text-muted-foreground">{inherit.hint}</span>
            )}
          </span>
          {inherit.active && <Check className="h-4 w-4 shrink-0 text-primary-hover" />}
        </button>
      )}

      {/* ── Colour ──────────────────────────────────────────────────────── */}
      {palette && (
        <CreateSurfaceField label={palette.label ?? "Colour"}>
          <div className="flex flex-wrap gap-2" role="radiogroup" aria-label="Colour">
            {palette.options.map((c) => (
              <button
                key={c.id}
                type="button"
                role="radio"
                aria-checked={palette.value === c.id}
                aria-label={c.id}
                onClick={() => palette.onChange(c.id)}
                style={{ backgroundColor: c.dot }}
                className={cn(
                  "h-7 w-7 rounded-lg transition-all coarse:h-9 coarse:w-9 group-data-[mobile=true]/surface:h-9 group-data-[mobile=true]/surface:w-9",
                  palette.value === c.id
                    ? "ring-2 ring-ring ring-offset-2 ring-offset-card"
                    : "opacity-60 hover:opacity-100",
                )}
              />
            ))}
          </div>
        </CreateSurfaceField>
      )}

      {/* ── Categories ──────────────────────────────────────────────────── */}
      {categories && (
        <div className="flex flex-wrap gap-1.5">
          {categories.options.map((c) => {
            const active = categories.value === c
            return (
              <button
                key={c}
                type="button"
                aria-pressed={active}
                onClick={() => categories.onChange(active ? null : c)}
                className={cn(
                  "h-7 rounded-full border px-2.5 text-[11px] capitalize transition-colors coarse:h-9 group-data-[mobile=true]/surface:h-9",
                  active
                    ? "border-primary/40 bg-primary/15 text-primary-hover"
                    : "border-hairline bg-foreground/[0.03] text-muted-foreground hover:text-foreground",
                )}
              >
                {c}
              </button>
            )
          })}
        </div>
      )}

      {/* ── Search + count ──────────────────────────────────────────────── */}
      {search && (
        <div className="flex items-center gap-2">
          <div className="relative min-w-0 flex-1">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground-soft" />
            <input
              value={search.value}
              onChange={(e) => search.onChange(e.target.value)}
              placeholder={search.placeholder ?? "Search…"}
              aria-label={search.placeholder ?? "Search"}
              className="h-8 w-full rounded-md border border-hairline bg-background pl-8 pr-2 text-xs text-foreground outline-none transition-colors focus:border-primary coarse:h-[44px] coarse:text-sm group-data-[mobile=true]/surface:h-[44px] group-data-[mobile=true]/surface:text-sm"
            />
          </div>
          <span className="shrink-0 text-[11px] tabular-nums text-muted-foreground-soft">
            {options.length}
          </span>
        </div>
      )}

      {/* ── The grid ────────────────────────────────────────────────────── */}
      {options.length === 0 ? (
        <p className="rounded-lg border border-dashed border-border/60 px-3 py-6 text-center text-xs text-muted-foreground">
          Nothing matches that.
        </p>
      ) : (
        <div
          role="radiogroup"
          aria-label="Choices"
          className={cn(
            // A fixed height, not an unbounded grid: 345 icons inside a body
            // that already scrolls gives you two nested scrollports and no way
            // to reach the footer.
            "grid max-h-[280px] gap-1.5 overflow-y-auto overscroll-contain rounded-lg border border-hairline bg-foreground/[0.02] p-2",
            "grid-cols-5",
            columns === 6 && "sm:grid-cols-6",
            columns === 8 && "sm:grid-cols-8",
          )}
        >
          {options.map((o) => {
            const active = o.id === value
            return (
              <button
                key={o.id}
                type="button"
                role="radio"
                aria-checked={active}
                aria-label={o.label}
                title={o.label}
                onClick={() => onChange(o.id)}
                className={cn(
                  // A fixed minimum, not `aspect-square`: in an 800px dialog a
                  // square cell in a five-column grid is 150px tall, and the
                  // 28px glyph inside it floats in the middle of nothing.
                  "flex min-h-[3.25rem] flex-col items-center justify-center gap-1 rounded-md border p-1.5 transition-colors",
                  active
                    ? "border-primary/50 bg-primary/15"
                    : "border-transparent hover:border-border hover:bg-foreground/[0.06]",
                )}
              >
                {o.render}
                {captions && (
                  <span
                    className={cn(
                      "w-full truncate text-center text-[10px] leading-tight",
                      active ? "text-primary-hover" : "text-muted-foreground",
                    )}
                  >
                    {o.label}
                  </span>
                )}
              </button>
            )
          })}
        </div>
      )}

      {extra}
    </div>
  )
}

/* --------------------------------------------------------------------------
 * Dropzone — Import page, Import skill and Import routine each drew a
 * different dashed box. `htmlFor` + `sr-only`, never `hidden`: display:none
 * takes the input out of the tab order, which makes Import mouse-only.
 * ------------------------------------------------------------------------ */

export function CreateSurfaceDropzone({
  id,
  accept,
  fileName,
  placeholder = "Choose a file",
  icon,
  concept,
  accent,
  onFile,
}: {
  id: string
  accept?: string
  fileName?: string | null
  placeholder?: string
  icon?: SurfaceIconComponent
  concept?: string
  accent?: AccentName
  onFile: (file: File) => void
}) {
  return (
    <label
      htmlFor={id}
      className="flex cursor-pointer items-center gap-2.5 rounded-lg border border-dashed border-border p-3.5 transition-colors hover:border-primary/40 hover:bg-primary/[0.04] focus-within:ring-1 focus-within:ring-ring max-sm:p-5 group-data-[mobile=true]/surface:p-5"
    >
      {(icon || concept) && <ConceptIcon concept={concept} icon={icon} accent={accent} size="md" />}
      <span className={cn("truncate text-xs", fileName ? "text-foreground/85" : "text-muted-foreground")}>
        {fileName || placeholder}
      </span>
      <input
        id={id}
        type="file"
        accept={accept}
        className="sr-only"
        onChange={(e) => {
          const f = e.target.files?.[0]
          if (f) onFile(f)
        }}
      />
    </label>
  )
}

/* --------------------------------------------------------------------------
 * Notice — the refusal / warning block. One tone scale, no per-page hex.
 * ------------------------------------------------------------------------ */

export function CreateSurfaceNotice({
  tone = "info",
  icon: Icon,
  children,
}: {
  tone?: "info" | "warn" | "error" | "ok"
  icon?: SurfaceIconComponent
  children: React.ReactNode
}) {
  return (
    <div
      role={tone === "error" ? "alert" : undefined}
      className={cn(
        "flex items-start gap-2 rounded-md border p-2.5 text-xs leading-relaxed",
        tone === "info" && "border-info/30 bg-info/[0.07] text-foreground/85",
        tone === "warn" && "border-warn/30 bg-warn/[0.07] text-foreground/85",
        tone === "error" && "border-destructive/40 bg-destructive/[0.07] text-foreground/90",
        tone === "ok" && "border-success/30 bg-success/[0.07] text-foreground/85",
      )}
    >
      {Icon && (
        <Icon
          className={cn(
            "mt-px h-3.5 w-3.5 shrink-0",
            tone === "info" && "text-info",
            tone === "warn" && "text-warn",
            tone === "error" && "text-destructive",
            tone === "ok" && "text-success",
          )}
        />
      )}
      <span className="min-w-0">{children}</span>
    </div>
  )
}

/* --------------------------------------------------------------------------
 * Refusal — what the server said when it said no.
 *
 * The thing every one of the twelve surfaces is missing. A create surface
 * spends most of its life in the happy path and then, once, has to tell you
 * that the slug is taken or that the devcontainer config failed a security
 * check — and today that arrives as a toast that has already faded by the time
 * you look up, or as nothing at all.
 *
 * It sits BETWEEN the body and the footer, outside the scrollport, for the
 * same reason the footer does: a refusal you have to scroll to find is a
 * refusal you will not find. And it carries the FIELD LIST, because a 400 that
 * names three fields is a worklist, not a sentence — that idea already exists
 * in the product, in the page importer's unresolved-reference block, and this
 * is it generalised.
 * ------------------------------------------------------------------------ */

export interface CreateSurfaceRefusalProps extends Omit<React.ComponentProps<"div">, "children"> {
  /** One sentence, in the user's terms. Null hides the whole band. */
  message: React.ReactNode | null
  /**
   * Not every band outside the scrollport is a refusal.
   *
   * Three surfaces needed a second and third band here — a dry run reports
   * PASS or fail, a partial save is a warning, and "Name is still empty" is a
   * blocker that must be visible on a phone (where `hint` is not). All three
   * hand-rolled this component's geometry rather than get a tone.
   */
  tone?: "error" | "warn" | "ok" | "info"
  /**
   * Field-level detail from a 400/422, rendered as rows you can act on.
   *
   * `detail` is the third rank — "(used by 2 panels)" — which the page importer
   * had to flatten into `reason` before this existed. A refusal that names a
   * location is going to be common.
   */
  fields?: { field: string; reason: React.ReactNode; detail?: React.ReactNode }[]
  /** Present only when retrying can plausibly work — a 500, not a 400. */
  onRetry?: () => void
  /** Dismiss. Absent means the refusal stays until the input changes. */
  onDismiss?: () => void
}

const BAND_TONE = {
  error: { edge: "border-destructive/30 bg-destructive/[0.07]", glyph: "text-destructive" },
  warn: { edge: "border-warn/30 bg-warn/[0.07]", glyph: "text-warn" },
  ok: { edge: "border-success/30 bg-success/[0.07]", glyph: "text-success" },
  info: { edge: "border-info/30 bg-info/[0.07]", glyph: "text-info" },
} as const

export function CreateSurfaceRefusal({
  message,
  fields,
  onRetry,
  onDismiss,
  tone = "error",
  className,
  ...props
}: CreateSurfaceRefusalProps) {
  if (message == null) return null

  const t = BAND_TONE[tone]
  return (
    <div
      // Only a failure interrupts. A pass or a hint is polite.
      role={tone === "error" ? "alert" : "status"}
      aria-live={tone === "error" ? "assertive" : "polite"}
      className={cn("shrink-0 border-t px-4 py-2.5 sm:px-5", t.edge, className)}
      {...props}
    >
      <div className="flex items-start gap-2">
        <TriangleAlert className={cn("mt-px h-3.5 w-3.5 shrink-0", t.glyph)} />
        <div className="min-w-0 flex-1">
          <p className="text-xs leading-relaxed text-foreground/90">{message}</p>

          {fields != null && fields.length > 0 && (
            <ul className="mt-1.5 flex flex-col gap-0.5">
              {fields.map((f) => (
                <li key={f.field} className="text-[11px] leading-relaxed">
                  <span className={cn("font-mono", t.glyph)}>{f.field}</span>
                  <span className="text-muted-foreground"> — {f.reason}</span>
                  {f.detail != null && (
                    <span className="text-muted-foreground-soft"> {f.detail}</span>
                  )}
                </li>
              ))}
            </ul>
          )}
        </div>

        {onRetry && (
          <Button variant="ghost" size="sm" onClick={onRetry} className="h-7 shrink-0 text-xs">
            Try again
          </Button>
        )}
        {onDismiss && (
          <Button
            variant="ghost"
            size="icon-xs"
            onClick={onDismiss}
            aria-label="Dismiss"
            className="shrink-0 text-muted-foreground hover:text-foreground"
          >
            <X className="h-3.5 w-3.5" />
          </Button>
        )}
      </div>
    </div>
  )
}

/* --------------------------------------------------------------------------
 * Loading — for the surfaces that cannot render until they have fetched.
 *
 * Half the doors need crews, agents, projects or labels before they can draw a
 * single control. Without this they each invent a spinner, and the surface
 * jumps when the data lands because the placeholder was not the shape of what
 * replaced it.
 * ------------------------------------------------------------------------ */

export function CreateSurfaceLoading({ rows = 3 }: { rows?: number }) {
  return (
    <div className="flex flex-col gap-4" aria-busy="true" aria-live="polite">
      <span className="sr-only">Loading</span>
      <div className="h-6 w-2/5 animate-pulse rounded bg-foreground/[0.06]" />
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className="flex flex-col gap-1.5">
          <div className="h-2.5 w-20 animate-pulse rounded bg-foreground/[0.05]" />
          <div className="h-8 w-full animate-pulse rounded-md bg-foreground/[0.04]" />
        </div>
      ))}
    </div>
  )
}

/* --------------------------------------------------------------------------
 * Footer — hint, then Cancel, then at most one secondary, then THE primary.
 * ------------------------------------------------------------------------ */

export interface CreateSurfaceFooterProps extends Omit<React.ComponentProps<"div">, "children"> {
  /**
   * Left-hand hint. Defaults to the keyboard contract, because it is true on
   * every surface now and was documented on almost none of them. Hidden on a
   * phone, which has no ⌘ and needs the width for the buttons.
   */
  hint?: React.ReactNode
  /** A "Create more" switch or an attachment control — never a third button. */
  aside?: React.ReactNode
  /**
   * The Cancel. Omit it only where there is nothing to cancel — a blocking
   * state, a review whose one answer is Done; then the footer has no Cancel.
   */
  onCancel?: () => void
  cancelLabel?: string
  /** At most one. `Back`, `Skip to defaults`, `Preview`. */
  secondary?: React.ReactNode
  /**
   * Optional. A Pick surface whose action IS the tile has no primary — and
   * before this was optional it rendered no footer at all, and therefore no
   * Cancel, contradicting this file's own "Cancel is always present" rule.
   */
  primaryLabel?: React.ReactNode
  onPrimary?: () => void
  primaryDisabled?: boolean
  /**
   * Route the footer's Cancel through the discard guard.
   *
   * ON by default, and that is a reversal.
   *
   * It was off, on the reasoning that some surfaces overload Cancel as "back
   * out of this panel" and prompting there is a false alarm. The reasoning is
   * sound and the default was still wrong: of the sixteen surfaces that
   * declare `dirty`, fifteen never opted in — so Esc, an overlay click and the
   * header × all asked before throwing work away, and the button labelled
   * Cancel silently did it. Cancel is the exit a user is most likely to take
   * deliberately, and it was the only unguarded one.
   *
   * Forgetting to guard loses work; forgetting to UNguard costs one extra
   * prompt. The default now fails in the cheaper direction. A surface whose
   * Cancel really means "back out of a panel" passes `guardCancel={false}` —
   * `create-project-modal.tsx` does exactly that, for its icon panel only.
   */
  guardCancel?: boolean
  /** Far left, before the hint. Survives to a phone, unlike `hint`. */
  lead?: React.ReactNode
  /** Focus the primary — a wizard landing on its Review step wants this. */
  primaryRef?: React.Ref<HTMLButtonElement>
  /** Renders the spinner and locks both the primary and Cancel. */
  busy?: boolean
  primaryIcon?: SurfaceIconComponent
}

/** A key in a footer hint, as a chip (v67 .kbd). */
const KEY_CHIP = "rounded border border-border bg-card px-1 font-mono text-micro text-muted-foreground"

export function CreateSurfaceFooter({
  hint: hintProp,
  aside,
  onCancel,
  cancelLabel = "Cancel",
  secondary,
  primaryLabel,
  onPrimary,
  primaryDisabled = false,
  busy = false,
  primaryIcon: PrimaryIcon,
  guardCancel = true,
  lead,
  primaryRef,
  className,
  ...props
}: CreateSurfaceFooterProps) {
  // The keyboard contract is only true inside a dialog: the page presentation
  // ignores Escape, so its footer must not advertise it.
  const footerInDialog = React.useContext(InDialog)
  const hint =
    hintProp !== undefined ? (
      hintProp
    ) : (
      <>
        <kbd className={KEY_CHIP}>⌘↵</kbd> to confirm
        {footerInDialog && (
          <>
            {" "}· <kbd className={KEY_CHIP}>Esc</kbd> to cancel
          </>
        )}
      </>
    )
  const guard = React.useContext(CloseGuard)
  return (
    <div
      {...props}
      className={cn(
        "shrink-0 flex items-center gap-2 border-t border-hairline px-4 py-2.5 sm:px-5 sm:py-3",
        // Past the home indicator, not under it.
        "max-sm:pb-[max(0.75rem,env(safe-area-inset-bottom))] group-data-[mobile=true]/surface:pb-3.5",
        className,
      )}
    >
      {lead}
      {hint != null && (
        <span className="text-[11px] text-muted-foreground-soft max-sm:hidden group-data-[mobile=true]/surface:hidden">
          {hint}
        </span>
      )}
      <div className="flex-1 max-sm:hidden group-data-[mobile=true]/surface:hidden" />
      {aside}
      {/* type="button": inside a <form> a bare button submits it. */}
      {onCancel && (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          onClick={() => (guardCancel ? guard(onCancel) : onCancel())}
          disabled={busy}
          className="h-8 text-xs coarse:h-[44px] max-sm:flex-1 coarse:text-sm group-data-[mobile=true]/surface:h-[44px] group-data-[mobile=true]/surface:flex-1 group-data-[mobile=true]/surface:text-sm"
        >
          {cancelLabel}
        </Button>
      )}
      {secondary}
      {primaryLabel != null && onPrimary != null && (
      <Button
        ref={primaryRef}
        size="sm"
        onClick={onPrimary}
        disabled={primaryDisabled || busy}
        className="h-8 gap-1.5 text-xs coarse:h-[44px] max-sm:flex-[2] coarse:text-sm group-data-[mobile=true]/surface:h-[44px] group-data-[mobile=true]/surface:flex-[2] group-data-[mobile=true]/surface:text-sm"
      >
        {busy ? <Spinner className="h-3 w-3" /> : PrimaryIcon ? <PrimaryIcon className="h-3 w-3" /> : null}
        {primaryLabel}
      </Button>
      )}
    </div>
  )
}

/** The one shape a footer's `secondary` slot is allowed to take. */
export function CreateSurfaceSecondaryAction({
  icon: Icon,
  className,
  children,
  ...props
}: React.ComponentProps<typeof Button> & { icon?: SurfaceIconComponent }) {
  return (
    <Button
      variant="outline"
      size="sm"
      className={cn(
        "h-8 gap-1.5 text-xs coarse:h-[44px] max-sm:flex-1 coarse:text-sm group-data-[mobile=true]/surface:h-[44px] group-data-[mobile=true]/surface:flex-1 group-data-[mobile=true]/surface:text-sm",
        className,
      )}
      {...props}
    >
      {Icon && <Icon className="h-3 w-3" />}
      {children}
    </Button>
  )
}
