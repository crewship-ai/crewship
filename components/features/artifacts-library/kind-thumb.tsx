import { cn } from "@/lib/utils"
import { KindArt } from "./kind-art"
import type { ArtifactKind } from "./kinds"

/**
 * What a card shows when there is no picture of the content: the kind's
 * drawing. It is the same drawing as in New artifact and the guide, so it
 * reads as the kind and not as this item. Nothing private is fetched or drawn.
 */
export function KindThumb({ kind, empty, className }: { kind: ArtifactKind; empty?: boolean; className?: string }) {
  return <div aria-hidden="true" data-thumb={kind} data-thumb-fallback="kind" className={cn("relative aspect-[16/10] overflow-hidden", className)}>
    <KindArt kind={kind} className={cn("absolute inset-0", empty && "opacity-45")} />
    {empty && <span className="absolute inset-0 grid place-items-center text-xs font-medium text-muted-foreground"><span className="rounded-md bg-card/90 px-2 py-1">Nothing here yet</span></span>}
  </div>
}
