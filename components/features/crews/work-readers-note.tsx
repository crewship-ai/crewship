/** Says that a list of agent work can leave some out. */
export function WorkReadersNote() {
  return (
    <p role="note" className="mt-3 text-label text-muted-foreground">
      Work you do not have access to is not listed.
    </p>
  )
}
