"use client"

import { useEffect } from "react"
import type { CraftApplicationId } from "@/hooks/use-documents-availability"
import { prepareEditorCode } from "@/lib/mooring/editor-code"

/**
 * Downloads the editors of these applications while the person looks around, so
 * that opening a document does not wait for one. The first is fetched first.
 * `editorCode` is what the server says this workspace runs (documents/status).
 */
export function useEditorCodeAhead(editorCode: Partial<Record<CraftApplicationId, string>> | undefined, applications: readonly CraftApplicationId[]) {
  const paths = applications.flatMap(application => editorCode?.[application] ?? []).join("\n")
  useEffect(() => {
    if (!paths) return
    // Only a browser that can frame an editor needs one, and not on a metered connection.
    if (!("credentialless" in HTMLIFrameElement.prototype)) return
    if ((navigator as Navigator & { connection?: { saveData?: boolean } }).connection?.saveData) return
    return prepareEditorCode(paths.split("\n"))
  }, [paths])
}
