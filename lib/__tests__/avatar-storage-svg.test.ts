import { beforeAll, describe, expect, it } from "vitest"
import {
  AVATAR_STORAGE_MAX_BYTES,
  AvatarStorageError,
  avatarStorageSVG,
} from "@/lib/avatar-storage-svg"
import { AVATAR_STYLES, getAgentAvatarSVG, preloadAvatarStyle } from "@/lib/agent-avatar"

const STATIC_STYLES = Object.keys(AVATAR_STYLES).filter((name) => !AVATAR_STYLES[name].animated)
const SEEDS = Array.from({ length: 40 }, (_, i) => `sweep-${i}`)

const parse = (svg: string) => new DOMParser().parseFromString(svg, "image/svg+xml")

/** What the server's allowlist refuses and DiceBear 11 emits. */
const REFUSED = /<use\b|\shref=|<!--|aria-hidden=|data-dicebear-component|<filter\b|\sfilter=/

function checkStoredCopy(svg: string) {
  expect(svg).toContain("<metadata")
  expect(svg).not.toMatch(REFUSED)
  expect(new TextEncoder().encode(svg).length).toBeLessThanOrEqual(AVATAR_STORAGE_MAX_BYTES)
  const doc = parse(svg)
  const all = Array.from(doc.getElementsByTagName("*"))
  // A clip path takes shapes directly; a <g> there would drop the clip.
  for (const el of all) {
    if (el.localName === "clipPath") {
      for (const child of Array.from(el.children)) expect(child.localName).not.toBe("g")
    }
  }
  const ids = all.map((el) => el.getAttribute("id")).filter((id): id is string => Boolean(id))
  expect(new Set(ids).size, "an id appears twice").toBe(ids.length)
  // Every url(#id) still points at something.
  for (const m of svg.matchAll(/url\(#([^)]+)\)/g)) expect(ids).toContain(m[1])
}

describe("static avatar storage", () => {
  beforeAll(async () => {
    await Promise.all(STATIC_STYLES.map((name) => preloadAvatarStyle(name)))
  })

  it.each(STATIC_STYLES)("converts %s over many seeds to markup the allowlist accepts", (name) => {
    for (const seed of SEEDS) {
      const raw = getAgentAvatarSVG(seed, name)
      expect(raw).toBeTruthy()
      checkStoredCopy(avatarStorageSVG(raw!))
    }
  })

  it("stores Bottts with a glowing bulb without the glow filter", () => {
    const glowing = Array.from({ length: 200 }, (_, i) => `glow-${i}`)
      .map((seed) => getAgentAvatarSVG(seed, "bottts")!)
      .filter((svg) => svg.includes("<filter"))
    expect(glowing.length).toBeGreaterThan(0)
    for (const raw of glowing) {
      const svg = avatarStorageSVG(raw)
      checkStoredCopy(svg)
    }
  })

  it("keeps the clip shape and paint when a component is used twice", () => {
    const svg = avatarStorageSVG(`<svg xmlns="http://www.w3.org/2000/svg">
      <defs><path id="face" d="M1 1h2v2Z"/><clipPath id="clip"><use href="#face"/></clipPath></defs>
      <use href="#face" fill="#abc" stroke="#123" transform="translate(2)" clip-path="url(#clip)"/>
    </svg>`)
    const doc = parse(svg)
    expect(doc.querySelector("clipPath > path")?.getAttribute("d")).toBe("M1 1h2v2Z")
    const group = doc.querySelector("g")
    expect(group?.getAttribute("fill")).toBe("#abc")
    expect(group?.getAttribute("stroke")).toBe("#123")
    expect(group?.getAttribute("transform")).toBe("translate(2)")
    expect(group?.getAttribute("clip-path")).toBe("url(#clip)")
    expect(group?.querySelector("path")?.getAttribute("d")).toBe("M1 1h2v2Z")
    // The original is gone once nothing references it; the clip path stays.
    expect(doc.getElementById("face")).toBeNull()
    expect(doc.getElementById("clip")).not.toBeNull()
  })

  it("expands nested components", () => {
    const svg = avatarStorageSVG(`<svg xmlns="http://www.w3.org/2000/svg">
      <defs><path id="eye" d="M0 0h1v1Z"/><g id="eyes"><use href="#eye"/><use href="#eye" transform="translate(3)"/></g></defs>
      <use href="#eyes"/><use href="#eyes" transform="translate(0 5)"/>
    </svg>`)
    expect(parse(svg).getElementsByTagName("path")).toHaveLength(4)
    expect(svg).not.toMatch(/<use\b| id=/)
  })

  it.each([
    ["an unresolved reference", `<use href="#missing"/>`],
    ["an external reference", `<use href="https://evil.test/x.svg#a"/>`],
    ["a reference cycle", `<defs><g id="a"><use href="#b"/></g><g id="b"><use href="#a"/></g></defs><use href="#a"/>`],
    ["a <use> with x and y", `<defs><path id="p" d="M0 0h1v1Z"/></defs><use href="#p" x="5" y="5"/>`],
    ["a <use> with a size", `<defs><path id="p" d="M0 0h1v1Z"/></defs><use href="#p" width="5"/>`],
    ["a group used in a clip path", `<defs><g id="g"><path d="M0 0h1v1Z"/></g><clipPath id="c"><use href="#g"/></clipPath></defs>`],
    ["paint on a <use> in a clip path", `<defs><path id="p" d="M0 0h1v1Z"/><clipPath id="c"><use href="#p" fill="#fff"/></clipPath></defs>`],
    ["a component holding ids", `<defs><g id="g"><path id="inner" d="M0 0h1v1Z"/></g></defs><use href="#g"/><use href="#g"/>`],
  ])("fails closed on %s", (_name, body) => {
    expect(() => avatarStorageSVG(`<svg xmlns="http://www.w3.org/2000/svg">${body}</svg>`)).toThrow(AvatarStorageError)
  })

  it("stops a nested-use bomb at the node budget", () => {
    // Each level draws the one below it twice: 2^30 copies if expanded.
    const levels = 30
    let defs = `<path id="l0" d="M0 0h1v1Z"/>`
    for (let i = 1; i <= levels; i++) defs += `<g id="l${i}"><use href="#l${i - 1}"/><use href="#l${i - 1}"/></g>`
    const bomb = `<svg xmlns="http://www.w3.org/2000/svg"><defs>${defs}</defs><use href="#l${levels}"/></svg>`
    const started = Date.now()
    expect(() => avatarStorageSVG(bomb)).toThrow(/node budget/)
    expect(Date.now() - started).toBeLessThan(5000)
  })

  it("refuses a result over the storage cap", () => {
    const big = `<path d="${"M0 0h1v1Z".repeat(AVATAR_STORAGE_MAX_BYTES / 8)}"/>`
    expect(() => avatarStorageSVG(`<svg xmlns="http://www.w3.org/2000/svg">${big}</svg>`)).toThrow(/storage cap/)
  })
})
