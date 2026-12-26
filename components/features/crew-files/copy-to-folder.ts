import { keepBothName, listFolder, moveItem, sameFile, type CrewFileItem } from "@/lib/crew-files/api"
import { fileErrorMessage, FileRequestError } from "@/lib/crew-files/errors"
import { uncertainWrite } from "@/lib/uncertain-write"

type CopyTarget = { workspaceId: string; crewId: string; item: CrewFileItem; folderKey: string; label: string }
type CopyResult = { kind: "done" | "failed"; text: string }

/** Copy to home or Crew shared. A missing reply never justifies a new name. */
export async function copyToFolder({ workspaceId, crewId, item, folderKey, label }: CopyTarget): Promise<CopyResult> {
  const unknown: CopyResult = { kind: "failed", text: `We couldn’t confirm the copy of ${item.name}. Check ${label} before trying again.` }
  const read = async () => {
    const { items } = await listFolder({ workspaceId, crewId, folderKey })
    return new Map(items.map(row => [row.path, row]))
  }
  try {
    const targets = await read()
    const taken = new Set<string>()
    let name = item.name
    let to = `${folderKey}/${name}`
    let target = targets.get(to)
    // Check numbered candidates too. An earlier copy may already occupy one.
    while (target) {
      if (await sameFile(workspaceId, crewId, item, target)) break
      taken.add(name)
      name = keepBothName(item.name, taken)
      to = `${folderKey}/${name}`
      target = targets.get(to)
    }
    if (!target) {
      try {
        await moveItem({ workspaceId, crewId, from: item.path, to, copy: true })
      } catch (error) {
        const conflict = error instanceof FileRequestError && error.status === 409
        if (!conflict && !uncertainWrite(error)) {
          return { kind: "failed", text: `${item.name} wasn’t copied: ${fileErrorMessage(error)}` }
        }
        const current = await read().then(rows => rows.get(to)).catch(() => undefined)
        const matches = current && await sameFile(workspaceId, crewId, item, current).catch(() => false)
        if (!matches) {
          if (!conflict) return unknown
          return { kind: "failed", text: current ? `${name} already exists in ${label}. Choose another name.` : fileErrorMessage(error) }
        }
      }
    }
    return { kind: "done", text: `${name} is copied to ${label}.` }
  } catch (error) {
    if (!uncertainWrite(error)) return { kind: "failed", text: fileErrorMessage(error) }
    return unknown
  }
}
