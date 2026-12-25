"use client"

import { lazy, Suspense, useEffect, useMemo, useRef, useState, type ReactNode } from "react"
import { CircleAlert, CircleCheck, OctagonAlert } from "lucide-react"
import { MetricView, useMetricFrames } from "@/components/features/pages/panels/metric-view"
import { TableView, useTableChanges } from "@/components/features/pages/panels/table-view"
import type { MetricPayload, TablePayload } from "@/components/features/pages/panels/types"
import type { CardsBlock, ChartBlock, GalleryBlock, MetricBlock, RowsSource, TableBlock } from "@/lib/pages/app-kit/check"
import { numberOf, rowsOf, valueOf } from "@/lib/pages/app-kit/values"
import type { DashboardDocument } from "@/lib/pages/artifact-dashboard"
import { prefersReducedMotion } from "@/lib/motion"
import { AttachedImage } from "./attached-image"
import { scrollerOf, useAppKit } from "./context"
import { EntryPhotos } from "./entry-photos"
import { InfoTip } from "./info-tip"
import { useZoom, type Picture } from "./picture-zoom"
import { CARD_ROWS } from "./waiting-rows"

const ChartDrawing = lazy(() => import("./chart-drawing"))

const AddPhotos = lazy(() => import("./add-photos").then(({ AddPhotos }) => ({ default: AddPhotos })))

const NO_PHOTOS: NonNullable<DashboardDocument["photos"]> = []

/** The ID ends in _title: an underscore is never part of an author's ID. */
export function BlockTitle({ id, title, info, note }: { id: string; title?: string; info?: string; note?: ReactNode }) {
  return title || note ? <div className="app-head">{title && <h3 id={`${id}_title`} className="app-title" data-size="3">{title}</h3>}{title && <InfoTip about={title} text={info} />}{note}</div> : null
}

const Wait = () => <div className="app-wait" aria-busy="true"><span className="sr-only">{useAppKit().words.loading}</span></div>
const Unavailable = () => <p className="app-note">{useAppKit().words.unavailable}</p>
const Empty = () => <p className="app-note">{useAppKit().words.empty}</p>

/** The rows of a block, or what is shown while there are none. */
export function useRows(source: RowsSource, max: number): { rows: DashboardDocument[]; count: ReactNode; instead: ReactNode } {
  const { source: { data }, words, write } = useAppKit()
  const collection = data.state === "ready" ? data.collections.get(source.collection) : undefined
  const { rows, total } = useMemo(() => rowsOf(collection, source, max, write.compare), [collection, source, max, write])
  return {
    rows,
    count: rows.length < total ? <p className="app-note tabular-nums">{words.count(write.number(rows.length), write.number(total))}</p> : null,
    instead: data.state === "loading" ? <Wait /> : data.state === "unavailable" ? <Unavailable /> : rows.length ? null : <Empty />,
  }
}

export function Metric({ block }: { block: MetricBlock }) {
  const { source: { data }, words, write } = useAppKit()
  const document = data.state === "ready" ? data.collections.get(block.source.collection)?.documents.find(item => item.id === block.source.document) : undefined
  const { value, delta, target } = block.fields
  const measured = valueOf(document, value)
  const payload: MetricPayload = {
    value: typeof measured === "boolean" ? write.value(measured) : measured, unit: block.unit,
    delta: numberOf(document, delta), target: numberOf(document, target), delta_good: block.good,
  }
  const drawing = useMetricFrames(payload, !prefersReducedMotion())
  return <section className="app-card app-metric" aria-label={block.label}>
    <div className="app-label"><p className="app-note">{block.label}</p><InfoTip about={block.label} text={block.info} /></div>
    {data.state === "loading" ? <Wait /> : data.state === "unavailable" ? <Unavailable />
      : <MetricView payload={payload} drawing={drawing} format={number => write.number(number, block.format)} words={words.target} />}
  </section>
}

/** Mounts its children once they come near the screen, so a chart further down costs nothing until then. */
function WhenVisible({ children }: { children: ReactNode }) {
  const place = useRef<HTMLDivElement>(null)
  const [seen, setSeen] = useState(typeof IntersectionObserver === "undefined")
  useEffect(() => {
    if (!place.current || typeof IntersectionObserver === "undefined") return
    const observer = new IntersectionObserver(entries => { if (entries.some(entry => entry.isIntersecting)) { setSeen(true); observer.disconnect() } }, { root: scrollerOf(place.current), rootMargin: "300px" })
    observer.observe(place.current)
    return () => observer.disconnect()
  }, [])
  return <div ref={place}>{seen ? <Suspense fallback={<Wait />}>{children}</Suspense> : <Wait />}</div>
}

export function Chart({ block, id }: { block: ChartBlock; id: string }) {
  const { rows, count, instead } = useRows(block.source, 50)
  return <section className="app-card app-chart" aria-labelledby={`${id}_title`}>
    <BlockTitle id={id} title={block.title} info={block.info} note={count} />
    {instead ?? <WhenVisible><ChartDrawing block={block} rows={rows} /></WhenVisible>}
  </section>
}

export function Table({ block, id }: { block: TableBlock; id: string }) {
  const { write } = useAppKit()
  const { rows, count, instead } = useRows(block.source, 200)
  const payload: TablePayload = useMemo(() => ({
    // By place, not by field: a field may fill two columns in two formats.
    columns: block.columns.map((column, index) => ({ key: String(index), label: column.label, align: column.align ?? (column.format === "number" || column.format === "percent" ? "right" : "left") })),
    rows: rows.map(row => block.columns.map(column => { const value = valueOf(row, column.field); return value === null ? null : write.value(value, column.format) })),
  }), [block, rows, write])
  const drawing = useTableChanges(payload, !prefersReducedMotion())
  return <section className="app-card" aria-labelledby={`${id}_title`}>
    <BlockTitle id={id} title={block.title} info={block.info} note={count} />
    {instead ?? <TableView drawing={drawing} />}
  </section>
}

const STATES = { ok: CircleCheck, warning: CircleAlert, critical: OctagonAlert }

function Status({ text, state }: { text: string | null; state: unknown }) {
  const { words } = useAppKit()
  const known = typeof state === "string" && Object.hasOwn(STATES, state) ? state as keyof typeof STATES : null
  if (!text && !known) return null
  const Icon = known && STATES[known]
  // The colour is never the only sign: the icon and the words say the same.
  return <p className="app-status mt-2" data-state={known ?? undefined}>{Icon && <Icon aria-hidden className="size-4 shrink-0" />}{text ?? (known && words[known])}</p>
}

export function Cards({ block, id }: { block: CardsBlock; id: string }) {
  const { access, source: { actions }, words, write } = useAppKit()
  const { rows, count, instead } = useRows(block.source, CARD_ROWS)
  const { fields } = block, Name = block.title ? "h4" : "h3"
  const { zoom, viewer } = useZoom(fields.image ? rows.map(row => ({ key: row.id, path: valueOf(row, fields.image), alt: write.text(row, fields.image_alt) ?? "", caption: write.text(row, fields.title) })) : [])
  return <section aria-labelledby={block.title ? `${id}_title` : undefined}>
    <BlockTitle id={id} title={block.title} info={block.info} note={count} />
    {instead ?? <ul className="app-grid">{rows.map(row => {
      const date = write.text(row, fields.date), subtitle = write.text(row, fields.subtitle), text = write.text(row, fields.text)
      return <li key={row.id} className="app-card app-item">
        {fields.image && <AttachedImage path={valueOf(row, fields.image)} alt={write.text(row, fields.image_alt) ?? ""} onZoom={zoom(row.id)} />}
        <Name className="font-semibold">{write.text(row, fields.title) ?? "—"}</Name>
        {(date || row.author) && <p className="app-note">
          {date ? <time dateTime={date}>{write.day(date)}</time> : row.updated_at && <time dateTime={row.updated_at}>{write.value(row.updated_at, "datetime")}</time>}{row.author && `${date || row.updated_at ? " · " : ""}${row.author.name || words.agent}`}
        </p>}
        {subtitle && <p className="app-note">{subtitle}</p>}
        {text && <p className="mt-2 whitespace-pre-line">{text}</p>}
        {(block.photos ? row.photos || row.photos_shown !== undefined : !row.photos && row.photos_shown !== undefined) && <EntryPhotos collection={block.source.collection} row={row} photos={row.photos ?? NO_PHOTOS} title={write.text(row, fields.title)} />}
        {actions && access.forms !== "closed" && (block.photos || actions.photos.read(block.source.collection, row.id).photos.length > 0) && <Suspense fallback={null}><AddPhotos queue={actions.photos} collection={block.source.collection} row={row} title={write.text(row, fields.title)} open={block.photos === true} /></Suspense>}
        <Status text={write.text(row, fields.status)} state={valueOf(row, fields.state)} />
      </li>
    })}</ul>}
    {viewer}
  </section>
}

function Pictures({ block, id, items }: { block: GalleryBlock; id: string; items: Picture[] }) {
  const { words } = useAppKit()
  const strip = block.layout === "strip"
  const { zoom, viewer } = useZoom(items)
  // A strip scrolls sideways, so a keyboard has to be able to reach it.
  return <><ul className={strip ? "app-strip" : "app-grid"} {...(strip ? { tabIndex: 0, "aria-label": block.title ?? words.pictures } : { "aria-labelledby": block.title ? `${id}_title` : undefined })}>
    {items.map(item => <li key={item.key}><figure>
      <AttachedImage path={item.path} alt={item.alt} onZoom={zoom(item.key)} />
      {item.caption && <figcaption className="app-note mt-2">{item.caption}</figcaption>}
    </figure></li>)}
  </ul>{viewer}</>
}

function DataGallery({ block, id, source, fields }: { block: GalleryBlock; id: string; source: RowsSource; fields: NonNullable<GalleryBlock["fields"]> }) {
  const { words, write } = useAppKit()
  const { rows, count, instead } = useRows(source, 100)
  return <>
    <BlockTitle id={id} title={block.title} note={count} />
    {instead ?? <Pictures block={block} id={id} items={rows.map(row => ({ key: row.id, path: valueOf(row, fields.image), alt: write.text(row, fields.alt) ?? words.undescribed, caption: write.text(row, fields.caption) }))} />}
  </>
}

export function Gallery({ block, id }: { block: GalleryBlock; id: string }) {
  if (block.source && block.fields) return <DataGallery block={block} id={id} source={block.source} fields={block.fields} />
  return <>
    <BlockTitle id={id} title={block.title} />
    <Pictures block={block} id={id} items={(block.images ?? []).map((image, index) => ({ key: String(index), path: image.file, alt: image.alt ?? "", caption: image.caption ?? null }))} />
  </>
}
