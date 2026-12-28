"use client"

/**
 * Content — the first of the editor's four sections (PRD
 * `docs/prd/pages-settings-editor-review-proposal-2026-09-10.md` §3).
 *
 * The P0 row reads *"Content — panel content, application controls, metadata"*:
 * all three, on every Page that has them. So this section is not a switch
 * between two screens. Every Page shows its own identity, facts and panels;
 * an application Page shows the review of a submitted change ABOVE them.
 *
 * Getting that wrong once cost real function (F1): routing an application
 * Page straight into the review left it with no way anywhere in the product to
 * be renamed, described, or opened as a document, because the review surface
 * has none of those.
 *
 * Whether the review appears at all is decided by the SERVER's review
 * snapshot, never by a flag on the Page (F2). §5 rule 6: a candidate that does
 * not exist, or one identical to what is live, does not open the review — the
 * reader goes straight to Content, and is told in one line why there is
 * nothing to review.
 *
 * Which Page even ASKS for that snapshot is `hasApplicationDraft`, because
 * `has_application` means a PUBLISHED application. A Page whose source is
 * still only a draft answered false, so the first publication — the one
 * candidate that has to be read in full (§3) — never reached the screen.
 *
 * The independent review's U02 is the other half of the acceptance test — *the
 * ordinary panel Page must be a complete first-class case, not Operations Lab
 * with features switched off* — so an ordinary Page renders no application
 * tab, no publication checklist, no permanently disabled Publish and no
 * greyed-out application heading. There is nothing here to switch off, because
 * none of it is built for that Page in the first place.
 *
 * Two properties worth stating, because both are easy to undo:
 *
 *  · **Metadata and the document are separate powers.** `PATCH /pages/{slug}`
 *    carries no panel list, so a Page holding a panel this viewer may not see
 *    can still be renamed — `mayEditDocument` closes the document editor and
 *    nothing else. Hiding the panel list along with it was V01.
 *
 *  · **Nothing is fetched to draw a panel list.** The panels are already on
 *    `props.page`. An ordinary Page issues no request at all from here: the
 *    review snapshot is read only when the Page has an application, and the
 *    application-hosting probe only when somebody opens that offer.
 *
 * Padding and the readable measure belong to the shell, which supplies them
 * for all four sections. A second `max-w-*` here would nest two measures and
 * make this section narrower than its neighbours for no reason.
 */

import * as React from "react"
import { Box, FileText, Layers, Plus } from "lucide-react"

import { Button } from "@/components/ui/button"
import { DetailCard, FieldLabel, Pill } from "@/components/ui/detail"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { Spinner } from "@/components/ui/spinner"
import { useKeptEdit } from "@/hooks/use-kept-edit"
import { apiFetch } from "@/lib/api-fetch"
import { apiErrorMessage } from "@/lib/api-error"
import { useQuery } from "@tanstack/react-query"
import { ApiMutationError, useApiMutation } from "@/hooks/use-api-mutation"
import { SAVE_EFFECT_NOTE, type ReviewSnapshotWire } from "@/lib/pages/editor-contract"
import { pagesKeys, toPanelView, type WirePanel } from "@/hooks/use-pages"
import { pageQueryString, type WirePageDetail } from "@/hooks/use-page-grants"
import { usePageReview } from "@/hooks/use-page-review"
import { PAGE_STATE_META } from "@/components/features/pages/page-state"
import { PageAvatar, PageGlyph } from "@/components/features/pages/page-glyph"
import { IconPickerDialog } from "@/components/ui/icon-picker-dialog"
import { PageRulesOnHold, rulesStillOnHold } from "@/components/features/pages/page-rules-on-hold"
import { toast } from "@/lib/toast"
import { PageEditor } from "@/components/features/pages/page-editor"
import type { EditorSectionProps } from "@/components/features/pages/editor/section-props"
import { usePageSave } from "@/components/ui/page-save-bar"

// Content on an application Page opens the review of the agent's change.
// S6 owns that surface; import it lazily so the ordinary panel Page never
// pays for it.
const EditorApplicationReview = React.lazy(async () => {
  const mod = await import("@/components/features/pages/editor/application-review")
  return { default: mod.EditorApplicationReview }
})

export function EditorContentSection(props: EditorSectionProps) {
  if (!props.capabilities.loaded || props.page == null) {
    return (
      <p role="status" className="type-page-value text-muted-foreground">
        This Page could not be read, so its content cannot be shown. This is not the same as a Page with
        nothing on it.
      </p>
    )
  }
  // `hasApplicationDraft`, not `hasApplication`: the wire's `has_application`
  // is `EXISTS(page_project_live WHERE published=1)`, so a Page whose
  // application has only ever been a draft reports false — and that is the
  // FIRST PUBLICATION, the one case §3 says must open the review and show the
  // whole candidate. Gating on the published flag hid exactly that screen.
  //
  // This decides only whether to ASK the server. What is then shown is
  // decided by the snapshot (`reviewGateOf`), never by either flag.
  //
  // Neither flag decides whether the Page's own identity and panels are
  // reachable — that was F1, and it left an application Page with no way
  // anywhere in the product to rename itself or open its document.
  if (!props.capabilities.hasApplicationDraft) return <PanelPageContent {...props} />
  return <ApplicationPageContent {...props} />
}

// ── The ordinary panel Page ────────────────────────────────────────────────

function PanelPageContent(props: EditorSectionProps) {
  return (
    <div className="flex flex-col gap-4">
      <PageOwnContent {...props} onDirtyChange={props.onDirtyChange} />

      {/* Structurally unreachable on a Page that already has application
          source: `hasApplicationDraft` sends those to the other Content, draft
          or publication alike. Offering to add a second one would be nonsense,
          and a draft nobody has published yet is still one. */}
      <AddApplicationOffer workspaceId={props.workspaceId} slug={props.slug} />
    </div>
  )
}

// ── The application Page ───────────────────────────────────────────────────

/**
 * What the authorized snapshot says there is to do here.
 *
 * The decision is taken from the SNAPSHOT and never from `has_application`
 * (F2). §5 rule 6 of the independent review is explicit: a candidate that does
 * not exist, or one identical to the live version, does not open the review
 * screen — it goes straight to Content. Routing on `has_application` opened an
 * empty review over a Page whose own content was then unreachable, which is
 * the same defect twice.
 */
type ReviewGate =
  | { kind: "loading" }
  | { kind: "review" }
  | { kind: "nothing"; sentence: string }
  | { kind: "unreadable"; reason: string }

function reviewGateOf(
  snapshot: ReviewSnapshotWire | undefined,
  pending: boolean,
  error: Error | null,
): ReviewGate {
  if (pending) return { kind: "loading" }
  if (error) return { kind: "unreadable", reason: error.message }
  if (!snapshot) {
    return { kind: "unreadable", reason: "The server sent no review of this application." }
  }
  if (!snapshot.candidate) {
    // `published` and a version of 0 are two different facts and the baseline
    // can carry either. "Published as version 0" is the sentence this branch
    // exists to never print: nothing has been published from this source yet.
    const live = snapshot.baseline.published && snapshot.baseline.publication_version > 0
    return {
      kind: "nothing",
      sentence: live
        ? `This Page runs a custom application, published as version ${snapshot.baseline.publication_version}. No agent has submitted a change, so there is nothing to review.`
        : "This Page has application source, but nothing has been published from it yet and no candidate is waiting for review.",
    }
  }
  // The server's own words when it says the candidate adds nothing — it is the
  // one that compared the digests, and "identical" is its verdict, not ours.
  const identical = snapshot.blockers.find((b) => b.code === "candidate_matches_live")
  if (identical) {
    return {
      kind: "nothing",
      sentence:
        identical.message ||
        "The submitted candidate is identical to what is already live, so there is nothing to review.",
    }
  }
  return { kind: "review" }
}

function ApplicationPageContent(props: EditorSectionProps) {
  const { workspaceId, slug, onDirtyChange } = props
  const review = usePageReview(workspaceId, slug, true)
  const gate = reviewGateOf(
    review.snapshot.data,
    review.snapshot.isPending,
    (review.snapshot.error as Error | null) ?? null,
  )

  // Two children can hold work on this screen, and the shell asks the SECTION,
  // not each of them. Aggregating here is what keeps the review's "I hold
  // nothing" from clearing the guard over a half-typed rename underneath it.
  const parts = React.useRef({ review: false, content: false })
  const report = React.useCallback(
    (which: "review" | "content") => (dirty: boolean) => {
      parts.current[which] = dirty
      onDirtyChange(parts.current.review || parts.current.content)
    },
    [onDirtyChange],
  )
  const reportReview = React.useMemo(() => report("review"), [report])
  const reportContent = React.useMemo(() => report("content"), [report])

  // The state of the application, as a card in the vocabulary the rest of the
  // detail uses: a blue border for "this Page runs an application", the
  // publication as the subtitle. The review itself, when there is one, is its
  // own surface below and not a card body.
  const snapshot = review.snapshot.data
  const applicationSubtitle =
    gate.kind === "loading"
      ? "loading"
      : snapshot?.baseline.published && snapshot.baseline.publication_version > 0
        ? `publication ${snapshot.baseline.publication_version}`
        : "not published"

  return (
    <div className="flex flex-col gap-4">
      {gate.kind !== "review" && (
        <DetailCard title="Application" icon={Box} tone="blue" subtitle={applicationSubtitle} data-slot="application-gate">
          <div className="flex flex-col gap-3">
          {gate.kind === "loading" && (
            <p role="status" className="flex items-center gap-2 type-page-value text-muted-foreground">
              <Spinner className="h-3.5 w-3.5" />
              Checking whether an agent has submitted a change to this Page…
            </p>
          )}

          {gate.kind === "unreadable" && (
            <div
              data-slot="review-unreadable"
              className="flex flex-col gap-2 rounded-md border border-warn/40 bg-warn/[0.06] px-3 py-2.5"
            >
              {/* `role="alert"` on the sentence, not on the box: a live region that
                  also contains the control is announced as one blob, and the
                  control is the part that has to be found. */}
              <p role="alert" className="type-page-value">
                This Page has a custom application, but its review could not be read, so this screen cannot
                say whether a change is waiting: {gate.reason} The Page&apos;s own content is below and
                unaffected.
              </p>
              <div>
                {/* A 503 is the transient case — project storage busy, the build
                    worker restarting — and the only recovery this screen used to
                    offer was a browser reload. It refetches the QUERY THE GATE
                    READ, so a successful retry moves the gate itself; anything
                    else would clear the message without clearing the state. */}
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="coarse:min-h-[44px]"
                  disabled={review.snapshot.isFetching}
                  onClick={() => {
                    void review.snapshot.refetch()
                  }}
                >
                  {review.snapshot.isFetching && <Spinner className="h-3.5 w-3.5" />}
                  Try reading the review again
                </Button>
              </div>
            </div>
          )}

          {gate.kind === "nothing" && (
            <p role="status" data-slot="nothing-to-review" className="type-page-value text-muted-foreground">
              {gate.sentence}
            </p>
          )}
          </div>
        </DetailCard>
      )}

      {gate.kind === "review" && (
        <React.Suspense
          fallback={
            <p role="status" className="flex items-center gap-2 type-page-value text-muted-foreground">
              <Spinner className="h-3.5 w-3.5" />
              Opening the review of the submitted change…
            </p>
          }
        >
          <EditorApplicationReview {...props} onDirtyChange={reportReview} />
        </React.Suspense>
      )}

      {/* Two definitions live on an application Page and they are not the
          same thing. Which one the Content card writes is said at its Save,
          and the card's title band separates it from the review above (§4). */}
      <PageOwnContent {...props} onDirtyChange={reportContent} />
    </div>
  )
}

/** The Page's own identity and panels. One copy, mounted by both Contents. */
function PageOwnContent({
  workspaceId,
  slug,
  page,
  capabilities,
  onNavigate,
  onDirtyChange,
}: EditorSectionProps) {
  return (
    <>
      <PageIdentityCard
        workspaceId={workspaceId}
        slug={slug}
        page={page}
        mayEdit={capabilities.mayEditMetadata}
        onDirtyChange={onDirtyChange}
      />

      <PageRulesOnHold workspaceId={workspaceId} slug={slug} rules={page?.rules_on_hold} unavailable={page?.rules_on_hold_unavailable} />

      <PanelListCard
        workspaceId={workspaceId}
        slug={slug}
        page={page}
        mayEditDocument={capabilities.mayEditDocument}
        documentRefusal={capabilities.documentRefusal}
        onNavigate={onNavigate}
      />
    </>
  )
}

// ── 1. Identity ────────────────────────────────────────────────────────────

interface Metadata {
  name: string
  description: string
  /** The page's avatar (#2563): a crew icon name and a palette key, or null. */
  icon: string | null
  color: string | null
}

function metadataOf(page: WirePageDetail | null): Metadata {
  return {
    name: page?.name?.trim() ?? "",
    description: page?.description ?? "",
    icon: page?.icon?.trim() || null,
    color: page?.color?.trim() || null,
  }
}

function sameMetadata(a: Metadata, b: Metadata): boolean {
  return a.name === b.name && a.description === b.description && a.icon === b.icon && a.color === b.color
}

const METADATA_FIELDS = ["name", "description", "icon", "color"] as const
const FIELD_LABEL: Record<keyof Metadata, string> = { name: "Name", description: "Description", icon: "Icon", color: "Colour" }

/** One Save: the fields it sends, what was typed in them, and the accepted
 *  values that was typed over. */
interface MetadataSave {
  fields: ReadonlyArray<keyof Metadata>
  typed: Metadata
  from: Metadata
  /** The answer never came, so the server may or may not hold these values. */
  unanswered?: boolean
}

/** `into`, with every field `keep` answers false for taken from `next`. */
function takeFields(into: Metadata, next: Metadata, keep: (field: keyof Metadata) => boolean): Metadata {
  const out = { ...into }
  for (const field of METADATA_FIELDS) {
    if (!keep(field)) Object.assign(out, { [field]: next[field] })
  }
  return sameMetadata(out, into) ? into : out
}

function PageIdentityCard({
  workspaceId,
  slug,
  page,
  mayEdit,
  onDirtyChange,
}: {
  workspaceId: string
  slug: string
  page: WirePageDetail | null
  mayEdit: boolean
  onDirtyChange: (dirty: boolean) => void
}) {
  const server = metadataOf(page)

  // Three values, not two. `form` is what is typed, `baseline` is what the
  // server last accepted, and the difference between them is the dirty flag.
  // A refused save moves NEITHER (#1563 rule 3: what was typed is what a retry
  // needs), which is the whole reason the accepted values are tracked here
  // rather than read back off `page` — that record does not change on a 403.
  const [form, setForm] = React.useState<Metadata>(server)
  const [baseline, setBaseline] = React.useState<Metadata>(server)
  const [refusal, setRefusal] = React.useState<string | null>(null)
  const [saved, setSaved] = React.useState(false)
  const [pickingIcon, setPickingIcon] = React.useState(false)

  // The Save on its way, or the one whose answer was lost. A field belongs to
  // the person when it differs from the last value the server got or is
  // getting: putting the old text back while the new one is being saved is an
  // edit too, although it equals `baseline`.
  const [sent, setSentState] = React.useState<MetadataSave | null>(null)
  const sentRef = React.useRef(sent)
  const setSent = (next: MetadataSave | null) => {
    sentRef.current = next
    setSentState(next)
  }
  const changedFields = METADATA_FIELDS.filter(
    (f) => form[f] !== baseline[f] || (sent?.fields.includes(f) && form[f] !== sent.typed[f]),
  )
  const dirty = changedFields.length > 0

  // A later read of the same Page (a realtime invalidation, somebody else's
  // save) is adopted field by field: a field nobody typed in here shows the new
  // value, a typed one keeps the edit in progress. Adopting nothing while one
  // field was typed left the others at values the next Save would put back.
  const formRef = React.useRef(form)
  formRef.current = form
  const baselineRef = React.useRef(baseline)
  baselineRef.current = baseline
  const readRef = React.useRef(server)
  React.useEffect(() => {
    const read = readRef.current
    readRef.current = server
    const typed = formRef.current
    const accepted = baselineRef.current
    const sending = sentRef.current
    const unread = (field: keyof Metadata) => server[field] === read[field]
    setForm((cur) =>
      takeFields(cur, server, (f) => unread(f) || typed[f] !== accepted[f] || !!sending?.fields.includes(f)))
    setBaseline((cur) => takeFields(cur, server, unread))
    // This read says what became of a Save that was never answered.
    if (sending?.unanswered) setSent({ ...sending, fields: sending.fields.filter(unread) })
    // The four values, not the object: `metadataOf` builds a fresh one each render.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [server.name, server.description, server.icon, server.color])

  // A change of session draws the page anew. What this person typed waits for
  // them: it goes straight back into the form when the Page is as it was, and is
  // offered when somebody saved a newer one meanwhile.
  const { edit: waiting, settle } = useKeptEdit<{ typed: Metadata; from: Metadata }>(
    workspaceId && page?.id ? [workspaceId, page.id] : null,
    dirty ? { typed: form, from: baseline } : null,
  )
  const takeBack = () => {
    if (!waiting) return
    setSaved(false)
    setForm((cur) => takeFields(cur, waiting.typed, (f) => waiting.typed[f] === waiting.from[f]))
    settle()
  }
  const newer = waiting !== null && !sameMetadata(waiting.from, server)
  React.useLayoutEffect(() => {
    if (waiting && !newer) takeBack()
    // Once per kept edit; `takeBack` only reads it.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [waiting, newer])

  // The shell guards Page switches, section switches and Back on this. It is
  // reported from an effect rather than from the change handler so the flag
  // can never disagree with what is on screen.
  React.useEffect(() => {
    onDirtyChange(dirty)
  }, [dirty, onDirtyChange])
  React.useEffect(() => () => onDirtyChange(false), [onDirtyChange])

  const save = useApiMutation<MetadataSave>({
    // PATCH /api/v1/pages/{slug} — `internal/api/pages_handler.go:776` (`Update`),
    // whose body is `pageWriteRequest` (:331). Every field is a pointer: an
    // omitted `panels` leaves the stored panel list, its gates and its
    // automations exactly as they are (:826), which is what makes renaming a
    // Page safe on a Page this viewer may not fully see.
    //
    // A field rides along ONLY when this form changed it. Another window, or
    // the header tile for the icon, saves on its own, and a form that always
    // sent what it last read would put the old value back with the next
    // rename. "" is the server's "clear", sent when Remove was pressed.
    request: ({ fields, typed }) => ({
      input: `/api/v1/pages/${encodeURIComponent(slug)}${pageQueryString(workspaceId)}`,
      init: {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          ...(fields.includes("name") ? { name: typed.name.trim() } : {}),
          ...(fields.includes("description") ? { description: typed.description } : {}),
          ...(fields.includes("icon") ? { icon: typed.icon ?? "" } : {}),
          ...(fields.includes("color") ? { color: typed.color ?? "" } : {}),
        }),
      },
    }),
    invalidateKeys: [pagesKeys.detail(workspaceId, slug), pagesKeys.list(workspaceId)],
    onOk: (data, { fields, typed, from }) => {
      const onHold = rulesStillOnHold(data)
      if (onHold) toast.info(onHold)
      // Only what was sent is accepted, and only where it still stands: what
      // was typed while the request ran is not saved yet, and a value read in
      // the meantime is newer than the one this Save started from.
      const accepted = { ...typed, name: typed.name.trim() }
      setBaseline((cur) => takeFields(cur, accepted, (f) => !fields.includes(f) || cur[f] !== from[f]))
      setForm((cur) => takeFields(cur, accepted, (f) => !fields.includes(f) || cur[f] !== typed[f]))
      setSent(null)
      setRefusal(null)
      setSaved(true)
    },
    onAlreadyRunning: (outcome) => {
      setSent(null)
      setRefusal(outcome.message)
    },
    onError: (err, v) => {
      // Refused: the server kept what it had. No answer, or a 5xx: it may hold
      // the sent values, so they still count as the last ones it got.
      setSent(err instanceof ApiMutationError && err.status < 500 ? null : { ...v, unanswered: true })
      // Rule 2 and rule 4: the server's own sentence for a refusal, a
      // different one for a transport failure — and the typed values stay.
      setRefusal(
        err instanceof ApiMutationError
          ? err.message
          : err instanceof Error
            ? `Could not reach the server: ${err.message}`
            : "Could not reach the server",
      )
      setSaved(false)
    },
  })

  const nameEmpty = form.name.trim() === ""
  const submittable = mayEdit && dirty && !nameEmpty && !save.isPending

  // On the page's floating Save bar (the editor shell mounts it): the typed
  // values join the bar, its Save sends this card's one PATCH, a refusal
  // rejects into the bar's corner toast and keeps what was typed, and its
  // Discard puts the accepted values back. Alone, the card keeps its Save.
  const changed = changedFields.filter((f) => f !== "color" || !changedFields.includes("icon")).length
  const start = (): MetadataSave => {
    const next = { fields: changedFields, typed: form, from: baseline }
    setSaved(false)
    setSent(next)
    return next
  }
  const inPage = usePageSave({
    label: `Page ${server.name || slug}`,
    count: mayEdit ? changed : 0,
    canSave: mayEdit && !nameEmpty,
    saving: save.isPending,
    save: async () => {
      const out = await save.mutateAsync(start())
      if (out.kind === "already-running") throw new Error(out.message)
    },
    discard: () => {
      setForm(baseline)
      setSent(null)
      setRefusal(null)
    },
  })

  const submit = (event: React.FormEvent) => {
    event.preventDefault()
    if (!submittable) return
    save.mutate(start())
  }

  const change = (next: Partial<Metadata>) => {
    setSaved(false)
    if (refusal) setRefusal(null)
    setForm((cur) => ({ ...cur, ...next }))
  }

  return (
    <DetailCard title="Content" icon={FileText} subtitle="name, description, icon">
      <form
        onSubmit={submit}
        data-slot="page-identity"
        // `touch-form` is the house rule for 44px targets under a coarse
        // pointer (app/globals.css) — the pointer decides, not the width.
        className="touch-form flex flex-col gap-4"
      >
      {waiting && newer && (
        <div role="status" data-slot="kept-edit" className="type-page-value flex flex-col gap-2 rounded-md border border-hairline p-3">
          <p>You have an unsaved edit from before you were signed out. This Page was changed since then.</p>
          <ul className="text-muted-foreground">
            {METADATA_FIELDS.filter((f) => waiting.typed[f] !== waiting.from[f]).map((f) => (
              <li key={f} className="break-words">{FIELD_LABEL[f]}: {waiting.typed[f] || "none"}</li>
            ))}
          </ul>
          <div className="flex flex-wrap gap-2">
            <Button type="button" size="sm" className="coarse:min-h-[44px]" onClick={takeBack}>Use my edit</Button>
            <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]" onClick={settle}>Discard it</Button>
          </div>
        </div>
      )}
      <div className="flex flex-col gap-1.5">
        <FieldLabel htmlFor="page-name">Name</FieldLabel>
        <Input
          id="page-name"
          value={form.name}
          readOnly={!mayEdit && dirty}
          disabled={!mayEdit && !dirty}
          onChange={(e) => change({ name: e.target.value })}
        />
        {nameEmpty && (
          <p className="type-page-meta text-muted-foreground">
            A Page needs a name. The server refuses a document without one.
          </p>
        )}
      </div>

      <div className="flex flex-col gap-1.5">
        <FieldLabel htmlFor="page-description">Description</FieldLabel>
        <Textarea
          id="page-description"
          rows={2}
          value={form.description}
          readOnly={!mayEdit && dirty}
          disabled={!mayEdit && !dirty}
          onChange={(e) => change({ description: e.target.value })}
        />
      </div>

      {/* The page's avatar (#2563): the same picker a crew and a folder use,
          the same vocabulary the server refuses by name. Part of THIS form —
          the choice is typed state until Save, like the name — so a picked
          icon that was never saved is dirty and the shell guards leaving. */}
      <div className="flex flex-col gap-1.5" data-slot="page-avatar-field">
        {/* A group, not a labelled control: the label names the field and
            the two buttons keep their own names ("Choose…", "Remove"). */}
        <FieldLabel id="page-avatar-label-heading" htmlFor={undefined}>Icon and colour</FieldLabel>
        <div className="flex items-center gap-3" role="group" aria-labelledby="page-avatar-label-heading">
          <PageAvatar icon={form.icon} color={form.color} size="sm" />
          <span className="flex min-w-0 flex-1 items-center gap-1.5 type-page-value text-muted-foreground">
            <PageGlyph icon={form.icon} color={form.color} className={form.icon ? undefined : "opacity-60"} />
            <span data-slot="page-avatar-label" className="truncate">
              {form.icon ?? "No icon"}
              {form.color ? ` · ${form.color}` : ""}
            </span>
          </span>
          {form.icon || form.color ? (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={!mayEdit}
              onClick={() => change({ icon: null, color: null })}
            >
              Remove
            </Button>
          ) : null}
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={!mayEdit}
            onClick={() => setPickingIcon(true)}
          >
            Choose…
          </Button>
        </div>
        <p className="type-page-meta text-muted-foreground">
          Shown beside the name in the list and on the page. The freshness state keeps its own glyph next to it.
        </p>
      </div>

      {/* The address, the folder and the derived facts used to sit here,
          between the description and Save. None of them is something this
          form writes: the folder and the address are in the Properties card,
          the dates in the strip under the header. */}

      {!mayEdit && (
        <p role="note" className="type-page-value text-muted-foreground">
          You may not change this Page&apos;s name, description, icon or colour.
        </p>
      )}

      {refusal && !inPage && (
        <p role="alert" className="type-page-value text-destructive">
          {refusal}
        </p>
      )}
      {saved && !dirty && !inPage && (
        <p role="status" className="type-page-value text-success">
          Saved. The live Page now shows this name, description and icon.
        </p>
      )}

      <div className="flex flex-wrap items-center justify-between gap-3 border-t border-hairline pt-3">
        {/* The save's effect, stated at the control, from the one place the
            editor keeps that vocabulary. In the editor the page bar's Save
            writes this card; there is no autosave. */}
        <p className="type-page-meta min-w-0 text-muted-foreground">
          {SAVE_EFFECT_NOTE["live-definition"]}
        </p>
        {!inPage && (
          <Button type="submit" size="sm" className="coarse:min-h-[44px]" disabled={!submittable}>
            {save.isPending && <Spinner className="h-3.5 w-3.5" />}
            Save changes
          </Button>
        )}
      </div>
      </form>

      <IconPickerDialog
        open={pickingIcon}
        onOpenChange={setPickingIcon}
        context={form.name.trim() || slug}
        concept="pages"
        description="Pick an icon and a colour for this Page. Both show beside its name in the list, next to its freshness state — the colour never stands for the state."
        icon={form.icon}
        color={form.color}
        defaultIcon="dashboard"
        onSave={({ icon: nextIcon, color: nextColor }) => {
          change({ icon: nextIcon || null, color: nextColor || null })
        }}
      />
    </DetailCard>
  )
}

// ── 2. Panels ──────────────────────────────────────────────────────────────

function panelsOf(page: WirePageDetail | null): WirePanel[] {
  return Array.isArray(page?.panels) ? page.panels : []
}

function PanelListCard({
  workspaceId,
  slug,
  page,
  mayEditDocument,
  documentRefusal,
  onNavigate,
}: {
  workspaceId: string
  slug: string
  page: WirePageDetail | null
  mayEditDocument: boolean
  documentRefusal: string | null
  onNavigate: (section: "content" | "data" | "access" | "history") => void
}) {
  const [editing, setEditing] = React.useState(false)
  const panels = panelsOf(page)

  return (
    <DetailCard
      title="Panels"
      icon={Layers}
      subtitle={`${panels.length} ${panels.length === 1 ? "panel" : "panels"}`}
      data-testid="page-panels"
      action={
        <Button
          type="button"
          variant="outline"
          size="xs"
          className="coarse:min-h-[44px]"
          disabled={!mayEditDocument}
          onClick={() => setEditing(true)}
        >
          Edit document
        </Button>
      }
      footer={
        <>
          Panels are edited as one document. Where each panel&apos;s data comes from is in{" "}
          <button
            type="button"
            className="underline underline-offset-2 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            onClick={() => onNavigate("data")}
          >
            Data &amp; actions
          </button>
          .
        </>
      }
    >
      <div data-slot="page-panels" className="flex flex-col gap-3">
      {panels.length === 0 ? (
        <p className="type-page-value text-muted-foreground">
          This Page declares no panels yet. Add one in the document, or push a first payload with{" "}
          <code className="type-page-stamp">crewship page set {slug}/&lt;panel&gt; --data -</code>.
        </p>
      ) : (
        <ul className="flex flex-col">
          {panels.map((raw, index) => (
            <PanelRow
              key={raw.id ?? raw.panel_id ?? index}
              raw={raw}
              index={index}
              mayEditDocument={mayEditDocument}
              onEdit={() => setEditing(true)}
            />
          ))}
        </ul>
      )}

      {/* The refusal sits WITH the control it refuses, and the list stays.
          A Page carrying a panel this viewer may not see cannot be saved as a
          document — the save would delete that panel — and that says nothing
          about reading the list or renaming the Page. */}
      {documentRefusal && !mayEditDocument && (
        <p role="note" data-slot="document-refusal" className="type-page-value text-warn">
          {documentRefusal}
        </p>
      )}

      {editing && (
        <PageEditor
          workspaceId={workspaceId}
          mode="edit"
          page={page}
          onClose={() => setEditing(false)}
          onSaved={() => setEditing(false)}
        />
      )}
      </div>
    </DetailCard>
  )
}

function PanelRow({
  raw,
  index,
  mayEditDocument,
  onEdit,
}: {
  raw: WirePanel
  index: number
  mayEditDocument: boolean
  onEdit: () => void
}) {
  const view = toPanelView(raw, index)
  const state = view.state ? PAGE_STATE_META[view.state] : null
  const StateIcon = state?.icon
  // The declared producer first, then whoever last actually wrote. They are
  // different claims — one is the spec, the other is the receipt — and the
  // declaration is what an editor is looking at.
  const producer = view.producer ?? view.snapshot.provenance?.producer ?? null

  if (view.spec.sealed) {
    return (
      <li
        data-slot="page-panel-row"
        data-sealed="true"
        className="flex flex-col gap-1 border-b border-hairline py-2.5 last:border-b-0"
      >
        <span className="type-page-value font-medium">{view.spec.id}</span>
        <span className="type-page-meta text-muted-foreground">
          Sealed · owned by {view.spec.owner_crew_name ?? "another crew"} · not shown to you
        </span>
      </li>
    )
  }

  return (
    <li
      data-slot="page-panel-row"
      data-panel={view.spec.id}
      className="flex flex-wrap items-start justify-between gap-2 border-b border-hairline py-2.5 last:border-b-0"
    >
      <div className="min-w-0 flex-1">
        <span className="type-page-value font-medium break-words">
          {view.spec.title ?? view.spec.id}
        </span>
        <p className="type-page-meta text-muted-foreground break-words">
          <span className="type-page-stamp">{view.spec.schema || "no schema declared"}</span>
          {" · "}
          {producer ? (
            <>Producer {producer}</>
          ) : (
            // Never a dash and never a zero here: "no producer declared" is a
            // fact about the spec, not a measurement (§9b.4).
            <>No producer declared</>
          )}
        </p>
      </div>
      <div className="flex shrink-0 items-center gap-3">
        {state ? (
          <Pill tone={state.pill}>
            {StateIcon && <StateIcon className="h-3 w-3" aria-hidden />}
            {state.label}
          </Pill>
        ) : (
          <Pill tone="default">State unknown</Pill>
        )}
        <Button
          type="button"
          variant="ghost"
          size="xs"
          className="coarse:min-h-[44px]"
          disabled={!mayEditDocument}
          onClick={onEdit}
        >
          Edit
        </Button>
      </div>
    </li>
  )
}

// ── 3. The offer of a custom application ───────────────────────────────────

/**
 * What this installation would let somebody do, in the server's own words.
 *
 * Read from `GET /pages/{slug}/project/preview`, which answers the question
 * exactly: it refuses with 403 before anything else when the caller may not
 * edit the Page (`pages_project.go:56`), with 503 when project storage
 * (`:59`) or the build worker (`pages_build.go:183`) is not configured or the
 * preview origin does not isolate this host (`:207`), and only then with a
 * 404 meaning "configured, and this Page has no draft yet".
 *
 * It is issued when the offer is opened, never on mount: an ordinary panel
 * Page must not pay a request to draw a panel list.
 */
type OfferState =
  | { kind: "available" }
  | { kind: "exists" }
  | { kind: "refused"; reason: string }
  | { kind: "unconfigured"; reason: string }
  | { kind: "unknown"; reason: string }

async function readOffer(
  slug: string,
  workspaceId: string,
  signal: AbortSignal | undefined,
): Promise<OfferState> {
  const res = await apiFetch(
    `/api/v1/pages/${encodeURIComponent(slug)}/project/preview${pageQueryString(workspaceId)}`,
    { signal },
  )
  if (res.ok) return { kind: "exists" }
  if (res.status === 404) return { kind: "available" }
  const body = await res.json().catch(() => null)
  const message = apiErrorMessage(body, `The server answered ${res.status}.`)
  if (res.status === 403) return { kind: "refused", reason: message }
  if (res.status === 503) return { kind: "unconfigured", reason: message }
  return { kind: "unknown", reason: message }
}

function AddApplicationOffer({ workspaceId, slug }: { workspaceId: string; slug: string }) {
  const [open, setOpen] = React.useState(false)

  const query = useQuery({
    queryKey: ["page-application-offer", workspaceId, { slug }],
    queryFn: ({ signal }) => readOffer(slug, workspaceId, signal),
    enabled: open,
    retry: false,
    gcTime: 0,
  })

  return (
    <section
      aria-labelledby="add-application-heading"
      data-slot="add-application"
      // Deliberately not a card and deliberately last: this is an optional
      // extra capability, not a missing part of the Page (independent review
      // §6). Giving it the panel list's visual weight is what turns an
      // ordinary Page into a demo with features switched off.
      className="rounded-md border border-dashed border-border/60 px-4 py-3"
    >
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <h4 id="add-application-heading" className="type-page-value font-medium text-muted-foreground">
            Need a custom interface?
          </h4>
          <p className="type-page-meta text-muted-foreground">
            Panels are a complete option. A custom application is an extra, not a missing half of this Page.
          </p>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="coarse:min-h-[44px]"
          aria-expanded={open}
          onClick={() => setOpen((v) => !v)}
        >
          <Plus className="h-3.5 w-3.5" aria-hidden />
          Add a custom application
        </Button>
      </div>

      {open && (
        <div className="mt-3 flex flex-col gap-2 border-t border-border/40 pt-3">
          {/* No one-click promise. Today this needs an authorized agent's MCP
              workflow, a build profile and a human publication, and saying
              otherwise would send somebody looking for a button that does not
              exist. */}
          <p className="type-page-value text-muted-foreground">
            This is not created from here in one click. An authorized agent writes the application&apos;s
            source over this Page&apos;s data through its MCP workflow, a build profile compiles that
            source into a preview, and a human reviews the build and publishes it. The panels stay either
            way — publishing an application does not delete them.
          </p>

          {query.isPending && (
            <p role="status" className="flex items-center gap-2 type-page-meta text-muted-foreground">
              <Spinner className="h-3.5 w-3.5" />
              Checking what this installation can host…
            </p>
          )}
          {query.isError && (
            <p role="alert" className="type-page-meta text-destructive">
              Could not check whether this installation can host an application:{" "}
              {(query.error as Error).message}
            </p>
          )}
          {query.data && <OfferAnswer state={query.data} />}
        </div>
      )}
    </section>
  )
}

function OfferAnswer({ state }: { state: OfferState }) {
  switch (state.kind) {
    case "available":
      return (
        <p role="status" data-slot="offer-state" className="type-page-meta text-muted-foreground">
          This installation can host one, and this Page has no application draft yet. Ask an agent with
          edit rights on this Page to write one.
        </p>
      )
    case "exists":
      return (
        <p role="status" data-slot="offer-state" className="type-page-meta text-muted-foreground">
          This Page already has an application draft. It appears here for review once its author submits a
          candidate.
        </p>
      )
    case "refused":
      // The concrete limitation, in the server's words rather than "you can't".
      return (
        <p role="note" data-slot="offer-state" className="type-page-meta text-warn">
          {state.reason}
        </p>
      )
    case "unconfigured":
      return (
        <p role="note" data-slot="offer-state" className="type-page-meta text-warn">
          {state.reason} Until an administrator configures the build worker and a separate runtime origin,
          no Page in this workspace can carry a custom application.
        </p>
      )
    case "unknown":
      return (
        <p role="note" data-slot="offer-state" className="type-page-meta text-muted-foreground">
          {state.reason}
        </p>
      )
  }
}
