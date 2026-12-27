"use client"
import { randomUUIDv4 } from "@/lib/random-id"
import { useLongWait } from "@/hooks/use-long-wait"

import { EDITOR_CODE_ARRIVAL_MS } from '@/lib/mooring/editor-code'
import {KEEP_VIEW_MAX_BYTES,nextPaint} from '@/lib/mooring/native-agent-version'
import * as React from 'react'
import {useRealtimeEventSafe} from '@/hooks/use-realtime'
import {registerDocumentDraftWriter} from '@/lib/document-queue'
import {readNativePreview,NativePreviewError,type NativePreviewSnapshot} from '@/lib/mooring/native-preview-client'
import {laterConfirmation,readLimitPassed,watchReadLimit,type ReadLimit} from '@/lib/mooring/read-limit'
import {confirmNativeRead} from '@/lib/mooring/native-read-loss'
import {createNativeEditorPort,type NativeEditorPort} from '@/lib/mooring/native-editor-port'
import {downloadNativeExport} from '@/lib/mooring/native-export-download'
import {nativeCraftFrameURL,nativeOpenBudget} from './native-craft-editor-host'
import {createEditorFrame,editorFrameSupported} from './workbook-editor-host'
import {EditorBrowserUnsupportedError,requireEditorBrowser} from '@/lib/mooring/editor-browser'
import {EmptyState} from '@/components/layout/empty-state'
import {Button} from '@/components/ui/button'
import {FileLock2} from 'lucide-react'

interface Props {
 humanId:string;workspaceId:string;pageId:string
 /** Another authorized read-only source (a saved version); default is the shared pin. Every recheck calls it again, so a refusal removes the content. */
 read?:(signal:AbortSignal)=>Promise<NativePreviewSnapshot>
 /** Visible name of what is shown, e.g. "Preview of version 3"; default "Shared preview". */
 label?:string
 /** Changes when a newer version is there to read; the preview then reads again at once. */
 revision?:string
}
/** A different identity/scope removes the old frame synchronously in React's
 * commit; delayed reads cannot insert content into its replacement. */
export function NativeCraftPreview(props:Props){
 const [attempt,setAttempt]=React.useState(0)
 return <PreviewSession key={JSON.stringify([props.humanId,props.workspaceId,props.pageId,attempt])} {...props} retry={()=>setAttempt(n=>n+1)}/>
}
function PreviewSession({humanId,workspaceId,pageId,retry,read:source,label='Shared preview',revision}:Props&{retry:()=>void}){
 const reader=React.useRef(source);reader.current=source
 const mount=React.useRef<HTMLDivElement>(null)
 const [version,setVersion]=React.useState<string>(),[latest,setLatest]=React.useState(false),[error,setError]=React.useState<string>(),[warning,setWarning]=React.useState<string>()
 const [updating,setUpdating]=React.useState(false),[checking,setChecking]=React.useState(false)
 const [legacy,setLegacy]=React.useState(false),[unshared,setUnshared]=React.useState(false)
 const recheck=React.useRef<()=>void>(()=>{})
 const downloadLegacy=React.useRef<()=>void>(()=>{})
 // Push: the server names only this person and this page, or no page ("re-check
 // everything", after a membership or role change).
 // The answer still comes from the ordinary authorised read; 30 s polling stays.
 useRealtimeEventSafe('page.access_recheck',event=>{const id=event.payload.page_id;if(id===undefined||id===pageId)recheck.current()})
 useRealtimeEventSafe('realtime.reconnected',()=>recheck.current())
 const seenRevision=React.useRef(revision)
 React.useEffect(()=>{if(seenRevision.current===revision)return;seenRevision.current=revision;recheck.current()},[revision])
 React.useEffect(()=>{
  const abort=new AbortController()
  let dead=false,reading=false,again=false,port:NativeEditorPort|undefined,frame:HTMLIFrameElement|undefined,current:NativePreviewSnapshot|undefined,deadline:ReturnType<typeof setTimeout>|undefined,readDeadline:ReturnType<typeof setTimeout>|undefined,poll:ReturnType<typeof setInterval>|undefined
  const load=()=>reader.current?reader.current(abort.signal):readNativePreview({workspaceId,pageId},abort.signal)
  // What is shown and given out counts from the moment the last confirmed read was asked for. After that, as when the
  // computer slept, it is covered and asked about; the same frame comes back with the yes.
  let confirmed=0,covered=false,limit:ReadLimit|undefined,focused:HTMLElement|undefined
  const cover=()=>{
   covered=true;setChecking(true)
   const box=mount.current,active=document.activeElement
   if(!box)return
   if(active instanceof HTMLElement&&box.contains(active))focused=active
   // Opacity, not visibility: a hidden frame stops rendering (#5060).
   box.style.opacity='0';box.setAttribute('inert','');box.setAttribute('aria-hidden','true')
  }
  const uncover=()=>{
   if(!covered)return
   covered=false;setChecking(false)
   const box=mount.current,back=focused;focused=undefined
   if(!box)return
   box.style.opacity='';box.removeAttribute('inert');box.removeAttribute('aria-hidden')
   if(back?.isConnected&&(!document.activeElement||document.activeElement===document.body))back.focus()
  }
  // False: the answer was on its way for longer than the limit and proves nothing now.
  const readConfirmed=(asked:number)=>{
   confirmed=laterConfirmation(confirmed,asked)
   limit??=watchReadLimit({confirmedAt:()=>confirmed,active:()=>!dead,ask:()=>{cover();void read();return true},end:()=>fail()})
   limit.check()
   if(readLimitPassed(confirmed))return false
   uncover();return true
  }
  const mayGiveOut=()=>{limit?.check();return !dead&&!covered}
  // During a team update only the last drawn frame survives. Its port is closed.
  let outgoing:HTMLIFrameElement|undefined,drawn=false
  const dropOutgoing=()=>{outgoing?.remove();outgoing=undefined}
  const clearFrame=()=>{clearTimeout(deadline);port?.close();port=undefined;frame?.remove();frame=undefined;current=undefined;drawn=false}
  const displayed=(snapshot:NativePreviewSnapshot)=>{
   setVersion(snapshot.version);setLatest(!reader.current&&snapshot.latest===true)
   setWarning(snapshot.calculationWarning);setUpdating(false)
  }
  const fail=(cause?:unknown)=>{
   if(dead)return
   dead=true;limit?.stop();setChecking(false);abort.abort();clearTimeout(readDeadline);clearInterval(poll);dropOutgoing();clearFrame();setVersion(undefined);setLegacy(false)
   if(!reader.current&&cause instanceof NativePreviewError&&cause.status===404){setUnshared(true);return}
   setError(cause instanceof EditorBrowserUnsupportedError?cause.says:`${label} is not available. Access was not confirmed.`)
  }
  const unregister=registerDocumentDraftWriter(humanId,async()=>fail())
  function show(snapshot:NativePreviewSnapshot){
   if(dead)return
   // Published pins and history authorize only their own version. Never extend them.
   const team=!reader.current&&snapshot.latest===true&&snapshot.format!=='native'&&snapshot.bytes.byteLength<=KEEP_VIEW_MAX_BYTES
   if(!team)dropOutgoing()
   else if(drawn&&frame&&current?.latest===true&&current.bytes.byteLength<=KEEP_VIEW_MAX_BYTES){
    outgoing=frame;frame=undefined
    outgoing.setAttribute('inert','')
   }
   clearFrame()
   setUpdating(Boolean(outgoing))
   if(!outgoing)setVersion(undefined)
   const {format,...documentSnapshot}=snapshot
   setLegacy(format==='native')
   if(format==='native'){
    current=snapshot
    displayed(snapshot)
    return
   }
   const src=nativeCraftFrameURL({...documentSnapshot,...(format?{format}:{}),quota:{usedBytes:'0',limitBytes:'0',warning:false,retention:'shared-version-only'}},window.location.origin)
   if(!src)throw Error('isolated_native_preview_unavailable')
   requireEditorBrowser(editorFrameSupported())
   let codeArrival:(arriving:boolean)=>void=()=>{}
   frame=createEditorFrame(document,src,()=>{if(frame===mountedFrame)port?.loaded()},arriving=>codeArrival(arriving))??undefined
   if(!frame)throw Error('isolated_native_preview_unavailable')
   frame.title=`${snapshot.applicationId==='gridcraft'?'GridCraft':'WordCraft'} · ${label.toLowerCase()}`
   frame.setAttribute('allow','clipboard-write *')
   if(outgoing){frame.style.opacity='0';frame.setAttribute('inert','')}
   mount.current?.append(frame)
   if(!frame.contentWindow)throw Error('isolated_native_preview_unavailable')
   const mountedFrame=frame
   let ready=false
   // This is only an ephemeral port binding, never a server admission/lease.
   // No draft journal, write transition, save API, or custody callback exists.
   const budget=format?nativeOpenBudget(snapshot.bytes.byteLength,"file"):undefined
   const ownPort=createNativeEditorPort({applicationId:snapshot.applicationId as "wordcraft"|"gridcraft",workbookFormat:format,enginePin:snapshot.enginePin,bundle:snapshot.editorBundle,frame:frame.contentWindow,scope:{workspaceId,pageId,baseVersion:snapshot.version,generation:'1',sessionId:`preview:${randomUUIDv4()}`},requireAccessProtocol:true,
    onChanged(){if(frame===mountedFrame&&ready)fail()},
    onSaveRequest(request){if(frame===mountedFrame&&request.requestId)port?.saveFailed(request.requestId,`${label} is read-only.`)},
    onExport(file){if(frame===mountedFrame&&mayGiveOut())try{downloadNativeExport(file,Boolean(budget))}catch{fail()}},
    onError(){if(frame===mountedFrame)fail()},
    onReady(){void Promise.resolve().then(async()=>{
     if(dead||port!==ownPort)return
     if(budget)await ownPort.bootstrap(snapshot.bytes,abort.signal,budget.stepMs)
     else await ownPort.bootstrap(snapshot.bytes,abort.signal)
     if(dead||port!==ownPort)return
     if(await ownPort.setReadOnly(true,abort.signal)!==true)throw Error('readonly_unconfirmed')
     if(dead||port!==ownPort)return
     if(outgoing){
      await nextPaint()
      if(dead||frame!==mountedFrame)return
      mountedFrame.style.opacity='';mountedFrame.removeAttribute('inert')
      dropOutgoing()
     }
     drawn=true;ready=true;clearTimeout(deadline);displayed(snapshot)
    }).catch(cause=>{if(frame===mountedFrame)fail(cause)})},
   })
   port=ownPort;current=snapshot
   const startClock=(ms:number)=>{clearTimeout(deadline);deadline=setTimeout(()=>fail(),ms)}
   const openMs=budget?.totalMs??20000
   startClock(openMs)
   // While the editor's code downloads, only its own bound runs.
   codeArrival=arriving=>{if(!dead&&frame===mountedFrame&&!ready)startClock(arriving?EDITOR_CODE_ARRIVAL_MS:openMs)}
  }
  async function read(){
   if(dead)return
   if(reading){again=true;return}
   reading=true
   readDeadline=setTimeout(()=>fail(),10000)
   try{
    // Once it is on screen, the server only has to confirm it.
    const shown=!reader.current&&(drawn||current?.format==='native')?current:undefined
    const asked=Date.now(),snapshot=shown?await readNativePreview({workspaceId,pageId},abort.signal,undefined,shown):await load()
    if(dead||abort.signal.aborted)return
    if(!readConfirmed(asked)){again=true;return}
    // A delivered version is a read of this Page, so older draft proofs are stale.
    confirmNativeRead({human:humanId,workspace:workspaceId,page:pageId})
    if(!snapshot)return
    if(!current||snapshot.version!==current.version||snapshot.format!==current.format||snapshot.enginePin!==current.enginePin||snapshot.editorBundle!==current.editorBundle||snapshot.editorURL!==current.editorURL||snapshot.applicationId!==current.applicationId||snapshot.latest!==current.latest)show(snapshot)
    else if(drawn){current=snapshot;displayed(snapshot)}
   }catch(cause){fail(cause)}finally{clearTimeout(readDeadline);reading=false;if(again&&!dead){again=false;void read()}}
  }
  downloadLegacy.current=()=>{void(async()=>{
   const selected=current
   if(dead||selected?.format!=='native')return
   try{
    const asked=Date.now(),snapshot=await load()
    if(dead||current!==selected||!readConfirmed(asked))return
    if(snapshot.version!==selected.version||snapshot.format!=='native'){
     await read()
     return
    }
    downloadNativeExport({name:`sheet-version-${snapshot.version}.json`,bytes:snapshot.bytes})
   }catch(cause){fail(cause)}
  })()}
  const message=(event:MessageEvent)=>port?.handleWindowMessage(event)
  recheck.current=()=>{void read()}
  const focus=()=>{limit?.check();void read()}
  window.addEventListener('message',message);window.addEventListener('focus',focus);window.addEventListener('online',focus)
  poll=setInterval(()=>{void read()},30000)
  void read()
  return()=>{dead=true;limit?.stop();recheck.current=()=>{};downloadLegacy.current=()=>{};abort.abort();clearTimeout(readDeadline);clearInterval(poll);unregister();dropOutgoing();clearFrame();window.removeEventListener('message',message);window.removeEventListener('focus',focus);window.removeEventListener('online',focus)}
 },[humanId,workspaceId,pageId,label])
 const showLoading=useLongWait(!unshared&&!error&&(!version||updating))
 if(unshared)return <section role="status" className="grid h-full min-h-96 flex-1 place-items-center">
  <EmptyState size="compact" icon={FileLock2} title="Nothing is shared here yet"
   description="The owner has not shared a version of this document. Ask them to share it, or to give you Edit."
   action={<Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={retry}>Check again</Button>} />
 </section>
 return <section className="flex h-full min-h-96 flex-col"><p className="p-3" role={error?'alert':'status'}><span className={!error&&!version&&!showLoading?"sr-only":undefined}>{error??(checking?'Checking your access…':version?(updating?`Showing version ${version}${showLoading?" · Updating…":""}`:latest?`Latest version · ${version}`:`${label} · version ${version}`):(source?`${label} · loading…`:'Loading the shared preview…'))}</span></p>{!error&&version&&warning&&<p className="px-3 pb-2 text-sm text-muted-foreground">{warning}</p>}{error&&<button type="button" className="self-start rounded border px-3 py-2 coarse:min-h-[44px]" onClick={retry}>Reload the preview</button>}{legacy&&!checking?<button type="button" className="mx-3 self-start rounded border px-3 py-2 coarse:min-h-[44px]" onClick={()=>downloadLegacy.current()}>Download Sheet version as JSON</button>:null}<div ref={mount} className={legacy?"hidden":"relative min-h-80 flex-1"}/></section>
}
