import { useEffect, useState } from "react"
import { Button } from "@/components/ui/button"
import { CraftEditorWaitLine, type CraftEditorWaitState } from "@/components/features/pages/craft-editor-wait"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"
import { versionNumber } from "@/components/features/chat/artifact-context/open-document"
import { useLongWait } from "@/hooks/use-long-wait"

/** An editor that has not drawn by then may never do so: the line above the document offers to load the page again. */
export const STUCK_MS = 60_000

/**
 * After Edit the document that was read stays over its editor until that has drawn it, however long that takes:
 * beside the chat and on a phone in Artifacts alike. `waits` says why this server can't open the editor yet. An
 * answer without an editor sets the document `aside` so that its reason shows; it is back once the editor may open
 * after all. A drawn or failed editor, a version saved past the one in view, or nothing to read ends the cover.
 */
export function useReadCover(status: NativeCraftHostStatus | null | undefined, readVersion: string | undefined) {
  const [cover, setCover] = useState<"none" | "over" | "aside">("none")
  const [waits, setWaits] = useState<CraftEditorWaitState>()
  const [stuck, setStuck] = useState(false)
  const covering = cover === "over"
  const slow = useLongWait(covering)
  const settled = Boolean(status && !status.opening)
  useEffect(() => { if (cover !== "none" && settled) setCover("none") }, [cover, settled])
  useEffect(() => {
    if (!covering || waits) return
    const timer = setTimeout(() => setStuck(true), STUCK_MS)
    return () => { clearTimeout(timer); setStuck(false) }
  }, [covering, waits])
  return {
    covering, waits, slow, stuck,
    start: () => setCover("over"),
    end: () => setCover("none"),
    onAvailability: (state: string, wait?: CraftEditorWaitState) => {
      setWaits(wait)
      const mayOpen = wait !== undefined || state === "loading" || state === "enabled"
      setCover(now => now === "none" ? now : mayOpen ? "over" : "aside")
    },
    onSaved: (version: string) => { if (isNewer(version, readVersion)) setCover("none") },
  }
}

/** Whether the editor has saved past the version the cover shows: the cover is then an old document. */
function isNewer(version: string, shown: string | undefined): boolean {
  const saved = versionNumber(version), read = versionNumber(shown)
  return saved !== undefined && (read === undefined || saved > read)
}

/** What the line above a covering document says about its editor; nothing for the first moment. */
export function coverText(cover: { slow: boolean }, label: string, status: NativeCraftHostStatus | null | undefined): string | undefined {
  if (!cover.slow) return undefined
  return status?.opening === "noted" ? `Downloading ${label}. This is needed only the first time.` : `Opening in ${label}…`
}

/** The same line where it needs more than a few words: the server can't open the editor yet, or the editor got stuck under the document. */
export function CoverNotice({ cover, application, label }: { cover: { waits?: CraftEditorWaitState; stuck: boolean }; application?: string; label: string }) {
  if (cover.waits) return <CraftEditorWaitLine state={cover.waits} application={application} />
  if (!cover.stuck) return null
  return <div role="status" className="flex flex-1 flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground">
    <span>{label} is still loading. You can keep reading, check your connection, or try again.</span>
    <Button type="button" size="xs" variant="outline" className="coarse:min-h-[44px]" onClick={() => window.location.reload()}>Reload</Button>
  </div>
}
