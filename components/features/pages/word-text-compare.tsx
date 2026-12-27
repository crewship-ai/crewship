import type { WordTextDiff } from "@/lib/wordcraft-text-diff"

/** What differs between the saved version of a Word document and a kept copy (or a proposal), paragraph by paragraph. `diff` null: it can't be compared. */
export function WordTextCompare({ version, equal, diff, proposal = false }: { version: string; equal: boolean; diff: WordTextDiff | null; proposal?: boolean }) {
  const copy = proposal ? "the proposal" : "your copy", Copy = proposal ? "The proposal" : "Your copy"
  if (equal) return <p className="md:col-span-2">{Copy} and saved version {version} are the same.</p>
  if (!diff) return <p className="md:col-span-2">{Copy} can’t be compared with saved version {version} here.{proposal ? " The change is described above." : " Choose Keep a copy to download it."}</p>
  const incomplete = diff.partial || diff.cut
  return <div className="grid gap-2 md:col-span-2">
    <p>{diff.same
      ? incomplete ? "The text that could be compared is the same. The rest was not compared." : "The text is the same. The files differ, possibly in formatting or other content."
      : `Text that differs between saved version ${version} and ${copy}:`}</p>
    {!diff.same && <ol aria-label="Text that differs" className="grid max-h-96 gap-1 overflow-auto">{diff.rows.map((row, index) => row.in === "same"
      ? <li key={index} className="text-xs text-muted-foreground">{row.count === 1 ? "1 paragraph is the same" : `${row.count} paragraphs are the same`}</li>
      : <li key={index} data-in={row.in} className="rounded-md border px-2 py-1">
        <span className="block text-xs text-muted-foreground">{row.in === "copy" ? `Only in ${copy}` : "Only in the saved version"}</span>
        <span className="whitespace-pre-wrap break-words">{row.text || "(empty paragraph)"}</span>
      </li>)}</ol>}
    {diff.cut && <p className="text-xs text-muted-foreground">There is more: not everything that differs is shown.</p>}
    {!diff.same && <p className="text-xs text-muted-foreground">Only text is compared, not formatting.{diff.partial ? " Pictures, shapes and some other parts were not compared." : ""}</p>}
    {diff.same && diff.partial && <p className="text-xs text-muted-foreground">Pictures, shapes and some other parts can’t be compared here.</p>}
  </div>
}
