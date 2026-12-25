import type { ArtifactKindKey } from "@/components/features/chat/artifact-context/new-artifact/artifact-kinds"
import { OFFERED_KINDS, type ArtifactKind } from "./kinds"

/** Library Docs uses human collaborative creation, distinct from the Word Craft flow and agent artifact kinds. */
export type LibraryCreationFlow = ArtifactKindKey
export const CREATE_FLOW: Record<ArtifactKind, readonly LibraryCreationFlow[]> = {
  docs: ["docs"], slides: ["slides"], design: ["design"], app: ["project", "page"], word: ["word"], sheet: ["sheet"], pdf: ["pdf"], cad: ["cad"], fig: ["fig"], presentation: ["presentation"], file: [],
}

export function creatableUiKinds(creatable: readonly ArtifactKindKey[], docsAvailable = false): { kind: ArtifactKind; flow: LibraryCreationFlow }[] {
  return OFFERED_KINDS.flatMap(kind => {
    const flow = CREATE_FLOW[kind].find(key => key === "docs" ? docsAvailable : creatable.includes(key))
    return flow ? [{ kind, flow }] : []
  })
}
