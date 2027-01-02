"use client"

import { useCallback, useEffect } from "react"
import type { CraftApplicationId } from "@/hooks/use-documents-availability"
import { isEditorCodePath, prepareEditorCode } from "@/lib/mooring/editor-code"

/** Only a browser that can frame an editor needs one, and not on a metered connection. */
const wanted = () => "credentialless" in HTMLIFrameElement.prototype
  && !(navigator as Navigator & { connection?: { saveData?: boolean } }).connection?.saveData

/** Only the authorized document can name the right bundle for a pinned editor. */
export function prepareDocumentEditorCode(path: unknown) {
  if (isEditorCodePath(path) && wanted()) prepareEditorCode([path])
}

/**
 * Downloads the editors of these applications while the person looks around, so
 * that opening a document does not wait for one. The first is fetched first.
 * `editorCode` is what the server says this workspace runs (documents/status);
 * `applications` is null while it is not known what the person looks at. The
 * returned function is for the click that opens a document: its editor alone
 * downloads from then on, before the document's own page is even here.
 */
export function useEditorCodeAhead(editorCode: Partial<Record<CraftApplicationId, string>> | undefined, applications: readonly CraftApplicationId[] | null) {
  const paths = applications?.flatMap(application => editorCode?.[application] ?? []).join("\n")
  useEffect(() => {
    if (paths === undefined || !wanted()) return
    return prepareEditorCode(paths ? paths.split("\n") : [])
  }, [paths])
  return useCallback((application: CraftApplicationId) => {
    const path = editorCode?.[application]
    if (path && wanted()) prepareEditorCode([path])
  }, [editorCode])
}
