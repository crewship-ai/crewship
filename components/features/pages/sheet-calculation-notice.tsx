"use client"

import * as React from "react"
import {AlertTriangle,Loader2} from "lucide-react"
import {Button} from "@/components/ui/button"
import {HintTooltip} from "@/components/ui/hint-tooltip"
import type {SheetCalculation,SheetCalculationAction} from "@/lib/mooring/sheet-calculation"

const POLL_MS=3000
export interface SheetCalculationSource {
 read(signal:AbortSignal):Promise<SheetCalculation>
 decide(action:SheetCalculationAction,version:string,signal:AbortSignal):Promise<SheetCalculation>
}

/**
 * Follows the state of a Sheet's formula results. It asks once for every `refreshKey` and again every few
 * seconds while a calculation runs. `onReady` is called when a Sheet that could not be edited now can be.
 */
export function useSheetCalculation({source,active,refreshKey,onReady}:{source:React.RefObject<SheetCalculationSource|null>;active:boolean;refreshKey:string;onReady:(edit:boolean)=>void}){
 const [state,setState]=React.useState<SheetCalculation>()
 const [busy,setBusy]=React.useState(false),[failed,setFailed]=React.useState(false),[round,setRound]=React.useState(0)
 const blocked=React.useRef<SheetCalculation>(undefined),ready=React.useRef(onReady)
 ready.current=onReady
 // The person chose to edit; the server may first have to prepare the file.
 const wanted=React.useRef(false)
 const take=React.useCallback((next:SheetCalculation,chosen:boolean)=>{
  setState(next)
  const edit=chosen||wanted.current
  wanted.current=edit&&!next.canEdit&&next.state==="pending"
  const before=blocked.current
  // A file that was only checked is the one on screen: nothing to open again.
  const opened=before&&next.canEdit&&!(before.state==="unchecked"&&before.version===next.version)
  blocked.current=next.canEdit?undefined:next
  if(opened)ready.current(edit)
 },[])
 React.useEffect(()=>{
  if(!active)return
  const abort=new AbortController()
  let timer:ReturnType<typeof setTimeout>|undefined
  const ask=async()=>{
   let again=Boolean(blocked.current)
   try{
    const next=await source.current?.read(abort.signal)
    if(!next||abort.signal.aborted)return
    take(next,false)
    again=(next.state==="pending"||next.state==="unchecked")&&!next.canEdit
   }catch{/* The next round asks again; a Sheet that is not blocked needs no answer. */}
   if(again&&!abort.signal.aborted)timer=setTimeout(()=>{void ask()},POLL_MS)
  }
  void ask()
  return()=>{abort.abort();clearTimeout(timer)}
 },[active,refreshKey,round,source,take])
 const decide=(action:SheetCalculationAction)=>{
  if(!state||busy)return
  setBusy(true);setFailed(false)
  void (async()=>{
   try{
    const next=await source.current?.decide(action,state.version,new AbortController().signal)
    if(next)take(next,action==="edit_anyway")
   }catch{setFailed(true)}
   // Whatever the answer was, the state may have moved on.
   setBusy(false);setRound(n=>n+1)
  })()
 }
 return {state:active?state:undefined,busy,failed,decide}
}

/** Why the Sheet cannot be edited yet, and what the person can do. Nothing once it can be. */
export function SheetCalculationNotice({state,busy,failed,onDecide,onDownload}:{state:SheetCalculation|undefined;busy:boolean;failed:boolean;onDecide:(action:SheetCalculationAction)=>void;onDownload?:()=>void}){
 if(!state||state.canEdit)return null
 const working=(state.state==="pending"||state.state==="unchecked")&&!state.canRetry
 return <div role="status" data-craft-banner="calculation" className="flex flex-wrap items-center gap-x-3 gap-y-1 border-y px-3 py-1.5 text-sm">
  {working?<Loader2 aria-hidden className="size-4 shrink-0 animate-spin text-muted-foreground"/>:<AlertTriangle aria-hidden className="size-4 shrink-0 text-warn"/>}
  <p className="min-w-0 flex-1 basis-56">{state.message??"This Sheet cannot be edited yet."}{failed&&<span className="block text-xs text-muted-foreground">That did not work. Try once more.</span>}</p>
  <div className="flex shrink-0 flex-wrap gap-2">
   {state.canRetry&&<Button size="sm" disabled={busy} onClick={()=>onDecide("retry")}>Try again</Button>}
   {state.canCalculate&&<Button size="sm" variant="outline" disabled={busy} onClick={()=>onDecide("calculate_signed")}>Calculate</Button>}
   {state.canConfirm&&<Button size="sm" variant="outline" disabled={busy} onClick={()=>onDecide("edit_anyway")}>Edit anyway</Button>}
   {!working&&onDownload&&<Button size="sm" variant="outline" onClick={onDownload}>Download</Button>}
  </div>
 </div>
}

/** The small mark that stays beside the status after somebody chose to edit anyway. */
export function SheetCalculationMark({state}:{state:SheetCalculation|undefined}){
 if(!state?.confirmed||!state.message)return null
 return <HintTooltip hint={state.message}><button type="button" className="inline-flex shrink-0 items-center gap-1 text-xs text-muted-foreground"><AlertTriangle aria-hidden className="size-3.5 text-warn"/>Totals may be wrong</button></HintTooltip>
}
