"use client"

import { useCallback, useEffect, useRef, useState } from "react"

/** The slice of the Web Speech API the composer uses (not in every TS DOM lib). */
interface RecognitionAlternative { transcript: string }
interface RecognitionResult { readonly length: number; [index: number]: RecognitionAlternative; isFinal?: boolean }
interface RecognitionEvent { results: { readonly length: number; [index: number]: RecognitionResult } }
interface RecognitionErrorEvent { error: string }
export interface SpeechRecognitionLike {
  lang: string
  interimResults: boolean
  continuous: boolean
  onresult: ((event: RecognitionEvent) => void) | null
  onerror: ((event: RecognitionErrorEvent) => void) | null
  onend: (() => void) | null
  start: () => void
  stop: () => void
  abort: () => void
}
type RecognitionCtor = new () => SpeechRecognitionLike

export function speechRecognitionCtor(): RecognitionCtor | null {
  if (typeof window === "undefined") return null
  const w = window as unknown as { SpeechRecognition?: RecognitionCtor; webkitSpeechRecognition?: RecognitionCtor }
  return w.SpeechRecognition ?? w.webkitSpeechRecognition ?? null
}

/** Shown under the box when the browser or the person refuses the microphone. */
export const MIC_NOT_ALLOWED = "Microphone not allowed here · allow it for this site in your browser to dictate"
/** The person closed or refused the browser's question this time; asking again is one click. */
export const MIC_NOT_GIVEN = "Microphone not allowed · click the microphone to be asked again"
export const MIC_MISSING = "No microphone found · connect one to dictate"
export const MIC_INSECURE = "Dictation needs a secure (https) address · open Crewship over https to use the microphone"
export const DICTATION_FAILED = "Dictation stopped · try again or type instead"

export type MicPermission = "granted" | "denied" | "prompt" | "unknown"

/** The site's microphone permission, where the browser can say (Chrome, Edge, Safari 16+, Firefox). */
export async function microphonePermission(): Promise<MicPermission> {
  try {
    const perms = typeof navigator !== "undefined" ? navigator.permissions : undefined
    if (!perms?.query) return "unknown"
    const status = await perms.query({ name: "microphone" as PermissionName })
    return status.state === "granted" || status.state === "denied" || status.state === "prompt" ? status.state : "unknown"
  } catch {
    return "unknown"
  }
}

/**
 * How to unblock the microphone in this browser, said once the permission is
 * "denied" (the browser no longer asks, so only its settings can change it).
 */
export function micBlockedHelp(userAgent = typeof navigator !== "undefined" ? navigator.userAgent : ""): string {
  const ua = userAgent
  const ios = /iPhone|iPad|iPod/.test(ua) || (/Macintosh/.test(ua) && /Mobile/.test(ua))
  if (/Firefox\//.test(ua)) return "Microphone blocked for this site · click the icon left of the address, remove the Microphone block, then click the microphone again"
  if (/Edg\//.test(ua)) return "Microphone blocked for this site · click the lock left of the address, set Microphone to Allow, then click the microphone again"
  if (/Chrome\/|CriOS\//.test(ua)) return "Microphone blocked for this site · click the site settings icon left of the address, turn Microphone on, then click the microphone again"
  if (ios) return "Microphone blocked for this site · tap aA in the address bar, open Website Settings, set Microphone to Allow, then tap the microphone again"
  if (/Safari\//.test(ua)) return "Microphone blocked for this site · choose Safari › Settings for this Website…, set Microphone to Allow, then click the microphone again"
  return MIC_NOT_ALLOWED
}

function errorText(code: string): string | null {
  if (code === "not-allowed" || code === "service-not-allowed") return MIC_NOT_ALLOWED
  if (code === "audio-capture") return MIC_MISSING
  // Silence and a deliberate stop are not failures.
  if (code === "no-speech" || code === "aborted") return null
  return DICTATION_FAILED
}

/** After a refusal: the browser's own settings if it now blocks the site, otherwise ask again next click. */
async function refusalText(): Promise<string> {
  const state = await microphonePermission()
  if (state === "denied") return micBlockedHelp()
  if (state === "prompt") return MIC_NOT_GIVEN
  return MIC_NOT_ALLOWED
}

/**
 * Dictation into the composer (PRD C5, P1): the Web Speech API writes the
 * running transcript after whatever the box held when it started. The
 * microphone opens only from the person's click; nothing listens otherwise.
 * `supported` is false where the API is missing, and the button is hidden.
 *
 * Permission is asked, not explained: a click on a site the browser has not
 * decided about yet calls getUserMedia({ audio: true }), which shows the
 * browser's own prompt (Chrome and Safari), and listening starts once it is
 * allowed. Only a permission that is "denied" shows how to change it in this
 * browser; an insecure (http) address gets a one-line reason.
 */
export function useDictation({ getText, setText, resetKey }: {
  getText: () => string
  setText: (text: string) => void
  /** A new conversation stops any dictation into the previous one. */
  resetKey: string
}) {
  const [supported, setSupported] = useState(false)
  const [listening, setListening] = useState(false)
  const [startedAt, setStartedAt] = useState<number | null>(null)
  const [error, setError] = useState<string | null>(null)
  /** The browser's microphone prompt is open. */
  const [asking, setAsking] = useState(false)
  const recognition = useRef<SpeechRecognitionLike | null>(null)
  const askSeq = useRef(0)
  const setTextRef = useRef(setText)
  setTextRef.current = setText

  // Read after mount: the static export has no window, and hydration must match.
  useEffect(() => { setSupported(speechRecognitionCtor() !== null) }, [])

  const stop = useCallback(() => {
    const r = recognition.current
    recognition.current = null
    setListening(false)
    setStartedAt(null)
    if (r) {
      r.onresult = null
      r.onerror = null
      r.onend = null
      try { r.stop() } catch { /* already ended */ }
    }
  }, [])

  const listen = useCallback(() => {
    const Ctor = speechRecognitionCtor()
    if (!Ctor || recognition.current) return
    setError(null)
    const base = getText().replace(/\s+$/, "")
    let r: SpeechRecognitionLike
    try {
      r = new Ctor()
    } catch {
      setError(DICTATION_FAILED)
      return
    }
    r.lang = typeof navigator !== "undefined" && navigator.language ? navigator.language : "en-US"
    r.interimResults = true
    r.continuous = true
    r.onresult = (event) => {
      let heard = ""
      for (let i = 0; i < event.results.length; i++) heard += event.results[i][0]?.transcript ?? ""
      heard = heard.trim()
      setTextRef.current(base && heard ? `${base} ${heard}` : base || heard)
    }
    r.onerror = (event) => {
      const text = errorText(event.error)
      stop()
      if (!text) return
      setError(text)
      // A refusal may be the person's "Don't allow" in the prompt or a block in settings: say which.
      if (text === MIC_NOT_ALLOWED) void refusalText().then((t) => setError((cur) => cur === MIC_NOT_ALLOWED ? t : cur))
    }
    r.onend = () => { if (recognition.current === r) stop() }
    recognition.current = r
    try {
      r.start()
    } catch {
      recognition.current = null
      setError(DICTATION_FAILED)
      return
    }
    setListening(true)
    setStartedAt(Date.now())
  }, [getText, stop])

  const start = useCallback(() => {
    if (!speechRecognitionCtor() || recognition.current || asking) return
    setError(null)
    if (typeof window !== "undefined" && window.isSecureContext === false) {
      setError(MIC_INSECURE)
      return
    }
    const media = typeof navigator !== "undefined" ? navigator.mediaDevices : undefined
    const hasPermissions = typeof navigator !== "undefined" && !!navigator.permissions?.query
    // Nothing to ask through first: starting recognition shows the browser's prompt itself.
    if (!media?.getUserMedia && !hasPermissions) {
      listen()
      return
    }
    const seq = ++askSeq.current
    setAsking(true)
    void (async () => {
      try {
        const state = await microphonePermission()
        if (seq !== askSeq.current) return
        if (state === "denied") {
          setError(micBlockedHelp())
          return
        }
        if (state !== "granted" && media?.getUserMedia) {
          // Shows the browser's prompt; the stream only proves the permission.
          const stream = await media.getUserMedia({ audio: true })
          stream.getTracks().forEach((t) => t.stop())
          if (seq !== askSeq.current) return
        }
        listen()
      } catch (e) {
        if (seq !== askSeq.current) return
        const name = e instanceof Error || (typeof DOMException !== "undefined" && e instanceof DOMException) ? (e as Error).name : ""
        if (name === "NotFoundError" || name === "OverconstrainedError") setError(MIC_MISSING)
        else if (name === "NotAllowedError" || name === "SecurityError") setError(await refusalText())
        else setError(DICTATION_FAILED)
      } finally {
        if (seq === askSeq.current) setAsking(false)
      }
    })()
  }, [asking, listen])

  const toggle = useCallback(() => {
    if (recognition.current) stop()
    else if (asking) { askSeq.current++; setAsking(false) }
    else start()
  }, [asking, start, stop])

  useEffect(() => () => {
    const r = recognition.current
    recognition.current = null
    if (r) { r.onresult = null; r.onerror = null; r.onend = null; try { r.abort() } catch { /* gone */ } }
  }, [])
  useEffect(() => { stop(); setError(null); askSeq.current++; setAsking(false) }, [resetKey, stop])

  return { supported, listening, asking, startedAt, error, clearError: () => setError(null), start, stop, toggle }
}

/** "0:07", "1:32". */
export function formatElapsed(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000))
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`
}
