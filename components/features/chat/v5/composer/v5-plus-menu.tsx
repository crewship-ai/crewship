"use client"

import { Brain, Camera, FileCode, FolderOpen, Link2, Monitor, Paperclip, Plus, Sparkles } from "lucide-react"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuShortcut,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"

/** What the "+" menu may offer here. An entry that is false is not rendered (PRD C2). */
export interface V5PlusMenuEntries {
  /** Touch devices: open the camera. */
  photo: boolean
  /** The browser has the Screen Capture API. */
  screenshot: boolean
  /** This chat may start an artifact ("New artifact" kinds). */
  newArtifact: boolean
  /** The side panel exists here (trusted chats): Artifacts and crew files open in it. */
  panel: boolean
}

export const PLUS_MENU_HINT = "Paste a screenshot with ⌘V or drop files anywhere in the chat."

const ITEM = "gap-2.5 rounded-lg px-2.5 py-2 text-body coarse:min-h-[44px]"
const ICON = "size-4 shrink-0 text-muted-foreground"

/**
 * The composer's "+" (PRD C2). Every entry leads to an existing capability:
 * files and photos go through the chat's one upload path, a screenshot is a
 * single captured frame, Artifacts and crew files open the side panel's tab.
 * "Paste a link…" (with `onLink`) asks for one validated web address and adds
 * it to the message, shown as a chip over the box.
 */
export function V5PlusMenu({ entries, onFiles, onPhoto, onScreenshot, onNewArtifact, onArtifacts, onCrewFiles, onLink, onRemember, disabled = false }: {
  entries: V5PlusMenuEntries
  onFiles: () => void
  onPhoto: () => void
  onScreenshot: () => void
  onNewArtifact: () => void
  onArtifacts: () => void
  onCrewFiles: () => void
  onLink?: () => void
  /** "Remember from this chat": the person's own private agent chat only. */
  onRemember?: () => void
  /** The box cannot send (no access, a missing credential): nothing can be added either. */
  disabled?: boolean
}) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild disabled={disabled}>
        <button type="button" disabled={disabled} aria-label="Add files and more" title="Add files and more" data-testid="v5-plus"
          className="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring data-[state=open]:bg-muted data-[state=open]:text-foreground disabled:pointer-events-none disabled:opacity-50 coarse:size-[44px]">
          <Plus className="size-4" aria-hidden="true" />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent side="top" align="start" className="w-72 max-w-[calc(100vw-2rem)] rounded-xl p-1.5" data-testid="v5-plus-menu">
        <DropdownMenuItem className={ITEM} onSelect={onFiles}>
          <Paperclip className={ICON} aria-hidden="true" />Add files or photos<DropdownMenuShortcut>⌘U</DropdownMenuShortcut>
        </DropdownMenuItem>
        {onLink && (
          <DropdownMenuItem className={ITEM} onSelect={onLink}>
            <Link2 className={ICON} aria-hidden="true" />Paste a link…
          </DropdownMenuItem>
        )}
        {entries.photo && (
          <DropdownMenuItem className={ITEM} onSelect={onPhoto}>
            <Camera className={ICON} aria-hidden="true" />Take a photo
          </DropdownMenuItem>
        )}
        {entries.screenshot && (
          <DropdownMenuItem className={ITEM} onSelect={onScreenshot}>
            <Monitor className={ICON} aria-hidden="true" />Take a screenshot
          </DropdownMenuItem>
        )}
        {entries.newArtifact && (
          <DropdownMenuItem className={ITEM} onSelect={onNewArtifact}>
            <Sparkles className={ICON} aria-hidden="true" />New artifact…
          </DropdownMenuItem>
        )}
        {entries.panel && (
          <>
            <DropdownMenuItem className={ITEM} onSelect={onArtifacts}>
              <FileCode className={ICON} aria-hidden="true" />Add from Artifacts
            </DropdownMenuItem>
            <DropdownMenuItem className={ITEM} onSelect={onCrewFiles}>
              <FolderOpen className={ICON} aria-hidden="true" />Add from crew files
            </DropdownMenuItem>
          </>
        )}
        {onRemember && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem className={ITEM} onSelect={onRemember} data-testid="v5-plus-remember">
              <Brain className={ICON} aria-hidden="true" />Remember from this chat
            </DropdownMenuItem>
          </>
        )}
        <DropdownMenuSeparator />
        <p className="px-2.5 py-1.5 text-label text-muted-foreground">{PLUS_MENU_HINT}</p>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
