"use client"

import {Suspense,useEffect,useState} from "react"
import {useSearchParams} from "next/navigation"
import {useSession} from "@/hooks/use-auth"
import {usePageWorkspace} from "@/hooks/use-page-workspace"
import {apiFetch} from "@/lib/api-fetch"
import {NativeCraftPreview} from "@/components/features/pages/native-craft-preview"
import {NativeCraftEditorHost} from "@/components/features/pages/native-craft-editor-host"
import {FileCraftEditorHost} from "@/components/features/pages/file-craft-editor-host"
import {DocumentLeaveGuard} from "@/components/features/pages/document-leave-guard"
import {isCraftFileApp} from "@/lib/mooring/craft-apps"
import {verifyNativeReadLoss} from "@/lib/mooring/native-read-loss"
import {useAccessMode} from "@/hooks/use-access-mode"
import {legacyPagesTarget} from "@/components/features/artifacts-library/legacy-pages-url"
import {LegacyPagesRedirect} from "@/components/features/artifacts-library/legacy-pages-redirect"
import {RestrictedPagesRedirect} from "@/components/features/artifacts-library/restricted-pages-redirect"
import {CraftEditorWait,craftEditorWaitState,type CraftEditorWaitState} from "@/components/features/pages/craft-editor-wait"
import {SERVER_CANNOT_RUN,SERVER_FAILED,appOffText,nativeAppOff} from "@/lib/mooring/native-app-off"

interface Availability {unsupported?:boolean;failed?:boolean;scope:string;state:"loading"|"enabled"|"preview"|"disabled"|"error";off?:string;preview?:boolean;application?:string;wait?:CraftEditorWaitState}
export default function CraftPage(){return <Suspense fallback={<p className="p-6">Connecting…</p>}><CraftEntry/></Suspense>}
// A trusted session opens the document in its Artifacts detail, /artifacts/<id>,
// which mounts this same editor host (#5129). Any address that does not resolve,
// and every restricted session, keeps this route.
// A restricted session never mounts the editor host (its availability read is
// outside the restricted allowlist): it moves to /artifacts/<id> (#5132), after
// the same read-loss proof the host ran when admission failed (draft-key only).
function CraftEntry(){const accessMode=useAccessMode();if(accessMode==='restricted')return <RestrictedCraftEntry/>;return <CraftEntryWithLibrary/>}
function RestrictedCraftEntry(){
 const params=useSearchParams(),session=useSession(),workspace=usePageWorkspace()
 if(session.status==='loading'||workspace.loading)return <p className="p-6">Connecting…</p>
 const pages=params?.getAll('page_id')??[],workspaces=params?.getAll('workspace_id')??[]
 const human=session.status==='authenticated'?session.data?.user.id:undefined,page=pages[0],linked=workspaces[0]
 const scope=human&&pages.length===1&&page&&page.length<=256&&!page.includes('\0')&&workspaces.length===1&&linked?{human,workspace:linked,page}:null
 return <RestrictedPagesRedirect before={()=>{if(scope)void verifyNativeReadLoss(scope).catch(()=>{})}}/>
}
function CraftEntryWithLibrary(){
 const params=useSearchParams(),workspace=usePageWorkspace(),accessMode=useAccessMode()
 if(workspace.loading||accessMode==='loading')return <p className="p-6">Connecting…</p>
 const target=workspace.workspaceId&&!workspace.linkUnavailable?legacyPagesTarget('/pages/craft/editor',params?.toString()??'',{workspaceId:workspace.workspaceId,trusted:accessMode==='trusted'}):null
 return target?.to==='resolve'?<LegacyPagesRedirect target={target}><NativeWordEntry/></LegacyPagesRedirect>:<NativeWordEntry/>
}
function NativeWordEntry(){
 const params=useSearchParams(),session=useSession(),workspace=usePageWorkspace()
 const pages=params?.getAll('page_id')??[],workspaces=params?.getAll('workspace_id')??[]
 const humanId=session.data?.user.id,pageId=pages[0],workspaceId=workspace.workspaceId
 const loading=session.status==='loading'||workspace.loading
 const valid=!loading&&session.status==='authenticated'&&Boolean(humanId)&&!workspace.linkUnavailable&&Boolean(workspaceId)&&pages.length===1&&Boolean(pageId)&&pageId.length<=256&&!pageId.includes('\0')&&workspaces.length===1&&workspaces[0]===workspaceId
 const scope=valid?JSON.stringify([humanId,workspaceId,pageId]):null
 const request=valid?`/api/v1/pages/${encodeURIComponent('@'+pageId)}/craft/availability?${new URLSearchParams({workspace_id:workspaceId!})}`:null
 const [availability,setAvailability]=useState<Availability>()
 const [attempt,setAttempt]=useState(0),[answered,setAnswered]=useState(0)
 // A workspace gone from this account's directory opens nothing, and may be why.
 // The link still names the immutable scope; only the server's proof erases.
 const linkScope=session.status==='authenticated'&&humanId&&workspace.linkUnavailable&&workspaces.length===1&&workspaces[0]&&pages.length===1&&Boolean(pageId)&&pageId.length<=256&&!pageId.includes('\0')?JSON.stringify([humanId,workspaces[0],pageId]):null
 useEffect(()=>{
  if(!linkScope)return
  const [human,linked,page]=JSON.parse(linkScope) as [string,string,string]
  void verifyNativeReadLoss({human,workspace:linked,page}).catch(()=>{})
 },[linkScope])
 useEffect(()=>{
  if(!scope||!request)return
  const abort=new AbortController()
  // Anything short of the editor may mean this person lost native read, but
  // says neither way: a draft left here is erased only on proof.
  const proveReadLoss=()=>void verifyNativeReadLoss({human:humanId!,workspace:workspaceId!,page:pageId}).catch(()=>{})
  // While the editor is being prepared, its screen stays until another answer replaces it.
  setAvailability(now=>now?.scope===scope&&now.wait?now:{scope,state:'loading'})
  void apiFetch(request,{signal:abort.signal,cache:'no-store',redirect:'error'}).then(async response=>{
   if(!response.ok)throw Error('native_availability_unconfirmed')
   const value:unknown=await response.json()
   const enabled=Boolean(value)&&typeof value==='object'&&!Array.isArray(value)&&(value as {enabled?:unknown}).enabled===true&&(value as {can_edit?:unknown}).can_edit===true
   const preview=Boolean(value)&&typeof value==='object'&&!Array.isArray(value)&&(value as {preview_enabled?:unknown}).preview_enabled===true
   // An application the administrator turned off never opens for editing (#5381).
   const off=Boolean(value)&&typeof value==='object'&&!Array.isArray(value)?nativeAppOff(value as Record<string,unknown>)??undefined:undefined
   if(abort.signal.aborted)return
   const application=Boolean(value)&&typeof value==='object'&&typeof (value as {application?:unknown}).application==='string'?(value as {application:string}).application:undefined
   setAvailability({scope,unsupported:(value as {server_unsupported?:unknown}|null)?.server_unsupported===true,failed:(value as {server_failed?:unknown}|null)?.server_failed===true,state:off?'disabled':enabled?'enabled':preview?'preview':'disabled',off,preview,application,wait:Boolean(value)&&typeof value==='object'?craftEditorWaitState(value as Record<string,unknown>):undefined})
   setAnswered(n=>n+1)
   if(!enabled||off)proveReadLoss()
  }).catch(()=>{if(!abort.signal.aborted){setAnswered(n=>n+1);setAvailability(now=>now?.scope===scope&&now.wait?now:{scope,state:'error'});proveReadLoss()}})
  return()=>abort.abort()
 },[scope,request,humanId,workspaceId,pageId,attempt])
 if(loading)return <p className="p-6">Connecting…</p>
 if(!valid)return <p role="alert" className="p-6">The document is not available.</p>
 // A previous page or human's result can never authorize this render, even
 // before effect cleanup or when a transport ignores AbortSignal.
 if(availability?.scope!==scope||availability.state==='loading')return <p className="p-6">Connecting…</p>
 if(availability.state==='error')return <p role="alert" className="p-6">Editor availability was not confirmed.</p>
 if(availability.wait)return <CraftEditorWait key={scope!} state={availability.wait} application={availability.application} answered={answered} onAsk={()=>setAttempt(n=>n+1)}/>
 if(isCraftFileApp(availability.application)&&!availability.off&&(availability.state==='enabled'||availability.state==='preview'))return <DocumentLeaveGuard key={scope!}>{guard=><FileCraftEditorHost workspaceId={workspaceId!} pageId={pageId} humanId={humanId!} applicationId={availability.application!} {...guard}/>}</DocumentLeaveGuard>
 if(availability.state==='preview')return <NativeCraftPreview key={scope!} humanId={humanId!} workspaceId={workspaceId!} pageId={pageId}/>
 if(availability.off)return <><p role="status" className="p-6">{appOffText(availability.off)}</p>{availability.preview&&<NativeCraftPreview key={scope!} humanId={humanId!} workspaceId={workspaceId!} pageId={pageId}/>}</>
 if(availability.unsupported)return <p role="status" className="p-6">{SERVER_CANNOT_RUN}</p>
 if(availability.failed)return <p role="status" className="p-6">{SERVER_FAILED}</p>
 if(availability.state!=='enabled')return <p className="p-6">The native editor is not turned on.</p>
 // The host's local UI and journal lifecycle must be remounted for every
 // identity/document scope; recovery data is never carried into a new scope.
 return <DocumentLeaveGuard key={scope!}>{guard=><NativeCraftEditorHost workspaceId={workspaceId!} pageId={pageId} humanId={humanId!} enabled {...guard}/>}</DocumentLeaveGuard>
}
