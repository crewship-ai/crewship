"use client"

import { useLayoutEffect, useMemo, useRef, useState } from "react"
import { useTweenedValues } from "@/components/features/pages/panel-motion"
import type { ChartBlock } from "@/lib/pages/app-kit/check"
import { axisNames, axisValues, CHART_FONT, textWidth, type Measure } from "@/lib/pages/app-kit/chart-scale"
import { numberOf } from "@/lib/pages/app-kit/values"
import type { DashboardDocument } from "@/lib/pages/artifact-dashboard"
import { prefersReducedMotion } from "@/lib/motion"
import { useAppKit } from "./context"

const TOP = 20, BOTTOM = 26, RIGHT = 8
const pointKey = (name: string, index: number) => `${name}\u0000${index}`

/**
 * The part of a chart that is loaded only when one comes near the screen. It
 * is drawn for the width it has, not scaled to it: the letters stay as large
 * as the text around them. A series keeps the colour of its place in app.json,
 * so the first one always has the App's own.
 */
export default function ChartDrawing({ block, rows }: { block: ChartBlock; rows: DashboardDocument[] }) {
  const { words, write } = useAppKit()
  const box = useRef<HTMLDivElement>(null)
  const [width, setWidth] = useState(640)
  const [measure, setMeasure] = useState<Measure>(() => textWidth)
  useLayoutEffect(() => {
    const place = box.current
    if (!place) return
    const measure = () => { if (place.clientWidth > 0) setWidth(place.clientWidth) }
    measure()
    if (typeof ResizeObserver === "undefined") return
    const observer = new ResizeObserver(measure)
    observer.observe(place)
    return () => observer.disconnect()
  }, [])
  useLayoutEffect(() => {
    const pen = box.current && document.createElement("canvas").getContext?.("2d")
    if (!pen) return
    pen.font = `${CHART_FONT}px ${getComputedStyle(box.current!).fontFamily}`
    let open = true
    const read = () => { if (open) setMeasure(() => (text: string) => Math.ceil(pen.measureText(text).width) + 1) }
    read()
    // The App's own font may arrive after the chart.
    void document.fonts?.ready.then(read)
    return () => { open = false }
  }, [])

  const [hidden, setHidden] = useState<ReadonlySet<string>>(new Set())
  const labels = useMemo(() => rows.map(row => write.text(row, block.label)), [rows, block.label, write])
  const all = useMemo(() => block.series.map((series, index) => ({ name: series.name, color: `var(--chart-${index + 1})`, values: rows.map(row => numberOf(row, series.field)) })), [block.series, rows])
  // Never all of them: names a new version dropped may still be in the set.
  const some = all.filter(series => !hidden.has(series.name)), shown = some.length ? some : all
  const frames = useTweenedValues(new Map(shown.flatMap(series => series.values.flatMap((value, index) => value === null ? [] : [[pointKey(series.name, index), value] as const]))), !prefersReducedMotion())
  const toggle = (name: string) => setHidden(before => { const next = new Set(before); if (!next.delete(name)) next.add(name); return next })

  const line = block.kind === "line"
  const height = width < 480 ? 220 : 300
  const measured = shown.flatMap(series => series.values).filter(value => value !== null)
  const scale = axisValues(measured), low = scale[0], high = scale[scale.length - 1]
  const left = Math.max(...scale.map(value => measure(write.short(value)))) + 10
  const room = Math.max(1, width - left - RIGHT) / labels.length
  // A moving value may still be outside the scale of the new ones.
  const yOf = (value: number) => TOP + (high - Math.min(high, Math.max(low, value))) / (high - low) * (height - TOP - BOTTOM)
  const xOf = (index: number) => left + room * (index + 0.5)
  const names = axisNames(labels, room, line, measure)
  const bar = Math.min(96, room * 0.8 / shown.length)
  // Drawn over the lines of the axis, so each has a rim in the colour under it.
  // Numbers beside the points only where each has its own place; the axis says the rest.
  const numbered = (!line || shown.length === 1) && measured.every(value => measure(write.short(value)) <= (line ? room : bar))
  const title = (name: string, index: number, value: number) => <title>{`${name}${labels[index] ? ` · ${labels[index]}` : ""}: ${write.number(value)}${block.unit ? ` ${block.unit}` : ""}`}</title>
  const number = (x: number, y: number, value: number) => numbered && <text x={x} y={value < 0 && !line ? y + CHART_FONT + 3 : y - 6} textAnchor="middle" fill="currentColor" stroke="var(--app-surface)" strokeWidth={4} strokeLinejoin="round" paintOrder="stroke">{write.short(value)}</text>

  return <div className="grid gap-2">
    <div ref={box} className="min-w-0 overflow-hidden">
      <svg data-app-chart={block.kind} width={width} height={height} viewBox={`0 0 ${width} ${height}`} role="img" fontSize={CHART_FONT} className="block text-muted-foreground"
        aria-label={words.chart(block.kind, block.unit, shown.map(series => series.name), labels.length, shown.length * labels.length - measured.length)}>
        {scale.map(value => <g key={value} data-app-axis="">
          <line x1={left} x2={width - RIGHT} y1={yOf(value)} y2={yOf(value)} stroke={value === 0 ? "currentColor" : "var(--border)"} strokeWidth={1} />
          <text x={left - 8} y={yOf(value) + 4} textAnchor="end" fill="currentColor">{write.short(value)}</text>
        </g>)}
        {shown.map((series, order) => {
          const at = (index: number, value: number) => yOf(frames.get(pointKey(series.name, index))?.value ?? value)
          const points = series.values.flatMap((value, index) => value === null ? [] : [{ index, value, y: at(index, value) }])
          if (!line) return <g key={series.name} fill={series.color}>{series.values.map((value, index) => {
            const x = xOf(index) + (order - shown.length / 2) * bar
            if (value === null) return <text key={index} x={x + bar / 2} y={yOf(0) - 6} textAnchor="middle" fill="currentColor">—</text>
            const y = at(index, value)
            return <g key={index}>
              <rect data-app-point={series.name} x={x + 1} y={Math.min(y, yOf(0))} width={Math.max(1, bar - 2)} height={Math.max(1, Math.abs(y - yOf(0)))} rx={2}>{title(series.name, index, value)}</rect>
              {number(x + bar / 2, y, value)}
            </g>
          })}</g>
          // A missing value breaks the line; one alone between two gaps is still a point.
          const path = points.map((point, order) => `${order && points[order - 1].index === point.index - 1 ? "L" : "M"}${xOf(point.index).toFixed(1)} ${point.y.toFixed(1)}`).join("")
          return <g key={series.name}>
            <path d={path} fill="none" stroke={series.color} strokeWidth={2.5} strokeLinecap="round" strokeLinejoin="round" />
            {points.map(point => <g key={point.index}>
              <circle data-app-point={series.name} cx={xOf(point.index)} cy={point.y} r={3.5} fill={series.color}>{title(series.name, point.index, point.value)}</circle>
              {number(xOf(point.index), point.y - 2, point.value)}
            </g>)}
          </g>
        })}
        {names.map((name, index) => {
          if (name === null) return null
          const half = measure(name) / 2
          return <text key={index} x={Math.max(half, Math.min(xOf(index), width - half))} y={height - 8} textAnchor="middle" fill="currentColor">{name}{name !== labels[index] && <title>{labels[index]}</title>}</text>
        })}
      </svg>
    </div>
    <ul className="app-note flex flex-wrap items-center gap-x-4">
      {all.map(series => {
        const off = !shown.includes(series), swatch = <span aria-hidden className="size-2.5 shrink-0 rounded-xs border-2" style={{ borderColor: series.color, background: off ? undefined : series.color }} />
        return <li key={series.name} className="min-w-0">{all.length === 1 ? <span className="flex min-h-6 items-center gap-1.5">{swatch}{series.name}</span>
          : <button type="button" aria-pressed={!off} disabled={!off && shown.length === 1} title={off ? words.show(series.name) : words.hide(series.name)} onClick={() => toggle(series.name)} className="flex min-h-6 items-center gap-1.5 text-left">
            {swatch}<span className={off ? "line-through" : undefined}>{series.name}</span>
          </button>}</li>
      })}
      {block.unit && <li className="ml-auto">{block.unit}</li>}
    </ul>
  </div>
}
