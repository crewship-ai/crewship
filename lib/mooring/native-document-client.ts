import {laterConfirmation} from "./read-limit"
import { workbookUploadLimitBytes } from "../upload-limit"
import { documentBytes, readCraftResponse, workbookHeaders, WORKBOOK_MEDIA } from "./workbook-wire"
import {GZIP_THRESHOLD,base64Parts,gzipBlob} from "./native-compact"
import { requestTrace } from "./save-trace"
import {craftApp,craftFileKind,isCraftApp,isCraftFileApp} from "./craft-apps"
import { engineBuildToken } from "./native-editor-port"
import { publishAgentVersion } from "./native-agent-version"
import { routeCraftAgentStreamEvent, type CraftAgentLeaseKept } from "./craft-agent-tools"
import { wordDroppedList, type WordDroppedMarkup } from "./craft-agent-word"
import { apiFetch,tryRefresh,type RefreshResult } from "../api-fetch"
import { SessionChangedError } from "../workspace-availability"
import {getAuthMode} from "../server-base"
import {MAX_NATIVE_BYTES,validNativeDraft,validNativeVersion,type NativeFileFormat} from "./native-draft"
import {NativeSaveError,type NativeRefusedPart,type NativeSaveRequest,type SaveProgress} from "./single-editor-save"
import {uploadWithProgress,type NativeUpload} from "./native-upload"
import {namesItself,serverNotReached} from "../server-back"
import {nativeAppOffFrom} from "./native-app-off"
import {parseSheetCalculation,sheetNotCalculatedFrom,sheetShareRefusedFrom,type SheetCalculation,type SheetCalculationAction} from "./sheet-calculation"
import {NATIVE_REAUTHORIZE_DEADLINE_MS} from "./native-revocation-bounds"
import {NATIVE_HISTORY_OFF,nativeHistoryOff,parseNativeRestoreReceipt,parseNativeVersionDocument,parseNativeVersionList,type NativeRestoreReceipt,type NativeRestoreRequest,type NativeVersionDocument,type NativeVersionList} from "./native-versions"

export interface NativeDocumentClientOptions {
 workspaceId:string;pageId:string;chatId?:string;fetch?:typeof fetch
 /** Transport fixtures supply their own credential rotation; production uses tryRefresh. */
 refresh?:()=>Promise<RefreshResult>;bearer?:()=>boolean
 /** How a save is sent when its upload progress is wanted. Default: XMLHttpRequest (fetch reports no upload
  * progress), unless `fetch` is supplied, which then carries every request. */
 upload?:NativeUpload
 /** The client this editor used before, as after a lost connection: what the person decided in it still holds. */
 previous?:NativeDocumentClient
}
export interface NativeDocumentSnapshot {
 version:string;bytes:Uint8Array;legacySource?:boolean;applicationId:string;enginePin:string;editorBundle:string;editorURL:string
 /** The engine build the server runs for this Sheet (engineBuild); absent when the package does not name it. */
 engineBuild?:string
 /** The stored file format for a workbook Sheet. */
 format?:NativeFileFormat;fileName?:string
 /** A file application's stored file extension (pdf, dxf, figcraft). */
 fileFormat?:string
 /** `level` (near 80 %, critical 95 %, full) when the server reports it; older servers send only `warning`. */
 quota:{usedBytes:string;limitBytes:string;warning:boolean;retention:string;level?:"none"|"near"|"critical"|"full"}
 /** What a Word document's import left out, as the page recorded it when it was created (kept after saves). */
 importDropped?:WordDroppedMarkup[]
}
export interface NativeShareRequest {
 workspaceId:string;pageId:string;applicationId:string;enginePin:string;sessionId:string;generation:string;baseVersion:string;targetVersion:string
}
export interface NativeShareReceipt {version:string;durability:'node';issuedBy:'crewship';phase:'shared'}
/** An agent's candidate prepared while a person holds the lease (#4480). */
export interface NativeProposal {id:string;authorName:string;baseVersion:string;summary:string;createdAt:string;state:'open'|'accepted'|'rejected'|'stale';resultVersion?:string}
const PROPOSAL_ID=/^ncp_[a-f0-9]{24}$/
function nativeProposal(raw:unknown):NativeProposal|null{
 if(!raw||typeof raw!=='object'||Array.isArray(raw))return null
 const v=raw as Record<string,unknown>,author=v.author as Record<string,unknown>|undefined
 if(typeof v.id!=='string'||!PROPOSAL_ID.test(v.id)||!Number.isSafeInteger(v.base_version)||(v.base_version as number)<1||typeof v.summary!=='string'||typeof v.created_at!=='string'||!['open','accepted','rejected','stale'].includes(v.state as string)||!author||author.kind!=='agent'||typeof author.display_name!=='string')return null
 return {id:v.id,authorName:author.display_name,baseVersion:String(v.base_version),summary:v.summary,createdAt:v.created_at,state:v.state as NativeProposal['state'],...(Number.isSafeInteger(v.result_version)?{resultVersion:String(v.result_version)}:{})}
}
export class WordProfileUnavailableError extends Error {
 constructor(){super("word_profile_unavailable")}
}
export class LegacyWorkbookError extends Error {
 constructor(readonly code?: string) { super("legacy_workbook_unavailable") }
}
/** Why a Sheet beside its chat opened only to view. `results` and `unconfirmed` can pass by the next opening. */
export type SheetReadOnlyReason="results"|"unconfirmed"|"preview_only"|"app_off"|"no_access"
const sheetReadOnlyReason=(v:unknown):v is SheetReadOnlyReason=>v==="results"||v==="unconfirmed"||v==="preview_only"||v==="app_off"||v==="no_access"
export type NativeDocumentAdmission = {sessionId:string;applicationId:string;realtime?:{canWrite:boolean;generation?:string;readOnlyReason?:SheetReadOnlyReason}}
export type NativeDocumentEvent = "lease" | "session_retired" | "sheet_agent_presence" | "sheet_agent_presence_snapshot" | "presence_disconnected" | "agent_version" | "agent_waiting_for_lease"

export interface NativeDocumentClient {
 open(signal: AbortSignal): Promise<NativeDocumentAdmission>
 read(signal:AbortSignal):Promise<NativeDocumentSnapshot>
 /** The same read and the same proof of access, for an editor that shows `shown`: null when the server confirms that
  * it would answer with exactly that, without sending it again. Only for a snapshot this client read; another one,
  * or an older server, gets a whole answer. */
 readChanged?(shown:NativeDocumentSnapshot,signal:AbortSignal):Promise<NativeDocumentSnapshot|null>
 originalWorkbook?(signal:AbortSignal):Promise<Uint8Array>
 events(signal:AbortSignal,onEvent:(event:NativeDocumentEvent,value:Record<string,unknown>)=>void):Promise<void>
 reauthorize(signal:AbortSignal):Promise<boolean>
 /** When the latest request that confirmed read was SENT (0: none yet). An answer only says what held after its
  * request left, however late it arrives and whoever shares it; a stream event counts from its stream's request. */
 confirmedAt?():number
 /** How many answers of any kind (a refusal and a broken one too) and stream events have ARRIVED so far. Unchanged
  * since a request left means that nothing was heard, whatever the clock says. A proxy that says it did not reach
  * the server is not an answer, once this client has seen how the server marks its own. */
 heard?():number
 lease(signal:AbortSignal):Promise<unknown>
 leaseAction(action:"acquire"|"renew"|"release"|"request-handoff"|"handoff",body:{generation?:string;request_id?:string;/** renew only: why this editor keeps the lease an agent waits for */agent_answer?:CraftAgentLeaseKept;/** acquire only: to restore a version of a Sheet that could not be calculated */purpose?:"restore"},signal:AbortSignal):Promise<unknown>
 share(request:NativeShareRequest,signal:AbortSignal):Promise<NativeShareReceipt>
 /** A Sheet: whether its formula results can be used, and the person's answer when they cannot. */
 calculation?(signal:AbortSignal):Promise<SheetCalculation>
 decideCalculation?(action:SheetCalculationAction,version:string,signal:AbortSignal):Promise<SheetCalculation>
 /** Undo of an agent's change under this session and its lease generation: the server's response as it is. */
 sheetAction?(generation:string,signal:AbortSignal,request?:Record<string,unknown>|string):Promise<Response>
 undo(operationId:string,generation:string,signal:AbortSignal):Promise<Response>
 proposals(signal:AbortSignal):Promise<NativeProposal[]>
 proposalBytes(id:string,signal:AbortSignal):Promise<Uint8Array>
 /** Accept is this admission's own fenced save; a "stale" result changed nothing. */
 decideProposal(id:string,decision:'accept'|'reject',generation:string|undefined,signal:AbortSignal):Promise<NativeProposal>
 /** Read-only history under this admission's Read authority; null while the workspace flag is off (404). */
 versions(signal:AbortSignal):Promise<NativeVersionList|typeof NATIVE_HISTORY_OFF>
 /** One saved version's bytes under this admission's Read authority, read-only; never a lease or a write. */
 version(version:string,signal:AbortSignal):Promise<NativeVersionDocument>
 /** The Sheet as an .xlsx file under this admission's Read authority: the confirmed head, or a saved version. */
 exportXlsx(signal:AbortSignal,version?:string):Promise<NativeExport>
 /** The existing fenced restore: holder, generation and base version, like a save. Appends a new version. */
 restore(request:NativeRestoreRequest,signal:AbortSignal):Promise<NativeRestoreReceipt>
 /** `progress`: the body's bytes sent so far, when this transport can tell (a slow uplink then gets the time it needs). */
 save(request: NativeSaveRequest,signal: AbortSignal,progress?:SaveProgress): Promise<unknown>
 reconcile(request: NativeSaveRequest,signal: AbortSignal): Promise<unknown>
 /** Best effort while the editor goes away (unmount, pagehide): a keepalive release of this session's lease at
  * `generation`, never awaited and never retried. The caller sends it only when nothing is unsaved; the lease
  * expires by itself if it never arrives. False when nothing was sent. */
 releaseOnExit(generation:string):boolean
 /** Best effort while the page closes with unsaved work: this editor session is over, so the same person's next
  * window need not wait for its lease to lapse. Keepalive, never awaited, never retried; it releases nothing and
  * restores nothing. False when nothing was sent. */
 endOnExit?():boolean
 close(): void
}
export interface NativeExport {blob:Blob;filename:string;version:string;/** Its formula results are missing, may be wrong, or are not known. */uncalculated?:boolean}
export type NativeExportReason="bad_version"|"forbidden"|"not_found"|"too_large"|"not_sheet"|"failed"|"busy"
/** A refused or failed xlsx export; `busy` carries the server's Retry-After. */
export class NativeExportError extends Error {
 constructor(readonly reason:NativeExportReason,readonly retryAfterSeconds?:number){super(`native_export_${reason}`)}
}
const EXPORT_VERSION=/^[1-9]\d{0,17}$/
const EXPORT_STATUS:Record<number,NativeExportReason>={400:"bad_version",401:"forbidden",403:"forbidden",404:"not_found",413:"too_large",422:"not_sheet",500:"failed",503:"busy"}
/** The download name from Content-Disposition: filename* (UTF-8) before filename, never a path or a control character. */
export function nativeExportFilename(disposition:string|null):string{
 let name=""
 const exact=/filename\*\s*=\s*UTF-8''([^;]+)/i.exec(disposition??"")
 if(exact){try{name=decodeURIComponent((exact[1]??"").trim())}catch{name=""}}
 if(!name&&!exact){const plain=/filename\s*=\s*"([^"]*)"|filename\s*=\s*([^;\s]+)/i.exec(disposition??"");name=plain?.[1]??plain?.[2]??""}
 // eslint-disable-next-line no-control-regex
 name=name.replace(/[\\/\u0000-\u001f\u007f]/g,"_").trim()
 if(!name||/^\.+$/.test(name))return "Sheet.xlsx"
 return /\.xlsx$/i.test(name)?name:name+".xlsx"
}
// Only network I/O and explicitly temporary HTTP failures can reconnect.
// Invalid metadata, changed authority and callback failures remain terminal.
export class NativeMetadataTransportError extends Error {}
/** X-Craft-Touched: the addresses as JSON, every character outside ASCII escaped, so a sheet name of any
 * script fits a header; or unknown. */
function touchedHeader(touched:string[]|"unknown"):string{
 if(touched==="unknown")return touched
 const ascii=JSON.stringify(touched).replace(/[\u007f-\uffff]/g,c=>"\\u"+c.charCodeAt(0).toString(16).padStart(4,"0"))
 // Match the server's 64 KiB cap against the ASCII bytes that Fetch actually sends.
 return ascii.length<=64*1024?ascii:"unknown"
}
/** Create version 1 from an Excel upload and optionally link it to a chat atomically. */
export async function initializeNativeWorkbook(args:{workspaceId:string;pageId:string;file:Blob;chatId?:string;fetch?:typeof fetch;signal?:AbortSignal}):Promise<Response>{
 const {workspaceId,pageId,file,chatId,signal}=args
 if(!identifier(workspaceId)||!identifier(pageId)||!(file instanceof Blob)||!file.size||(chatId!==undefined&&!/^[A-Za-z0-9_-]{1,128}$/.test(chatId)))throw new Error("invalid_native_workbook")
 if(file.size>workbookUploadLimitBytes())throw new Error("native_workbook_too_large")
 const send=args.fetch??((input,init)=>apiFetch(input,{...init,skipRefresh:true}))
 return send(`/api/v1/pages/${encodeURIComponent("@"+pageId)}/craft/initialize?${new URLSearchParams({workspace_id:workspaceId})}`,{method:"POST",redirect:"error",cache:"no-store",signal,headers:{...workbookHeaders({application_id:"gridcraft"}),...(chatId===undefined?{}:{"X-Craft-Chat":chatId})},body:file})
}
/** Create version 1 of a file application's document (PDF, CAD, FigCraft) from its own file. */
export async function initializeNativeFile(args:{workspaceId:string;pageId:string;applicationId:string;file:Blob;fetch?:typeof fetch;signal?:AbortSignal}):Promise<Response>{
 const {workspaceId,pageId,applicationId,file,signal}=args
 const app=craftApp(applicationId)
 if(!identifier(workspaceId)||!identifier(pageId)||!app||app.format!=="file"||!(file instanceof Blob)||!file.size)throw new Error("invalid_native_file")
 if(file.size>MAX_NATIVE_BYTES)throw new Error("native_file_too_large")
 const bytes=new Uint8Array(await file.arrayBuffer())
 if(!craftFileKind(app,bytes))throw new Error("native_file_kind")
 const send=args.fetch??((input,init)=>apiFetch(input,{...init,skipRefresh:true}))
 return send(`/api/v1/pages/${encodeURIComponent("@"+pageId)}/craft/initialize?${new URLSearchParams({workspace_id:workspaceId})}`,{method:"POST",redirect:"error",cache:"no-store",signal,headers:{"Content-Type":"application/json"},body:JSON.stringify({application_id:applicationId,bytes:nativeBase64(bytes)})})
}
/** Gives back the edit lease the initialization session holds, so the editor that opens next takes it.
 * Best effort: a lease not given back expires on its own. */
export async function releaseInitializedLease(args:{workspaceId:string;pageId:string;reply:unknown;fetch?:typeof fetch}):Promise<void>{
 const v=args.reply as {session_token?:unknown;generation?:unknown}|null
 if(!v||typeof v.session_token!=="string"||!/^[a-f0-9]{64}$/.test(v.session_token)||!validNativeVersion(v.generation)||v.generation==="0")return
 const send=args.fetch??((input,init)=>apiFetch(input,{...init,skipRefresh:true}))
 await send(`/api/v1/pages/${encodeURIComponent("@"+args.pageId)}/craft/lease/release?${new URLSearchParams({workspace_id:args.workspaceId})}`,{method:"POST",redirect:"error",cache:"no-store",headers:{"Content-Type":"application/json","X-Craft-Session":v.session_token},body:JSON.stringify({generation:v.generation})}).catch(()=>undefined)
}
/** The parts a fidelity refusal names (codes, counts and checks only), or undefined. */
function refusedParts(raw:unknown):NativeRefusedPart[]|undefined{
 if(!Array.isArray(raw)||raw.length<1||raw.length>32)return undefined
 const word=(v:unknown)=>typeof v==="string"&&/^[a-z][a-z0-9_]{0,63}$/.test(v)
 const parts:NativeRefusedPart[]=[]
 for(const p of raw){
  if(!p||typeof p!=="object"||!word((p as {code?:unknown}).code)||!Number.isSafeInteger((p as {count?:unknown}).count)||((p as {count:number}).count)<1)return undefined
  const v=p as Record<string,unknown>
  parts.push({code:v.code as string,count:v.count as number,...(["part","element","check"] as const).reduce((o,k)=>word(v[k])?{...o,[k]:v[k]}:o,{})})
 }
 return parts
}
/** The server's refusal code (`{code}`), or "". */
const refusalCode=async(response:Response)=>{try{const v:unknown=await response.clone().json();return v&&typeof v==="object"&&typeof (v as {code?:unknown}).code==="string"?(v as {code:string}).code:""}catch{return ""}}
const identifier=(value:unknown):value is string=>typeof value==="string"&&value.length>0&&value.length<=256&&!value.includes("\0")
const nativeBase64=(bytes:Uint8Array)=>{
 let binary="";for(let i=0;i<bytes.length;i+=32768)binary+=String.fromCharCode(...bytes.subarray(i,i+32768));return btoa(binary)
}
// The last admission of each client, kept past close() so the same editor can continue. In memory only.
const lastAdmissions=new WeakMap<NativeDocumentClient,string>()
/** Admission tokens stay in this one mounted lifecycle, never in draft data or
 * iframe messages. Ambiguous mutations are never retried by this transport. */
export function createNativeDocumentClient(options: NativeDocumentClientOptions): NativeDocumentClient {
 options={...options}
 if(!identifier(options.workspaceId)||!identifier(options.pageId))throw new Error("invalid_native_scope")
 const transport:typeof fetch=options.fetch??((input,init)=>apiFetch(input,{...init,skipRefresh:true}))
 // A native mutation has one attempt. Redirects and automatic auth replay
 // would cross the private admission boundary or repeat an unknown commit.
 let heard=0,serverNamed=false
 const hear=(response:Response)=>{
  if(response.ok&&namesItself(response))serverNamed=true
  if(!serverNamed||!serverNotReached(response))heard++
  return response
 }
 // The server's word that the cookies hold another session arrives as this error. It is a refusal, not silence.
 const refused=(error:unknown):never=>{if(error instanceof SessionChangedError)heard++;throw error}
 const send:typeof fetch=async(input,init)=>{
  let response:Response
  try{response=await transport(input,{...init,redirect:"error"})}catch(error){return refused(error)}
  return hear(response)
 }
 const upload:NativeUpload|undefined=options.upload??(options.fetch||typeof XMLHttpRequest==="undefined"?undefined:uploadWithProgress)
 const base=`/api/v1/pages/${encodeURIComponent("@"+options.pageId)}/craft/`
 const query=new URLSearchParams({workspace_id:options.workspaceId}).toString()
 let realtime=false
 let active=true,token:string|undefined,sessionId:string|undefined,applicationId:string|undefined
 let opening:Promise<NativeDocumentAdmission>|undefined,reauthorizing:Promise<boolean>|undefined,reauthorizeAbort:AbortController|undefined
 const refresh=options.refresh??(options.fetch?undefined:tryRefresh),bearer=options.bearer??(()=>getAuthMode()==='bearer')
 let confirmed=0
 const confirm=(sent:number)=>{confirmed=laterConfirmation(confirmed,sent)}
 let cookieRefreshedAt:number|undefined,rotation=0,eventRunning=false,eventRecovering=false,eventAbort:AbortController|undefined
 const rotationReason=new Error('native_credential_rotated')
 async function freshCookie(signal:AbortSignal){
  if(!refresh||bearer())return
  const now=Date.now()
  // Refresh well before the 15-minute access horizon, including the FIRST
  // admission. A clock correction must not postpone the next refresh forever.
  if(cookieRefreshedAt!==undefined&&now>=cookieRefreshedAt&&now-cookieRefreshedAt<5*60*1000)return
  const result=await refresh()
  if(!active||signal.aborted)throw new Error('native_client_unavailable')
  if(result==='session_changed')throw new SessionChangedError()
  if(result==='retryable_failed')throw new NativeMetadataTransportError('native_auth_refresh_unconfirmed')
  if(result!=='ok')throw new Error('native_auth_refresh_unconfirmed')
  cookieRefreshedAt=Date.now()
 }
 async function reconnectPause(signal:AbortSignal,delay=100){
  await new Promise<void>((resolve,reject)=>{
   const done=()=>{signal.removeEventListener('abort',abort);resolve()},timer=setTimeout(done,delay)
   const abort=()=>{clearTimeout(timer);signal.removeEventListener('abort',abort);reject(signal.reason??new Error('native_stream_aborted'))}
   signal.addEventListener('abort',abort,{once:true});if(signal.aborted)abort()
  })
 }
 const ready=()=>{if(!active||!token||!sessionId||!applicationId)throw new Error("native_client_unavailable")}
 async function mutate(operation:"save"|"reconcile",request:NativeSaveRequest,signal:AbortSignal,progress?:SaveProgress):Promise<unknown>{
  ready()
  if(!validNativeDraft(request)||request.baseVersion==="0"||request.workspaceId!==options.workspaceId||request.pageId!==options.pageId||request.sessionId!==sessionId||request.applicationId!==applicationId||!/^sha256:[a-f0-9]{64}$/.test(request.contentHash))throw new Error("invalid_native_snapshot_binding")
  const headers:Record<string,string>={"Content-Type":"application/json","X-Craft-Session":token!}
  if(operation==="save"&&request.touched!==undefined)headers["X-Craft-Touched"]=touchedHeader(request.touched)
  if(operation==="save"&&request.rebase==="keep-local")headers["X-Craft-Rebase"]="keep-local"
  // A draft restored over a newer version names its cells from the version it was made on (D11).
  if(operation==="save"&&Array.isArray(request.touched)&&request.touchedBase!==undefined&&request.touchedBase!==request.baseVersion)headers["X-Craft-Touched-Base"]=request.touchedBase
  let body:BodyInit
  const trace=operation==="save"?requestTrace(request):undefined,encodeStarted=performance.now()
  // Reconcile asks about an attempt by its hash; the server never reads its bytes.
  const metadata={...request,bytes:undefined,format:undefined,rebase:undefined,touched:undefined,touchedBase:undefined}
  if(request.format)headers.Accept=WORKBOOK_MEDIA
  if(operation==="reconcile")body=JSON.stringify(metadata)
  else if(request.format){
   Object.assign(headers,workbookHeaders(metadata))
   body=request.bytes as BodyInit
  }
  else if(request.bytes.byteLength*4/3<=GZIP_THRESHOLD)body=JSON.stringify({...request,bytes:nativeBase64(request.bytes),format:undefined,rebase:undefined,touched:undefined,touchedBase:undefined})
  else{
   // A large document: the JSON is assembled as Blob parts (no 40 MB string), compressed
   // by the browser's own stream (about 15:1 for a spreadsheet) and declared with its
   // inflated length, which the server enforces. A browser without CompressionStream
   // sends the same Blob uncompressed.
   const marker="\u0000BYTES\u0000",json=JSON.stringify({...request,bytes:marker,format:undefined,rebase:undefined,touched:undefined,touchedBase:undefined}),at=json.indexOf(JSON.stringify(marker))
   if(at<0)throw new Error("invalid_native_snapshot_binding")
   const plain=new Blob([json.slice(0,at),'"',...base64Parts(request.bytes),'"',json.slice(at+JSON.stringify(marker).length)],{type:"application/json"})
   const packed=await gzipBlob(plain)
   if(packed&&packed.length<plain.size){body=packed as unknown as BodyInit;headers["Content-Encoding"]="gzip";headers["X-Craft-Uncompressed-Length"]=String(plain.size)}
   else body=plain
  }
  if(trace){trace.trace.encodeMs=Math.round((performance.now()-encodeStarted)*10)/10;trace.trace.gzip=headers["Content-Encoding"]==="gzip";trace.trace.sentBytes=typeof body==="string"?body.length:body instanceof Blob?body.size:(body as Uint8Array).byteLength}
  const requestStarted=performance.now()
  const url=`${base}document/${operation}?${query}`
  const uploaded=progress&&trace?(sent:number,total:number)=>{if(total>0&&sent>=total&&trace.trace.uploadMs===undefined)trace.trace.uploadMs=Math.round((performance.now()-requestStarted)*10)/10;progress?.(sent,total)}:progress
  const response=operation==="save"&&uploaded&&upload?await upload(url,{method:"POST",headers,body:body as string|Blob|Uint8Array,signal},uploaded).then(hear,refused):await send(url,{method:"POST",cache:"no-store",signal,headers,body})
  if(trace)trace.trace.requestMs=Math.round((performance.now()-requestStarted)*10)/10
  ready()
  // Only reconcile answers 410: the server retired that attempt; it never commits (#4899).
  if(operation==="reconcile"&&response.status===410)throw new NativeSaveError("absent")
  // Refused because the Sheet has a newer version: told apart, so the editor can replay it.
  // A question answered with attempt_limit: the server can't give up any more attempts, so this one may still be stored.
  if(response.status===409){const code=await refusalCode(response);throw new NativeSaveError(operation==="save"&&code==="moved"?"moved":operation==="reconcile"&&code==="attempt_limit"?"attempt_limit":"conflict")}
  // The file itself was refused: not a workbook, encrypted, or another format.
  if(response.status===415)throw new NativeSaveError("unsupported")
  // The file would lose or change macros, signatures or customXml; nothing was stored.
  if(response.status===422&&operation==="save"){
   const problem:unknown=await response.clone().json().catch(()=>null);ready()
   if(problem&&typeof problem==="object"){
    if("reason" in problem&&problem.reason==="too_many_ranges")throw new NativeSaveError("too_many_ranges")
    if("code" in problem&&problem.code==="fidelity_loss")throw new NativeSaveError("fidelity_loss",refusedParts((problem as {parts?:unknown}).parts))
   }
  }
  if(response.status===503&&operation==="save"&&applicationId==="gridcraft"&&options.chatId){
   const problem:unknown=await response.clone().json().catch(()=>null);ready()
   if(problem&&typeof problem==="object"&&"reason" in problem&&problem.reason==="busy")throw new NativeSaveError("busy")
  }
  // The engine is still being prepared after a start or an install: nothing was judged or stored.
  // A wait, not a refusal: the save pipeline sends the same capture again after Retry-After.
  if(response.status===503&&await refusalCode(response)==="craft_engine_preparing"){
   const after=Number(response.headers.get("Retry-After"))
   throw new NativeSaveError("preparing",undefined,Number.isFinite(after)&&after>0?Math.min(after,300)*1000:undefined)
  }
  if(response.status===507&&await refusalCode(response)==="storage_headroom")throw new NativeSaveError("storage_headroom")
  if(response.status===413){
   // The server says "quota" for a full version history; any other 413 (the body cap, a proxy in
   // front of the server) means the document itself is too large to send, which is not a quota.
   let detail="",code="";try{const body:unknown=await response.clone().json();if(body&&typeof body==="object"&&typeof (body as {code?:unknown}).code==="string")code=(body as {code:string}).code;if(typeof body==="object"&&body!==null&&typeof (body as {detail?:unknown}).detail==="string")detail=(body as {detail:string}).detail;else if(typeof body==="object"&&body!==null&&typeof (body as {error?:unknown}).error==="string")detail=(body as {error:string}).error}catch{/* a proxy page */}
   throw new NativeSaveError(code==="quota"||/quota/i.test(detail)?"quota":"too_large")
  }
  // A refused bearer or write is insufficient evidence to erase readable data.
  // Only the independently authenticated lifecycle's explicit read loss purges.
  if(response.status===401||response.status===403)throw new NativeSaveError("write_revoked")
  if(!response.ok)throw new Error("native_snapshot_unconfirmed")
  const value:unknown=request.format?await readCraftResponse(response):await response.json();ready();return value
 }
 const continued=options.previous&&lastAdmissions.get(options.previous)
 // What the server named each snapshot. Kept with this admission: another session or person starts without any.
 const tags=new WeakMap<NativeDocumentSnapshot,string>()
 /** `held`: the tag of what is on screen. Null: the server confirmed it, which is only asked with a tag. */
 async function readDocument(signal:AbortSignal,held?:string):Promise<NativeDocumentSnapshot|null>{
  ready()
  let sent=0
  const read=()=>{sent=Date.now();return send(`${base}document?${query}`,{method:"GET",cache:"no-store",signal,headers:{"X-Craft-Session":token!,Accept:WORKBOOK_MEDIA,...(held?{"If-None-Match":held}:{})}})}
  let response=await read().catch(error=>{
   if(signal.aborted||!(error instanceof TypeError))throw error
   throw new NativeMetadataTransportError("native_document_transport")
  })
  ready()
  if(applicationId==="gridcraft"&&response.status===409){
   const reason=await response.json().catch(()=>null)
   if(reason?.code==="legacy_workbook"){
    ready()
    const result=await send(`${base}document/migrate-workbook?${query}`,{method:"POST",cache:"no-store",signal,headers:{"X-Craft-Session":token!}})
    ready()
    if(!result.ok){
     const refused=await result.json().catch(()=>null)
     throw new LegacyWorkbookError(typeof refused?.code==="string"?refused.code:result.status===403?"legacy_workbook_needs_editor":undefined)
    }
    response=await read()
    ready()
   }
  }
  if(applicationId==="wordcraft"&&response.status===503){
   const reason=await response.json().catch(()=>null)
   if(reason?.code==="word_profile_unavailable")throw new WordProfileUnavailableError()
  }
  if(held&&response.status===304){confirm(sent);return null}
  // The admission stays valid: 403 here means no private read, not read loss.
  if(response.status===403)throw new Error("native_private_read_refused")
  if(!response.ok)throw new Error("native_document_unavailable")
  const value:unknown=await readCraftResponse(response);ready();confirm(sent)
  if(!value||typeof value!=="object")throw new Error("invalid_native_document")
  const v=value as Record<string,unknown>,q=v.quota as Record<string,unknown>|undefined
  if(!validNativeVersion(v.version)||v.version==="0"||v.applicationId!==applicationId||typeof v.enginePin!=="string"||!/^[a-f0-9]{64}$/.test(v.enginePin)||typeof v.editorBundle!=="string"||!/^[a-f0-9]{64}$/.test(v.editorBundle)||typeof v.editorURL!=="string"||!v.editorURL.endsWith(`/b/${v.editorBundle}/index.html`)||!q||!validNativeVersion(q.usedBytes)||!validNativeVersion(q.limitBytes)||q.limitBytes==="0"||typeof q.warning!=="boolean"||typeof q.retention!=="string")throw new Error("invalid_native_document")
  const fileApp=isCraftFileApp(applicationId)
  if(v.format!==undefined&&(fileApp?!craftApp(applicationId)!.files.some(k=>k.extension===v.format):applicationId!=="gridcraft"||v.format!=="xlsx"&&v.format!=="xlsm"))throw new Error("invalid_native_document")
  let bytes:Uint8Array
  try {bytes=documentBytes(v)}catch{throw new Error("invalid_native_document")}
  if(fileApp?!craftFileKind(craftApp(applicationId)!,bytes):v.format!==undefined&&(bytes[0]!==0x50||bytes[1]!==0x4b))throw new Error("invalid_native_document")
  const importDropped=applicationId==="wordcraft"?wordDroppedList(v.importDropped):[]
  const snapshot:NativeDocumentSnapshot={version:v.version,bytes,...(importDropped.length?{importDropped}:{}),...(fileApp&&typeof v.format==="string"?{fileFormat:v.format}:{}),...(v.legacySource===true?{legacySource:true}:{}),...(v.format==="xlsx"||v.format==="xlsm"?{format:v.format}:{}),applicationId:applicationId!,enginePin:v.enginePin,...(engineBuildToken(v.engineBuild)?{engineBuild:v.engineBuild}:{}),editorBundle:v.editorBundle,editorURL:v.editorURL,quota:{usedBytes:q.usedBytes,limitBytes:q.limitBytes,warning:q.warning,retention:q.retention,...(q.level==="none"||q.level==="near"||q.level==="critical"||q.level==="full"?{level:q.level}:{})}}
  const tag=response.headers.get("ETag");if(tag)tags.set(snapshot,tag)
  return snapshot
 }
 const client:NativeDocumentClient={
  open(signal){
   if(!active)return Promise.reject(new Error("native_client_unavailable"))
   if(!opening)opening=(async()=>{
    await freshCookie(signal)
    if(!active||signal.aborted)throw new Error('native_client_unavailable')
    const sent=Date.now()
    const response=await send(`${base}sessions?${query}`,{method:"POST",cache:"no-store",signal,headers:{"Content-Type":"application/json",...(continued?{"X-Craft-Session":continued}:{})},body:options.chatId ? JSON.stringify({chat_id:options.chatId}) : "{}"})
    if(!active||!response.ok)throw new Error("native_session_unavailable")
    const value:unknown=await response.json()
    if(!active||!value||typeof value!=="object")throw new Error("invalid_native_session")
    const v=value as Record<string,unknown>
    if(typeof v.session_token!=="string"||!/^[a-f0-9]{64}$/.test(v.session_token)||!identifier(v.session_id)||v.page_id!==options.pageId||!isCraftApp(v.application_id))throw new Error("invalid_native_session")
    token=v.session_token;sessionId=v.session_id;applicationId=v.application_id
    lastAdmissions.set(client,token);confirm(sent)
    realtime=Boolean(options.chatId)&&v.realtime_sheet===true&&applicationId==="gridcraft"
    const generation=validNativeVersion(v.generation)&&v.generation!=="0"?v.generation:undefined
    return {sessionId,applicationId,...(realtime?{realtime:{canWrite:v.can_write===true&&Boolean(generation),generation,...(sheetReadOnlyReason(v.read_only_reason)?{readOnlyReason:v.read_only_reason}:{})}}:{})}
   })()
   return opening
  },
  async sheetAction(generation,signal,request){
   ready()
   if(applicationId!=='gridcraft'||!validNativeVersion(generation))throw Error('invalid_sheet_action')
   const lookup=typeof request==='string'?'&attemptId='+encodeURIComponent(request):''
   const write=typeof request==='object'
   const response=await send(`${base}document/action?${query}${lookup}`,{
    method:write?'POST':'GET',cache:'no-store',signal,
    headers:{'Content-Type':'application/json','X-Craft-Session':token!,'X-Craft-Generation':generation},
    ...(write?{body:JSON.stringify({...request,sessionId})}:{}),
   })
   ready();return response
  },
  async undo(operationId,generation,signal){
   ready()
   if(typeof operationId!=='string'||!/^[A-Za-z0-9_.:-]{1,128}$/.test(operationId)||!validNativeVersion(generation))throw new Error('native_undo_invalid')
   const response=await send(`${base}document/undo?${query}`,{method:'POST',cache:'no-store',signal,headers:{'Content-Type':'application/json','X-Craft-Session':token!,'X-Craft-Generation':generation},body:JSON.stringify({operation_id:operationId})})
   ready();return response
  },
  async share(request,signal){
   ready()
   if(!request||Object.keys(request).length!==8||request.workspaceId!==options.workspaceId||request.pageId!==options.pageId||request.applicationId!==applicationId||request.sessionId!==sessionId||!/^[a-f0-9]{64}$/.test(request.enginePin)||![request.generation,request.baseVersion,request.targetVersion].every(v=>validNativeVersion(v)&&v!=='0'))throw new Error('invalid_native_share_binding')
   const response=await send(`${base}document/share?${query}`,{method:'POST',cache:'no-store',signal,headers:{'Content-Type':'application/json','X-Craft-Session':token!},body:JSON.stringify({...request})})
   ready()
   const refused=await sheetShareRefusedFrom(response);ready();if(refused)throw refused
   if(response.status===409)throw new NativeSaveError('conflict')
   if(response.status===401||response.status===403)throw new NativeSaveError('write_revoked')
   if(!response.ok)throw new Error('native_share_unconfirmed')
   const value:unknown=await response.json();ready()
   if(!value||typeof value!=='object'||Array.isArray(value))throw new Error('native_share_unconfirmed')
   const v=value as Record<string,unknown>
   if(Object.keys(v).length!==4||v.version!==request.targetVersion||v.durability!=='node'||v.issuedBy!=='crewship'||v.phase!=='shared')throw new Error('native_share_unconfirmed')
   return v as unknown as NativeShareReceipt
  },
  async calculation(signal){
   ready();const response=await send(`${base}document/calculation?${query}`,{method:"GET",cache:"no-store",signal,headers:{"X-Craft-Session":token!}})
   ready();if(!response.ok)throw new Error("sheet_calculation_unavailable")
   const value:unknown=await response.json();ready();return parseSheetCalculation(value)
  },
  async decideCalculation(action,version,signal){
   ready();const response=await send(`${base}document/calculation?${query}`,{method:"POST",cache:"no-store",signal,headers:{"Content-Type":"application/json","X-Craft-Session":token!},body:JSON.stringify({action,version})})
   ready();if(!response.ok)throw new Error("sheet_calculation_refused")
   const value:unknown=await response.json();ready();return parseSheetCalculation(value)
  },
  async lease(signal){
   ready();const sent=Date.now(),response=await send(`${base}lease?${query}`,{method:"GET",cache:"no-store",signal,headers:{"X-Craft-Session":token!}})
   ready();if(!response.ok)throw new Error("native_lease_unavailable")
   const value:unknown=await response.json();ready();confirm(sent);return value
  },
  async leaseAction(action,body,signal){
   ready()
   if(!["acquire","renew","release","request-handoff","handoff"].includes(action)||!body||Object.keys(body).some(key=>key!=="generation"&&key!=="request_id"&&key!=="purpose"&&key!=="agent_answer")||body.agent_answer!==undefined&&action!=="renew"||body.purpose!==undefined&&(action!=="acquire"||body.purpose!=="restore")||(action==="renew"||action==="release"||action==="handoff")&&(!validNativeVersion(body.generation)||body.generation==="0")||action==="handoff"&&!identifier(body.request_id))throw new Error("invalid_native_lease_action")
   const response=await send(`${base}lease/${action}?${query}`,{method:"POST",cache:"no-store",signal,headers:{"Content-Type":"application/json","X-Craft-Session":token!},body:JSON.stringify({...body})})
   ready()
   // The administrator turned the application off or it is draining (#5381).
   const off=await nativeAppOffFrom(response,applicationId);ready();if(off)throw off
   const uncalculated=await sheetNotCalculatedFrom(response);ready();if(uncalculated)throw uncalculated
   if(response.status===409)throw new NativeSaveError("conflict")
   if(response.status===401||response.status===403)throw new NativeSaveError("write_revoked")
   // An intermediary may have lost the upstream reply after the commit.
   // Preserve explicit application refusals above, including a draining app.
   if((action==="release"||action==="handoff")&&[502,503,504].includes(response.status))throw new TypeError("native_lease_unconfirmed")
   if(!response.ok)throw new Error("native_lease_unconfirmed")
   const value:unknown=await response.json();ready();return value
  },
  async reauthorize(signal){
   ready();if(reauthorizing)return reauthorizing
   const controller=new AbortController(),originalSignal=signal
   reauthorizeAbort=controller
   const abort=()=>controller.abort(originalSignal.reason)
   originalSignal.addEventListener('abort',abort,{once:true});if(originalSignal.aborted)abort()
   signal=controller.signal
   // No answer counts as a failed attempt: a stalled request must not hide a revocation.
   const deadline=setTimeout(()=>controller.abort(new NativeMetadataTransportError('native_reauthorization_deadline')),NATIVE_REAUTHORIZE_DEADLINE_MS)
   const operation=(async()=>{
   ready();await freshCookie(signal);ready()
   let response:Response
   const sent=Date.now()
   try{response=await send(`${base}sessions/reauthorize?${query}`,{method:"POST",cache:"no-store",signal,headers:{"Content-Type":"application/json","X-Craft-Session":token!},body:"{}"})}
   catch(error){if(signal.aborted||error instanceof SessionChangedError)throw error;throw new NativeMetadataTransportError("native_session_unavailable")}
   ready()
   if([408,429,500,502,503,504].includes(response.status))throw new NativeMetadataTransportError("native_session_unavailable")
   if(!response.ok)throw new Error("native_session_unavailable")
   const value:unknown=await response.json();ready()
   if(!value||typeof value!=="object"||typeof (value as Record<string,unknown>).renewed!=="boolean")throw new Error("invalid_native_session")
   const renewed=(value as {renewed:boolean}).renewed
   confirm(sent)
   if(renewed){
    // The HTTP middleware correctly retains the old request's JWT horizon.
    // Replace ONLY that GET after fresh same-identity admission renewal.
    rotation++;if(!eventRecovering)eventAbort?.abort(rotationReason)
   }
   return renewed

   })()
   // close() also settles a coalesced recovery while credential refresh is
   // pending. Its late continuation still checks active/signal before I/O.
   const pending=new Promise<boolean>((resolve,reject)=>{
    const stopped=()=>reject(signal.reason??new Error('native_client_unavailable'))
    signal.addEventListener('abort',stopped,{once:true})
    operation.then(resolve,reject).finally(()=>signal.removeEventListener('abort',stopped))
    if(signal.aborted)stopped()
   })
   reauthorizing=pending
   try{return await pending}finally{
    clearTimeout(deadline)
    originalSignal.removeEventListener('abort',abort)
    if(reauthorizing===pending)reauthorizing=undefined
    if(reauthorizeAbort===controller)reauthorizeAbort=undefined
   }
  },
  async events(signal,onEvent){
   ready()
   if(eventRunning)throw new Error('native_stream_already_active')
   eventRunning=true
   let reconnecting=false,transportRecovery=false,retries=0,networkRetries=0
   try{
    while(active&&!signal.aborted){
     const controller=new AbortController(),startedRotation=rotation
     eventAbort=controller
     let verifiedLease=false,streamStarted:number|undefined
     const abort=()=>controller.abort(signal.reason)
     signal.addEventListener('abort',abort,{once:true});if(signal.aborted)abort()
     try{
      let response:Response
      const sent=Date.now()
      try{response=await send(`${base}events?${query}`,{method:'GET',cache:'no-store',signal:controller.signal,headers:{Accept:'text/event-stream','X-Craft-Session':token!}})}
      catch(error){if(controller.signal.aborted||error instanceof SessionChangedError)throw error;throw new NativeMetadataTransportError('native_stream_unavailable')}
      ready();if(controller.signal.aborted)throw controller.signal.reason
      // A reset may leave the old server stream alive for several seconds.
      // Network recovery uses its shared exponential budget; planned credential
      // rotation keeps the short bounded handoff grace.
      if(response.status===409&&reconnecting){
       await response.body?.cancel().catch(()=>{})
       if(transportRecovery)throw new NativeMetadataTransportError('native_stream_unavailable')
       if(retries<8){retries++;await reconnectPause(controller.signal);continue}
      }
      if([408,429,500,502,503,504].includes(response.status)){await response.body?.cancel().catch(()=>{});throw new NativeMetadataTransportError('native_stream_unavailable')}
      if(!response.ok||!response.headers.get('Content-Type')?.startsWith('text/event-stream')||!response.body)throw new Error('native_stream_unavailable')
      retries=0;reconnecting=false;transportRecovery=false;streamStarted=Date.now()
      const reader=response.body.getReader(),decoder=new TextDecoder('utf-8',{fatal:true});let buffer=''
      try{
       while(true){
        const {done,value}=await reader.read().catch(error=>{if(controller.signal.aborted)throw error;throw new NativeMetadataTransportError('native_stream_disconnected')});ready();if(controller.signal.aborted)throw controller.signal.reason
        if(value&&value.byteLength>65536)throw new Error('invalid_native_stream')
        buffer+=(done?decoder.decode():decoder.decode(value,{stream:true}));buffer=buffer.replace(/\r\n/g,'\n')
        if(buffer.length>65536)throw new Error('invalid_native_stream')
        let boundary:number
        while((boundary=buffer.indexOf('\n\n'))>=0){
         const block=buffer.slice(0,boundary);buffer=buffer.slice(boundary+2)
         if(!block||block.startsWith(':'))continue
         heard++
         let event='',data=''
         for(const line of block.split('\n')){
          if(line.startsWith(':'))continue
          if(line.startsWith('event: ')&&!event)event=line.slice(7)
          else if(line.startsWith('data: ')&&!data)data=line.slice(6)
          else throw new Error('invalid_native_stream')
         }
         if(event!=='lease'&&event!=='document_version'&&event!=='session_retired'&&event!=='agent_version'&&event!=='agent_waiting_for_lease'&&!(realtime&&(event==='sheet_agent_presence'||event==='sheet_agent_presence_snapshot')))throw new Error('invalid_native_stream')
         const v:unknown=JSON.parse(data)
         if(!v||typeof v!=='object'||Array.isArray(v))throw new Error('invalid_native_stream')
         const record=v as Record<string,unknown>
         if(event==='session_retired'&&(record.delivery!=='stopped'||!['purge','retain'].includes(String(record.draft))||typeof record.reason!=='string'))throw new Error('invalid_native_stream')
         if(event==='document_version'){
          if(!validNativeVersion(record.version)||record.version==="0"||Object.keys(record).length!==1)throw new Error('invalid_native_stream')
          ready()
          publishAgentVersion({pageId:options.pageId,version:record.version})
          continue
         }
         // Craft agent events go to the page's editor buses (craft-agent-tools.ts) as well.
         if(event==='agent_version'||event==='agent_waiting_for_lease'){ready();routeCraftAgentStreamEvent(options.pageId,event,record);onEvent(event,record);continue}
         ready();if(event==='lease'||event==='sheet_agent_presence_snapshot'){verifiedLease=true;confirm(sent)}onEvent(event as NativeDocumentEvent,record)
         if(event==='session_retired')return
        }
        if(done){if(buffer.trim())throw new Error('invalid_native_stream');throw new NativeMetadataTransportError('native_stream_disconnected')}
       }
      }finally{if(realtime&&active&&!signal.aborted)onEvent('presence_disconnected',{});await reader.cancel().catch(()=>{});reader.releaseLock()}
     }catch(error){
      const aborted=error===rotationReason||typeof error==='object'&&error!==null&&'name'in error&&error.name==='AbortError'
      if(active&&!signal.aborted&&controller.signal.reason===rotationReason&&rotation!==startedRotation&&aborted){reconnecting=true;retries=0;continue}
      if(!(error instanceof NativeMetadataTransportError)||!active||signal.aborted||controller.signal.aborted)throw error
      // Recover only metadata for this exact admission. A lost save response
      // never reaches this path, and no acquire/session creation is replayed.
      // A valid initial lease alone is not evidence of a stable connection:
      // short-lived streams must not reset the retry budget indefinitely.
      if(verifiedLease&&streamStarted!==undefined&&Date.now()-streamStarted>=5000)networkRetries=0
      eventRecovering=true
      let authorized=false
      while(!authorized){
       if(networkRetries>=8)throw new NativeMetadataTransportError('native_stream_unavailable')
       await reconnectPause(controller.signal,Math.min(100*2**networkRetries++,5000))
       ready()
       // The response is already cancelled; eventRecovering suppresses only
       // rotation aborts. close() must still cancel this authorization fetch.
       try{await client.reauthorize(controller.signal);ready();if(controller.signal.aborted)throw controller.signal.reason;authorized=true}
       catch(renewalError){if(!(renewalError instanceof NativeMetadataTransportError)||!active||signal.aborted||controller.signal.aborted)throw renewalError}
      }
      reconnecting=true;transportRecovery=true;retries=0
     }finally{eventRecovering=false;signal.removeEventListener('abort',abort);if(eventAbort===controller)eventAbort=undefined}
    }
    ready();throw new Error('native_stream_aborted')
   }finally{eventRunning=false}
  },
  async read(signal){return (await readDocument(signal))!},
  async readChanged(shown,signal){return readDocument(signal,tags.get(shown))},
  async originalWorkbook(signal){
   ready()
   const response=await send(`${base}document/original-workbook?${query}`,{method:"GET",cache:"no-store",signal,headers:{"X-Craft-Session":token!}})
   ready()
   if(!response.ok||!response.headers.get("content-disposition")?.startsWith("attachment"))throw new Error("original_workbook_unavailable")
   const bytes=new Uint8Array(await response.arrayBuffer())
   ready()
   if(!bytes.length||bytes.length>32*1024*1024)throw new Error("invalid_original_workbook")
   return bytes
  },
  async proposals(signal){
   ready();const response=await send(`${base}proposals?${query}`,{method:'GET',cache:'no-store',signal,headers:{'X-Craft-Session':token!}})
   ready();if(!response.ok)throw new Error('native_proposals_unavailable')
   const value=await response.json() as {proposals?:unknown};ready()
   if(!value||!Array.isArray(value.proposals))throw new Error('native_proposals_unavailable')
   return value.proposals.map(nativeProposal).filter((p):p is NativeProposal=>p!==null)
  },
  async proposalBytes(id,signal){
   ready();if(!PROPOSAL_ID.test(id))throw new Error('invalid_native_proposal')
   const headers:Record<string,string>={'X-Craft-Session':token!}
   if(applicationId==="gridcraft")headers.Accept=WORKBOOK_MEDIA
   const response=await send(`${base}proposals/${id}?${query}`,{method:'GET',cache:'no-store',signal,headers})
   ready();if(!response.ok)throw new Error('native_proposal_unavailable')
   const value=await readCraftResponse(response) as Record<string,unknown>;ready()
   if(nativeProposal(value?.proposal)?.id!==id||typeof value.engine_pin!=="string"||!/^[a-f0-9]{64}$/.test(value.engine_pin)
    ||typeof value.content_hash!=="string"||!/^sha256:[a-f0-9]{64}$/.test(value.content_hash))throw new Error("invalid_native_proposal")
   // Only the workbook frame carries a format. Legacy JSON keeps the native byte limit.
   const framed=value.bytes instanceof Uint8Array
   if(framed?(applicationId!=="gridcraft"||value.applicationId!==applicationId||(value.format!=="xlsx"&&value.format!=="xlsm"))
    :value.applicationId!==undefined||value.format!==undefined)throw new Error("invalid_native_proposal")
   const bytes=documentBytes(value,true)
   const digest=new Uint8Array(await crypto.subtle.digest("SHA-256",bytes));ready()
   if("sha256:"+Array.from(digest,b=>b.toString(16).padStart(2,"0")).join("")!==value.content_hash)throw new Error("invalid_native_proposal")
   return bytes
  },
  async decideProposal(id,decision,generation,signal){
   ready()
   if(!PROPOSAL_ID.test(id)||decision==='accept'&&(!validNativeVersion(generation)||generation==='0'))throw new Error('invalid_native_proposal')
   const body=decision==='accept'?{sessionId,generation}:{}
   const response=await send(`${base}proposals/${id}/${decision}?${query}`,{method:'POST',cache:'no-store',signal,headers:{'Content-Type':'application/json','X-Craft-Session':token!},body:JSON.stringify(body)})
   ready()
   const value=await response.json().catch(()=>null) as Record<string,unknown>|null;ready()
   const proposal=nativeProposal(value&&'proposal' in value?value.proposal:value)
   if(response.status===409&&proposal?.state==='stale')return proposal
   if(response.status===409)throw new NativeSaveError('conflict')
   if(response.status===401||response.status===403)throw new NativeSaveError('write_revoked')
   if(!response.ok||!proposal)throw new Error('native_proposal_unconfirmed')
   return proposal
  },
  async versions(signal){
   ready();const response=await send(`${base}document/versions?${query}`,{method:'GET',cache:'no-store',signal,headers:{'X-Craft-Session':token!}})
   ready();if(await nativeHistoryOff(response)){ready();return NATIVE_HISTORY_OFF}
   if(!response.ok)throw new Error('native_versions_unavailable')
   const list=parseNativeVersionList(await response.json());ready()
   if(!list)throw new Error('invalid_native_versions')
   return list
  },
  async version(version,signal){
   ready();if(!validNativeVersion(version)||version==='0')throw new Error('invalid_native_version')
   const response=await send(`${base}document/versions/${version}?${query}`,{method:'GET',cache:'no-store',signal,headers:{'X-Craft-Session':token!,Accept:WORKBOOK_MEDIA}})
   ready();if(!response.ok)throw new Error('native_version_unavailable')
   const document=parseNativeVersionDocument(await readCraftResponse(response),version);ready()
   if(!document)throw new Error('invalid_native_version')
   return document
  },
  async exportXlsx(signal,version){
   ready()
   if(version!==undefined&&!EXPORT_VERSION.test(version))throw new NativeExportError("bad_version")
   const q=version===undefined?query:`${query}&${new URLSearchParams({version})}`
   const response=await send(`${base}document/export.xlsx?${q}`,{method:"GET",cache:"no-store",signal,headers:{"X-Craft-Session":token!}})
   ready()
   if(!response.ok){
    const reason=EXPORT_STATUS[response.status]??"failed"
    const retry=Number(response.headers.get("Retry-After"))
    throw new NativeExportError(reason,reason==="busy"&&Number.isSafeInteger(retry)&&retry>0?retry:undefined)
   }
   const exported=response.headers.get("X-Craft-Version")??""
   if(!EXPORT_VERSION.test(exported))throw new NativeExportError("failed")
   const blob=await response.blob();ready()
   const calculated=response.headers.get("X-Craft-Calculation")
   return {blob,filename:nativeExportFilename(response.headers.get("Content-Disposition")),version:exported,...(calculated&&calculated!=="current"?{uncalculated:true}:{})}
  },
  async restore(request,signal){
   ready()
   if(!request||Object.keys(request).length!==8||request.workspaceId!==options.workspaceId||request.pageId!==options.pageId||request.applicationId!==applicationId||request.sessionId!==sessionId||!/^[a-f0-9]{64}$/.test(request.enginePin)||![request.generation,request.baseVersion,request.targetVersion].every(v=>validNativeVersion(v)&&v!=='0'))throw new Error('invalid_native_restore_binding')
   const response=await send(`${base}document/restore?${query}`,{method:'POST',cache:'no-store',signal,headers:{'Content-Type':'application/json','X-Craft-Session':token!},body:JSON.stringify({...request})})
   ready()
   const uncalculated=await sheetNotCalculatedFrom(response);ready();if(uncalculated)throw uncalculated
   if(response.status===409)throw new NativeSaveError('conflict')
   if(response.status===401||response.status===403)throw new NativeSaveError('write_revoked')
   if(!response.ok)throw new Error('native_restore_unconfirmed')
   const receipt=parseNativeRestoreReceipt(await response.json());ready()
   if(!receipt||BigInt(receipt.version)!==BigInt(request.baseVersion)+1n)throw new Error('native_restore_unconfirmed')
   return receipt
  },
  save:(request,signal,progress)=>mutate("save",request,signal,progress),
  reconcile:(request,signal)=>mutate("reconcile",request,signal),
  releaseOnExit(generation){
   if(!active||!token||!validNativeVersion(generation)||generation==="0")return false
   try{void send(`${base}lease/release?${query}`,{method:"POST",cache:"no-store",keepalive:true,headers:{"Content-Type":"application/json","X-Craft-Session":token},body:JSON.stringify({generation})}).catch(()=>undefined)}catch{return false}
   return true
  },
  endOnExit(){
   if(!active||!token)return false
   try{void send(`${base}sessions/end?${query}`,{method:"POST",cache:"no-store",keepalive:true,headers:{"X-Craft-Session":token}}).catch(()=>undefined)}catch{return false}
   return true
  },
  confirmedAt:()=>confirmed,
  heard:()=>heard,
  close(){active=false;const reason=new Error('native_client_unavailable');eventAbort?.abort(reason);reauthorizeAbort?.abort(reason);token=undefined;sessionId=undefined;applicationId=undefined},
 }
 // Until this one is admitted, the editor is still known by the admission before it.
 if(continued)lastAdmissions.set(client,continued)
 return client
}
