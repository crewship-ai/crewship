import { interactiveRuntimeProblem, missingInteractiveRuntime } from "@/lib/pages/interactive-artifact"
import type { FrameStatus } from "@/components/features/artifacts-library/frame/status"
import type { ArtifactFile } from "../projects/types"
import type { ArtifactViewerParts } from "./artifact-viewer-panel"

/** A project that brings code but never asked for the runtime; one that asked is judged by its runtime. */
export const hasOwnCode = (files: ArtifactFile[]) => !files.some(file => file.path === "interactive.json")
  && files.some(file => file.media_type === "text/html" && /<script\b/i.test(file.content))

/** Why this project's own code cannot run for this reader, or null when it runs or never asked to. */
export function staticReason({ data, previewKind }: Pick<ArtifactViewerParts, "data" | "previewKind">): string | null {
  if (previewKind === "static" && hasOwnCode(data.manifest.files)) return "This version does not ask to run its own code. If the app needs it, ask the author to add interactive.json and dashboard.json."
  if (previewKind !== "interactive") return null
  return data.interactive ? interactiveRuntimeProblem(data.interactive) : missingInteractiveRuntime(data.manifest.files)
}

/** The same for a frame's status chip: the page keeps all of its room, and the reason is one press away. */
export const staticStatus = (noun: "app" | "dashboard", reason: string): FrameStatus => ({ key: "readonly", label: "Static view",
  detail: `This is a static view: the ${noun}'s own code can't run here, so its buttons don't work. ${reason}` })

/** Said above the inert view of a project whose own code cannot run here; the fix stays one click away, for a reader who can ask for it. */
export function StaticViewNote({ noun, reason }: { noun: "app" | "dashboard"; reason?: string }) {
  return <div role="status" data-static-fallback className="text-sm text-muted-foreground">
    This is a static view: the {noun}&apos;s own code can&apos;t run here, so its buttons don&apos;t work.
    {reason && <details className="inline-block align-top"><summary className="ml-1 cursor-pointer underline underline-offset-2">Why?</summary>{reason}</details>}
  </div>
}
