import * as React from "react"
import { CreateSurface, CreateSurfaceBody, CreateSurfaceHeader } from "@/components/layout/create-surface"
import { Button } from "@/components/ui/button"
import { lineActions, type LineAction, type SheetActions, type SheetAction, type SheetActionReceipt } from "@/lib/mooring/sheet-actions"

export function SheetLineActions({offer, disabled, undo, apply}:{
  offer: SheetActions
  disabled: boolean
  undo?: SheetActionReceipt
  apply: (action: SheetAction, base: string)=>Promise<void>
}) {
  const [open,setOpen]=React.useState(false)
  const [sheet,setSheet]=React.useState(offer.sheets[0])
  const [action,setAction]=React.useState((Object.keys(lineActions) as LineAction[]).find(key=>offer.actions[key]?.available)!)
  const [range,setRange]=React.useState("")
  const [count,setCount]=React.useState("1")
  const [confirmed,setConfirmed]=React.useState(false)
  const rows=action.endsWith("rows"), insert=action.startsWith("insert")
  const target=range.trim().toUpperCase()
  const valid=(rows?/^[1-9]\d{0,6}(:[1-9]\d{0,6})?$/:/^[A-Z]{1,3}(:[A-Z]{1,3})?$/).test(target) &&
    (!insert||(!target.includes(":")&&/^[1-9]\d{0,5}$/.test(count)))
  const name=rows?"row":"column"
  const field="block mt-1 w-full min-w-0 rounded-md border bg-background px-3 py-2 coarse:min-h-12"
  const run=(command:SheetAction)=>{setOpen(false);void apply(command,offer.version)}
  return <>
    <Button size="sm" variant="outline" className="coarse:min-h-12" disabled={disabled}
      onClick={()=>{setRange("");setConfirmed(false);setOpen(true)}}>Rows &amp; columns</Button>
    <CreateSurface open={open} onOpenChange={setOpen} size="sm" ariaLabel="Rows and columns">
      <CreateSurfaceHeader title="Rows and columns" onClose={()=>setOpen(false)}/>
      <CreateSurfaceBody>
        <form className="grid gap-4 text-sm" onSubmit={event=>{
          event.preventDefault()
          if(disabled||!valid||!offer.actions[action].available)return
          if(!insert&&!confirmed){setConfirmed(true);return}
          run({action,sheet,range:target,...(insert?{count:Number(count)}:{})})
        }}>
          <label>Sheet<select className={field} value={sheet} onChange={e=>{setSheet(e.target.value);setConfirmed(false)}}>
            {offer.sheets.map(name=><option key={name}>{name}</option>)}
          </select></label>
          <label>Action<select className={field} value={action} onChange={e=>{setAction(e.target.value as LineAction);setRange("");setConfirmed(false)}}>
            {(Object.keys(lineActions) as LineAction[]).map(key=><option key={key} value={key} disabled={!offer.actions[key]?.available}>{lineActions[key]}</option>)}
          </select></label>
          <label>{insert?"Before ":"Delete "}{name}{insert?"":"s"}<input className={field} value={range} inputMode={rows&&insert?"numeric":"text"}
            placeholder={rows?insert?"5":"5 or 5:7":insert?"C":"C or C:E"} onChange={e=>{setRange(e.target.value);setConfirmed(false)}}/></label>
          {insert&&<label>How many<input className={field} type="number" min={1} value={count} onChange={e=>setCount(e.target.value)}/></label>}
          {valid&&<p role="status">{insert?`Insert ${count} ${name}${count==="1"?"":"s"} before ${target}`:`Delete ${name}s ${target} and their contents`} on “{sheet}”.</p>}
          <p className="text-muted-foreground">Cell edits are saved first. Reopening the Sheet may reset your selection and scroll position.</p>
          <Button type="submit" className="coarse:min-h-12" variant={confirmed?"destructive":"default"} disabled={disabled||!valid}>
            {insert?"Save and insert":confirmed?"Confirm deletion":"Review deletion"}
          </Button>
          {undo?.version===offer.version&&<Button type="button" disabled={disabled} variant="outline" onClick={()=>run({action:"undo",undoOf:undo.operationId})}>Undo last row or column change</Button>}
        </form>
      </CreateSurfaceBody>
    </CreateSurface>
  </>
}
