import { afterEach, describe, expect, it } from "vitest"
import { fullLink, setPublicOrigin } from "@/lib/public-address"

afterEach(() => { setPublicOrigin(""); delete window.__CREWSHIP_SERVER_BASE__ })

describe("fullLink", () => {
  it("puts the server's public address before the one open now", () => {
    setPublicOrigin("https://crew.example.com")
    expect(fullLink("/p/abc")).toBe("https://crew.example.com/p/abc")
    expect(fullLink("/join#invitation_token=a%2Bb")).toBe("https://crew.example.com/join#invitation_token=a%2Bb")
  })

  it("uses the address open now when the server has no public one", () => {
    expect(fullLink("/p/abc")).toBe(`${window.location.origin}/p/abc`)
  })

  it("uses the connected server when the app runs somewhere else", () => {
    window.__CREWSHIP_SERVER_BASE__ = "https://box.example.com"
    expect(fullLink("/p/abc")).toBe("https://box.example.com/p/abc")
  })

  it("leaves an address that is already whole as it is", () => {
    setPublicOrigin("https://crew.example.com")
    expect(fullLink("https://other.example.com/p/abc?x=1")).toBe("https://other.example.com/p/abc?x=1")
  })
})
