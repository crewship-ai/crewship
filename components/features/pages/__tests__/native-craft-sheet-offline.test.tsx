// A Sheet draft kept during a network outage and opened
// again in a new editor (back online, or Restore) is saved with the cells it changed, over a newer version
// counted from its own version; D12: offline, the draft is written to this browser at once, and the bar says
// "kept in this browser" only once it is. The real document client runs against a scripted server; the
// journal, its read-only peek and the Sheet editor port are scripted.
import {webcrypto} from 'node:crypto'
import {act,cleanup,fireEvent,render,screen} from '@testing-library/react'
import {afterEach,beforeEach,describe,expect,it,vi,type Mock} from 'vitest'
import type {NativeDraft,NativeDraftJournal,NativeRecovery} from '@/lib/mooring/native-draft'
import type {NativeEditorPortOptions} from '@/lib/mooring/native-editor-port'
import {useState} from 'react'
import {ArtifactFrame,craftFrameStatus,NO_FRAME_CAPABILITIES} from '@/components/features/artifacts-library/frame'
import {NativeCraftEditorHost,type NativeCraftHostStatus} from '../native-craft-editor-host'
import {DocumentLeaveGuard} from '../document-leave-guard'
import {navigationAllowed} from '@/hooks/use-navigation-guard'

/** What each save sent: its base, the X-Craft-Touched list and X-Craft-Touched-Base. */
let sent:Array<{base:string;touched:unknown;touchedBase:string|null}>=[]
type Route='sessions'|'reauthorize'|'lease'|'document'|'save'|'reconcile'|'sheet-offer'|'action-result'|'calculation'|'events'|'action'|'draft-key'|'proposals'|'other'
const m=vi.hoisted(()=>({server:undefined as unknown as (input:string,init:RequestInit)=>Promise<Response>,port:vi.fn(),journal:vi.fn(),capture:vi.fn(),purge:vi.fn(),peek:vi.fn(),confirmNewer:vi.fn(),confirmLeave:vi.fn()}))
vi.mock('@/lib/api-fetch',()=>({apiFetch:(input:string,init:RequestInit)=>m.server(input,init),tryRefresh:async()=>'ok',AUTH_EVENT:'unit-native-auth-retired'}))
vi.mock('@/lib/server-base',async()=>({...await vi.importActual('@/lib/server-base'),getAuthMode:()=>'bearer'}))
vi.mock('@/lib/mooring/native-editor-port',async()=>({
 ...await vi.importActual<typeof import('@/lib/mooring/native-editor-port')>('@/lib/mooring/native-editor-port'),
 createNativeEditorPort:()=>{throw Error('a workbook file never opens through the native JSON port')},
}))
vi.mock('@/lib/mooring/gridcraft-native-port',()=>({createGridcraftNativePort:m.port}))
vi.mock('@/lib/mooring/native-draft',async()=>({...await vi.importActual('@/lib/mooring/native-draft'),openNativeDraftJournal:m.journal,peekNativeRecovery:m.peek}))
vi.mock('@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet',async()=>({...await vi.importActual('@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet'),confirmRestoreOverNewer:m.confirmNewer,confirmLeaveUnsavedSheet:m.confirmLeave}))
vi.mock('@/lib/artifact-drafts',async()=>({...await vi.importActual('@/lib/artifact-drafts'),captureLocalDraftPage:m.capture,purgeLocalDraftPage:m.purge}))
vi.mock('../native-craft-agent-start',()=>({NativeCraftAgentStart:()=>null}))
vi.mock('../native-craft-agent-task-status',()=>({NativeCraftAgentTaskStatus:()=>null}))
vi.mock('../native-craft-version-history',()=>({NativeCraftVersionHistory:()=>null}))
vi.mock('../workbook-editor-host',()=>({editorFrameSupported:()=>true,createEditorFrame:(doc:Document,src:string,onLoad:()=>void)=>{const f=doc.createElement('iframe');f.srcdoc='';f.src=src;queueMicrotask(onLoad);return f}}))

const holder={actor_id:'user:human',display_name:'Pavel',kind:'human'}
let leaseDurationMs=15_000,docVersion='1'
const mineLease=()=>({can_edit:true,holder,mine:true,generation:'7',can_write:true,acquired_at:new Date().toISOString(),expires_at:new Date(Date.now()+leaseDurationMs).toISOString(),handoff_requested_by:[]})
const vacant=()=>({can_edit:true,holder:null,mine:false,generation:null,can_write:false,acquired_at:null,expires_at:null,handoff_requested_by:[]})
/** What the lease route answers; a take-over always answers ours. */
let leaseNow:()=>unknown=mineLease
const lease=mineLease
const bundle='b'.repeat(64)
const workbook=new Uint8Array([0x50,0x4b,3,4,1,2,3])
const bytes=btoa(String.fromCharCode(...workbook))
const json=(value:unknown,status=200)=>new Response(JSON.stringify(value),{status})
const encoder=new TextEncoder()
function route(url:string,method='GET'):Route{
 if(url.includes('/draft-key'))return 'draft-key'
 if(url.includes('sessions/reauthorize'))return 'reauthorize'
 if(url.includes('craft/sessions'))return 'sessions'
 if(url.includes('craft/lease/'))return 'action'
 if(url.includes('craft/lease'))return 'lease'
 if(url.includes('craft/events'))return 'events'
 if(url.includes('craft/proposals'))return 'proposals'
 if(url.includes('craft/document/calculation'))return 'calculation'
 if(method==='GET'&&url.includes('craft/document/action?'))return new URL(url,'https://test.invalid').searchParams.has('attemptId')?'action-result':'sheet-offer'
 if(method==='POST'&&url.includes('craft/document/reconcile'))return 'reconcile'
 if(url.includes('craft/document/')&&['POST','PUT','DELETE'].includes(method))return 'save'
 if(url.includes('craft/document'))return 'document'
 return 'other'
}
/** One scripted server. `reachable` is the browser's network, `state` the server's truth. */
function scriptedServer(){
 const s={
  reachable:true,
  loseReply:false,
  holdReply:undefined as Promise<void>|undefined,
  accepted:[] as Uint8Array[],
  receipts:new Map<string,unknown>(),
  recoveredReplies:0,
  state:'readable' as 'readable'|'read-lost'|'comment-only'|'signed-out'|'reader',
  proofDelay:0,
  stall:new Set<Route>(),
  calls:[] as Route[],
  stream:undefined as ReadableStreamDefaultController<Uint8Array>|undefined,
  probes:[] as AbortSignal[],
  retiredPush:0,
  push(event:string,value:unknown){s.stream!.enqueue(encoder.encode(`event: ${event}\ndata: ${JSON.stringify(value)}\n\n`))},
  dropStream(){s.stream?.error(TypeError('network down'));s.stream=undefined},
  count(name:Route){return s.calls.filter(call=>call===name).length},
 }
 m.server=async(input,init)=>{
  // Count attempts before a network failure can throw.
  const name=route(String(input),init.method);s.calls.push(name)
  if(name==='draft-key'&&init.signal)s.probes.push(init.signal)
  if(!s.reachable)throw TypeError('Failed to fetch')
  // The server decides when the request arrives; a delay only holds the answer.
  const state=s.state
  if(s.stall.has(name))return new Promise<Response>((_,reject)=>init.signal?.addEventListener('abort',()=>reject(init.signal!.reason),{once:true}))
  if(name==='draft-key'){
   if(s.proofDelay)await new Promise(resolve=>setTimeout(resolve,s.proofDelay))
   // The real route: draft-key asks canonical Page read, which Comment passes.
   if(state==='comment-only')return json({readable:true})
   if(state==='signed-out')return json({error:'fresh human authentication required'},401)
   if(state==='read-lost')return json({error:'current Page read access is required',code:'draft_read_revoked'},403)
   return json({readable:true})
  }
  if(s.state==='signed-out')return json({error:'authentication required'},401)
  if(s.state==='read-lost'||s.state==='comment-only')return json({error:'native Craft access denied'},403)
  // Read: admitted, and refused the latest content. The shared version is elsewhere.
  if(s.state==='reader'&&name==='document')return json({error:'latest content refused'},403)
  switch(name){
   case 'sessions':return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p'},201)
   case 'reauthorize':return json({renewed:false})
   case 'lease':return json(leaseNow())
   case 'action-result':return json({error:'absent'},410)
   case 'sheet-offer':return json({})
   case 'action':return json(lease())
   // Nothing sent while offline reached this server: asked about, such an attempt is absent.
   case 'reconcile':{
    const {attemptId}=JSON.parse(String(init.body))
    if(!s.receipts.has(attemptId))return json({error:'absent'},410)
    if(s.holdReply)await s.holdReply
    s.recoveredReplies++
    return json(s.receipts.get(attemptId))
   }
   case 'save':{const headers=new Headers(init.headers)
    const request=JSON.parse(Buffer.from(headers.get('X-Craft-Metadata')!,'base64url').toString('utf8'))
    const touched=headers.get('X-Craft-Touched')
    sent.push({base:request.baseVersion,touched:touched===null||touched==='unknown'?touched:JSON.parse(touched),touchedBase:headers.get('X-Craft-Touched-Base')})
    s.accepted.push(new Uint8Array(init.body as Uint8Array))
    const receipt={...request,bytes:undefined,version:String(BigInt(request.baseVersion)+1n),candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'}
    s.receipts.set(request.attemptId,receipt)
    if(s.loseReply){s.loseReply=false;throw TypeError('Response lost after commit')}
    return json(receipt)
   }
   case 'calculation':return json({state:'current',version:docVersion,canEdit:true})
   case 'proposals':return json({proposals:[]})
   case 'document':return json({version:docVersion,bytes,applicationId:'gridcraft',format:'xlsx',fileName:'Plan.xlsx',size:String(workbook.length),enginePin:'a'.repeat(64),editorBundle:bundle,editorURL:`https://editor.example/b/${bundle}/index.html`,quota:{usedBytes:'1',limitBytes:'100',warning:false,retention:'all'}})
   case 'events':{
    const body=new ReadableStream<Uint8Array>({start(controller){s.stream=controller}})
    return new Response(body,{headers:{'Content-Type':'text/event-stream'}})
   }
   default:return json({})
  }
 }
 return s
}

let server:ReturnType<typeof scriptedServer>,options:NativeEditorPortOptions[],online=true
let journal:{persist:Mock<NativeDraftJournal['persist']>,confirm:Mock,recovery:Mock,discardRecovered:Mock,onRetire:Mock,close:Mock,revokeRead:Mock,eraseOwnRow:Mock}
const frame=()=>document.querySelector('iframe') as HTMLIFrameElement|null
const contentVisible=()=>{const f=frame();return Boolean(f&&f.style.visibility!=='hidden'&&f.style.opacity!=='0')}
const barText=()=>[...document.querySelectorAll('[data-slot="craft-status-text"],[role="status"]')].map(node=>node.textContent??'').join(' | ')
async function advance(ms:number){let left=ms;while(left>0){const step=Math.min(250,left);await act(async()=>{await vi.advanceTimersByTimeAsync(step)});left-=step}}
const realTimeout=globalThis.setTimeout
async function settle(ready:()=>boolean,rounds=300){for(let i=0;i<rounds&&!ready();i++){await advance(20);await new Promise(resolve=>realTimeout(resolve,5))}}
const kept=(draft:Partial<NativeDraft>={},savedAt=Date.now()-60_000):NativeRecovery=>({draft:{applicationId:'gridcraft',format:'xlsx',enginePin:'a'.repeat(64),sessionId:'earlier',generation:'5',baseVersion:'1',editorRevision:'r-earlier',bytes:new Uint8Array([0x50,0x4b,3,4,9]),touched:["'L'!B2"],...draft},actions:['compare','copy'],source:{id:'row-1',snapshot:'s'},savedAt})
/** The cells the Sheet editor says it changed since its saved version, per port. */
let editorTouched:string[]=[]
/** The host as Artifacts shows it: its status is the chip in the frame's header, and its own row is not drawn. */
function Framed(){
 const [craft,setCraft]=useState<NativeCraftHostStatus|null>(null)
 return <ArtifactFrame name="Plan" kind={{kind:'sheet'}} caps={{...NO_FRAME_CAPABILITIES,status:craft?craftFrameStatus(craft):null}} onHome={()=>{}} layout="desktop">
  <NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled onStatus={setCraft} placeLease={(controls,edit)=><div>{controls}{edit&&<button type="button" disabled={edit.disabled} onClick={edit.onEdit}>{edit.label}</button>}</div>}/>
 </ArtifactFrame>
}
const chip=()=>screen.queryByRole('button',{name:/^Status: /})?.getAttribute('aria-label')
function show(framed=false,onStatus?:(status:NativeCraftHostStatus)=>void){render(framed?<Framed/>:<NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled onStatus={onStatus}/>)}
async function edit(framed=false,onStatus?:(status:NativeCraftHostStatus)=>void){
 show(framed,onStatus)
 await advance(50)
 server.push('lease',mineLease());await advance(50)
 fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}))
 await settle(()=>contentVisible()&&server.count('action')>0&&!screen.queryByRole('button',{name:/^(Take over editing|Edit)$/}))
 expect(contentVisible()).toBe(true)
}
/** The network goes: the browser says so, nothing reaches the server, the stream breaks. */
async function goOffline(){
 online=false;server.reachable=false;server.dropStream()
 act(()=>{window.dispatchEvent(new Event('offline'))})
}
/** The stream gives up after its retries and the editor stops writing, staying on screen. */
async function untilKept(){
 const readOnly=()=>(m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]===true
 for(let i=0;i<40&&!(readOnly()&&!screen.queryByRole('button',{name:/^(Stop editing|Done)$/})&&barText().includes('Offline. Typing is paused. Your earlier changes are kept in this browser.'));i++)await settle(()=>false,25)
}
/** The persisted rows as the journal (and a reload's peek) would offer them. */
const persistedRows=()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()}))
function expectOfflineAttempts(){
 expect(server.calls.filter(call=>call==='save'||call==='reconcile')).toEqual(['save','reconcile','reconcile'])
 expect(sent).toEqual([])
 expect(contentVisible()).toBe(true)
 expect(barText()).toContain('Offline. Typing is paused. Your earlier changes are kept in this browser.')
}
async function checkOffline(){
 expectOfflineAttempts()
 await advance(30_000)
 expectOfflineAttempts()
 expect(server.count('sheet-offer')).toBe(1)
 expect(server.count('action-result')).toBe(0)
}
async function comeBack(){
 await checkOffline()
 online=true;server.reachable=true
 act(()=>{window.dispatchEvent(new Event('online'))})
}
const saves=()=>server.count('save')
// Opening and reopening each fetch an offer. Saving a new version fetches one more.
async function checkOffers(expected:number){
 expect(server.count('sheet-offer')).toBe(expected)
 await advance(30_000)
 expect(server.count('sheet-offer')).toBe(expected)
 expect(server.count('action-result')).toBe(0)
}

beforeEach(()=>{
 leaseDurationMs=15_000;docVersion='1';leaseNow=mineLease;online=true;sent=[];editorTouched=[]
 vi.useFakeTimers({shouldAdvanceTime:false})
 vi.stubGlobal('crypto',webcrypto)
 // Saves go through the scripted server, not jsdom's XMLHttpRequest upload.
 vi.stubGlobal('XMLHttpRequest',undefined)
 Object.defineProperty(window.navigator,'onLine',{configurable:true,get:()=>online})
 server=scriptedServer();options=[]
 journal={persist:vi.fn<NativeDraftJournal['persist']>().mockResolvedValue(undefined),confirm:vi.fn().mockResolvedValue(undefined),recovery:vi.fn().mockResolvedValue([]),discardRecovered:vi.fn().mockResolvedValue(undefined),onRetire:vi.fn(()=>()=>{}),close:vi.fn().mockResolvedValue(undefined),revokeRead:vi.fn().mockResolvedValue(undefined),eraseOwnRow:vi.fn().mockResolvedValue(undefined)}
 m.journal.mockResolvedValue(journal);m.peek.mockResolvedValue([]);m.confirmNewer.mockResolvedValue(false)
 m.capture.mockResolvedValue({local:[],artifacts:[],documents:[]});m.purge.mockResolvedValue(undefined)
 m.port.mockImplementation((o:NativeEditorPortOptions)=>{options.push(o);queueMicrotask(()=>o.onReady?.('qualified'));return {loaded:vi.fn(),handleWindowMessage:vi.fn(),bootstrap:vi.fn(async()=>{(o as {onOpened?:(opened:unknown)=>void}).onOpened?.({document:'doc',revision:'1',format:'xlsx',calculated:true,warnings:[]});return {bytes:workbook,editorRevision:'doc:1',documentId:'doc'}}),snapshot:vi.fn(async()=>({bytes:new Uint8Array([0x50,0x4b,3,4,7]),editorRevision:'doc:2',documentId:'doc',format:'xlsx',touched:[...editorTouched]})),validate:vi.fn().mockResolvedValue(undefined),ack:vi.fn().mockResolvedValue(true),saveFailed:vi.fn(),setReadOnly:vi.fn(async(v:boolean)=>v),close:vi.fn()}})
})
afterEach(()=>{cleanup();vi.useRealTimers();vi.unstubAllGlobals();vi.clearAllMocks();delete (window.navigator as {onLine?:boolean}).onLine})

describe('a Sheet through a lost network',()=>{
 it('keeps the reconciled Sheet version when its late notification arrives after the save acknowledgement',async()=>{
  let status:NativeCraftHostStatus|undefined
  await edit(false,next=>{status=next})
  editorTouched=["'L'!B2"]
  server.loseReply=true
  const port=options.at(-1)!
  act(()=>port.onSaveRequest({documentId:'doc',editorRevision:'doc:2',requestId:'save-2'}))
  await settle(()=>barText().includes('Saved')&&server.recoveredReplies===1)
  expect(server.recoveredReplies).toBe(1)
  expect(status).toMatchObject({version:'2',savedVersion:'2',dirty:false})
  act(()=>port.onChanged('doc:2','doc'))
  expect(status).toMatchObject({version:'2',savedVersion:'2',dirty:false})
  await advance(11_000)
  expect(saves()).toBe(1)
  act(()=>port.onChanged('doc:3','doc'))
  expect(status).toMatchObject({savedVersion:undefined,dirty:true})
 })

 it.each([['doc:3','doc:2'],['doc:2','doc:3']])('autosaves the later Sheet edit after %s then %s while checking a lost reply',async(first,second)=>{
  let status:NativeCraftHostStatus|undefined
  await edit(false,next=>{status=next})
  const port=options.at(-1)!
  const later=new Uint8Array([0x50,0x4b,3,4,8])
  editorTouched=["'L'!B2"]
  server.loseReply=true
  let release!:()=>void
  server.holdReply=new Promise<void>(resolve=>{release=resolve})
  act(()=>port.onSaveRequest({documentId:'doc',editorRevision:'doc:2',requestId:'save-2'}))
  await settle(()=>server.count('reconcile')===1)
  expect(server.count('reconcile')).toBe(1)
  m.port.mock.results.at(-1)!.value.snapshot.mockResolvedValue({bytes:later,editorRevision:'doc:3',documentId:'doc',format:'xlsx',touched:editorTouched})
  act(()=>{port.onChanged(first,'doc');port.onChanged(second,'doc')})
  release()
  await settle(()=>server.recoveredReplies===1&&status?.phase!=='saving')
  expect(server.recoveredReplies).toBe(1)
  expect(status).toMatchObject({phase:'dirty',dirty:true,savedVersion:undefined})
  await advance(10_000)
  await settle(()=>status?.savedVersion==='3')
  expect(server.accepted).toHaveLength(2)
  expect(server.accepted[1]).toEqual(later)
  expect(sent[1].base).toBe('2')
  expect(status).toMatchObject({savedVersion:'3',dirty:false})
 })

 it('D12: offline, the change is written to this browser at once, and only then is it called kept; a reload offers it',async()=>{
  await edit()
  let wrote!:()=>void
  journal.persist.mockImplementationOnce(()=>new Promise<void>(resolve=>{wrote=resolve}))
  editorTouched=["'L'!B2"]
  act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  const asked=server.count('calculation');expect(asked).toBeGreaterThan(0)
  expect(server.count('sheet-offer')).toBe(1)
  await goOffline()
  await settle(()=>journal.persist.mock.calls.length>0,50)
  // Long before the 10 s autosave; nothing went to the server.
  expect(journal.persist).toHaveBeenCalledOnce();expect(saves()).toBe(0)
  expect(server.count('calculation')).toBe(asked)
  expect(barText()).toContain('Offline · not saved yet');expect(barText()).not.toContain('kept in this browser')
  await act(async()=>{wrote()})
  await settle(()=>barText().includes('Offline · your changes are kept in this browser'),50)
  expect(barText()).toContain('Offline · your changes are kept in this browser')
  expect(server.count('sheet-offer')).toBe(1)
  expect(saves()).toBe(0)
  // The row holds the cells the change touched.
  expect(journal.persist.mock.calls[0][0]).toMatchObject({applicationId:'gridcraft',format:'xlsx',baseVersion:'1',touched:["'L'!B2"]})
  // A reload (here: a fresh page, still offline) finds it in the journal and says so.
  const row=persistedRows()[0]
  cleanup();leaseNow=vacant;m.peek.mockResolvedValue([row])
  online=true;server.reachable=true
  show()
  await settle(()=>barText().includes('Copy from'))
  expect(barText()).toMatch(/Copy from \d{1,2}:\d{2}:\d{2}.*Some of your latest changes may be missing, also ones typed before that time\. The last word or value may be only partly there/)
 })
 it('inside the Artifacts frame the header says it is not saved, then that this browser keeps it',async()=>{
  await edit(true)
  let wrote!:()=>void
  journal.persist.mockImplementationOnce(()=>new Promise<void>(resolve=>{wrote=resolve}))
  act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  await goOffline()
  await settle(()=>journal.persist.mock.calls.length>0,50)
  expect(document.querySelector('[data-testid="craft-status-bar"]')).toBeNull()
  expect(chip()).toBe('Status: Offline · not saved yet')
  expect(document.querySelector('div.sr-only[role="status"]')).toHaveTextContent('Offline · not saved yet')
  await act(async()=>{wrote()})
  await settle(()=>chip()!=='Status: Offline · not saved yet',50)
  expect(chip()).toBe('Status: Offline · kept in this browser')
  // Once the session is given up, nothing typed gets in any more.
  await untilKept()
  expect(chip()).toBe('Status: Offline. Typing is paused.')
 })
 it.each([false,true])('D11: back online, the kept change is saved once with the cells it touched (lost reply: %s)',async loseReply=>{
  await edit()
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"]
  await goOffline()
  act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  await untilKept()
  expect(server.count('sheet-offer')).toBe(1)
  const draft=journal.persist.mock.calls.at(-1)![0]
  expect(draft.touched).toEqual(["'L'!B2"])
  expect(draft.bytes).toEqual(new Uint8Array([0x50,0x4b,3,4,7]))
  server.loseReply=loseReply
  // The editor opened on the draft has changed nothing itself.
  editorTouched=[]
  leaseNow=vacant
  await comeBack()
  leaseNow=mineLease
  await settle(()=>sent.length>0&&/Saved/.test(barText()),600)
  await checkOffers(3)
  expect(server.accepted).toEqual([draft.bytes])
  expect(server.recoveredReplies).toBe(loseReply?1:0)
  expect(sent).toEqual([{base:'1',touched:["'L'!B2"],touchedBase:null}])
  expect(barText()).toMatch(/Saved/)
 })
 it('D11: Restore over a newer version saves the draft on top, its cells counted from the version it was made on',async()=>{
  leaseNow=vacant;docVersion='2';const row=kept({baseVersion:'1',touched:["'L'!B2"]});m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  m.confirmNewer.mockResolvedValue(true);leaseNow=mineLease
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await settle(()=>sent.length>0&&journal.discardRecovered.mock.calls.length>0)
  expect(m.confirmNewer).toHaveBeenCalledWith('1','2','unknown',false)
  expect(sent).toEqual([{base:'2',touched:["'L'!B2"],touchedBase:'1'}])
  expect(journal.discardRecovered).toHaveBeenCalledWith(row)
 })
 it('D11: Restore on the same version saves the draft with its cells and no older base',async()=>{
  leaseNow=vacant;const row=kept({touched:["'L'!B2","'L'!C3"]});m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  leaseNow=mineLease
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await settle(()=>sent.length>0)
  expect(sent).toEqual([{base:'1',touched:["'L'!B2","'L'!C3"],touchedBase:null}])
 })
 it('D11: a kept draft from before cells were kept is saved as unknown, never as an empty list',async()=>{
  leaseNow=vacant;const row=kept({touched:undefined});m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  leaseNow=mineLease
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await settle(()=>sent.length>0)
  expect(sent).toEqual([{base:'1',touched:'unknown',touchedBase:null}])
 })
})

describe('leaving outside a chat',()=>{
 type Keys={onEditAttempt(kind:'pointer'|'key'):void;onHeldInputDropped(reason:string):void}
 const sheet=()=>options.at(-1)! as unknown as NativeEditorPortOptions&Keys
 const seen:NativeCraftHostStatus[]=[]
 const last=()=>seen.at(-1)
 async function open(answer:()=>unknown){
  leaseNow=answer;seen.length=0;m.confirmLeave.mockReset().mockResolvedValue(false)
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled leaveRef={guard.leaveRef} onStatus={status=>{seen.push(status);guard.onStatus(status)}}/>}</DocumentLeaveGuard>)
  await settle(()=>Boolean(m.port.mock.results.length)&&contentVisible()&&last()?.ready===true);await advance(300)
 }
 const back=()=>{const retry=vi.fn();let now=false;act(()=>{now=navigationAllowed(retry)});return {left:()=>now||retry.mock.calls.length>0}}
 it('my earlier session is ending and a key is held: does not leave silently',async()=>{
  await open(()=>({can_edit:true,holder:{...holder,live:false},mine:false,generation:'6',can_write:false,acquired_at:new Date().toISOString(),expires_at:new Date(Date.now()+30_000).toISOString(),handoff_requested_by:[]}))
  const real=m.server
  m.server=async(input,init)=>String(input).includes('craft/lease/')?new Response(JSON.stringify({error:'held'}),{status:409}):real(input,init)
  act(()=>sheet().onEditAttempt('key'));await advance(300)
  const press=back();await advance(4_000)
  expect(press.left()).toBe(false)
  expect(m.confirmLeave).toHaveBeenCalledOnce()
 })
})
