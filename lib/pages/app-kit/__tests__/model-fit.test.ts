import { expect, it } from "vitest"
import { fitView } from "../model-fit"

const box = (r: [number, number], u: [number, number], n: [number, number]) => r.flatMap(right => u.flatMap(up => n.map(near => [right, up, near] as const)))

it.each([
  ["flat", box([-10, 10], [-1, 1], [-8, 8]), 1.6],
  ["tall and away from the middle", box([4, 6], [-3, 20], [-1, 1]), 1.6],
  ["on a phone held upright", box([-10, 10], [-1, 1], [-8, 8]), 0.5],
])("fills the picture with a model that is %s and cuts nothing off", (_, points, aspect) => {
  const tall = 0.3, wide = tall * aspect
  const view = fitView(visit => points.forEach(point => visit(...point)), wide, tall)!
  const across = points.map(([right, , near]) => (right - view.right) / (view.distance - near) / wide)
  const upward = points.map(([, up, near]) => (up - view.up) / (view.distance - near) / tall)
  for (const at of [...across, ...upward]) expect(Math.abs(at)).toBeLessThanOrEqual(1 + 1e-9)
  // It touches two opposite edges.
  const touches = [across, upward].some(all => Math.max(...all) > 1 - 1e-9 && Math.min(...all) < -1 + 1e-9)
  expect(touches).toBe(true)
})

it("has no view of nothing", () => { expect(fitView(() => {}, 1, 1)).toBeNull() })
