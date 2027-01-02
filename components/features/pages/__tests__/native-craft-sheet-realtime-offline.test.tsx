// The realtime Sheet beside a chat stays open during a network outage. It behaves as
// the single-editor Sheet does (D3/D12): the editor stays on screen read-only, its change is kept in this browser
// at once, and back online it writes again and saves that change by itself while the Sheet is still on the
// version it was made on. The real document client runs against a scripted realtime server; the journal and
// the Sheet editor port are scripted.
import {webcrypto} from 'node:crypto'
import {act,cleanup,fireEvent,render,screen} from '@testing-library/react'
import {afterEach,beforeEach,describe,expect,it,vi,type Mock} from 'vitest'
import type {NativeDraftJournal,NativeRecovery} from '@/lib/mooring/native-draft'
import type {NativeEditorPortOptions} from '@/lib/mooring/native-editor-port'
import {NativeCraftEditorHost,type NativeCraftHostStatus} from '../native-craft-editor-host'
import {DocumentLeaveGuard} from '../document-leave-guard'
import {navigationAllowed,registerNavigationGuard} from '@/hooks/use-navigation-guard'
import {SHEET_REALTIME_CAPABILITIES} from '@/lib/mooring/sheet-realtime'

/** What each save sent: its base, the X-Craft-Touched list and X-Craft-Touched-Base. */
let sent:Array<{base:string;touched:unknown;touchedBase:string|null}>=[]
type Route='sessions'|'reauthorize'|'lease'|'document'|'save'|'sheet-offer'|'action-result'|'calculation'|'events'|'action'|'draft-key'|'proposals'|'other'
const m=vi.hoisted(()=>({server:undefined as unknown as (input:string,init:RequestInit)=>Promise<Response>,port:vi.fn(),journal:vi.fn(),capture:vi.fn(),purge:vi.fn(),peek:vi.fn(),confirmNewer:vi.fn(),confirmLeave:vi.fn()}))
// As the real one: every request also tells whether the server answers.
vi.mock('@/lib/api-fetch',async()=>{const {observeServer}=await vi.importActual<typeof import('@/lib/server-back')>('@/lib/server-back');return {apiFetch:(input:string,init:RequestInit)=>observeServer(()=>m.server(input,init),init?.signal),tryRefresh:async()=>'ok',AUTH_EVENT:'unit-native-auth-retired'}})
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

const ENGINE_BUILD='0.19.1+59f6b6c14a37 patch '+'d'.repeat(64)
let docVersion='1'
/** A realtime Sheet has no holder: whoever may write does so under the chat's generation. */
const mineLease=()=>({realtime_sheet:true,can_edit:true,can_write:true,holder:null,generation:'1'})
const readingLease=()=>({...mineLease(),can_edit:false,can_write:false,mine:false,generation:null})
const lease=mineLease
/** What this person may do now. */
let access:()=>{can_write:boolean;generation:string|null}=mineLease
const leaseNow=()=>access()
const bundle='b'.repeat(64)
const workbook=new Uint8Array([0x50,0x4b,3,4,1,2,3])
const bytes=btoa(String.fromCharCode(...workbook))
const json=(value:unknown,status=200)=>new Response(JSON.stringify(value),{status,headers:{'X-Crewship-Server-Version':'1.0'}})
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
  /** The status a renewal of the access gets instead of an answer. */
  renewal:0,
  saveStatus:0,
  /** How long the answer to the next renewal is on its way; the server decides when it arrives. */
  renewalTakes:0,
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
  if(name==='reauthorize'&&s.renewalTakes){const takes=s.renewalTakes;s.renewalTakes=0;await new Promise(resolve=>setTimeout(resolve,takes));return json({renewed:false})}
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
   case 'sessions':return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:access().can_write,...(access().generation?{generation:access().generation}:{})},201)
   case 'reauthorize':return s.renewal?json({error:'busy'},s.renewal):json({renewed:false})
   case 'lease':return json(leaseNow())
   case 'action-result':return json({error:'absent'},410)
   case 'sheet-offer':return json({})
   case 'action':return json(lease())
   // Nothing sent while offline reached this server: asked about, such an attempt is absent.
   case 'save':{if(s.saveStatus)return json({error:'busy'},s.saveStatus);if(String(input).includes('document/reconcile'))return json({error:'absent'},410);const headers=new Headers(init.headers)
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
 for(let i=0;i<40&&!(readOnly()&&barText().includes('Offline. Typing is paused. Your earlier changes are kept in this browser.'));i++)await settle(()=>false,25)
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
 access=mineLease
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
afterEach(()=>{cleanup();fireEvent.pointerDown(document.body);vi.useRealTimers();vi.unstubAllGlobals();vi.clearAllMocks();delete (window.navigator as {onLine?:boolean}).onLine})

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
  expect(barText()).toContain('Offline. Typing is paused. Your earlier changes are kept in this browser.')
  expect(statuses.at(-1)?.offlineText).toBe('Offline. Typing is paused. Your earlier changes are kept in this browser.')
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
  await settle(()=>readOnly()&&barText().includes('Offline. Typing is paused. Your earlier changes are kept in this browser.'),100)
  expect(readOnly()).toBe(true)
  expect(journal.persist).toHaveBeenCalled()
  expect(frame()!.style.visibility).not.toBe('hidden')
  // One sentence while offline: no "not saved yet" or "Check save" in between.
  const seen=new Set<string|undefined>()
  for(let i=0;i<20;i++){await advance(1000);seen.add(statuses.at(-1)?.offlineText)}
  expect([...seen]).toEqual(['Offline. Typing is paused. Your earlier changes are kept in this browser.'])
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
  expect(barText()).toContain('Offline. Typing is paused. Your earlier changes are kept in this browser.')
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

// The Sheet is on screen before it can be edited, and GridCraft keeps what is typed until then (10 s at most).
describe('typing into a realtime Sheet that a lost network locked',()=>{
 const PAUSED='Offline. Typing is paused.',KEPT=PAUSED+' Your earlier changes are kept in this browser.'
 const LOST='What you typed while editing was paused was not entered.'
 const text=()=>statuses.at(-1)?.offlineText,told=()=>screen.queryAllByText(LOST).length
 const type=(key='x')=>act(()=>{fireEvent.keyDown(document.activeElement!,{key})})
 const off=()=>{online=false;server.reachable=false;act(()=>{window.dispatchEvent(new Event('offline'))})}
 const on=()=>{online=true;server.reachable=true;act(()=>{window.dispatchEvent(new Event('online'))})}
 const back=()=>settle(()=>writing()&&statuses.at(-1)?.editing===true&&text()===undefined,600)
 it('says at once that typing is paused, and after the return once that it was not entered',async()=>{
  await edit()
  off()
  expect(text()).toBe(PAUSED)
  type();type('y');await advance(3000)
  expect(text()).toBe(PAUSED);expect(told()).toBe(0)
  on();await back();await advance(400)
  expect(told()).toBe(1);expect(text()).toBeUndefined()
  await advance(9000);expect(told()).toBe(0)
  await advance(20_000);expect(told()).toBe(0)
 })
 it('speaks of earlier changes only once this browser confirmed its copy of them',async()=>{
  await edit()
  let confirm=()=>{};journal.persist.mockImplementation(()=>new Promise<void>(resolve=>{confirm=()=>resolve()}))
  editorTouched=["'L'!B2"];act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  off();await settle(()=>journal.persist.mock.calls.length>0,50)
  expect(text()).toBe(PAUSED)
  journal.persist.mockResolvedValue(undefined);await act(async()=>confirm())
  await settle(()=>text()===KEPT,100);expect(text()).toBe(KEPT)
 })
 it('says nothing about lost typing when nobody typed, or typed into the chat',async()=>{
  const chat=document.body.appendChild(document.createElement('textarea'))
  try{
   await edit();chat.focus();off()
   type();await advance(3000);expect(document.activeElement).toBe(chat)
   on();await back();await advance(1000)
   expect(told()).toBe(0);expect(text()).toBeUndefined()
  }finally{chat.remove()}
 })
 it('stays locked and says so through a second loss before the first one was over, and tells of both once',async()=>{
  await edit();off();type();await advance(2000)
  on();off();expect(text()).toBe(PAUSED);type();await advance(2000)
  expect(text()).toBe(PAUSED);expect(told()).toBe(0)
  on();await back();await advance(400);expect(told()).toBe(1);expect(text()).toBeUndefined()
 })
 it('says that it reconnects, not that typing is paused offline, once the network is back',async()=>{
  await edit();off();await advance(2000);server.stall.add('sessions')
  on();await advance(100);expect(text()).toBe('Reconnecting…')
  type();server.stall.clear()
 })
 it('does not stay behind when the network comes back after the Sheet was hidden',async()=>{
  await edit();off();type();await advance(90_000);expect(contentVisible()).toBe(false);expect(text()).toBe(PAUSED)
  on();await back();await advance(400);expect(told()).toBe(1);expect(text()).toBeUndefined();expect(contentVisible()).toBe(true)
 })
 it('starts clean when it was closed during the outage and is opened again after it',async()=>{
  await edit();off();type();await advance(1000);cleanup()
  online=true;server.reachable=true;statuses=[]
  await edit();await advance(1000);expect(told()).toBe(0);expect(text()).toBeUndefined()
 })
})
describe('leaving a realtime Sheet before editing has started',()=>{
 type Keys={onEditAttempt(kind:'pointer'|'key'):void;onHeldInputDropped(reason:string):void}
 const sheet=()=>options.at(-1)! as unknown as NativeEditorPortOptions&Keys
 /** Shown and readable, with editing still being turned on until `start` is called. */
 async function starting(){
  let start!:()=>void
  m.journal.mockReturnValue(new Promise(resolve=>{start=()=>resolve(journal)}))
  m.confirmLeave.mockResolvedValue(false)
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" leaveRef={guard.leaveRef} onStatus={status=>{statuses.push(status);guard.onStatus(status)}}/>}</DocumentLeaveGuard>)
  await settle(()=>Boolean(m.port.mock.results.length)&&contentVisible()&&statuses.at(-1)?.starting===true&&m.journal.mock.calls.length>0)
  expect(frame()!.hasAttribute('inert')).toBe(false)
  expect(statuses.at(-1)).toMatchObject({editing:false,dirty:false})
  return start
 }
 const back=()=>{const retry=vi.fn();let now=false;act(()=>{now=navigationAllowed(retry)});return {left:()=>now||retry.mock.calls.length>0}}
 it('waits for a key typed just before Back to go in, saves it, and only then leaves',async()=>{
  const start=await starting(),press=back()
  // The frame reports the key a moment after it was pressed.
  await advance(20);act(()=>sheet().onEditAttempt('key'))
  await advance(600);expect(press.left()).toBe(false)
  start();await settle(writing)
  editorTouched=["'L'!B2"]
  await advance(60);act(()=>sheet().onChanged('doc:2','doc'))
  await settle(press.left,400)
  expect(press.left()).toBe(true)
  expect(sent).toMatchObject([{base:'1',touched:["'L'!B2"]}])
  expect(m.confirmLeave).not.toHaveBeenCalled()
 })
 it('leaves at once when nothing was typed, without a question and without waiting for editing',async()=>{
  await starting();const press=back()
  await advance(250)
  expect(press.left()).toBe(true);expect(m.confirmLeave).not.toHaveBeenCalled();expect(writing()).toBe(false)
 })
 it('asks and stays when something was typed and editing does not start',async()=>{
  await starting();act(()=>sheet().onEditAttempt('key'));const press=back()
  await advance(9_000);expect(m.confirmLeave).not.toHaveBeenCalled();expect(press.left()).toBe(false)
  // GridCraft throws them away after 10 s; the person is asked then, not at the end of the whole wait.
  act(()=>sheet().onHeldInputDropped('timeout'));await advance(500)
  expect(m.confirmLeave).toHaveBeenCalledOnce();expect(press.left()).toBe(false);expect(frame()).not.toBeNull()
 })
 it('asks when the Sheet threw the keys away because it was locked before they went in',async()=>{
  const start=await starting();act(()=>sheet().onEditAttempt('key'))
  const lock=port().setReadOnly;lock.mockImplementation(async(v:boolean)=>{if(v)setTimeout(()=>sheet().onHeldInputDropped('refused'),5);return v})
  const press=back();start()
  await settle(()=>m.confirmLeave.mock.calls.length>0,400)
  expect(m.confirmLeave).toHaveBeenCalledOnce();expect(press.left()).toBe(false)
 })
 it('the person chose to stay, then editing starts: they can go on editing',async()=>{
  const start=await starting();act(()=>sheet().onEditAttempt('key'));const press=back()
  // GridCraft gives the keys up after 10 s; the person is asked then and stays.
  await advance(10_000);act(()=>sheet().onHeldInputDropped('timeout'));await advance(500)
  expect(m.confirmLeave).toHaveBeenCalledOnce();expect(press.left()).toBe(false)
  start();await settle(writing);await advance(60)
  editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'))
  await advance(90_000)
  expect(writing()).toBe(true);expect(statuses.at(-1)?.editing).toBe(true)
  // Pressed again it leaves as usual: one routine runs, with nothing left over from the first.
  const again=back();await settle(again.left,400)
  expect(again.left()).toBe(true);expect(m.confirmLeave).toHaveBeenCalledOnce()
 })
 it('opens the Sheet for editing again when locking it took longer than the person waited, once everything is saved',async()=>{
  const start=await starting();act(()=>sheet().onEditAttempt('key'));start();await settle(writing);await advance(1_000)
  editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'))
  const first=port(),answer=first.setReadOnly.getMockImplementation()!
  first.setReadOnly.mockImplementation(async(v:boolean,...rest:unknown[])=>{if(v)await new Promise(resolve=>setTimeout(resolve,28_000));return answer(v,...rest)})
  const press=back();await advance(27_000)
  // Saved before it is locked, and not opened anew while the lock is still under way.
  expect(m.confirmLeave).toHaveBeenCalledOnce();expect(sent).toMatchObject([{base:'1',touched:["'L'!B2"]}]);expect(m.port).toHaveBeenCalledOnce()
  docVersion='2';await advance(20_000);await settle(writing)
  expect(m.port).toHaveBeenCalledTimes(2);expect(statuses.at(-1)).toMatchObject({editing:true,dirty:false,version:'2'})
  expect(press.left()).toBe(false);expect(sent).toHaveLength(1)
 })
 it('keeps the Sheet and the question when locking took too long and the last change is only in this browser',async()=>{
  const start=await starting();act(()=>sheet().onEditAttempt('key'));start();await settle(writing);await advance(1_000)
  editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'))
  const first=port() as unknown as {setReadOnly:Mock,snapshot:Mock},answer=first.setReadOnly.getMockImplementation()!
  first.setReadOnly.mockImplementation(async(v:boolean,...rest:unknown[])=>{if(v)await new Promise(resolve=>setTimeout(resolve,28_000));return answer(v,...rest)})
  // What the editor holds when it is locked is not what the server confirmed.
  const read=first.snapshot.getMockImplementation()!
  first.snapshot.mockImplementation(async()=>sent.length?{...await read(),bytes:new Uint8Array([0x50,0x4b,3,4,9]),editorRevision:'doc:3'}:read())
  const press=back();await advance(47_000)
  expect(m.confirmLeave).toHaveBeenCalledOnce();expect(press.left()).toBe(false);expect(sent).toHaveLength(1)
  expect(m.port).toHaveBeenCalledOnce();expect(frame()).not.toBeNull()
  expect(new Uint8Array(journal.persist.mock.calls.at(-1)![0].bytes as Uint8Array)[4]).toBe(9)
  // What is only here can be looked at again.
  expect(frame()!.hasAttribute('inert')).toBe(false);expect(statuses.at(-1)?.typingPaused).toBeFalsy()
  const again=back();await advance(27_000)
  expect(m.confirmLeave).toHaveBeenCalledTimes(2);expect(again.left()).toBe(false);expect(m.port).toHaveBeenCalledOnce()
 })
 it('stays locked, but does not go on saying that typing is paused, when the editor did not confirm the lock',async()=>{
  const start=await starting();start();await settle(writing);await advance(1_000)
  editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'))
  const first=port(),answer=first.setReadOnly.getMockImplementation()!
  first.setReadOnly.mockImplementation(async(v:boolean,...rest:unknown[])=>{if(v)throw Error('no answer');return answer(v,...rest)})
  const press=back();await settle(()=>m.confirmLeave.mock.calls.length>0,400)
  expect(m.confirmLeave).toHaveBeenCalled();expect(press.left()).toBe(false)
  expect(statuses.at(-1)?.typingPaused).toBeFalsy()
  expect(frame()?.hasAttribute('inert')??true).toBe(true)
 })
 it('says that what was typed was not entered when the Sheet threw keys away and the person stayed',async()=>{
  const start=await starting();act(()=>sheet().onEditAttempt('key'))
  const first=port(),keys=sheet(),answer=first.setReadOnly.getMockImplementation()!
  first.setReadOnly.mockImplementation(async(v:boolean,...rest:unknown[])=>{if(v)setTimeout(()=>keys.onHeldInputDropped('refused'),5);return answer(v,...rest)})
  const press=back();start();await settle(writing);await advance(40)
  editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'))
  await settle(()=>m.confirmLeave.mock.calls.length>0,400)
  m.journal.mockReturnValue(journal)
  await advance(1_000);await settle(writing,100)
  expect(press.left()).toBe(false);expect(statuses.at(-1)?.editing).toBe(true)
  expect(sent).toMatchObject([{base:'1',touched:["'L'!B2"]}])
  expect(document.body.textContent).toMatch(/What you typed was not entered/)
 })
 it.each([['after the person stayed',true],['without leaving',false]])('went offline: saves the change by itself soon after the connection is back, %s',async(_,leaves)=>{
  const start=await starting();start();await settle(writing);await advance(1_000)
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'));await goOffline()
  await advance(100);const press=leaves?back():undefined;await advance(30_000)
  expect(m.confirmLeave).toHaveBeenCalledTimes(leaves?1:0);expect(press?.left()??false).toBe(false);expect(sent).toHaveLength(0)
  editorTouched=[];online=true;server.reachable=true;act(()=>{window.dispatchEvent(new Event('online'))})
  await advance(3_000);await settle(()=>statuses.at(-1)?.phase==='saved',50)
  expect(sent).toMatchObject([{base:'1',touched:["'L'!B2"]}]);expect(statuses.at(-1)).toMatchObject({phase:'saved',dirty:false,editing:true})
 })
 it.each([20_000,90_000])('writes fail for %i ms: Back asks, the person stays, and the change is saved once they work again',async lasts=>{
  const start=await starting();start();await settle(writing);await advance(1_000)
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  server.renewal=503;server.saveStatus=503
  editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'));await advance(100)
  const press=back();await advance(lasts)
  expect(m.confirmLeave).toHaveBeenCalled();expect(press.left()).toBe(false)
  // Past the bound it was hidden, and shown again only by a fresh admission.
  expect(contentVisible()).toBe(true);expect(server.count('sessions')>1).toBe(lasts>60_000)
  expect(document.body.textContent).not.toMatch(/connection to the editor ended|The connection was closed/)
  server.renewal=0;server.saveStatus=0;sent=[];if(lasts>60_000)editorTouched=[]
  await advance(30_000);await settle(()=>statuses.at(-1)?.phase==='saved',400)
  expect(sent.at(-1)).toMatchObject({touched:["'L'!B2"]});expect(contentVisible()).toBe(true)
 })
 /** A link was pressed in a Sheet with a change in B2, whose save gets no answer (`stall`) or a refusal (503). */
 async function linkPressed(how:'stall'|'503'){
  const start=await starting();start();await settle(writing);await advance(1_000)
  if(how==='stall')server.stall.add('save');else server.saveStatus=503
  editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'));act(()=>frame()!.focus())
  const press=back()
  return {press}
 }
 const typeOn=()=>{const at=frame()!.parentElement!,chat=vi.fn();at.focus();document.addEventListener('keydown',chat);fireEvent.keyDown(at,{key:'x'});document.removeEventListener('keydown',chat);return chat}
 const dropped=()=>document.querySelector('[data-take-over-notice="dropped"]')
 it('a link pressed while its save takes long: says at once that typing is paused, and a key typed then is told of once the person stays',async()=>{
  const {press}=await linkPressed('stall')
  let waited=0;while(!frame()!.hasAttribute('inert')&&waited++<50)await advance(10)
  expect(frame()!.hasAttribute('inert')).toBe(true);expect(statuses.at(-1)?.typingPaused).toBe(true)
  expect(typeOn()).not.toHaveBeenCalled()
  for(let i=0;i<16;i++){await advance(500);expect(frame()!.hasAttribute('inert')).toBe(true);expect(statuses.at(-1)?.typingPaused).toBe(true)}
  for(let i=0;i<100&&!m.confirmLeave.mock.calls.length;i++)await advance(1_000)
  expect(m.confirmLeave).toHaveBeenCalledOnce();await advance(500);expect(press.left()).toBe(false)
  expect(frame()!.hasAttribute('inert')).toBe(false);expect(statuses.at(-1)).toMatchObject({editing:true});expect(statuses.at(-1)?.typingPaused).toBeFalsy()
  expect(dropped()).toHaveTextContent('What you typed was not entered.')
  // Until then the keyboard is still on its way into the document.
  await advance(600)
  expect(typeOn(),'the page has its keys again').toHaveBeenCalledOnce()
 })
 it('the same when the server refuses the save',async()=>{
  const {press}=await linkPressed('503')
  let waited=0;while(!frame()!.hasAttribute('inert')&&waited++<50)await advance(10)
  expect(frame()!.hasAttribute('inert')).toBe(true);expect(statuses.at(-1)?.typingPaused).toBe(true);typeOn()
  for(let i=0;i<60&&!m.confirmLeave.mock.calls.length;i++)await advance(1_000)
  expect(m.confirmLeave).toHaveBeenCalledOnce();await advance(500);expect(press.left()).toBe(false)
  expect(frame()!.hasAttribute('inert')).toBe(false);expect(statuses.at(-1)?.typingPaused).toBeFalsy();expect(dropped()).not.toBeNull()
 })
 it('a key typed while the save runs is no reason to ask: the change is saved, and the Sheet is left',async()=>{
  const start=await starting();await advance(20);act(()=>sheet().onEditAttempt('key'));start();await settle(writing)
  const inner=m.server;let confirm!:()=>void;const held=new Promise<void>(resolve=>{confirm=resolve})
  m.server=async(input,init)=>{if(route(String(input),init.method)==='save')await held;return inner(input,init)}
  const press=back();editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'))
  await settle(()=>statuses.at(-1)?.typingPaused===true,100);expect(statuses.at(-1)?.typingPaused).toBe(true);typeOn()
  confirm();await settle(press.left,400);expect(press.left()).toBe(true);expect(dropped()).toBeNull();expect(m.confirmLeave).not.toHaveBeenCalled();expect(sent).toHaveLength(1)
 })
 describe('typing on after staying',()=>{
  const note=()=>document.querySelector('[data-craft-banner="click-to-type"]')
  const TEXT='Click or tap in the Sheet to continue typing.'
  async function stays(focus:()=>void){
   const start=await starting();start();await settle(writing);await advance(1_000);act(focus)
   expect(note()).toHaveTextContent('')
   editorTouched=["'L'!B2"];server.stall.add('save');act(()=>sheet().onChanged('doc:2','doc'));await advance(100)
   // The server does not confirm the save, so the person is asked and stays.
   const press=back();for(let i=0;i<60&&!m.confirmLeave.mock.calls.length;i++)await advance(2_000)
   expect(m.confirmLeave).toHaveBeenCalledOnce();expect(press.left()).toBe(false);expect(statuses.at(-1)?.editing).toBe(true)
  }
  it('says to click in the Sheet, which holds the focus but gets no key, until the editor reports a change',async()=>{
   await stays(()=>frame()!.focus())
   expect(document.activeElement).toBe(frame());expect(note()).toHaveAttribute('role','status');expect(note()).toHaveTextContent(TEXT)
   await advance(120_000);expect(note()).toHaveTextContent(TEXT);expect(document.activeElement).toBe(frame())
   act(()=>sheet().onChanged('doc:3','doc'));expect(note()).toHaveTextContent('')
  })
  it('goes while the Sheet is locked, and is said again once it can be written in',async()=>{
   await stays(()=>frame()!.focus());expect(note()).toHaveTextContent(TEXT)
   act(()=>{window.dispatchEvent(new Event('offline'))});await advance(1_000)
   expect(statuses.at(-1)?.editing).toBe(false);expect(note()).toHaveTextContent('')
   server.stall.delete('save');act(()=>{window.dispatchEvent(new Event('online'))})
   await settle(()=>statuses.at(-1)?.editing===true,900);expect(statuses.at(-1)?.editing).toBe(true);expect(note()).toHaveTextContent(TEXT);expect(document.activeElement).toBe(frame())
  })
  it('takes somebody who was elsewhere to the Sheet they chose to keep editing, and says nothing more',async()=>{
   const field=document.body.appendChild(document.createElement('input'))
   await stays(()=>field.focus())
   expect(document.activeElement).toBe(frame());expect(note()).toHaveTextContent('')
   field.remove()
  })
 })
 describe('somebody who comes back before anything took the place of the Sheet',()=>{
  /** A change in B2, then the chat asks the Sheet to leave; its save waits for `confirm`. */
  async function leavingSheet(){
   const ref:{current:null|((kept?:()=>void,staying?:AbortSignal)=>Promise<boolean>)}={current:null}
   render(<NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" prepareLeaveRef={ref} onStatus={status=>statuses.push(status)}/>)
   await settle(()=>Boolean(m.port.mock.results.length)&&writing()&&contentVisible()&&statuses.at(-1)?.editing===true)
   const real=m.server;let confirm!:()=>void;const held=new Promise<void>(resolve=>{confirm=resolve})
   m.server=async(input,init)=>{if(route(String(input),init.method)==='save')await held;return real(input,init)}
   editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'));await advance(100)
   const staying=new AbortController();let left:boolean|undefined
   void ref.current!(undefined,staying.signal).then(answer=>{left=answer})
   await advance(500);expect(left).toBeUndefined();expect(frame()!.hasAttribute('inert')).toBe(true)
   expect(statuses.at(-1)?.typingPaused,'locked, and says so').toBe(true)
   return {staying,confirm,left:()=>left}
  }
  /** The Sheet can be typed in, and what is typed now reaches the server. */
  async function typesOn(){
   await settle(()=>statuses.at(-1)?.editing===true&&writing()&&!frame()?.hasAttribute('inert'),600)
   expect(statuses.at(-1)?.editing).toBe(true);expect(frame()!.hasAttribute('inert')).toBe(false)
   // Like the real editor, a new change is a new revision with other bytes.
   const editor=port() as unknown as {snapshot:Mock},read=editor.snapshot.getMockImplementation()!
   editor.snapshot.mockImplementation(async()=>({...await read(),bytes:new Uint8Array([0x50,0x4b,3,4,9]),editorRevision:'doc:9'}))
   editorTouched=["'L'!C3"];act(()=>sheet().onChanged('doc:9','doc'))
   const arrived=()=>sent.some(save=>Array.isArray(save.touched)&&save.touched.includes("'L'!C3"))
   await settle(()=>arrived()&&statuses.at(-1)?.phase==='saved'&&!statuses.at(-1)?.dirty,900)
   expect(arrived()).toBe(true);expect(statuses.at(-1)).toMatchObject({phase:'saved',dirty:false,editing:true})
  }
  it('while it is still being saved: types on at once, and the next cell is saved after a late confirmation',async()=>{
   const l=await leavingSheet();act(()=>l.staying.abort());expect(frame()!.hasAttribute('inert')).toBe(false);expect(statuses.at(-1)?.typingPaused).toBeFalsy()
   l.confirm();await settle(()=>l.left()!==undefined);expect(l.left()).toBe(false);await advance(3_000)
   await typesOn()
  })
  it('after it was saved and locked: the Sheet opens again, and the next cell is saved',async()=>{
   const l=await leavingSheet(),opened=options.length
   l.confirm();await settle(()=>l.left()!==undefined,600);expect(l.left()).toBe(true);expect(statuses.at(-1)?.editing).toBe(false)
   await settle(()=>options.length>opened,900);expect(options.length).toBe(opened+1)
   await typesOn();expect(options.length).toBe(opened+1)
  })
  it('after it was saved and locked: takes no key and claims to take none until it opens again, and says what was typed meanwhile',async()=>{
   const l=await leavingSheet(),opened=options.length,chat=vi.fn()
   document.addEventListener('keydown',chat)
   try{
    l.confirm();await settle(()=>l.left()!==undefined,600);expect(l.left()).toBe(true)
    const from=statuses.length-1
    // Everything a person can see or do here until the new editor stands.
    while(options.length===opened){
     const still=frame();if(still)expect(still.hasAttribute('inert')).toBe(true)
     expect(statuses.at(-1)?.takesKeys).toBeFalsy();expect(statuses.at(-1)?.starting).toBeFalsy()
     await advance(100);if(statuses.length-from>400)break
     if(document.querySelector('iframe')&&!chat.mock.calls.length&&statuses.at(-1)?.typingPaused){
      const at=document.querySelector('iframe')!.parentElement!;at.focus();fireEvent.keyDown(at,{key:'x'})
      expect(chat).not.toHaveBeenCalled();break
     }
    }
    expect(statuses.slice(from).some(status=>status.typingPaused)).toBe(true)
    await settle(()=>options.length>opened&&statuses.at(-1)?.editing===true,900)
    expect(statuses.at(-1)?.typingPaused).toBeFalsy()
    expect(document.querySelector('[data-take-over-notice="dropped"]')).not.toBeNull()
    await typesOn()
   }finally{document.removeEventListener('keydown',chat)}
  })
  describe('while another document still holds the leaving',()=>{
   /** The Sheet beside a document that agrees only once `lets` is called; the first change is saved and the Sheet left. */
   async function held(){
    let agreed=false,again:(()=>void)|undefined
    render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" leaveRef={guard.leaveRef} onStatus={status=>{statuses.push(status);guard.onStatus(status)}}/>}</DocumentLeaveGuard>)
    await settle(()=>Boolean(m.port.mock.results.length)&&writing()&&contentVisible()&&statuses.at(-1)?.editing===true)
    // Opened after the Sheet, so asked after it.
    const gone=registerNavigationGuard(retry=>{if(agreed)return true;again=retry;return false})
    editorTouched=["'L'!B2"];act(()=>sheet().onChanged('doc:2','doc'));await advance(100)
    const opened=options.length,press=back()
    await settle(()=>again!==undefined,600);expect(again).toBeDefined();expect(sent).toHaveLength(1);expect(press.left()).toBe(false)
    return {press,opened,gone,lets:()=>act(()=>{agreed=true;again!()})}
   }
   it('lets go within the pause: leaves, asks nothing, and the Sheet had taken nothing',async()=>{
    const h=await held()
    try{
     expect(frame()!.hasAttribute('inert')).toBe(true);await advance(1_000);expect(frame()!.hasAttribute('inert')).toBe(true)
     h.lets();await settle(h.press.left,100);expect(h.press.left()).toBe(true);expect(m.confirmLeave).not.toHaveBeenCalled()
    }finally{h.gone()}
   })
   it.each([0,20_000])('lets go after the Sheet opened again (its opening took %i ms more): the first key typed then is saved before leaving',async slow=>{
    const inner=m.server;let admit=()=>{}
    const h=await held()
    try{
     if(slow){const admitted=new Promise<void>(resolve=>{admit=resolve});m.server=async(input,init)=>{if(route(String(input),init.method)==='sessions')await admitted;return inner(input,init)}}
     if(slow){
      for(let i=0;i<slow/500;i++){await advance(500);if(frame())expect(frame()!.hasAttribute('inert')).toBe(true);expect(statuses.at(-1)?.takesKeys).toBeFalsy()}
      admit()
     }
     await settle(()=>options.length>h.opened&&statuses.at(-1)?.editing===true&&writing()&&!frame()?.hasAttribute('inert'),900)
     expect(statuses.at(-1)?.editing).toBe(true)
     const editor=port() as unknown as {snapshot:Mock},read=editor.snapshot.getMockImplementation()!
     editor.snapshot.mockImplementation(async()=>({...await read(),bytes:new Uint8Array([0x50,0x4b,3,4,9]),editorRevision:'doc:9'}))
     editorTouched=["'L'!C3"];act(()=>sheet().onChanged('doc:9','doc'))
     h.lets();expect(h.press.left()).toBe(false)
     await settle(h.press.left,600);expect(h.press.left()).toBe(true)
     expect(sent.at(-1)?.touched).toEqual(["'L'!C3"]);expect(m.confirmLeave).not.toHaveBeenCalled()
    }finally{h.gone()}
   })
  })
  it('not once it is gone',async()=>{
   const l=await leavingSheet(),opened=options.length
   l.confirm();await settle(()=>l.left()!==undefined,600);expect(l.left()).toBe(true);cleanup()
   await advance(10_000);expect(options.length).toBe(opened)
  })
 })
 it('waits longer for the keys of somebody who had been typing for a while',async()=>{
  const start=await starting();act(()=>sheet().onEditAttempt('key'))
  await advance(6_000);start();await settle(writing)
  const press=back()
  // Six seconds of typing take over two to go in; nothing is saved or locked before that.
  await advance(1_500);expect(port().setReadOnly.mock.calls.at(-1)?.[0]).toBe(false);expect(press.left()).toBe(false)
  await settle(press.left,400);expect(press.left()).toBe(true)
 })
 /** Opened while the server still calculates version 1: only to read, until the results are saved as version 2. */
 async function calculating(answers:'pending'|'unanswered'|'unchecked'='pending'){
  const real=m.server,now={pending:true}
  m.server=async(input,init)=>{
   const name=route(String(input),init.method)
   if(now.pending&&name==='sessions')return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:false},201)
   if(now.pending&&name==='lease')return json(readingLease())
   if(now.pending&&name==='calculation')return answers==='unanswered'?json({error:'Sheet calculation state unavailable'},503):json({state:answers,version:docVersion,canEdit:false,message:'Calculating.'})
   return real(input,init)
  }
  m.confirmLeave.mockResolvedValue(false)
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" leaveRef={guard.leaveRef} onStatus={status=>{statuses.push(status);guard.onStatus(status)}}/>}</DocumentLeaveGuard>)
  await settle(()=>Boolean(m.port.mock.results.length)&&contentVisible()&&statuses.at(-1)?.ready===true);await advance(300)
  expect(statuses.at(-1)).toMatchObject({editing:false,dirty:false,version:'1'})
  return {done(version='2'){now.pending=false;docVersion=version}}
 }
 it('a key typed while the Sheet is still being calculated: asks, and never leaves silently',async()=>{
  await calculating();act(()=>sheet().onEditAttempt('key'));const press=back()
  await advance(600)
  expect(press.left()).toBe(false);expect(m.confirmLeave).toHaveBeenCalledOnce()
 })
 it('a key reported only after Back was pressed counts too',async()=>{
  await calculating();const press=back();await advance(20);act(()=>sheet().onEditAttempt('key'))
  await advance(600)
  expect(press.left()).toBe(false);expect(m.confirmLeave).toHaveBeenCalledOnce()
 })
 it('leaves a Sheet that is still being calculated at once when nothing was typed',async()=>{
  await calculating();const press=back();await advance(250)
  expect(press.left()).toBe(true);expect(m.confirmLeave).not.toHaveBeenCalled()
 })
 it('opens the calculated version by itself, can be edited then, and says that what was typed before was not entered',async()=>{
  const server=await calculating();act(()=>sheet().onEditAttempt('key'))
  server.done();await settle(()=>statuses.at(-1)?.version==='2'&&statuses.at(-1)?.editing===true,900)
  expect(statuses.at(-1)).toMatchObject({version:'2',editing:true})
  expect(document.querySelector('[data-take-over-notice="dropped"]')).not.toBeNull()
 })
 it.each([['typed','x',true],['pressed Tab','Tab',false]] as const)('says so also when it was %s after the old frame went and before the new one stood',async(_,key,told)=>{
  const server=await calculating();act(()=>document.querySelector('iframe')!.focus())
  // The new admission takes a moment, as over a network.
  const inner=m.server;let admit!:()=>void;const admitted=new Promise<void>(resolve=>{admit=resolve})
  m.server=async(input,init)=>{if(route(String(input),init.method)==='sessions')await admitted;return inner(input,init)}
  server.done();await settle(()=>!document.querySelector('iframe'),900);expect(document.querySelector('iframe')).toBeNull()
  fireEvent.keyDown(document.body,{key});admit()
  await settle(()=>statuses.at(-1)?.version==='2'&&statuses.at(-1)?.editing===true,900);expect(statuses.at(-1)).toMatchObject({version:'2',editing:true})
  expect(Boolean(document.querySelector('[data-take-over-notice="dropped"]'))).toBe(told)
 })
 it('opens the calculated version also when the first question about the results got no answer',async()=>{
  const now=await calculating('unanswered');now.done()
  await settle(()=>statuses.at(-1)?.version==='2'&&statuses.at(-1)?.editing===true,900)
  expect(statuses.at(-1)).toMatchObject({version:'2',editing:true})
 })
 it('can be edited when the first question got no answer and the server then only checked the version on screen',async()=>{
  const now=await calculating('unanswered');now.done('1')
  await settle(()=>statuses.at(-1)?.editing===true,900)
  expect(statuses.at(-1)).toMatchObject({version:'1',editing:true})
 })
 it('opens a Sheet that stays refused once more, not again and again, and says so',async()=>{
  const real=m.server;let opened=0
  m.server=async(input,init)=>{const name=route(String(input),init.method);if(name==='sessions'){opened++;return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:false},201)}return name==='lease'?json(readingLease()):real(input,init)}
  show();await settle(()=>barText().includes('opened this Sheet only to view'),900)
  expect(barText()).toContain('opened this Sheet only to view');expect(opened).toBe(2)
  await advance(120_000);expect(opened).toBe(2);expect(statuses.at(-1)).toMatchObject({ready:true,editing:false})
  // The person can ask for it; what was in the way may be gone by then.
  m.server=real;fireEvent.click(screen.getByRole('button',{name:'Try again'}))
  await settle(()=>statuses.at(-1)?.editing===true,900)
  expect(statuses.at(-1)?.editing).toBe(true);expect(barText()).not.toContain('only to view')
 })
 it.each([['no_access','You can view this Sheet here but not edit it.'],['app_off','An administrator turned off editing Sheets.'],['preview_only','can show a Sheet beside a chat, but not edit it']])('says why a Sheet is only to view (%s): no second opening, no Try again, no question on leaving',async(reason,text)=>{
  const real=m.server;let opened=0
  m.server=async(input,init)=>{const name=route(String(input),init.method);if(name==='sessions'){opened++;return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:false,read_only_reason:reason},201)}return name==='lease'?json(readingLease()):real(input,init)}
  m.confirmLeave.mockResolvedValue(false)
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" leaveRef={guard.leaveRef} onStatus={status=>{statuses.push(status);guard.onStatus(status)}}/>}</DocumentLeaveGuard>)
  await settle(()=>barText().includes(text));await advance(10_000)
  expect(barText()).toContain(text);expect(opened).toBe(1);expect(screen.queryByRole('button',{name:'Try again'})).toBeNull()
  act(()=>sheet().onEditAttempt('key'));const press=back();await advance(100)
  expect(press.left()).toBe(true);expect(m.confirmLeave).not.toHaveBeenCalled()
 })
 it('can be edited once the person gets the right: after coming back to the window, without loading the Sheet again before',async()=>{
  const real=m.server;let may=false,asked=0,light=0
  m.server=async(input,init)=>{const name=route(String(input),init.method);if(String(input).includes('/craft/availability')){light++;return json({can_edit:may})}if(name==='sessions'){asked++;if(!may)return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:false,read_only_reason:'no_access'},201)}return name==='lease'&&!may?json(readingLease()):real(input,init)}
  show();await settle(()=>barText().includes('here but not edit it'));await advance(10_000)
  const frames=m.port.mock.calls.length;expect(asked).toBe(1)
  act(()=>{window.dispatchEvent(new Event('focus'))});act(()=>{window.dispatchEvent(new Event('focus'))});await advance(500)
  expect(light).toBe(1);expect(asked).toBe(1);expect(m.port.mock.calls.length).toBe(frames);expect(barText()).toContain('here but not edit it')
  await advance(120_000);expect(light).toBe(1) // Nobody came back, nothing asks.
  may=true;act(()=>{window.dispatchEvent(new Event('focus'))})
  await settle(()=>statuses.at(-1)?.editing===true,900)
  expect(statuses.at(-1)?.editing).toBe(true);expect(barText()).not.toContain('not edit it')
 })
 it('can be edited as soon as the server says that access changed, and a reader who gained nothing keeps the Sheet as it is',async()=>{
  const real=m.server;let may=false,asked=0,light=0
  m.server=async(input,init)=>{const name=route(String(input),init.method);if(String(input).includes('/craft/availability')){light++;return json({can_edit:may})}if(name==='sessions'){asked++;if(!may)return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:false,read_only_reason:'no_access'},201)}return name==='lease'&&!may?json(readingLease()):real(input,init)}
  const host=(accessChanged:number)=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" accessChanged={accessChanged} onStatus={status=>statuses.push(status)}/>
  const view=render(host(3));await settle(()=>barText().includes('here but not edit it'));expect(asked).toBe(1)
  const frames=m.port.mock.calls.length;view.rerender(host(4));await advance(500)
  expect(light).toBe(1);expect(asked).toBe(1);expect(m.port.mock.calls.length).toBe(frames)
  may=true;view.rerender(host(5));await settle(()=>statuses.at(-1)?.editing===true,900)
  expect(statuses.at(-1)?.editing).toBe(true)
 })
 /** Somebody who comes back to the window twenty times beside a Sheet they may not change here; answers how many admissions that took. */
 async function comesBack(right:boolean){
  const real=m.server;let admissions=0
  m.server=async(input,init)=>{const name=route(String(input),init.method);if(String(input).includes('/craft/availability'))return json({can_edit:right});if(name==='sessions'){admissions++;return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:false,read_only_reason:'no_access'},201)}return name==='lease'?json(readingLease()):real(input,init)}
  const host=(accessChanged:number)=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" accessChanged={accessChanged} onStatus={status=>statuses.push(status)}/>
  const view=render(host(0));await settle(()=>barText().includes('here but not edit it'));expect(admissions).toBe(1)
  const returns=async()=>{for(let i=0;i<20;i++){await advance(11_000);act(()=>{window.dispatchEvent(new Event('focus'))});await advance(200)}return admissions-1}
  return {returns,changes:async()=>{view.rerender(host(1));await advance(500);return admissions-1}}
 }
 it('takes no admission for a reader who comes back to the window twenty times',async()=>{
  const reader=await comesBack(false);expect(await reader.returns()).toBe(0);expect(await reader.changes()).toBe(0)
 })
 it('tries a right this Sheet cannot use once, and again only after access changed',async()=>{
  const holder=await comesBack(true);expect(await holder.returns()).toBe(1);expect(await holder.changes()).toBe(2);expect(await holder.returns()).toBe(2)
 })
 it('asks at once whether an unconfirmed save landed when the live connection is back',async()=>{
  const real=m.server;let down=false,asks=0
  m.server=async(input,init)=>{const url=String(input);if(url.includes('document/reconcile'))asks++;if(down&&route(url,init.method)==='save')throw TypeError('Failed to fetch');return real(input,init)}
  const host=(reconnected:number)=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" reconnected={reconnected} onStatus={status=>statuses.push(status)}/>
  const view=render(host(0));await settle(()=>Boolean(m.port.mock.results.length)&&writing()&&contentVisible());await advance(1_000)
  down=true;editorTouched=["'L'!B2"];act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  // Past the first pauses: the next question by itself is half a minute away.
  for(let i=0;i<400&&asks<2;i++)await advance(250)
  await advance(1_000);expect(asks).toBe(2);expect(statuses.at(-1)?.phase).toBe('uncertain')
  down=false;view.rerender(host(1));await advance(250)
  expect(asks).toBe(3)
 })
 it('says what to do when nobody answers, and Try again opens the calculated version',async()=>{
  const now=await calculating('unanswered');await advance(60_000)
  expect(server.count('calculation')).toBe(0)
  expect(barText()).toContain('Try again in a moment')
  now.done();fireEvent.click(screen.getByRole('button',{name:'Try again'}))
  await settle(()=>statuses.at(-1)?.version==='2'&&statuses.at(-1)?.editing===true,900)
  expect(statuses.at(-1)).toMatchObject({version:'2',editing:true})
  expect(screen.queryByRole('button',{name:'Try again'})).toBeNull()
 })
 it('can be edited once the server only checked the version on screen',async()=>{
  const now=await calculating('unchecked');now.done('1')
  await settle(()=>statuses.at(-1)?.editing===true,900)
  expect(statuses.at(-1)).toMatchObject({version:'1',editing:true})
 })
 it('somebody who may only view the Sheet leaves without a question, even after typing',async()=>{
  const real=m.server
  m.server=async(input,init)=>{const name=route(String(input),init.method);return name==='sessions'?json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:false},201):name==='lease'?json(readingLease()):real(input,init)}
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" leaveRef={guard.leaveRef} onStatus={status=>{statuses.push(status);guard.onStatus(status)}}/>}</DocumentLeaveGuard>)
  await settle(()=>Boolean(m.port.mock.results.length)&&contentVisible()&&statuses.at(-1)?.ready===true);await advance(300)
  act(()=>sheet().onEditAttempt('key'));const press=back();await advance(250)
  expect(press.left()).toBe(true);expect(m.confirmLeave).not.toHaveBeenCalled()
 })
 /** Somebody who may only view the Sheet; the server still answers that its results are ready to be edited. */
 async function readerOpens(pending=true){
  const real=m.server,now={pending}
  m.server=async(input,init)=>{
   const name=route(String(input),init.method)
   if(name==='sessions'){server.calls.push(name);return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'gridcraft',page_id:'p',realtime_sheet:true,can_write:false},201)}
   if(name==='lease')return json(readingLease())
   if(name==='calculation'&&now.pending){server.calls.push(name);return json({state:'pending',version:docVersion,canEdit:false,message:'Calculating.'})}
   return real(input,init)
  }
  m.confirmLeave.mockResolvedValue(false)
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" leaveRef={guard.leaveRef} onStatus={status=>{statuses.push(status);guard.onStatus(status)}}/>}</DocumentLeaveGuard>)
  await settle(()=>Boolean(m.port.mock.results.length)&&contentVisible()&&statuses.at(-1)?.ready===true);await advance(300)
  return {done(version='2'){now.pending=false;docVersion=version}}
 }
 it('a reader who pressed a key is not told to type it again when the Sheet opens anew',async()=>{
  const opened=await readerOpens();act(()=>sheet().onEditAttempt('key'));opened.done()
  let told=false;await settle(()=>{told||=Boolean(document.querySelector('[data-take-over-notice="dropped"]'));return false},250)
  expect(statuses.at(-1)?.version).toBe('2');expect(told).toBe(false)
 })
 it('versions saved by others do not open a reader’s Sheet anew each time',async()=>{
  await readerOpens(false);await settle(()=>barText().includes('only to view'),400);await advance(5_000)
  const before=server.count('sessions')
  for(const version of ['2','3','4','5']){docVersion=version;server.push('lease',readingLease());await advance(20_000);await settle(()=>false,40)}
  expect(statuses.at(-1)?.version).toBe('5');expect(server.count('sessions')).toBe(before)
 })
 it('says that what was typed was not entered when editing took too long to start',async()=>{
  await starting();act(()=>sheet().onEditAttempt('key'));act(()=>sheet().onHeldInputDropped('timeout'))
  expect(screen.getByText(/What you typed was not entered/)).toBeInTheDocument()
  // Nothing waits any more: leaving is quick again.
  const press=back();await advance(250);expect(press.left()).toBe(true)
 })
})

describe('a renewal of the access without an answer',()=>{
 const hidden=()=>{let drawn=true;const real=HTMLElement.prototype.checkVisibility
  HTMLElement.prototype.checkVisibility=()=>drawn
  return {hide(){drawn=false},show(){drawn=true},restore(){HTMLElement.prototype.checkVisibility=real}}}
 it('is asked for again soon, and one 503 changes nothing for the person',async()=>{
  await edit();server.renewal=503
  await advance(31_000);expect(server.count('reauthorize')).toBeGreaterThan(0)
  server.renewal=0;const asked=server.count('reauthorize')
  await advance(4_000);expect(server.count('reauthorize')).toBeGreaterThan(asked)
  await advance(60_000)
  expect(contentVisible()).toBe(true);expect(writing()).toBe(true);expect(statuses.at(-1)).toMatchObject({editing:true})
  expect(server.count('sessions')).toBe(1)
 })
 it.each(['503','stall'])('hides the content 60 s after the last confirmed access, however often it was asked (%s), and shows it again once confirmed',async how=>{
  await edit();journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"];server.stall.add('save');act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  if(how==='stall')server.stall.add('reauthorize');else server.renewal=503
  await advance(62_000)
  expect(contentVisible()).toBe(false);expect(statuses.at(-1)?.ready).toBe(false)
  expect(journal.persist).toHaveBeenCalled();expect(journal.discardRecovered).not.toHaveBeenCalled();expect(m.purge).not.toHaveBeenCalled()
  editorTouched=[];server.renewal=0;server.stall.clear();sent=[]
  await advance(20_000);await settle(()=>sent.length>0&&statuses.at(-1)?.phase==='saved',400)
  expect(sent.at(-1)).toMatchObject({touched:["'L'!B2"]});expect(contentVisible()).toBe(true)
 })
 it('hides the content in time also while the editor is not drawn, and takes the change out once it is',async()=>{
  const page=hidden()
  try{
   await edit();journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
   const p=m.port.mock.results.at(-1)!.value as {snapshot:Mock},answer=p.snapshot.getMockImplementation()!
   // Not drawn, the editor answers nothing.
   let release=()=>{};const shown=new Promise<void>(resolve=>{release=resolve})
   p.snapshot.mockImplementation(async(...args:unknown[])=>{await shown;return answer(...args)})
   editorTouched=["'L'!B2"];act(()=>options.at(-1)!.onChanged('doc:2','doc'));page.hide();server.renewal=503
   await advance(120_000)
   expect(contentVisible()).toBe(false);expect(statuses.at(-1)?.ready).toBe(false)
   expect(screen.queryByText(/connection to the editor ended|original editor stays locked/)).toBeNull()
   page.show();release();await settle(()=>journal.persist.mock.calls.length>0,50);editorTouched=[];server.renewal=0;sent=[]
   await advance(20_000);await settle(()=>sent.length>0&&statuses.at(-1)?.phase==='saved',400)
   expect(sent.at(-1)).toMatchObject({touched:["'L'!B2"]});expect(contentVisible()).toBe(true)
  }finally{page.restore()}
 })
 it('ends at once when the access is refused, also while the editor is not drawn',async()=>{
  const page=hidden()
  try{await edit();page.hide();server.state='read-lost';await advance(31_000)
   expect(contentVisible()).toBe(false);expect(statuses.at(-1)?.ready).toBe(false)
  }finally{page.restore()}
 })
 it('says that no copy exists when the editor itself stops, keeps it on screen and opens it again only when asked',async()=>{
  await edit();journal.persist.mockRejectedValue(Error('storage'));act(()=>options.at(-1)!.onChanged('doc:2','doc'));await advance(50)
  act(()=>options.at(-1)!.onError('native_access_unconfirmed'));await advance(500)
  const lost=screen.getByRole('group',{name:'Editor stopped'})
  expect(lost).toHaveTextContent('this browser has no copy of them');expect(contentVisible()).toBe(true)
  await advance(5_000);expect(options).toHaveLength(1)
  fireEvent.click(screen.getByRole('button',{name:'Open the Sheet again'}))
  await settle(()=>options.length===2&&writing())
  expect(options).toHaveLength(2);expect(screen.queryByRole('group',{name:'Editor stopped'})).toBeNull()
 })
})
/** At 5 s the stream breaks and its recovery asks for the access; that answer is on its way for 26 s. */
async function sharedAnswer(how:string){
 await advance(5_000);server.renewalTakes=26_000;server.dropStream();await advance(1_000)
 expect(server.count('reauthorize')).toBe(1)
 // From here on nothing confirms the access: read was taken away, and no answer says so.
 for(const name of ['lease','document','sessions'] as const)server.stall.add(name)
 if(how==='503')server.renewal=503;else server.stall.add('reauthorize')
}
describe('an answer shared with the recovery of the stream',()=>{
 it.each([['reader','503'],['reader','stall'],['editor','503'],['editor','stall']])('counts from when it was asked for (%s, %s)',async(who,how)=>{
  if(who==='reader'){access=readingLease;show();await settle(()=>contentVisible()&&Boolean(server.stream))}else await edit()
  const started=Date.now();await sharedAnswer(how)
  // The periodic renewal at 30 s joins it; it arrives at 31 s.
  await advance(56_000);expect(contentVisible()).toBe(true)
  await advance(started+66_500-Date.now());expect(contentVisible()).toBe(false)
 })
 it('does not end a background tab whose timers run late, but hides what it holds until read is confirmed',async()=>{
  await edit()
  const visibility=vi.spyOn(document,'visibilityState','get').mockReturnValue('hidden')
  try{
   server.stall.add('reauthorize');server.stall.add('document');await advance(61_000)
   expect(contentVisible()).toBe(false);expect(server.count('sessions')).toBe(1)
   server.stall.clear();await advance(35_000);await settle(contentVisible,100)
   expect(contentVisible()).toBe(true)
  }finally{visibility.mockRestore()}
 })
})
describe('waking up long after the last confirmed access, with the tab in view',()=>{
 const wake=async()=>{editorTouched=["'L'!B2"];act(()=>options.at(-1)!.onChanged('doc:2','doc'));await advance(100);server.calls.length=0;vi.setSystemTime(Date.now()+10*60_000);await advance(1_000)}
 it('hides at once, asks, and goes on in the same editor with what was typed',async()=>{
  await edit();server.renewalTakes=2_000;server.stall.add('document');const before=frame(),opened=options.length
  await wake();expect(contentVisible()).toBe(false);expect(server.count('reauthorize')).toBe(1)
  await advance(4_000);expect(contentVisible()).toBe(false)
  // A fresh read is what shows it again.
  server.stall.clear();await advance(15_000);expect(contentVisible()).toBe(true)
  // A workbook is saved after a longer pause than Word.
  await advance(30_000);await settle(()=>server.count('save')>0,200)
  expect(contentVisible()).toBe(true);expect(frame()).toBe(before);expect(options).toHaveLength(opened)
  expect(server.count('sessions')).toBe(0);expect(server.count('save')).toBeGreaterThan(0)
 })
 it('takes a confirmation that lies in the future for none after the clock was set back',async()=>{
  await edit();server.stall.add('document');const before=frame()
  vi.setSystemTime(Date.now()-60*60_000);await advance(1_000)
  expect(contentVisible()).toBe(false)
  server.stall.clear();await advance(15_000);await settle(contentVisible,100)
  expect(contentVisible()).toBe(true);expect(frame()).toBe(before)
 })
 it.each(['refused','no answer'])('shows nothing again when the access is not confirmed: %s',async how=>{
  await edit();const opened=options.length
  if(how==='refused')server.state='read-lost';else for(const name of ['reauthorize','document','lease','sessions'] as const)server.stall.add(name)
  await wake()
  for(let i=0;i<40;i++){expect(contentVisible()).toBe(false);await advance(1_000)}
  expect(options).toHaveLength(opened)
 })
})
describe('a tab hidden right after typing',()=>{
 it.each([0,45_000])('saves the text by itself once the person is back, also after an outage of %i ms',async outage=>{
  await edit()
  const p=m.port.mock.results.at(-1)!.value as {snapshot:Mock},answer=p.snapshot.getMockImplementation()!
  // Without animation frames the editor answers nothing.
  let release=()=>{};const shown=new Promise<void>(resolve=>{release=resolve})
  p.snapshot.mockImplementation(async(...args:unknown[])=>{await shown;return answer(...args)})
  const visibility=vi.spyOn(document,'visibilityState','get').mockReturnValue('hidden')
  try{
   server.calls.length=0;editorTouched=["'L'!B2"];act(()=>{options.at(-1)!.onChanged('doc:2','doc');document.dispatchEvent(new Event('visibilitychange'))})
   if(outage){server.renewal=503;server.saveStatus=503}
   await advance(45_000);expect(server.count('save')).toBe(0)
   server.renewal=0;server.saveStatus=0;visibility.mockReturnValue('visible');release();act(()=>{document.dispatchEvent(new Event('visibilitychange'))})
   await advance(35_000);await settle(()=>server.count('save')>0&&contentVisible(),200)
   expect(server.count('save')).toBeGreaterThan(0);expect(contentVisible()).toBe(true)
   expect(screen.queryByText(/original editor stays locked/)).toBeNull();expect(server.count('sessions')).toBe(0)
  }finally{visibility.mockRestore()}
 })
})

describe('a realtime Sheet after the server was gone and the network was not',()=>{
 it('saves the change within seconds once the server answers another request',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"];act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  server.reachable=false;server.dropStream();await advance(100_000)
  expect(sent).toEqual([]);editorTouched=[]
  server.reachable=true;await (await import('@/lib/api-fetch')).apiFetch('/api/v1/chats',{})
  const from=Date.now()
  for(let i=0;i<600&&!(sent.length>0&&statuses.at(-1)?.phase==='saved');i++){await advance(100);await new Promise(resolve=>realTimeout(resolve,2))}
  expect(Date.now()-from).toBeLessThan(10_000)
  expect(sent).toEqual([{base:'1',touched:["'L'!B2"],touchedBase:null}])
 })
})

describe('the keyboard of a realtime Sheet through a lost network',()=>{
 const note=()=>document.querySelector('[data-craft-banner="click-to-type"]')
 const TEXT='Click or tap in the Sheet to continue typing.'
 /** Escape as the page hears it: true when something may still close the document on it. */
 const escapes=()=>{const heard=vi.fn((event:KeyboardEvent)=>!event.defaultPrevented);document.addEventListener('keydown',heard);fireEvent.keyDown(document.activeElement??document.body,{key:'Escape'});document.removeEventListener('keydown',heard);return heard.mock.results.some(result=>result.value===true)}
 async function away(ms:number){
  await edit();act(()=>frame()!.focus())
  journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"];act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  await goOffline();await untilKept();await advance(ms);editorTouched=[]
 }
 async function back(){online=true;server.reachable=true;act(()=>{window.dispatchEvent(new Event('online'))});await settle(()=>sent.length>0&&statuses.at(-1)?.phase==='saved',600);expect(statuses.at(-1)?.editing).toBe(true)}
 it.each([5_000,61_000])('is given back after %i ms with a word to click, and nothing typed meanwhile is replayed',async ms=>{
  await away(ms);const before=frame(),opened=options.length
  expect(document.activeElement).not.toBe(before);expect(note()).toHaveTextContent('')
  fireEvent.keyDown(document.activeElement!,{key:'x'});expect(escapes()).toBe(false)
  await back()
  expect(options.length).toBeGreaterThan(opened);expect(frame()).not.toBe(before)
  expect(document.activeElement).toBe(frame());expect(note()).toHaveTextContent(TEXT)
  // Only the change from before the outage was saved.
  expect(sent).toEqual([{base:'1',touched:["'L'!B2"],touchedBase:null}])
  act(()=>options.at(-1)!.onChanged('doc:3','doc'));expect(note()).toHaveTextContent('')
 })
 it.each(['focus','press'])('stays with somebody who went elsewhere meanwhile (%s)',async how=>{
  await away(5_000)
  const field=document.body.appendChild(document.createElement('input'))
  try{
   if(how==='focus')act(()=>field.focus());else fireEvent.pointerDown(document.body)
   const at=document.activeElement
   await back();expect(document.activeElement).toBe(at);expect(document.activeElement).not.toBe(frame());expect(note()).toHaveTextContent('')
  }finally{field.remove()}
 })
 it('is not taken by a Sheet nobody was typing in',async()=>{
  await edit();journal.recovery.mockImplementation(async()=>persistedRows().slice(-1))
  editorTouched=["'L'!B2"];act(()=>options.at(-1)!.onChanged('doc:2','doc'))
  await goOffline();await untilKept();editorTouched=[];await back()
  expect(document.activeElement).not.toBe(frame());expect(note()).toHaveTextContent('')
 })
 it('leaves Escape alone while the Sheet is open and nothing is under way',async()=>{
  await edit();await advance(1_000);expect(escapes()).toBe(true)
 })
 it('keeps the document on Escape while a return to the tab is being checked, and closes it once it is shown',async()=>{
  await edit();act(()=>(document.activeElement as HTMLElement|null)?.blur());expect(document.activeElement).toBe(document.body);expect(escapes()).toBe(true)
  const field=document.body.appendChild(document.createElement('input'))
  try{
   server.stall.add('document');act(()=>{document.dispatchEvent(new Event('visibilitychange'))});await advance(200)
   expect(contentVisible()).toBe(false);expect(escapes()).toBe(false)
   // A shortcut in another field is that field's own.
   act(()=>field.focus());expect(escapes()).toBe(true);act(()=>field.blur())
   server.stall.delete('document');act(()=>{document.dispatchEvent(new Event('visibilitychange'))});await settle(contentVisible)
   expect(contentVisible()).toBe(true);expect(escapes()).toBe(true)
  }finally{field.remove()}
 })
})
// The question lies over the document until it has faded out: a press on the document reaches only the page by then.
describe('going on in a realtime Sheet right after Keep editing',()=>{
 const LOST='What you typed while editing was paused was not entered.',told=()=>screen.queryAllByText(LOST).length
 /** Pressed Back, the save failed, and the question was answered with Keep editing. The question holds the keyboard for `fades` ms more. */
 async function stayed(fades:number){
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled realtimeChatId="chat-1" leaveRef={guard.leaveRef} onStatus={status=>{statuses.push(status);guard.onStatus(status)}}/>}</DocumentLeaveGuard>)
  await settle(()=>Boolean(m.port.mock.results.length)&&writing()&&statuses.at(-1)?.editing===true,900);expect(statuses.at(-1)?.editing).toBe(true)
  server.saveStatus=503;editorTouched=["'L'!B2"];act(()=>options.at(-1)!.onChanged('doc:2','doc'));await advance(200)
  vi.spyOn(HTMLElement.prototype,'getBoundingClientRect').mockReturnValue({left:0,top:0,right:500,bottom:500,width:500,height:500,x:0,y:0,toJSON:()=>({})} as DOMRect)
  m.confirmLeave.mockResolvedValue(false)
  let fading=true
  const focus=HTMLElement.prototype.focus
  vi.spyOn(HTMLElement.prototype,'focus').mockImplementation(function(this:HTMLElement,options){if(!(fading&&this instanceof HTMLIFrameElement))focus.call(this,options)})
  act(()=>{navigationAllowed(vi.fn())})
  for(let i=0;i<600&&!m.confirmLeave.mock.calls.length;i++)await advance(250)
  expect(m.confirmLeave).toHaveBeenCalledOnce()
  act(()=>{(document.activeElement as HTMLElement).blur()})
  setTimeout(()=>{fading=false},fades)
 }
 const press=(clientX:number)=>act(()=>{fireEvent.pointerDown(document.documentElement,{clientX,clientY:100})})
 afterEach(()=>{vi.restoreAllMocks()})
 it.each([0,800,3_000])('a press on it brings the keyboard, and what was typed before is told of once (%s ms)',async fades=>{
  await stayed(fades);press(100)
  if(fades){act(()=>{fireEvent.keyDown(document.activeElement!,{key:'x'})});expect(told()).toBe(0)}
  await advance(fades+100);expect(document.activeElement).toBe(frame())
  await advance(700);expect(told()).toBe(fades?1:0)
 })
 it('lets go of the keys once the document is closed',async()=>{
  await stayed(3_000);cleanup();await advance(40)
  expect(fireEvent.keyDown(document.body,{key:'x'})).toBe(true)
 })
 it('a press in the chat leaves the keyboard there',async()=>{
  await stayed(800);press(900);await advance(2_000)
  expect(document.activeElement).not.toBe(frame());expect(told()).toBe(0)
 })
})
