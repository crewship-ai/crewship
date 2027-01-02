"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { createPortal } from "react-dom"
import { Mic, Square } from "lucide-react"
import { toast } from "@/lib/toast"
import { cn } from "@/lib/utils"
import { Popover, PopoverAnchor, PopoverContent } from "@/components/ui/popover"
import { useDrawerStore } from "@/stores/drawer-store"
import { useAttachmentUpload } from "../../composer/attachment-zone"
import { NewArtifactPanel } from "../../artifact-context/new-artifact/new-artifact-menu"
import type { V5ComposerToolsApi } from "./composer-host"
import { SCREEN_CAPTURE_REFUSED, captureScreenshot, coarsePointer, screenCaptureSupported } from "./v5-capture"
import { useColumnDrop, V5DropOverlay } from "./v5-drop-overlay"
import { takeHandedOffFiles } from "./handed-off-files"
import { V5ModeChip, V5ModeMenu, type ComposerMode } from "./v5-modes"
import { V5PlusMenu } from "./v5-plus-menu"
import { V5LinkChip, V5LinkForm, withLink, withoutLink } from "./v5-link"
import { formatElapsed, useDictation } from "./use-dictation"

export interface V5ComposerToolsConfig {
  agentName: string
  /** The footer row's left slot (V5Composer). */
  footerSlot: HTMLElement | null
  /** Just over the box: the listening line, the mode tag. */
  statusSlot: HTMLElement | null
  /** Trusted chats with a side panel: "Add from Artifacts" and "Add from crew files". */
  panelAvailable: boolean
  /** "/" typed into an empty box opens the chat commands (C8). */
  onOpenCommands?: () => void
  /** "Remember from this chat" in the + menu; absent where it cannot be sent. */
  onRemember?: () => void
  /** C6, behind its own flag. */
  modesEnabled: boolean
}

const TOOL = "inline-flex size-7 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:size-[44px]"

/** Ticks once a second while dictation listens, for the elapsed time. */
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
 * The v5 composer's tools (PRD C2–C8), rendered by ChatComposer inside its
 * upload provider and placed into V5Composer's footer by a portal:
 * "+" (files, photo, screenshot, new artifact, Artifacts, crew files), ⌘U,
 * drop anywhere on the column, the mode switch (flagged), dictation, and "/"
 * for commands. Paste goes through the box's own attachment zone. Every file
 * takes the one upload path (useAttachmentUpload), so chips, cancel, retry
 * and the draft-session row behave exactly as with the paperclip.
 */
export function V5ComposerTools({ api, config }: { api: V5ComposerToolsApi; config: V5ComposerToolsConfig }) {
  const { agentId, sessionId, input, setInput, textareaRef } = api
  const { upload } = useAttachmentUpload(agentId, sessionId)
  // N5a: files a restricted member picked on the New chat page arrive here once.
  useEffect(() => {
    const handed = takeHandedOffFiles(agentId)
    if (handed.length) void upload(handed, "picker")
  }, [agentId, sessionId, upload])
  const fileInput = useRef<HTMLInputElement>(null)
  const cameraInput = useRef<HTMLInputElement>(null)
  const anchor = useRef<HTMLDivElement>(null)
  const [artifactOpen, setArtifactOpen] = useState(false)
  // What the popover over "+" shows: a New artifact pick or the link form.
  const [popover, setPopover] = useState<"artifact" | "link">("artifact")
  // Links added with "Paste a link"; a chip shows while its line is in the message.
  const [links, setLinks] = useState<string[]>([])
  const shownLinks = links.filter((link) => input.split("\n").some((line) => line.trim() === link))
  const [mode, setMode] = useState<ComposerMode>("chat")
  const [caps, setCaps] = useState({ photo: false, screenshot: false })
  useEffect(() => { setCaps({ photo: coarsePointer(), screenshot: screenCaptureSupported() }) }, [])
  useEffect(() => { setMode("chat"); setArtifactOpen(false); setLinks([]) }, [sessionId])

  const pickFiles = useCallback(() => fileInput.current?.click(), [])
  const focusBox = useCallback(() => requestAnimationFrame(() => textareaRef.current?.focus()), [textareaRef])

  // ⌘U / Ctrl+U in the box: Add files or photos.
  useEffect(() => {
    const ta = textareaRef.current
    if (!ta) return
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey && (e.key === "u" || e.key === "U")) {
        e.preventDefault()
        pickFiles()
      }
    }
    ta.addEventListener("keydown", onKey)
    return () => ta.removeEventListener("keydown", onKey)
  }, [textareaRef, pickFiles, config.footerSlot])

  // "/" as the first thing typed into an empty box opens the chat commands;
  // what the person types next goes to the palette's search. The palette
  // takes focus a frame later, so a fast next key can still land in the box
  // on top of the "/" (the box then held "/r" after picking /remember): until
  // the box has focus again, a slash token left in it is cleared, and the
  // keys typed meanwhile are kept out of it.
  const previous = useRef(input)
  const slashOpened = useRef(false)
  const openCommands = config.onOpenCommands
  // If the palette never took focus (it did not open), the box is the person's again shortly.
  const armSlash = useCallback(() => {
    slashOpened.current = true
    window.setTimeout(() => { if (document.activeElement === textareaRef.current) slashOpened.current = false }, 600)
  }, [textareaRef])
  useEffect(() => {
    const was = previous.current
    previous.current = input
    if (input === "/" && was === "" && openCommands) {
      armSlash()
      setInput("")
      openCommands()
    } else if (slashOpened.current && /^\/\S*$/.test(input)) {
      setInput("")
    }
  }, [input, setInput, openCommands, armSlash])
  useEffect(() => {
    const ta = textareaRef.current
    if (!ta || !openCommands) return
    const onKey = (e: KeyboardEvent) => {
      if (e.isComposing || e.metaKey || e.ctrlKey || e.altKey) return
      if (e.key === "/" && ta.value === "") {
        e.preventDefault()
        armSlash()
        openCommands()
      } else if (slashOpened.current && e.key.length === 1) {
        e.preventDefault()
      }
    }
    // Back in the box (the palette closed): a stray slash token goes, and typing is the person's again.
    const onFocus = () => {
      if (!slashOpened.current) return
      slashOpened.current = false
      if (/^\/\S*$/.test(ta.value)) setInput("")
    }
    ta.addEventListener("keydown", onKey)
    ta.addEventListener("focus", onFocus)
    return () => { ta.removeEventListener("keydown", onKey); ta.removeEventListener("focus", onFocus) }
  }, [textareaRef, openCommands, setInput, armSlash])

  const textRef = useRef(input)
  textRef.current = input
  const dictation = useDictation({ getText: () => textRef.current, setText: setInput, resetKey: sessionId })
  const now = useTick(dictation.listening)

  const dropRect = useColumnDrop(anchor, (files) => void upload(files, "drop"), !!config.footerSlot)

  const takeScreenshot = useCallback(async () => {
    try {
      const file = await captureScreenshot()
      await upload([file], "picker")
      focusBox()
    } catch {
      toast(SCREEN_CAPTURE_REFUSED)
    }
  }, [upload, focusBox])

  const openPanel = (tab: "artifacts" | "files") => {
    const drawer = useDrawerStore.getState()
    drawer.setActiveTab(tab)
    drawer.setOpen(true)
  }

  const tools = (
    <div ref={anchor} className="flex shrink-0 items-center gap-0.5" data-testid="v5-composer-tools">
      <Popover open={artifactOpen} onOpenChange={setArtifactOpen}>
        <PopoverAnchor asChild>
          <span className="inline-flex">
            <V5PlusMenu
              entries={{ photo: caps.photo, screenshot: caps.screenshot, newArtifact: api.artifactKinds.length > 0 && !api.disabled && !api.isStreaming, panel: config.panelAvailable }}
              onFiles={pickFiles}
              onPhoto={() => cameraInput.current?.click()}
              onScreenshot={() => void takeScreenshot()}
              onNewArtifact={() => { setPopover("artifact"); setArtifactOpen(true) }}
              onLink={() => { setPopover("link"); setArtifactOpen(true) }}
              onArtifacts={() => openPanel("artifacts")}
              onCrewFiles={() => openPanel("files")}
              onRemember={config.onRemember}
            />
          </span>
        </PopoverAnchor>
        {/* The + menu hands focus back to "+" as it closes, after this opens:
            that focus move must not dismiss it (a click outside still does). */}
        <PopoverContent onFocusOutside={(e) => e.preventDefault()} aria-label={popover === "link" ? "Paste a link" : "New artifact"} align="start" side="top" className="max-h-[min(70vh,520px)] w-[min(28rem,calc(100vw-2rem))] overflow-auto rounded-xl p-3">
          {popover === "link"
            ? <V5LinkForm onCancel={() => { setArtifactOpen(false); focusBox() }}
                onAdd={(link) => { setInput(withLink(input, link)); setLinks((old) => old.includes(link) ? old : [...old, link]); setArtifactOpen(false); focusBox() }} />
            : <NewArtifactPanel dialog={false} kinds={api.artifactKinds} onClose={() => setArtifactOpen(false)}
                onPick={(id, prompt) => { api.pickArtifactKind(id, prompt); setArtifactOpen(false); focusBox() }} />}
        </PopoverContent>
      </Popover>
      {config.modesEnabled && <V5ModeMenu mode={mode} onChange={(m) => { setMode(m); focusBox() }} />}
      {dictation.supported && (
        <button type="button" onClick={dictation.toggle} aria-pressed={dictation.listening}
          aria-label={dictation.listening ? "Stop dictation" : dictation.asking ? "Cancel microphone request" : "Dictate"} title={dictation.listening ? "Stop dictation" : dictation.asking ? "Waiting for your browser's microphone prompt" : "Dictate"}
          aria-busy={dictation.asking || undefined}
          data-testid="v5-dictate"
          className={cn(TOOL, dictation.listening && "bg-destructive/10 text-destructive hover:bg-destructive/15 hover:text-destructive")}>
          <Mic className="size-4" aria-hidden="true" />
        </button>
      )}
      <input ref={fileInput} type="file" multiple className="hidden" data-testid="v5-file-input" tabIndex={-1}
        onChange={(e) => {
          const files = Array.from(e.target.files ?? [])
          if (files.length) void upload(files, "picker")
          e.target.value = ""
        }} />
      <input ref={cameraInput} type="file" accept="image/*" capture="environment" multiple className="hidden" data-testid="v5-camera-input" tabIndex={-1}
        onChange={(e) => {
          const files = Array.from(e.target.files ?? [])
          if (files.length) void upload(files, "camera")
          e.target.value = ""
        }} />
    </div>
  )

  const status = (dictation.listening || dictation.asking || dictation.error || mode !== "chat" || shownLinks.length > 0) ? (
    <div className="flex flex-wrap items-center gap-2">
      <V5ModeChip mode={mode} onClear={() => { setMode("chat"); focusBox() }} />
      {shownLinks.map((link) => <V5LinkChip key={link} link={link} onRemove={() => { setInput(withoutLink(input, link)); setLinks((old) => old.filter((l) => l !== link)); focusBox() }} />)}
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

  return (
    <>
      {config.footerSlot ? createPortal(tools, config.footerSlot) : null}
      {config.statusSlot && status ? createPortal(status, config.statusSlot) : null}
      <V5DropOverlay rect={dropRect} agentName={config.agentName} />
    </>
  )
}
