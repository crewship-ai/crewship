import type { NotSeen as Left } from "@/lib/pages/client-links"

const TYPES: Record<string, string> = { table: "Table", chart: "Chart", metric: "Number", cards: "Cards", gallery: "Gallery", tasks: "Tasks", form: "Form", file: "File", drawing: "Drawing", model: "3D model" }
const WHY: Record<string, string> = { no_approved_field: "no approved field", form_not_approved: "form not approved", file_not_approved: "file not approved" }

/** What the server says it keeps from clients with one choice, or nothing. */
export function NotSeen({ left: { blocks, files } }: { left: Left }) {
  if (!blocks.length && !files.length) return null
  return <section aria-label="What clients don’t see" className="grid gap-1.5 rounded-md border p-2 text-xs">
    {blocks.length > 0 && <>
      <h4 className="font-semibold">Clients don’t see</h4>
      <ul aria-label="Blocks clients don’t see" className="grid gap-1">{blocks.map(({ title, type, screen, reason }, index) => <li key={index} className="[overflow-wrap:anywhere]">
        <span className="font-medium">{title || TYPES[type] || "Block"}</span> <span className="text-muted-foreground">on “{screen}” · {WHY[reason] ?? "not approved"}</span>
      </li>)}</ul>
    </>}
    {files.length > 0 && <>
      <h4 className="font-semibold">Clients see the name, but can’t open the file</h4>
      <ul aria-label="Files clients can’t open" className="grid gap-1">{files.map(path => <li key={path} className="font-medium [overflow-wrap:anywhere]">{path}</li>)}</ul>
    </>}
  </section>
}
