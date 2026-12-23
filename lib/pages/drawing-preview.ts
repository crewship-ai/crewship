const STATES = ["pending", "ready", "refused", "unavailable"] as const
/** How far the PDF of an attached DXF drawing is. `reason`, `dimensions` and `unchecked` come only to those the server tells them. */
export interface DrawingPreview {
  state: typeof STATES[number]; reason?: string
  /** The digest of the PDF. */
  pdf?: string
  /** What the PDF does not show. */
  missing: [kind: string, count: number][]
  /** Dimensions the PDF would show with another number. */
  dimensions: { kind: string; value: string; layer?: string }[]
  /** Dimensions whose number the file gives nothing to compare with. */
  unchecked: number
}

/** The drawing can still come without anybody doing anything: it is being made, or the server will make it when it can. */
export const drawingMayCome = ({ state, reason }: { state: string; reason?: string }): boolean => state === "pending" || (state === "refused" && reason === "server")

const object = (value: unknown): value is Record<string, unknown> => typeof value === "object" && value !== null && !Array.isArray(value)
const count = (value: unknown): value is number => Number.isSafeInteger(value) && (value as number) >= 0

export function parseDrawing(raw: unknown): DrawingPreview | null {
  const state = object(raw) && STATES.find(item => item === raw.state)
  if (!object(raw) || !state) return null
  const pdf = object(raw.pdf) && typeof raw.pdf.sha256 === "string" && /^[0-9a-f]{64}$/.test(raw.pdf.sha256) ? raw.pdf.sha256 : undefined
  if (state === "ready" && !pdf) return null
  return { state, pdf, ...(typeof raw.reason === "string" ? { reason: raw.reason } : {}),
    missing: object(raw.missing) ? Object.entries(raw.missing).filter((item): item is [string, number] => count(item[1]) && item[1] > 0) : [],
    unchecked: count(raw.unchecked_dimensions) ? raw.unchecked_dimensions : 0,
    dimensions: Array.isArray(raw.dimensions) ? raw.dimensions.flatMap(item => object(item) && typeof item.kind === "string" && typeof item.value === "string" ? [{ kind: item.kind, value: item.value, ...(typeof item.layer === "string" && item.layer ? { layer: item.layer } : {}) }] : []) : [] }
}
