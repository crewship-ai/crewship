/** A PDF, CAD or FigCraft file opened by someone with Read or Comment: the server gives the file only to people with Edit. */
export function FileNeedsEdit({ label }: { label: string }) {
  return <p role="alert" className="p-4 text-sm text-muted-foreground">You need Edit access to open this {label} file. Ask the owner for edit access.</p>
}
