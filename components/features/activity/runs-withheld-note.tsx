/** Says why a list of routine runs is shorter than what happened. */
export function RunsWithheldNote() {
  return (
    <p role="note" className="px-4 py-3 text-xs text-muted-foreground">
      Some runs are not listed because you do not have access to them.
    </p>
  )
}
