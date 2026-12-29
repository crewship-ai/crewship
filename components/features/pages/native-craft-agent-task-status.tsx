"use client"

import {useEffect,useMemo,useState} from "react"
import {apiFetch,AUTH_EVENT} from "@/lib/api-fetch"
import {validNativeVersion} from "@/lib/mooring/native-draft"

interface Scope {workspaceId:string;pageId:string;humanId:string;enabled?:boolean;/** A task this editor just started; otherwise the URL selector. */workId?:string}
interface Event {operation:string;status:number;holder_kind?:string}
interface Task {state:string;uncertain:boolean;inflight:boolean;events:Event[];version?:string;proposal:boolean;reply?:string;failure?:string}
const object=(value:unknown):value is Record<string,unknown>=>Boolean(value)&&typeof value==='object'&&!Array.isArray(value)
const id=(value:unknown):value is string=>typeof value==='string'&&value.length>0&&value.length<=256&&!value.includes('\0')
/** The agent's closing answer or the server's reason; the server bounds both. */
const note=(value:unknown):value is string|undefined=>value===undefined||typeof value==='string'&&value.length<=4096
function taskView(raw:unknown,workId:string,scope:Scope):Task {
 if(!object(raw)||raw.work_id!==workId||!id(raw.state)||!id(raw.agent_id)||typeof raw.run_id!=='string'||raw.run_id.length>256||!['wordcraft','gridcraft','pdfcraft','cadcraft','figcraft','deckcraft'].includes(String(raw.application))||typeof raw.uncertain!=='boolean'||typeof raw.operation_inflight!=='boolean'||!Array.isArray(raw.events)||raw.events.length>64||raw.outcome!==undefined&&raw.outcome!=='saved'&&raw.outcome!=='proposal'||!note(raw.reply)||!note(raw.failure))throw Error('invalid_native_task_status')
 const events:Event[]=[]
 for(const event of raw.events){
  if(!object(event)||!['read','acquire','renew','apply','propose','release'].includes(String(event.operation))||!Number.isInteger(event.status)||Number(event.status)<100||Number(event.status)>599||event.holder_kind!==undefined&&!['human','agent','unknown'].includes(String(event.holder_kind)))throw Error('invalid_native_task_event')
  events.push({operation:String(event.operation),status:Number(event.status),holder_kind:event.holder_kind as string|undefined})
 }
 let version:string|undefined
 if(raw.last_committed_receipt!==undefined){
  const receipt=raw.last_committed_receipt
  if(!object(receipt)||receipt.workspaceId!==scope.workspaceId||receipt.pageId!==scope.pageId||receipt.applicationId!==raw.application||receipt.sessionId!=='native-agent:'+raw.run_id||receipt.phase!=='committed'||receipt.issuedBy!=='crewship'||receipt.durability!=='node'||!validNativeVersion(receipt.version)||receipt.version==='0'||typeof receipt.candidateHash!=='string'||!/^sha256:[a-f0-9]{64}$/.test(receipt.candidateHash)||receipt.contentHash!==receipt.candidateHash)throw Error('invalid_native_task_receipt')
  version=receipt.version
 }
 return {state:raw.state,uncertain:raw.uncertain,inflight:raw.operation_inflight,events,version,proposal:raw.outcome==='proposal',reply:raw.reply||undefined,failure:raw.failure||undefined}
}

/** An explicit task link selects a read-only projection under the human's
 * current Page rights. It cannot grant or resume an agent run. */
export function NativeCraftAgentTaskStatus({workspaceId,pageId,humanId,enabled=false,workId:started}:Scope){
 const workId=started??(typeof window==='undefined'?null:new URLSearchParams(window.location.search).get('craft_task_id'))
 // Each scope transition gets a fresh lifetime, including A → B → A.
 // Reusing a string scope key could expose an old receipt before revalidation.
 const key=useMemo(()=>({humanId,workspaceId,pageId,enabled,workId}),[humanId,workspaceId,pageId,enabled,workId])
 const [value,setValue]=useState<{key:object;selected:boolean;task?:Task;error?:boolean;retry?:()=>void}>()
 useEffect(()=>{
  if(!enabled||!humanId)return
  if(!id(workId))return
  let active=true,delay=2000,timer:ReturnType<typeof setTimeout>|undefined,call:AbortController|undefined
  const retire=()=>{active=false;clearTimeout(timer);call?.abort();setValue(undefined)}
  window.addEventListener(AUTH_EVENT,retire)
  const poll=async()=>{
   if(!active||call)return
   clearTimeout(timer)
   const current=new AbortController()
   call=current
   const timeout=setTimeout(()=>current.abort(),5000)
   let permanent=false
   try{
    const query=new URLSearchParams({workspace_id:workspaceId})
    const response=await apiFetch(`/api/v1/pages/${encodeURIComponent('@'+pageId)}/craft/tasks/${encodeURIComponent(workId)}?${query}`,{method:'GET',cache:'no-store',redirect:'error',skipRefresh:true,signal:current.signal})
    if(!response.ok){
     permanent=[401,403,404].includes(response.status)
     throw Error('native_task_unavailable')
    }
    const body=await response.json()
    permanent=true
    const task=taskView(body,workId,{workspaceId,pageId,humanId,enabled})
    if(!active)return
    if(current.signal.aborted)throw Error('native_task_timeout')
    setValue({key,selected:true,task})
    if(['succeeded','failed','cancelled'].includes(task.state))return
    delay=2000
    timer=setTimeout(poll,delay)
   }catch{
    if(!active)return
    if(permanent&&!current.signal.aborted){
     active=false
     setValue({key,selected:true,error:true})
     return
    }
    const retry=()=>{
     if(!active||call)return
     setValue({key,selected:true,error:true})
     void poll()
    }
    setValue({key,selected:true,error:true,retry})
    timer=setTimeout(retry,delay)
    delay=Math.min(delay*2,30000)
   }finally{clearTimeout(timeout);call=undefined}
  }
  void poll()
  return()=>{active=false;clearTimeout(timer);call?.abort();window.removeEventListener(AUTH_EVENT,retire)}
 },[key,enabled,humanId,workspaceId,pageId,workId])
 if(!enabled||value?.key!==key||!value.selected)return null
 if(value.error||!value.task)return <p role="alert" className="border-b px-3 py-2 text-sm">The agent task status is not available.{value.retry&&<> Checking again soon. <button type="button" className="underline coarse:min-h-[44px]" onClick={value.retry}>Check now</button></>}</p>
 const task=value.task,states:Record<string,string>={queued:'Agent task queued',starting:'Agent is starting',running:'Agent is working',succeeded:'Agent task finished',failed:'Agent task failed',cancelled:'Agent task cancelled',needs_reconciliation:'Checking the task result'}
 const lastAcquire=task.events.findLast(event=>event.operation==='acquire')
 const humanBusy=lastAcquire?.status===409&&lastAcquire.holder_kind==='human'
 const unchanged=task.state==='failed'&&Boolean(task.reply)&&!task.version&&!task.proposal
 return <aside aria-label="Agent task in the document" className="border-b px-3 py-2 text-sm" aria-live="polite">
  <p>{unchanged?'The agent did not change the document':states[task.state]??'Checking the task status'}</p>
  {humanBusy&&<p>The agent did not take over editing: a person was editing the document.</p>}
  {(task.uncertain||task.inflight)&&<p>Checking the result of the write.</p>}
  {task.proposal&&<p>The agent prepared a proposal for review.</p>}
  {task.version&&<p>Last confirmed version {task.version}</p>}
  {task.reply?<div role="group" aria-label="Answer from the agent" className="mt-1 max-h-40 overflow-y-auto whitespace-pre-wrap break-words text-muted-foreground">{task.reply}</div>:task.failure&&<p className="text-muted-foreground">{task.failure}</p>}
 </aside>
}
