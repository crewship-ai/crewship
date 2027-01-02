"use client"

import { useState } from "react"
import type { TasksBlock } from "@/lib/pages/app-kit/check"
import type { TaskSet } from "@/lib/pages/app-kit/tasks"
import { valueOf } from "@/lib/pages/app-kit/values"
import { useAppKit } from "./context"
import { BlockTitle, useRows } from "./data-blocks"

/** Things to do. A tick is saved at once, into a collection of its own. */
export function TaskList({ block, id }: { block: TasksBlock; id: string }) {
  const { access, source: { actions, data, version }, words: { tasks: words }, write } = useAppKit()
  const { rows, count, instead } = useRows(block.source, 200)
  // What was just ticked, until the data says the same.
  const [set, setSet] = useState<Record<string, boolean>>({})
  const [failed, setFailed] = useState<{ version: number; name: string; why: Exclude<TaskSet, "saved"> }>()
  const states = data.state === "ready" ? data.collections.get(block.done)?.documents : undefined
  const done = new Set(states?.filter(row => valueOf(row, "done") === true).map(row => row.id))
  for (const [task, value] of Object.entries(set)) if (value) done.add(task); else done.delete(task)
  const writable = access.forms === "open"

  const change = async (task: string, name: string, value: boolean) => {
    if (!actions || Object.hasOwn(set, task)) return
    setFailed(undefined)
    setSet(old => ({ ...old, [task]: value }))
    const result = await actions.setTask(block.id, task, value)
    if (result !== "saved") setFailed({ version, name, why: result })
    // The new rows first, or the box would jump back for a moment.
    await actions.refresh()
    setSet(({ [task]: _, ...others }) => others)
  }
  return <section className="app-card" aria-labelledby={`${id}_title`}>
    <BlockTitle id={id} title={block.title} info={block.info} note={<>
      {!instead && <p className="app-note tabular-nums">{words.done(write.number(rows.filter(row => done.has(row.id)).length), write.number(rows.length))}</p>}{count}
    </>} />
    {instead ?? <ul className="app-tasks">{rows.map((row, index) => {
      const name = write.text(row, block.fields.title) ?? "—", note = write.text(row, block.fields.note), due = valueOf(row, block.fields.due)
      const about = note || due !== null ? `${id}_${index}` : undefined
      return <li key={row.id}><label className="app-task" data-done={done.has(row.id) ? "" : undefined} data-writable={writable ? "" : undefined}>
        <input type="checkbox" checked={done.has(row.id)} disabled={!writable} aria-label={name} aria-describedby={about} aria-busy={Object.hasOwn(set, row.id) || undefined} onChange={event => void change(row.id, name, event.target.checked)} />
        <span className="app-task-text"><span className="app-task-name">{name}</span>
          {about && <span id={about} className="app-note">{[due !== null && words.due(write.value(due, "date")), note].filter(Boolean).join(" · ")}</span>}</span>
      </label></li>
    })}</ul>}
    <p role="alert" className="app-problem">{failed?.version === version ? `${failed.name}: ${words.failed[failed.why]}` : ""}</p>
    {access.forms === "old" && <p className="app-note">{words.old}</p>}
  </section>
}
