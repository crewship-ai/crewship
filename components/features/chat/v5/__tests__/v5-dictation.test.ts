import { act, renderHook, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import { MIC_INSECURE, MIC_MISSING, MIC_NOT_GIVEN, micBlockedHelp, useDictation } from "../composer/use-dictation"

const CHROME = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
const SAFARI = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15"
const IOS = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"

type Rec = { start: ReturnType<typeof vi.fn>; onerror: ((e: { error: string }) => void) | null }
let made: Rec[]
let permission: { state: string }
let getUserMedia: ReturnType<typeof vi.fn>
const stopTrack = vi.fn()

function setNavigator(key: string, value: unknown) {
  Object.defineProperty(navigator, key, { value, configurable: true })
}

beforeEach(() => {
  made = []
  ;(window as unknown as { webkitSpeechRecognition: unknown }).webkitSpeechRecognition = class {
    lang = ""; interimResults = false; continuous = false
    onresult = null; onerror: ((e: { error: string }) => void) | null = null; onend = null
    start = vi.fn(); stop = vi.fn(); abort = vi.fn()
    constructor() { made.push(this) }
  }
  permission = { state: "prompt" }
  getUserMedia = vi.fn(async () => ({ getTracks: () => [{ stop: stopTrack }] }))
  setNavigator("permissions", { query: vi.fn(async () => permission) })
  setNavigator("mediaDevices", { getUserMedia })
  setNavigator("userAgent", CHROME)
  Object.defineProperty(window, "isSecureContext", { value: true, configurable: true })
})
afterEach(() => {
  delete (window as unknown as { webkitSpeechRecognition?: unknown }).webkitSpeechRecognition
  setNavigator("permissions", undefined)
  setNavigator("mediaDevices", undefined)
  vi.clearAllMocks()
})

function mountHook() {
  let text = ""
  return renderHook(() => useDictation({ getText: () => text, setText: (t) => { text = t }, resetKey: "s1" }))
}

describe("useDictation permission (C5)", () => {
  it("prompt: asks through getUserMedia so the browser shows its prompt, then listens", async () => {
    const { result } = mountHook()
    act(() => result.current.toggle())
    expect(result.current.asking).toBe(true)
    await waitFor(() => expect(result.current.listening).toBe(true))
    expect(getUserMedia).toHaveBeenCalledWith({ audio: true })
    expect(stopTrack).toHaveBeenCalled()
    expect(made).toHaveLength(1)
    expect(made[0].start).toHaveBeenCalled()
    expect(result.current.asking).toBe(false)
    expect(result.current.error).toBeNull()
  })

  it("granted: listens without asking again", async () => {
    permission = { state: "granted" }
    const { result } = mountHook()
    act(() => result.current.toggle())
    await waitFor(() => expect(result.current.listening).toBe(true))
    expect(getUserMedia).not.toHaveBeenCalled()
  })

  it("denied: does not ask, says how to allow it in this browser", async () => {
    permission = { state: "denied" }
    const { result } = mountHook()
    act(() => result.current.toggle())
    await waitFor(() => expect(result.current.error).toBe(micBlockedHelp(CHROME)))
    expect(result.current.error).toContain("site settings icon left of the address")
    expect(getUserMedia).not.toHaveBeenCalled()
    expect(made).toHaveLength(0)
    expect(result.current.listening).toBe(false)
  })

  it("a dismissed prompt says one click asks again; a block found after the prompt gives the how-to", async () => {
    getUserMedia.mockRejectedValueOnce(Object.assign(new Error("no"), { name: "NotAllowedError" }))
    const { result } = mountHook()
    act(() => result.current.toggle())
    await waitFor(() => expect(result.current.error).toBe(MIC_NOT_GIVEN))
    getUserMedia.mockImplementationOnce(async () => { permission = { state: "denied" }; throw Object.assign(new Error("no"), { name: "NotAllowedError" }) })
    act(() => result.current.toggle())
    await waitFor(() => expect(result.current.error).toBe(micBlockedHelp(CHROME)))
  })

  it("no microphone says so", async () => {
    getUserMedia.mockRejectedValueOnce(Object.assign(new Error("none"), { name: "NotFoundError" }))
    const { result } = mountHook()
    act(() => result.current.toggle())
    await waitFor(() => expect(result.current.error).toBe(MIC_MISSING))
  })

  it("an insecure address gets a one-line reason and asks nothing", () => {
    Object.defineProperty(window, "isSecureContext", { value: false, configurable: true })
    const { result } = mountHook()
    act(() => result.current.toggle())
    expect(result.current.error).toBe(MIC_INSECURE)
    expect(getUserMedia).not.toHaveBeenCalled()
  })

  it("a recognition refusal on a blocked site turns into the how-to", async () => {
    permission = { state: "granted" }
    const { result } = mountHook()
    act(() => result.current.toggle())
    await waitFor(() => expect(result.current.listening).toBe(true))
    permission = { state: "denied" }
    act(() => made[0].onerror?.({ error: "not-allowed" }))
    await waitFor(() => expect(result.current.error).toBe(micBlockedHelp(CHROME)))
  })

  it("names Safari's own settings on a Mac and on an iPhone", () => {
    expect(micBlockedHelp(SAFARI)).toContain("Safari › Settings for this Website")
    expect(micBlockedHelp(IOS)).toContain("tap aA in the address bar")
  })
})
