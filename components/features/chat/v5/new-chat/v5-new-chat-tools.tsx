"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { Mic, Square } from "lucide-react"
import { toast } from "@/lib/toast"
import { cn } from "@/lib/utils"
import { SCREEN_CAPTURE_REFUSED, captureScreenshot, coarsePointer, screenCaptureSupported } from "../composer/v5-capture"
import { V5ModeChip, V5ModeMenu, useComposerModes, type ComposerMode } from "../composer/v5-modes"
import { V5PlusMenu } from "../composer/v5-plus-menu"
import { V5LinkChip, V5LinkForm, withLink, withoutLink } from "../composer/v5-link"
import { Popover, PopoverAnchor, PopoverContent } from "@/components/ui/popover"
import { formatElapsed, useDictation } from "../composer/use-dictation"

// The thread composer's tool look (composer/v5-composer-tools.tsx), so both rows match.
const TOOL = "inline-flex size-7 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:pointer-events-none disabled:opacity-50 coarse:size-[44px]"

function useTick(active: boolean): number {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!active) return
    setNow(Date.now())
    const t = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(t)
  }, [active])
  return now
}

/**
 * The New chat page's composer tools, built from the thread composer's own
 * parts (F5): "+" (files, photo on touch, screenshot where the browser can),
 * the mode switch behind its flag, and dictation. Nothing exists on the
 * server before Send, so files go to the page's own list (`onFiles`), not to
 * the chat's upload path; drop and paste stay the page's single handlers.
 * Returns the left-hand tools and the status line that sits over the box.
 */
export function useNewChatTools({ text, setText, onFiles, disabled, resetKey }: {
  text: string
  setText: (text: string) => void
  onFiles: (files: File[]) => void
  disabled?: boolean
  /** A different agent stops dictation into the previous draft. */
  resetKey: string
}): {
  tools: React.ReactNode
  status: React.ReactNode
  /** The composer modes are on (C6 flag): the page offers them as starter chips too (08). */
  modesEnabled: boolean
  mode: ComposerMode
  setMode: (mode: ComposerMode) => void
} {
  const fileInput = useRef<HTMLInputElement>(null)
  const cameraInput = useRef<HTMLInputElement>(null)
  const modesEnabled = useComposerModes()
  const [mode, setMode] = useState<ComposerMode>("chat")
  const [caps, setCaps] = useState({ photo: false, screenshot: false })
  const [linkOpen, setLinkOpen] = useState(false)
  const [links, setLinks] = useState<string[]>([])
  const shownLinks = links.filter((link) => text.split("\n").some((line) => line.trim() === link))
  useEffect(() => { setCaps({ photo: coarsePointer(), screenshot: screenCaptureSupported() }) }, [])

  const textRef = useRef(text)
  textRef.current = text
  const dictation = useDictation({ getText: () => textRef.current, setText, resetKey })
  const now = useTick(dictation.listening)

  const takeScreenshot = useCallback(async () => {
    try {
      onFiles([await captureScreenshot()])
    } catch {
      toast(SCREEN_CAPTURE_REFUSED)
    }
  }, [onFiles])

  const pick = (input: HTMLInputElement) => {
    const files = Array.from(input.files ?? [])
    if (files.length) onFiles(files)
    input.value = ""
  }

  const tools = (
    <div className="flex shrink-0 items-center gap-0.5" data-testid="v5-new-chat-tools">
      <Popover open={linkOpen} onOpenChange={setLinkOpen}>
        <PopoverAnchor asChild>
          <span className="inline-flex">
            <V5PlusMenu
              entries={{ photo: caps.photo, screenshot: caps.screenshot, newArtifact: false, panel: false }}
              onFiles={() => fileInput.current?.click()}
              onPhoto={() => cameraInput.current?.click()}
              onScreenshot={() => void takeScreenshot()}
              onNewArtifact={() => {}}
              onArtifacts={() => {}}
              onCrewFiles={() => {}}
              onLink={() => setLinkOpen(true)}
              disabled={disabled}
            />
          </span>
        </PopoverAnchor>
        <PopoverContent onFocusOutside={(e) => e.preventDefault()} aria-label="Paste a link" align="start" side="top" className="w-[min(24rem,calc(100vw-2rem))] rounded-xl p-3">
          <V5LinkForm onCancel={() => setLinkOpen(false)}
            onAdd={(link) => { setText(withLink(text, link)); setLinks((old) => old.includes(link) ? old : [...old, link]); setLinkOpen(false) }} />
        </PopoverContent>
      </Popover>
      {modesEnabled && <V5ModeMenu mode={mode} onChange={setMode} disabled={disabled} />}
      {dictation.supported && (
        <button type="button" onClick={dictation.toggle} aria-pressed={dictation.listening} disabled={disabled && !dictation.listening}
          aria-label={dictation.listening ? "Stop dictation" : dictation.asking ? "Cancel microphone request" : "Dictate"} title={dictation.listening ? "Stop dictation" : dictation.asking ? "Waiting for your browser's microphone prompt" : "Dictate"}
          aria-busy={dictation.asking || undefined}
          data-testid="v5-dictate"
          className={cn(TOOL, dictation.listening && "bg-destructive/10 text-destructive hover:bg-destructive/15 hover:text-destructive")}>
          <Mic className="size-4" aria-hidden="true" />
        </button>
      )}
      <input ref={fileInput} type="file" multiple hidden data-testid="file-input" tabIndex={-1} onChange={(e) => pick(e.target)} />
      <input ref={cameraInput} type="file" accept="image/*" capture="environment" multiple hidden data-testid="camera-input" tabIndex={-1} onChange={(e) => pick(e.target)} />
    </div>
  )

  const status = (dictation.listening || dictation.asking || dictation.error || mode !== "chat" || shownLinks.length > 0) ? (
    <div className="flex flex-wrap items-center gap-2 px-1" data-testid="v5-new-chat-status">
      <V5ModeChip mode={mode} onClear={() => setMode("chat")} />
      {shownLinks.map((link) => <V5LinkChip key={link} link={link} onRemove={() => { setText(withoutLink(text, link)); setLinks((old) => old.filter((l) => l !== link)) }} />)}
      {dictation.listening && (
        <span data-testid="v5-listening" className="inline-flex items-center gap-2 text-label text-muted-foreground">
          <span className="size-2 rounded-full bg-destructive motion-safe:animate-pulse" aria-hidden="true" />
          <span className="text-foreground">Listening</span>
          <span className="tabular-nums">{formatElapsed(now - (dictation.startedAt ?? now))}</span>
          <button type="button" onClick={dictation.stop}
            className="inline-flex items-center gap-1 rounded-md px-2 py-0.5 font-medium text-foreground hover:bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
            <Square className="size-3" aria-hidden="true" />Done
          </button>
        </span>
      )}
      {dictation.asking && (
        <p role="status" data-testid="v5-mic-asking" className="text-label text-muted-foreground">Allow the microphone in your browser's prompt to start dictating</p>
      )}
      {dictation.error && !dictation.listening && (
        <p role="note" data-testid="v5-dictation-error" className="text-label text-muted-foreground">{dictation.error}</p>
      )}
    </div>
  ) : null

  return { tools, status, modesEnabled, mode, setMode }
}
