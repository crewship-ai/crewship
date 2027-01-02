/** One width for tabs and documents (P4), in px. */
export const V5_PANEL_DEFAULT = 460
export const V5_PANEL_MIN = 300
/** Dragging below this closes the panel. */
export const V5_PANEL_CLOSE_BELOW = 260
/** The thread keeps at least this much beside the panel. */
export const V5_CHAT_MIN = 380
export const V5_PANEL_STEP = 32
const MAX_WITHOUT_ROW = 1100

export function v5PanelMax(rowWidth: number): number {
  return rowWidth > 0 ? Math.max(V5_PANEL_MIN, rowWidth - V5_CHAT_MIN) : MAX_WITHOUT_ROW
}

export function clampV5PanelWidth(width: number, rowWidth: number): number {
  if (!Number.isFinite(width)) return V5_PANEL_DEFAULT
  return Math.round(Math.min(v5PanelMax(rowWidth), Math.max(V5_PANEL_MIN, width)))
}

/** Double-click cycles: compact, half, wide (as in the prototype). */
export function v5PanelPresets(rowWidth: number): number[] {
  const row = rowWidth > 0 ? rowWidth : 1440
  return [400, Math.round(row * 0.5), Math.round(row * 0.64)].map(w => clampV5PanelWidth(w, rowWidth))
}

export function nextV5Preset(current: number, rowWidth: number): number {
  const presets = v5PanelPresets(rowWidth)
  return presets.find(w => w > current + 8) ?? presets[0]
}

/** The user preference key. The old drawer keeps `chat.drawer.width.<user>` (280–520 px); v5 has its own range. */
export const v5PanelWidthKey = (userId: string) => `chat.v5.panel.width.${userId}`
