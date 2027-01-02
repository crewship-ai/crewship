/** Calls `visit` with each point of the model along the axes of the camera: right, up and towards it. */
export type EachPoint = (visit: (right: number, up: number, near: number) => void) => void

/**
 * Where a camera has to stand to see all points as large as they fit.
 * `wide` and `tall` are the tangents of half its angles. The outline as it is
 * seen decides, so a flat model fills the picture where a sphere around it
 * would leave most of it empty.
 */
export function fitView(points: EachPoint, wide: number, tall: number): { right: number; up: number; distance: number } | null {
  let r = -Infinity, l = -Infinity, u = -Infinity, d = -Infinity
  points((right, up, near) => {
    // A point is inside when |right - camera| <= wide * (distance - near), and the same up.
    r = Math.max(r, right + wide * near); l = Math.max(l, wide * near - right)
    u = Math.max(u, up + tall * near); d = Math.max(d, tall * near - up)
  })
  const distance = Math.max((r + l) / (2 * wide), (u + d) / (2 * tall))
  return Number.isFinite(distance) ? { right: (r - l) / 2, up: (u - d) / 2, distance } : null
}
