"use client"

import { useQuery } from "@tanstack/react-query"
import { FileText } from "lucide-react"
import { drawingPath, type DrawingBlock } from "@/lib/pages/app-kit/check"
import { drawingMayCome } from "@/lib/pages/drawing-preview"
import { FileRefused, useAppKit } from "./context"
import { ReplaceFile } from "./replace-file"

/**
 * A DXF drawing as the PDF the server made of it. The server makes none when
 * something would be wrong or missing, and says what the PDF does not show;
 * the file itself can be downloaded by everyone who was given it.
 */
export function Drawing({ block, id }: { block: DrawingBlock; id: string }) {
  const { access, files, source, write, words: { drawing: words, notAttached } } = useAppKit()
  const path = drawingPath(block.file) ? block.file : undefined
  const file = path && files.get(path)
  const { data, error } = useQuery({
    queryKey: ["app-kit-drawing", source.place, source.edition, path, file ? file.sha256 : ""],
    enabled: Boolean(path),
    queryFn: ({ signal }) => source.readDrawing(path!, signal),
    refetchInterval: ({ state }) => state.data && drawingMayCome(state.data) ? Math.min(2000 + 1000 * state.dataUpdateCount, 15_000) : false,
    retry: (failures, error) => failures < 1 && !(error instanceof FileRefused), gcTime: 0, staleTime: Infinity, refetchOnWindowFocus: false,
  })
  const pdf = data?.state === "ready" ? data.pdf : undefined
  const none = Boolean(error) || data?.state === "refused" || data?.state === "unavailable"
  const why = !access.remove || !none ? undefined : words.why[data?.state === "unavailable" ? "unavailable" : data?.reason ?? ""]
  const face = (note: string) => <>
    <FileText aria-hidden className="size-6 shrink-0" />
    <span className="grid min-w-0 flex-1">
      <span id={`${id}_title`} className="app-file-name font-semibold">{block.title}</span>
      {block.description && <span className="app-note">{block.description}</span>}
      <span className="app-note">{note}</span>
    </span>
  </>
  return <section className="app-drawing" aria-labelledby={`${id}_title`}>
    {path && pdf
      ? <button type="button" className="app-card app-file" onClick={() => source.openDrawing(path, block.title, pdf)}>{face(words.open)}</button>
      : <div className="app-card app-file" role="status">{face(!path || (data === null && !file) ? access.remove ? notAttached : words.absent : none || data === null ? words.none : words.preparing)}</div>}
    {pdf && <p className="app-note">{words.check}</p>}
    {pdf && data!.missing.length > 0 && <p className="app-note">{words.lacks} {data!.missing.map(([kind, count]) => `${words.missing[kind] ?? words.missing.other} (${count})`).join(", ")}.</p>}
    {pdf && data!.unchecked > 0 && (access.remove ? <p className="app-problem">{words.unchecked(write.number(data!.unchecked))}</p> : <p className="app-note">{words.unsure(write.number(data!.unchecked))}</p>)}
    {why && <p className="app-problem">{why}{data?.dimensions.length ? ` ${words.wrong(data.dimensions.map(item => words.dimension(words.kinds[item.kind] ?? "", item.value, item.layer)).join(", "))}` : ""}</p>}
    {file && <button type="button" className="app-text-button" onClick={() => source.openFile(file, block.title)}>{words.original}</button>}
    <ReplaceFile path={block.file} title={block.title} />
  </section>
}
