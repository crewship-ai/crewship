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
export const MIC_MISSING = "No microphone found · connect one to dictate"
export const DICTATION_FAILED = "Dictation stopped · try again or type instead"

function errorText(code: string): string | null {
  if (code === "not-allowed" || code === "service-not-allowed") return MIC_NOT_ALLOWED
  if (code === "audio-capture") return MIC_MISSING
  // Silence and a deliberate stop are not failures.
  if (code === "no-speech" || code === "aborted") return null
  return DICTATION_FAILED
}

/**
 * Dictation into the composer (PRD C5, P1): the Web Speech API writes the
 * running transcript after whatever the box held when it started. The
 * microphone opens only from the person's click; nothing listens otherwise.
 * `supported` is false where the API is missing, and the button is hidden.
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
  const recognition = useRef<SpeechRecognitionLike | null>(null)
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

  const start = useCallback(() => {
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
      if (text) setError(text)
      stop()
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

  const toggle = useCallback(() => { if (recognition.current) stop(); else start() }, [start, stop])

  useEffect(() => () => {
    const r = recognition.current
    recognition.current = null
    if (r) { r.onresult = null; r.onerror = null; r.onend = null; try { r.abort() } catch { /* gone */ } }
  }, [])
  useEffect(() => { stop(); setError(null) }, [resetKey, stop])

  return { supported, listening, startedAt, error, clearError: () => setError(null), start, stop, toggle }
}

/** "0:07", "1:32". */
export function formatElapsed(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000))
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`
}
