import * as React from "react"
import { CreateSurface, CreateSurfaceBody, CreateSurfaceHeader } from "@/components/layout/create-surface"
import { Button } from "@/components/ui/button"
import { columnName } from "@/lib/workbooks/snapshot"
import { browserSortLanguage, lineActions, type LineAction, type SheetActions, type SheetAction, type SheetActionReceipt, type SortKey, type SortAction } from "@/lib/mooring/sheet-actions"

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
  const [header,setHeader]=React.useState("")
  const [language,setLanguage]=React.useState<SortAction["language"]|"">("")
  const [keys,setKeys]=React.useState<SortKey[]>([{column:"",order:"asc"}])
  const sorting=action==="sort"
  const [count,setCount]=React.useState("1")
  const [confirmed,setConfirmed]=React.useState(false)
  const rows=action.endsWith("rows"), insert=action.startsWith("insert")
  const target=range.trim().toUpperCase()
  const area=/^([A-Z]{1,3})([1-9]\d{0,6}):([A-Z]{1,3})([1-9]\d{0,6})$/.exec(target)
  const columnIndex=(s:string)=>Array.from(s).reduce((n,c)=>26*n+c.charCodeAt(0)-64,0)
  const first=area?columnIndex(area[1]):0
  const last=area?columnIndex(area[3]):0
  const columns=sorting&&first>0&&last<=16384?Array.from({length:last-first+1},(_,i)=>columnName(first+i-1)):[]
  const hint=offer.sortHints?.[sheet]
  const labels=header==="yes"&&hint?.range===target?hint.headings:undefined
  function reset(nextSheet:string,nextAction:LineAction){
    const suggestion=nextAction==="sort"?offer.sortHints?.[nextSheet]:undefined
    setRange(suggestion?.range??"")
    setHeader(suggestion?.header?"yes":"")
    setLanguage(browserSortLanguage(navigator.language))
    setKeys([{column:"",order:"asc"}])
    setConfirmed(false)
  }
  const valid=sorting?Boolean(area&&header&&language&&Number(area[4])<=1048576&&
    Number(area[4])-Number(area[2])>=(header==="yes"?2:1)&&columnIndex(area[3])<=16384&&
    new Set(keys.map(k=>k.column)).size===keys.length&&keys.every(k=>/^[A-Z]{1,3}$/.test(k.column)&&
      columnIndex(k.column)>=columnIndex(area[1])&&columnIndex(k.column)<=columnIndex(area[3]))):
    (rows?/^[1-9]\d{0,6}(:[1-9]\d{0,6})?$/:/^[A-Z]{1,3}(:[A-Z]{1,3})?$/).test(target) &&
    (!insert||(!target.includes(":")&&/^[1-9]\d{0,5}$/.test(count)))
  const name=rows?"row":"column"
  const field="block mt-1 w-full min-w-0 rounded-md border bg-background px-3 py-2 coarse:min-h-[44px]"
  const run=(command:SheetAction)=>{setOpen(false);void apply(command,offer.version)}
  return <>
    <Button size="sm" variant="outline" className="coarse:min-h-[44px]" disabled={disabled}
      onClick={()=>{reset(sheet,action);setOpen(true)}}>Rows &amp; columns</Button>
    <CreateSurface open={open} onOpenChange={setOpen} size="sm" ariaLabel="Rows and columns">
      <CreateSurfaceHeader title="Rows and columns" onClose={()=>setOpen(false)}/>
      <CreateSurfaceBody>
        <form className="grid gap-4 text-sm" onSubmit={event=>{
          event.preventDefault()
          if(disabled||!valid||!offer.actions[action].available)return
          if(action==="sort"){
            if(language)run({action,sheet,range:target,header:header==="yes",language,by:keys})
            return
          }
          if(!insert&&!confirmed){setConfirmed(true);return}
          run({action,sheet,range:target,...(insert?{count:Number(count)}:{})})
        }}>
          <label>Sheet<select className={field} value={sheet} onChange={e=>{setSheet(e.target.value);if(sorting)reset(e.target.value,action);setConfirmed(false)}}>
            {offer.sheets.map(name=><option key={name}>{name}</option>)}
          </select></label>
          <label>Action<select className={field} value={action} onChange={e=>{const next=e.target.value as LineAction;setAction(next);reset(sheet,next)}}>
            {(Object.keys(lineActions) as LineAction[]).map(key=><option key={key} value={key} disabled={!offer.actions[key]?.available}>{lineActions[key]}</option>)}
          </select></label>
          {sorting?<React.Fragment>
            <label>List range<input className={field} placeholder="A1:D20" value={range} onChange={e=>{
              setRange(e.target.value)
              setHeader(hint?.header&&hint.range===e.target.value.trim().toUpperCase()?"yes":"")
              setKeys([{column:"",order:"asc"}])
            }}/></label>
            <p>Include every column that should move together. Leave out totals.</p>
            <label>First row<select className={field} value={header} onChange={e=>setHeader(e.target.value)}>
              <option value="">Choose…</option><option value="yes">Keep as headings</option><option value="no">Sort with the data</option>
            </select></label>
            <label>Language of the data<select className={field} value={language} onChange={e=>setLanguage(e.target.value as typeof language)}>
              <option value="">Choose…</option><option value="cs">Czech</option><option value="sk">Slovak</option><option value="en">English</option>
            </select></label>
            {keys.map((key,i)=><div key={i} className="grid grid-cols-2 gap-2">
              <label>{i===0?"Sort by column":"Then by column"}<select className={field} value={key.column} disabled={!columns.length}
                onChange={e=>setKeys(keys.map((k,j)=>i===j?{...k,column:e.target.value}:k))}>
                <option value="">Choose…</option>
                {columns.map((col,index)=><option key={col} value={col}>{labels?.[index]?`${col} – ${labels[index]}`:col}</option>)}
              </select></label>
              <label>Order<select className={field} value={key.order}
                onChange={e=>setKeys(keys.map((k,j)=>i===j?{...k,order:e.target.value as SortKey["order"]}:k))}>
                <option value="asc">Ascending</option><option value="desc">Descending</option>
              </select></label>
            </div>)}
            <div className="flex flex-wrap gap-2">
              {keys.length<Math.min(5,columns.length)&&<Button type="button" variant="outline" onClick={()=>setKeys([...keys,{column:"",order:"asc"}])}>Add column</Button>}
              {keys.length>1&&<Button type="button" variant="outline" onClick={()=>setKeys(keys.slice(0,-1))}>Remove last column</Button>}
            </div>
            {valid&&area&&<p role="status">Sort {area[1]}{Number(area[2])+(header==="yes"?1:0)}:{area[3]}{area[4]} on “{sheet}” by {keys.map(k=>k.column+(k.order==="asc"?" ↑":" ↓")).join(", ")}. {header==="yes"?"Keep the first row.":"Include the first row."}</p>}
          </React.Fragment>:<label>{insert?"Before ":"Delete "}{name}{insert?"":"s"}<input className={field} value={range} inputMode={rows&&insert?"numeric":"text"}
            placeholder={rows?insert?"5":"5 or 5:7":insert?"C":"C or C:E"} onChange={e=>{setRange(e.target.value);setConfirmed(false)}}/></label>}
          {insert&&<label>How many<input className={field} type="number" min={1} value={count} onChange={e=>setCount(e.target.value)}/></label>}
          {!sorting&&valid&&<p role="status">{insert?`Insert ${count} ${name}${count==="1"?"":"s"} before ${target}`:`Delete ${name}s ${target} and their contents`} on “{sheet}”.</p>}
          <p className="text-muted-foreground">Cell edits are saved first. Reopening the Sheet may reset your selection and scroll position.</p>
          <Button type="submit" className="coarse:min-h-[44px]" variant={confirmed?"destructive":"default"} disabled={disabled||!valid}>
            {sorting?"Save and sort":insert?"Save and insert":confirmed?"Confirm deletion":"Review deletion"}
          </Button>
          {undo?.version===offer.version&&<Button type="button" disabled={disabled} variant="outline" onClick={()=>run({action:"undo",undoOf:undo.operationId})}>Undo last row or column change</Button>}
        </form>
      </CreateSurfaceBody>
    </CreateSurface>
  </>
}
