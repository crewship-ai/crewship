import { expect, it } from "vitest"
import { isVersionImage, projectPath } from "../version-files"

it.each([
  ["index.html", "photos/a.jpg", "photos/a.jpg"], ["docs/x.html", "../photos/a%20b.jpg?v=1#x", "photos/a b.jpg"], ["docs/x.html", "./a.pdf", "docs/a.pdf"],
  ["index.html", "../a.jpg", null], ["index.html", "%2e%2e/a.jpg", null], ["index.html", "a%2Fb.jpg", null], ["index.html", "%zz.jpg", null],
  ["index.html", "/a.jpg", null], ["index.html", "\\\\host/a.jpg", null], ["index.html", "//host/a.jpg", null], ["index.html", " https://host/a.jpg", null], ["index.html", "data:image/png,x", null],
])("from %s, %s is %s", (from, ref, path) => expect(projectPath(from, ref)).toBe(path))

it("never counts SVG or a download as an image", () => {
  const file = { path: "a", sha256: "", size: 1, inline: true, media_type: "image/svg+xml" }
  expect(isVersionImage(file)).toBe(false)
  expect(isVersionImage({ ...file, media_type: "image/png" })).toBe(true)
  expect(isVersionImage({ ...file, media_type: "image/png", inline: false })).toBe(false)
})
