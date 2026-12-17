import { describe, expect, it } from "vitest"
import { avatarStorageSVG } from "@/lib/avatar-storage-svg"
import { AVATAR_STYLES, getAgentAvatarSVG, preloadAvatarStyle } from "@/lib/agent-avatar"

describe("static avatar storage", () => {
  const styles = Object.keys(AVATAR_STYLES).filter(name => !AVATAR_STYLES[name].animated)
  it.each(styles)("inlines %s and preserves attribution", async name => {
    await preloadAvatarStyle(name)
    const raw = getAgentAvatarSVG("alice", name)
    expect(raw).toBeTruthy()
    const svg = avatarStorageSVG(raw!)
    expect(svg).toContain("<metadata")
    expect(svg).not.toMatch(/<use\b| href=|<!--|aria-hidden=|data-dicebear-component/)
  })

  it("keeps the clip shape and paint when a component is used twice", () => {
    const svg = avatarStorageSVG(`<svg xmlns="http://www.w3.org/2000/svg">
      <defs><path id="face" d="M1 1h2v2Z"/><clipPath id="clip"><use href="#face"/></clipPath></defs>
      <use href="#face" fill="#abc" stroke="#123" transform="translate(2)" clip-path="url(#clip)"/>
    </svg>`)
    const doc = new DOMParser().parseFromString(svg, "image/svg+xml")
    expect(doc.querySelector("clipPath > path")?.getAttribute("d")).toBe("M1 1h2v2Z")
    const group = doc.querySelector("g")
    expect(group?.getAttribute("fill")).toBe("#abc")
    expect(group?.getAttribute("stroke")).toBe("#123")
    expect(group?.getAttribute("transform")).toBe("translate(2)")
    expect(group?.getAttribute("clip-path")).toBe("url(#clip)")
    expect(group?.querySelector("path")?.getAttribute("d")).toBe("M1 1h2v2Z")
  })

  it("refuses unresolved references", () => {
    expect(() => avatarStorageSVG('<svg xmlns="http://www.w3.org/2000/svg"><use href="#missing"/></svg>'))
      .toThrow("Unknown avatar component")
  })
})
