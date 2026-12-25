// The realtime Sheet beside a chat stays open during a network outage. It behaves as
// the single-editor Sheet does (D3/D12): the editor stays on screen read-only, its change is kept in this browser
// at once, and back online it writes again and saves that change by itself while the Sheet is still on the
// version it was made on. The real document client runs against a scripted realtime server; the journal and
// the Sheet editor port are scripted.
import {webcrypto} from 'node:crypto'
import {act,cleanup,render,screen} from '@testing-library/react'
import {afterEach,beforeEach,describe,expect,it,vi,type Mock} from 'vitest'
import type {NativeDraftJournal,NativeRecovery} from '@/lib/mooring/native-draft'
import type {NativeEditorPortOptions} from '@/lib/mooring/native-editor-port'
import {NativeCraftEditorHost,type NativeCraftHostStatus} from '../native-craft-editor-host'
import {SHEET_REALTIME_CAPABILITIES} from '@/lib/mooring/sheet-realtime'

/** What each save sent: its base, the X-Craft-Touched list and X-Craft-Touched-Base. */
let sent:Array<{base:string;touched:unknown;touchedBase:string|null}>=[]
type Route='sessions'|'reauthorize'|'lease'|'document'|'save'|'sheet-offer'|'action-result'|'calculation'|'events'|'action'|'draft-key'|'proposals'|'other'
const m=vi.hoisted(()=>({server:undefined as unknown as (input:string,init:RequestInit)=>Promise<Response>,port:vi.fn(),journal:vi.fn(),capture:vi.fn(),purge:vi.fn(),peek:vi.fn(),confirmNewer:vi.fn()}))
vi.mock('@/lib/api-fetch',()=>({apiFetch:(input:string,init:RequestInit)=>m.server(input,init),tryRefresh:async()=>'ok',AUTH_EVENT:'unit-native-auth-retired'}))
vi.mock('@/lib/server-base',async()=>({...await vi.importActual('@/lib/server-base'),getAuthMode:()=>'bearer'}))
vi.mock('@/lib/mooring/native-editor-port',async()=>({
 ...await vi.importActual<typeof import('@/lib/mooring/native-editor-port')>('@/lib/mooring/native-editor-port'),
 createNativeEditorPort:()=>{throw Error('a workbook file never opens through the native JSON port')},
}))
vi.mock('@/lib/mooring/gridcraft-native-port',()=>({createGridcraftNativePort:m.port}))
vi.mock('@/lib/mooring/native-draft',async()=>({...await vi.importActual('@/lib/mooring/native-draft'),openNativeDraftJournal:m.journal,peekNativeRecovery:m.peek}))
vi.mock('@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet',async()=>({...await vi.importActual('@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet'),confirmRestoreOverNewer:m.confirmNewer}))
vi.mock('@/lib/artifact-drafts',async()=>({...await vi.importActual('@/lib/artifact-drafts'),captureLocalDraftPage:m.capture,purgeLocalDraftPage:m.purge}))
vi.mock('../native-craft-agent-start',()=>({NativeCraftAgentStart:()=>null}))
vi.mock('../native-craft-agent-task-status',()=>({NativeCraftAgentTaskStatus:()=>null}))
vi.mock('../native-craft-version-history',()=>({NativeCraftVersionHistory:()=>null}))
vi.mock('../workbook-editor-host',()=>({editorFrameSupported:()=>true,createEditorFrame:(doc:Document,src:string,onLoad:()=>void)=>{const f=doc.createElement('iframe');f.srcdoc='';f.src=src;queueMicrotask(onLoad);return f}}))

const ENGINE_BUILD='0.19.1+59f6b6c14a37 patch '+'d'.repeat(64)
let docVersion='1'
/** A realtime Sheet has no holder: whoever may write does so under the chat's generation. */
const mineLease=()=>({realtime_sheet:true,can_edit:true,can_write:true,holder:null,generation:'1'})
const leaseNow:()=>unknown=mineLease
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
 if(url.includes('craft/document/')&&['POST','PUT','DELETE'].includes(method))return 'save'
 if(url.includes('craft/document'))return 'document'
 return 'other'
}
/** One scripted server. `reachable` is the browser's network, `state` the server's truth. */
function scriptedServer(){
 const s={
  reachable:true,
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
   case 'sessions':return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:true,generation:'1'},201)
   case 'reauthorize':return json({renewed:false})
   case 'lease':return json(leaseNow())
   case 'action-result':return json({error:'absent'},410)
   case 'sheet-offer':return json({})
   case 'action':return json(lease())
   // Nothing sent while offline reached this server: asked about, such an attempt is absent.
   case 'save':{if(String(input).includes('document/reconcile'))return json({error:'absent'},410);const headers=new Headers(init.headers)
    const request=JSON.parse(Buffer.from(headers.get('X-Craft-Metadata')!,'base64url').toString('utf8'))
    const touched=headers.get('X-Craft-Touched')
    sent.push({base:request.baseVersion,touched:touched===null||touched==='unknown'?touched:JSON.parse(touched),touchedBase:headers.get('X-Craft-Touched-Base')});return json({...request,bytes:undefined,version:String(BigInt(request.baseVersion)+1n),candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'})}
   case 'calculation':return json({state:'current',version:docVersion,canEdit:true})
   case 'proposals':return json({proposals:[]})
   case 'document':return json({version:docVersion,bytes,applicationId:'gridcraft',format:'xlsx',fileName:'Plan.xlsx',engineBuild:ENGINE_BUILD,size:String(workbook.length),enginePin:'a'.repeat(64),editorBundle:bundle,editorURL:`https://editor.example/b/${bundle}/index.html`,quota:{usedBytes:'1',limitBytes:'100',warning:false,retention:'all'}})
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
/** The cells the Sheet editor says it changed since its saved version, per port. */
let editorTouched:string[]=[]
let statuses:NativeCraftHostStatus[]=[]
function show(){render(<NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" onStatus={status=>statuses.push(status)}/>)}
const port=()=>m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}
const writing=()=>port()?.setReadOnly.mock.calls.at(-1)?.[0]===false
async function edit(){
 show()
 await settle(()=>Boolean(m.port.mock.results.length)&&writing()&&contentVisible())
 expect(writing()).toBe(true)
}
/** The network goes: the browser says so, nothing reaches the server, the stream breaks. */
async function goOffline(){
 online=false;server.reachable=false;server.dropStream()
 act(()=>{window.dispatchEvent(new Event('offline'))})
}
/** The stream gives up after its retries and the editor stops writing, staying on screen. */
async function untilKept(){
 const readOnly=()=>port().setReadOnly.mock.calls.at(-1)?.[0]===true
 for(let i=0;i<40&&!(readOnly()&&barText().includes('Offline · your changes are kept in this browser'));i++)await settle(()=>false,25)
}
/** The persisted rows as the journal (and a reload's peek) would offer them. */
const persistedRows=()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()}))
async function checkOffline(){
 await advance(30_000)
 expect(saves()).toBe(0)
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
 docVersion='1';online=true;sent=[];editorTouched=[];statuses=[]
 vi.useFakeTimers({shouldAdvanceTime:false})
 vi.stubGlobal('crypto',webcrypto)
 // Saves go through the scripted server, not jsdom's XMLHttpRequest upload.
 vi.stubGlobal('XMLHttpRequest',undefined)
 Object.defineProperty(window.navigator,'onLine',{configurable:true,get:()=>online})
 server=scriptedServer();options=[]
 journal={persist:vi.fn<NativeDraftJournal['persist']>().mockResolvedValue(undefined),confirm:vi.fn().mockResolvedValue(undefined),recovery:vi.fn().mockResolvedValue([]),discardRecovered:vi.fn().mockResolvedValue(undefined),onRetire:vi.fn(()=>()=>{}),close:vi.fn().mockResolvedValue(undefined),revokeRead:vi.fn().mockResolvedValue(undefined),eraseOwnRow:vi.fn().mockResolvedValue(undefined)}
 m.journal.mockResolvedValue(journal);m.peek.mockResolvedValue([]);m.confirmNewer.mockResolvedValue(false)
 m.capture.mockResolvedValue({local:[],artifacts:[],documents:[]});m.purge.mockResolvedValue(undefined)
 m.port.mockImplementation((o:NativeEditorPortOptions)=>{options.push(o);queueMicrotask(()=>o.onReady?.('qualified',ENGINE_BUILD,SHEET_REALTIME_CAPABILITIES));return {loaded:vi.fn(),handleWindowMessage:vi.fn(),bootstrap:vi.fn(async()=>{(o as {onOpened?:(opened:unknown)=>void}).onOpened?.({document:'doc',revision:'1',format:'xlsx',calculated:true,warnings:[]});return {bytes:workbook,editorRevision:'doc:1',documentId:'doc'}}),snapshot:vi.fn(async()=>({bytes:new Uint8Array([0x50,0x4b,3,4,7]),editorRevision:'doc:2',documentId:'doc',format:'xlsx',touched:[...editorTouched]})),validate:vi.fn().mockResolvedValue(undefined),ack:vi.fn().mockResolvedValue(true),saveFailed:vi.fn(),setReadOnly:vi.fn(async(v:boolean)=>v),close:vi.fn()}})
})
afterEach(()=>{cleanup();vi.useRealTimers();vi.unstubAllGlobals();vi.clearAllMocks();delete (window.navigator as {onLine?:boolean}).onLine})

describe('the realtime Sheet beside a chat through a lost network',()=>{
 it('stays on screen read only with the change kept in this browser, and back online writes again and saves it',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"]
  act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  const asked=server.count('calculation');expect(asked).toBeGreaterThan(0)
  expect(server.count('sheet-offer')).toBe(1)
  await goOffline()
  // Kept in this browser at once, long before the autosave; nothing reached the server.
  await settle(()=>journal.persist.mock.calls.length>0,50)
  expect(journal.persist).toHaveBeenCalled();expect(saves()).toBe(0)
  expect(server.count('calculation')).toBe(asked)
  await untilKept()
  // Well past the point where it used to close ("The connection was closed."): the editor stays, read only.
  await advance(30_000)
  expect(server.count('sheet-offer')).toBe(1)
  expect(frame()).not.toBeNull()
  expect(screen.queryByText(/The connection was closed/)).toBeNull()
  expect(barText()).toContain('Offline · your changes are kept in this browser')
  expect(statuses.at(-1)?.offlineText).toBe('Offline · your changes are kept in this browser')
  expect(port().setReadOnly.mock.calls.at(-1)?.[0]).toBe(true)
  expect(journal.persist.mock.calls.at(-1)![0]).toMatchObject({baseVersion:'1',touched:["'L'!B2"]})
  // The editor opened on the draft has changed nothing itself.
  editorTouched=[]
  await comeBack()
  await settle(()=>sent.length>0&&statuses.at(-1)?.phase==='saved',600)
  await checkOffers(3)
  // Saved by itself on the version it was made on, with the cells it touched; no "Read only … in the draft".
  expect(sent).toEqual([{base:'1',touched:["'L'!B2"],touchedBase:null}])
  expect(statuses.at(-1)).toMatchObject({editing:true,dirty:false,phase:'saved'})
  expect(statuses.at(-1)?.offlineText).toBeUndefined()
  expect(screen.queryByText(/The document is read-only/)).toBeNull()
  expect(writing()).toBe(true)
 })
 it('goes read only at the offline event even while its stream stays silent, with one bar text, and saves the change back online (G)',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"]
  act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  // The browser says offline; the open stream does not break (as in a real outage, or an emulated one).
  online=false;server.reachable=false
  act(()=>{window.dispatchEvent(new Event('offline'))})
  const readOnly=()=>port().setReadOnly.mock.calls.at(-1)?.[0]===true
  // At once, not after the stream or the 30 s reauthorization notices.
  await settle(()=>readOnly()&&barText().includes('Offline · your changes are kept in this browser'),100)
  expect(readOnly()).toBe(true)
  expect(journal.persist).toHaveBeenCalled()
  expect(frame()!.style.visibility).not.toBe('hidden')
  // One sentence while offline: no "not saved yet" or "Check save" in between.
  const seen=new Set<string|undefined>()
  for(let i=0;i<20;i++){await advance(1000);seen.add(statuses.at(-1)?.offlineText)}
  expect([...seen]).toEqual(['Offline · your changes are kept in this browser'])
  expect(screen.queryByRole('button',{name:/Check/})).toBeNull()
  expect(saves()).toBe(0)
  expect(server.count('sheet-offer')).toBe(1)
  editorTouched=[]
  await comeBack()
  await settle(()=>sent.length>0&&statuses.at(-1)?.phase==='saved',600)
  await checkOffers(3)
  expect(sent).toEqual([{base:'1',touched:["'L'!B2"],touchedBase:null}])
  expect(writing()).toBe(true)
  expect(statuses.at(-1)?.offlineText).toBeUndefined()
 })
 it('offline past the detection bound says why the Sheet is hidden instead of an empty panel (H)',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"]
  act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  await goOffline()
  await untilKept()
  expect(screen.queryByTestId('sheet-offline-hidden')).toBeNull()
  await advance(61_000)
  expect(screen.getByTestId('sheet-offline-hidden')).toHaveTextContent(/hidden until the connection is back. Your changes are kept in this browser/)
  expect(barText()).toContain('Offline · your changes are kept in this browser')
  await comeBack()
  await settle(()=>sent.length>0&&statuses.at(-1)?.phase==='saved',600)
  expect(screen.queryByTestId('sheet-offline-hidden')).toBeNull()
  await checkOffers(3)
 })
 it('back online after the agent saved meanwhile: writes again and offers the kept change to restore, never saving it over',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"]
  act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  await goOffline()
  await untilKept()
  docVersion='2'
  await comeBack()
  await settle(()=>writing()&&Boolean(screen.queryByRole('button',{name:'Restore my changes'})),600)
  await checkOffers(2)
  expect(sent).toEqual([])
  expect(writing()).toBe(true)
  expect(screen.getByRole('button',{name:'Restore my changes'})).toBeEnabled()
 })
})
