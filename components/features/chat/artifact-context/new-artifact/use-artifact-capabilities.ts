"use client"

import { useDocumentsAvailability } from "@/hooks/use-documents-availability"
import { usePageCreationAccess } from "@/hooks/use-page-creation-access"
import { artifactsDesign } from "@/lib/feature-flags"
import { useArtifactAvailability } from "../projects/use-artifact-project-data"
import type { ArtifactCapabilities } from "./artifact-kinds"

/** What this workspace serves right now, for the registry's `live` predicates. Unconfirmed is false. */
export function useArtifactCapabilities(workspaceId: string): ArtifactCapabilities {
  const pages = usePageCreationAccess(workspaceId)
  const documents = useDocumentsAvailability(workspaceId)
  const artifacts = useArtifactAvailability(workspaceId)
  return {
    pages,
    projects: artifacts.enabled,
    dashboards: artifacts.dashboards,
    designs: artifactsDesign(),
    slides: false,
    // Word is offered for any confirmed format, the native WordCraft profile
    // (wordcraft_native) included, exactly as Sheet follows gridcraft_native;
    // unconfirmed or failed reads withdraw it.
    documents: documents.data === true || documents.wordcraftNative === true || Boolean(documents.wordcraftSDKPrefix) || documents.wordcraftCommands === true,
    // Sheet is offered only when the server advertises the native GridCraft
    // profile (gridcraft_native); unconfirmed or failed reads withdraw it.
    sheets: documents.gridcraftNative === true,
    // The Doc format creates Docs; Word needs one of the Word editor formats.
    docs: documents.data === true,
    words: documents.wordcraftNative === true || Boolean(documents.wordcraftSDKPrefix) || documents.wordcraftCommands === true,
    // Why a Craft application is missing, when the administrator turned it off (#5381).
    craftModes: documents.applications,
    craftFiles: documents.craftFiles,
    editorCode: documents.editorCode,
  }
}
