// An open Word or Sheet that only shows a document asks for it every few seconds, because that read also proves the
// access. What is already on screen is only confirmed, not sent again. The real document client runs against a
// scripted server that names every answer, as the real one does.
import {createHash,webcrypto} from 'node:crypto'
import {act,cleanup,fireEvent,render,screen} from '@testing-library/react'
import {afterEach,beforeEach,expect,it,vi,type Mock} from 'vitest'
import type {NativeDraftJournal} from '@/lib/mooring/native-draft'
import type {NativeEditorPortOptions} from '@/lib/mooring/native-editor-port'
import {NativeCraftEditorHost} from '../native-craft-editor-host'

type Route='sessions'|'reauthorize'|'lease'|'document'|'save'|'events'|'action'|'draft-key'|'proposals'|'other'
const m=vi.hoisted(()=>({server:undefined as unknown as (input:string,init:RequestInit)=>Promise<Response>,port:vi.fn(),journal:vi.fn(),capture:vi.fn(),purge:vi.fn(),peek:vi.fn(),confirmNewer:vi.fn(),confirmLeave:vi.fn()}))
// As the real one: every request also tells whether the server answers.
vi.mock('@/lib/api-fetch',async()=>{const {observeServer}=await vi.importActual<typeof import('@/lib/server-back')>('@/lib/server-back');return {apiFetch:(input:string,init:RequestInit)=>observeServer(()=>m.server(input,init),init?.signal),tryRefresh:async()=>'ok',AUTH_EVENT:'unit-native-auth-retired'}})
vi.mock('@/lib/server-base',async()=>({...await vi.importActual('@/lib/server-base'),getAuthMode:()=>'bearer'}))
vi.mock('@/lib/mooring/native-editor-port',async()=>({
 ...await vi.importActual<typeof import('@/lib/mooring/native-editor-port')>('@/lib/mooring/native-editor-port'),
 createNativeEditorPort:m.port,
}))
vi.mock('@/lib/mooring/native-draft',async()=>({...await vi.importActual('@/lib/mooring/native-draft'),openNativeDraftJournal:m.journal,peekNativeRecovery:m.peek}))
vi.mock('@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet',async()=>({...await vi.importActual('@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet'),confirmRestoreOverNewer:m.confirmNewer,confirmLeaveUnsavedSheet:m.confirmLeave}))
vi.mock('@/lib/artifact-drafts',async()=>({...await vi.importActual('@/lib/artifact-drafts'),captureLocalDraftPage:m.capture,purgeLocalDraftPage:m.purge}))
vi.mock('../native-craft-agent-start',()=>({NativeCraftAgentStart:()=>null}))
vi.mock('../native-craft-agent-task-status',()=>({NativeCraftAgentTaskStatus:()=>null}))
vi.mock('../native-craft-version-history',()=>({NativeCraftVersionHistory:()=>null}))
vi.mock('../workbook-editor-host',()=>({editorFrameSupported:()=>true,createEditorFrame:(doc:Document,src:string,onLoad:()=>void)=>{const f=doc.createElement('iframe');f.srcdoc='';f.src=src;queueMicrotask(onLoad);return f}}))

const holder={actor_id:'user:human',display_name:'Pavel',kind:'human'}
let leaseDurationMs=15_000,docVersion='1'
/** What the document route adds to its metadata, whether it holds its answer back, and what it answered. */
let more:Record<string,unknown>={},hold:Promise<void>|undefined
let answers:Array<{held:string|null;status:number}>=[]
const mineLease=()=>({can_edit:true,holder,mine:true,generation:'7',can_write:true,acquired_at:new Date().toISOString(),expires_at:new Date(Date.now()+leaseDurationMs).toISOString(),handoff_requested_by:[]})
const vacant=()=>({can_edit:true,holder:null,mine:false,generation:null,can_write:false,acquired_at:null,expires_at:null,handoff_requested_by:[]})
const jana=()=>({can_edit:true,holder:{actor_id:'user:jana',display_name:'Jana',kind:'human',live:true},mine:false,generation:'9',can_write:false,acquired_at:new Date().toISOString(),expires_at:new Date(Date.now()+15_000).toISOString(),handoff_requested_by:[]})
/** What the lease route answers; a take-over always answers ours. */
let leaseNow:()=>unknown=mineLease
/** What a take-over answers; by default it is granted. */
let actionNow:(url:string)=>Response=()=>json(mineLease())
const bundle='b'.repeat(64)
const bytes=btoa('{"body":[]}')
const json=(value:unknown,status=200)=>new Response(JSON.stringify(value),{status,headers:{'X-Crewship-Server-Version':'1.0'}})
const encoder=new TextEncoder()
function route(url:string):Route{
 if(url.includes('/draft-key'))return 'draft-key'
 if(url.includes('sessions/reauthorize'))return 'reauthorize'
 if(url.includes('craft/sessions'))return 'sessions'
 if(url.includes('craft/lease/'))return 'action'
 if(url.includes('craft/lease'))return 'lease'
 if(url.includes('craft/events'))return 'events'
 if(url.includes('craft/proposals'))return 'proposals'
 if(url.includes('craft/document/versions'))return 'other'
 if(url.includes('craft/document/'))return 'save'
 if(url.includes('craft/document'))return 'document'
 return 'other'
}
/** One scripted server. `reachable` is the browser's network, `state` the server's truth. */
function scriptedServer(){
 const s={
  reachable:true,
  state:'readable' as 'readable'|'read-lost'|'comment-only'|'signed-out'|'reader',
  proofDelay:0,
  /** The status every write and renewal gets instead of an answer; reads and the stream go on. */
  posts:0,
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
  const name=route(String(input));s.calls.push(name)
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
  if(s.posts&&(name==='reauthorize'||name==='save'))return json({error:'busy'},s.posts)
  switch(name){
   case 'sessions':return json({session_token:'a'.repeat(64),session_id:'private-session',application_id:'wordcraft',page_id:'p'},201)
   case 'reauthorize':return json({renewed:false})
   case 'lease':return json(leaseNow())
   case 'action':return actionNow(String(input))
   case 'save':{const request=JSON.parse(String(init.body));return json({...request,bytes:undefined,version:String(BigInt(request.baseVersion)+1n),candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'})}
   case 'proposals':return json({proposals:[]})
   case 'document':{
    const text=JSON.stringify({version:docVersion,bytes,applicationId:'wordcraft',enginePin:'a'.repeat(64),editorBundle:bundle,editorURL:`https://editor.example/b/${bundle}/index.html`,quota:{usedBytes:'1',limitBytes:'100',warning:false,retention:'all'},...more})
    const tag=`"${createHash('sha256').update(text).digest('hex')}"`,held=new Headers(init.headers).get('If-None-Match'),status=held===tag?304:200
    answers.push({held,status})
    if(hold)await hold
    return new Response(status===304?null:text,{status,headers:{ETag:tag,'X-Crewship-Server-Version':'1.0'}})
   }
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
async function advance(ms:number){let left=ms;while(left>0){const step=Math.min(250,left);await act(async()=>{await vi.advanceTimersByTimeAsync(step)});left-=step}}
const realTimeout=globalThis.setTimeout
async function settle(ready:()=>boolean,rounds=300){for(let i=0;i<rounds&&!ready();i++){await advance(20);await new Promise(resolve=>realTimeout(resolve,5))}}
function show(){return render(<NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled/>)}
async function edit(){
 show()
 await advance(50)
 server.push('lease',mineLease());await advance(50)
 fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}))
 await settle(()=>contentVisible()&&server.count('action')>0&&!screen.queryByRole('button',{name:/^(Take over editing|Edit)$/}))
 expect(contentVisible()).toBe(true)
}
beforeEach(()=>{
 leaseDurationMs=15_000;docVersion='1';more={};hold=undefined;answers=[];leaseNow=mineLease;actionNow=()=>json(mineLease());online=true
 vi.useFakeTimers({shouldAdvanceTime:false})
 vi.stubGlobal('crypto',webcrypto)
 Object.defineProperty(window.navigator,'onLine',{configurable:true,get:()=>online})
 server=scriptedServer();options=[]
 journal={persist:vi.fn<NativeDraftJournal['persist']>().mockResolvedValue(undefined),confirm:vi.fn().mockResolvedValue(undefined),recovery:vi.fn().mockResolvedValue([]),discardRecovered:vi.fn().mockResolvedValue(undefined),onRetire:vi.fn(()=>()=>{}),close:vi.fn().mockResolvedValue(undefined),revokeRead:vi.fn().mockResolvedValue(undefined),eraseOwnRow:vi.fn().mockResolvedValue(undefined)}
 m.journal.mockResolvedValue(journal);m.peek.mockResolvedValue([]);m.confirmNewer.mockResolvedValue(false)
 m.capture.mockResolvedValue({local:[],artifacts:[],documents:[]});m.purge.mockResolvedValue(undefined)
 m.port.mockImplementation((o:NativeEditorPortOptions)=>{options.push(o);queueMicrotask(()=>o.onReady?.('qualified'));return {loaded:vi.fn(),handleWindowMessage:vi.fn(),bootstrap:vi.fn().mockResolvedValue({bytes:encoder.encode('{"body":[1]}'),editorRevision:'initial',documentId:'doc'}),snapshot:vi.fn().mockResolvedValue({bytes:encoder.encode('{"body":[1]}'),editorRevision:'typed',documentId:'doc'}),validate:vi.fn().mockResolvedValue(undefined),ack:vi.fn().mockResolvedValue(true),saveFailed:vi.fn(),setReadOnly:vi.fn(async(v:boolean)=>v),close:vi.fn()}})
})
afterEach(()=>{cleanup();vi.useRealTimers();vi.unstubAllGlobals();vi.clearAllMocks();delete (window.navigator as {onLine?:boolean}).onLine})

const opened=()=>m.port.mock.calls.length
const whole=()=>answers.filter(answer=>answer.status===200).length
const quotaUsed=()=>document.querySelector('[data-quota-used]')?.getAttribute('data-quota-used')
/** The document stays open for a while; the stream wakes the reader every 5 s, as the server's does. */
async function watch(ms:number){for(let t=0;t<ms;t+=5_000){server.push('lease',leaseNow());await advance(5_000)}}
async function reading(){
 leaseNow=jana
 const shown=show();await advance(50);server.push('lease',jana());await settle(contentVisible)
 expect(contentVisible()).toBe(true)
 await watch(10_000)
 return shown
}

it('a document that does not change is downloaded once, and its access is still asked for every time',async()=>{
 await reading()
 const before=answers.length,downloads=whole(),editors=opened()
 await watch(60_000)
 expect(answers.length-before).toBeGreaterThanOrEqual(11)
 expect(whole()-downloads).toBe(0)
 expect(opened()).toBe(editors);expect(contentVisible()).toBe(true)
})
it('a new version is downloaded once and then confirmed under its own name',async()=>{
 await reading()
 const downloads=whole(),editors=opened(),named=answers.at(-1)!.held
 docVersion='2';await watch(30_000)
 expect(whole()-downloads).toBe(1);expect(opened()-editors).toBe(1);expect(contentVisible()).toBe(true)
 expect(answers.at(-1)!.status).toBe(304);expect(answers.at(-1)!.held).not.toBe(named)
})
it('the same version with other metadata updates the page and leaves the editor as it is',async()=>{
 await reading()
 const editors=opened()
 expect(quotaUsed()).toBe('1')
 more={quota:{usedBytes:'97',limitBytes:'100',warning:true,retention:'all'}};await watch(15_000)
 expect(quotaUsed()).toBe('97');expect(opened()).toBe(editors)
 expect(answers.at(-1)!.status).toBe(304)
})
it('the same version for another engine opens in that engine',async()=>{
 await reading()
 const editors=opened()
 more={enginePin:'c'.repeat(64)};await watch(15_000)
 expect(opened()-editors).toBe(1);expect(options.at(-1)!.enginePin).toBe('c'.repeat(64));expect(contentVisible()).toBe(true)
 expect(answers.at(-1)!.status).toBe(304)
})
it('lost access removes the document although it did not change',async()=>{
 await reading()
 server.state='read-lost';await watch(10_000)
 expect(contentVisible()).toBe(false)
})
it('an answer that comes after the person began to edit changes nothing, and editing reads the document whole',async()=>{
 leaseNow=vacant
 show();await advance(50);server.push('lease',vacant());await settle(contentVisible);await watch(10_000)
 let release!:()=>void;hold=new Promise(done=>{release=done})
 more={enginePin:'c'.repeat(64)};server.push('lease',vacant());await advance(50)
 const late=answers.length
 expect(answers.at(-1)!.held).not.toBeNull()
 hold=undefined;more={};leaseNow=mineLease
 fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}))
 await settle(()=>server.count('action')>0&&!screen.queryByRole('button',{name:/^(Take over editing|Edit)$/}))
 expect(answers.slice(late).every(answer=>answer.held===null)).toBe(true)
 const editors=opened()
 release();await watch(10_000)
 expect(opened()).toBe(editors);expect(contentVisible()).toBe(true)
 expect(screen.queryByRole('button',{name:/^(Take over editing|Edit)$/})).toBeNull()
})
it('the person who edits asks for no document at all',async()=>{
 await edit();await watch(10_000)
 const before=answers.length
 await watch(30_000)
 expect(answers.length).toBe(before)
})
it('a document opened anew in the same editor place names nothing the one before had, and never shows it',async()=>{
 const mounted=await reading()
 expect(answers.at(-1)!.held).not.toBeNull()
 const before=frame(),asked=answers.length
 mounted.rerender(<NativeCraftEditorHost workspaceId="w" pageId="p" humanId="other" enabled/>)
 expect(frame()===before&&contentVisible()).toBe(false)
 await advance(50);server.push('lease',jana());await settle(()=>contentVisible()&&answers.length>asked)
 expect(answers[asked]).toEqual({held:null,status:200});expect(frame()).not.toBe(before)
 await watch(10_000);expect(answers.at(-1)!.status).toBe(304)
})
