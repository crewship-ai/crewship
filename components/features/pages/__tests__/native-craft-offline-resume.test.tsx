// D3: a lost network keeps the editor on screen, read-only, and puts what was written back once the
// connection returns; kept drafts are said in the bar without Edit first. The real document client runs
// against a scripted server; the journal and its read-only peek are scripted.
import {webcrypto} from 'node:crypto'
import {act,cleanup,fireEvent,render,screen} from '@testing-library/react'
import {afterEach,beforeEach,describe,expect,it,vi,type Mock} from 'vitest'
import type {NativeDraft,NativeDraftJournal,NativeRecovery} from '@/lib/mooring/native-draft'
import type {NativeEditorPortOptions} from '@/lib/mooring/native-editor-port'
import {useState} from 'react'
import {ArtifactFrame,craftFrameStatus,NO_FRAME_CAPABILITIES} from '@/components/features/artifacts-library/frame'
import {DocumentOnScreen} from '@/components/features/chat/artifact-context/open-document'
import {navigationAllowed} from '@/hooks/use-navigation-guard'
import {WORDCRAFT_KEYBOARD_BUILDS} from '@/lib/wordcraft-keyboard-builds'
import {DocumentLeaveGuard} from '../document-leave-guard'
import {LEFT_STAYS_MS,NativeCraftEditorHost,type NativeCraftHostStatus,type NativeLeaveOutcome} from '../native-craft-editor-host'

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
const mineLease=()=>({can_edit:true,holder,mine:true,generation:'7',can_write:true,acquired_at:new Date().toISOString(),expires_at:new Date(Date.now()+leaseDurationMs).toISOString(),handoff_requested_by:[]})
const vacant=()=>({can_edit:true,holder:null,mine:false,generation:null,can_write:false,acquired_at:null,expires_at:null,handoff_requested_by:[]})
const jana=()=>({can_edit:true,holder:{actor_id:'user:jana',display_name:'Jana',kind:'human',live:true},mine:false,generation:'9',can_write:false,acquired_at:new Date().toISOString(),expires_at:new Date(Date.now()+15_000).toISOString(),handoff_requested_by:[]})
/** What the lease route answers; a take-over always answers ours. */
let leaseNow:()=>unknown=mineLease
/** What a take-over answers; by default it is granted. */
let actionNow:(url:string)=>Response=()=>json(mineLease())
/** A server that gives the edit access on a take-over and takes it back on a release. */
const leaseByAction=(url:string)=>{leaseNow=url.includes('/lease/release')?vacant:mineLease;return json(leaseNow())}
let bundle='b'.repeat(64)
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
  /** The same for the next question about the lease. */
  leaseTakes:0,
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
   case 'lease':{const takes=s.leaseTakes;s.leaseTakes=0;if(takes)await new Promise(resolve=>setTimeout(resolve,takes));const value=leaseNow();return value instanceof Response?value:json(value)}
   case 'action':return actionNow(String(input))
   case 'save':{const request=JSON.parse(String(init.body));return json({...request,bytes:undefined,version:String(BigInt(request.baseVersion)+1n),candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'})}
   case 'proposals':return json({proposals:[]})
   case 'document':return json({version:docVersion,bytes,applicationId:'wordcraft',enginePin:'a'.repeat(64),editorBundle:bundle,editorURL:`https://editor.example/b/${bundle}/index.html`,quota:{usedBytes:'1',limitBytes:'100',warning:false,retention:'all'}})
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
const kept=(draft:Partial<NativeDraft>={},savedAt=Date.now()-60_000):NativeRecovery=>({draft:{applicationId:'wordcraft',enginePin:'a'.repeat(64),sessionId:'earlier',generation:'5',baseVersion:'1',editorRevision:'r-earlier',bytes:encoder.encode('{"body":["kept"]}'),...draft},actions:['compare','copy'],source:{id:'row-1',snapshot:'s'},savedAt})
/** The host as Artifacts shows it: its status is the chip in the frame's header, and its own row is not drawn. */
function Framed(){
 const [craft,setCraft]=useState<NativeCraftHostStatus|null>(null)
 return <ArtifactFrame name="Plan" kind={{kind:'sheet'}} caps={{...NO_FRAME_CAPABILITIES,status:craft?craftFrameStatus(craft):null}} onHome={()=>{}} layout="desktop">
  <NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled onStatus={setCraft} placeLease={(controls,edit)=><div>{controls}{edit&&<button type="button" disabled={edit.disabled} onClick={edit.onEdit}>{edit.label}</button>}</div>}/>
 </ArtifactFrame>
}
const chip=()=>screen.queryByRole('button',{name:/^Status: /})?.getAttribute('aria-label')
function show(framed=false){render(framed?<Framed/>:<NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled/>)}
async function edit(framed=false){
 show(framed)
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
async function comeBack(){
 online=true;server.reachable=true
 act(()=>{window.dispatchEvent(new Event('online'))})
}
const saves=()=>server.count('save')

beforeEach(()=>{
 leaseDurationMs=15_000;docVersion='1';leaseNow=mineLease;actionNow=()=>json(mineLease());online=true
 vi.useFakeTimers({shouldAdvanceTime:false})
 vi.stubGlobal('crypto',webcrypto)
 Object.defineProperty(window.navigator,'onLine',{configurable:true,get:()=>online})
 server=scriptedServer();options=[]
 journal={persist:vi.fn<NativeDraftJournal['persist']>().mockResolvedValue(undefined),confirm:vi.fn().mockResolvedValue(undefined),recovery:vi.fn().mockResolvedValue([]),discardRecovered:vi.fn().mockResolvedValue(undefined),onRetire:vi.fn(()=>()=>{}),close:vi.fn().mockResolvedValue(undefined),revokeRead:vi.fn().mockResolvedValue(undefined),eraseOwnRow:vi.fn().mockResolvedValue(undefined)}
 m.journal.mockResolvedValue(journal);m.peek.mockResolvedValue([]);m.confirmNewer.mockResolvedValue(false)
 m.capture.mockResolvedValue({local:[],artifacts:[],documents:[]});m.purge.mockResolvedValue(undefined)
 m.port.mockImplementation((o:NativeEditorPortOptions)=>{options.push(o);queueMicrotask(()=>o.onReady?.('qualified'));return {loaded:vi.fn(),handleWindowMessage:vi.fn(),bootstrap:vi.fn().mockResolvedValue({bytes:encoder.encode('{"body":[1]}'),editorRevision:'initial',documentId:'doc'}),snapshot:vi.fn().mockResolvedValue({bytes:encoder.encode('{"body":[1]}'),editorRevision:'typed',documentId:'doc'}),validate:vi.fn().mockResolvedValue(undefined),ack:vi.fn().mockResolvedValue(true),saveFailed:vi.fn(),setReadOnly:vi.fn(async(v:boolean)=>v),close:vi.fn()}})
})
afterEach(()=>{cleanup();fireEvent.pointerDown(document.body);vi.useRealTimers();vi.unstubAllGlobals();vi.clearAllMocks();delete (window.navigator as {onLine?:boolean}).onLine})

describe('after a reload, in View only',()=>{
 it('does not take a copy kept from earlier for the latest changes when reading is taken away',async()=>{
  leaseNow=vacant;m.peek.mockResolvedValue([kept()])
  show();await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore my changes'})))
  await act(async()=>server.push('session_retired',{delivery:'stopped',draft:'purge',reason:'authority_changed'}))
  await settle(()=>Boolean(screen.queryByText('You no longer have access to this document.')))
  expect(screen.getByText('You no longer have access to this document.')).toBeInTheDocument()
  expect(screen.queryByText(/latest changes/)).toBeNull();expect(screen.queryByRole('button',{name:'Restore my changes'})).toBeNull()
 })
 describe('a kept copy after Edit',()=>{
  const restoreButton=()=>screen.queryByRole('button',{name:'Restore my changes'}),hint=()=>document.body.textContent!.includes('To restore this copy, stop editing first.')
  async function editing(){
   leaseNow=vacant;actionNow=leaseByAction;m.peek.mockResolvedValue([kept()]);journal.recovery.mockResolvedValue([kept()])
   show()
   await settle(()=>Boolean(restoreButton()));expect(hint()).toBe(false)
   fireEvent.click(screen.getByRole('button',{name:'Edit'}))
   await settle(()=>hint()&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/})))
  }
  const stop=async()=>{fireEvent.click(screen.getByRole('button',{name:/^(Stop editing|Done)$/}));await settle(()=>Boolean(screen.queryByRole('button',{name:'Edit'}))&&restoreButton()?.hasAttribute('disabled')===false)}
  it('says how to get back to Restore, and offers it again once editing stopped',async()=>{
   await editing()
   expect(restoreButton()).toBeNull();expect(hint()).toBe(true)
   expect(screen.getByRole('button',{name:'Keep a copy'})).toBeEnabled()
   await stop()
   expect(restoreButton()).toBeEnabled();expect(hint()).toBe(false);expect(journal.discardRecovered).not.toHaveBeenCalled()
  })
  it('after typing asks before the copy goes over what was saved meanwhile',async()=>{
   await editing()
   act(()=>options.at(-1)!.onChanged('typed','doc'))
   await settle(()=>saves()>0);docVersion='2'
   await stop()
   expect(restoreButton()).toBeEnabled();expect(m.confirmNewer).not.toHaveBeenCalled()
   fireEvent.click(restoreButton()!)
   await settle(()=>m.confirmNewer.mock.calls.length>0)
   expect(m.confirmNewer.mock.calls[0].slice(0,2)).toEqual(['1','2'])
  })
  // Restore is pressed while the document still opens to view after Stop editing: the answer about who edits is on its way.
  describe.each(['nothing changes','another document is opened meanwhile','the right to edit is taken meanwhile'] as const)('Restore pressed right after Stop editing, and %s',what=>{
   it(what==='nothing changes'?'is carried out':'is given up, also later',async()=>{
    // Leaving the page gives the edit access back by itself: only taking it counts.
    let taken=0
    leaseNow=vacant;actionNow=url=>{if(url.includes('/lease/acquire'))taken++;return leaseByAction(url)};m.peek.mockResolvedValue([kept()]);journal.recovery.mockResolvedValue([kept()])
    // Stop editing saves what the editor holds, and the server is on that version from then on.
    const answer=m.server;m.server=async(input,init)=>{const reply=await answer(input,init);if(route(String(input))==='save')docVersion=String((await reply.clone().json() as {version:string}).version);return reply}
    m.confirmNewer.mockResolvedValue(true)
    const page=(pageId:string)=><NativeCraftEditorHost workspaceId="w" pageId={pageId} humanId="human" enabled/>
    const {rerender}=render(page('p'))
    await settle(()=>Boolean(restoreButton()))
    fireEvent.click(screen.getByRole('button',{name:'Edit'}))
    await settle(()=>hint()&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/})))
    server.leaseTakes=4_000
    fireEvent.click(screen.getByRole('button',{name:/^(Stop editing|Done)$/}))
    await settle(()=>restoreButton()?.hasAttribute('disabled')===false,40)
    expect(server.leaseTakes,'the answer is on its way').toBe(0);expect(restoreButton()).toBeEnabled()
    // Stop editing may have saved on its own: only what comes after the press counts.
    const actions=taken,saved=saves();expect(actions).toBe(1);expect(m.confirmNewer).not.toHaveBeenCalled()
    fireEvent.click(restoreButton()!);await advance(250)
    expect(taken,'still waiting').toBe(actions);expect(m.confirmNewer).not.toHaveBeenCalled()
    if(what==='another document is opened meanwhile'){m.peek.mockResolvedValue([]);rerender(page('q'))}
    if(what==='the right to edit is taken meanwhile'){leaseNow=()=>({...vacant(),can_edit:false});await act(async()=>server.push('lease',leaseNow()))}
    await advance(6_000);await settle(()=>false,40)
    if(what==='nothing changes'){await settle(()=>saves()>saved);expect(m.confirmNewer).toHaveBeenCalledOnce();expect(m.confirmNewer.mock.calls[0].slice(0,2)).toEqual(['1',String(1+saved)]);expect(taken).toBe(actions+1);expect(saves()).toBe(saved+1);return}
    expect(saves()).toBe(saved);expect(taken).toBe(actions);expect(m.confirmNewer).not.toHaveBeenCalled()
    m.peek.mockResolvedValue([kept()])
    if(what==='another document is opened meanwhile')rerender(page('p'))
    else{leaseNow=vacant;await act(async()=>server.push('lease',vacant()))}
    await settle(()=>restoreButton()?.hasAttribute('disabled')===false);await advance(3_000)
    expect(restoreButton(),'offered again').toBeEnabled()
    expect(saves()).toBe(saved);expect(taken).toBe(actions);expect(m.confirmNewer).not.toHaveBeenCalled();expect(journal.discardRecovered).not.toHaveBeenCalled()
   })
  })
  // The person chose another document: what they pressed before must not take the keyboard or write in the one they left.
  describe('Restore, and then another document over it',()=>{
   const focused=()=>vi.mocked(HTMLElement.prototype.focus).mock.contexts.filter(at=>(at as Element).tagName==='IFRAME').length
   const leaveRef:{current:((kept?:()=>void,staying?:AbortSignal)=>Promise<NativeLeaveOutcome>)|null}={current:null}
   const page=(onScreen:boolean)=><><button>Budget</button><DocumentOnScreen.Provider value={onScreen}><NativeCraftEditorHost leaveRef={leaveRef} workspaceId="w" pageId="p" humanId="human" enabled/></DocumentOnScreen.Provider></>
   const unlocks=()=>m.port.mock.results.flatMap(made=>(made.value as {setReadOnly:Mock}).setReadOnly.mock.calls).filter(call=>call[0]===false).length
   let taken=0,given=0,takes=0,view:ReturnType<typeof render>
   const editors=()=>m.port.mock.calls.length
   beforeEach(async()=>{
    bundle=WORDCRAFT_KEYBOARD_BUILDS[0].bundle;taken=0;given=0;takes=0;leaseNow=vacant;m.confirmNewer.mockResolvedValue(true)
    actionNow=url=>{if(url.includes('/lease/acquire'))taken++;if(url.includes('/lease/release'))given++;return leaseByAction(url)}
    m.peek.mockResolvedValue([kept()]);journal.recovery.mockResolvedValue([kept()])
    const answer=m.server;m.server=async(input,init)=>{const url=String(input),reply=await answer(input,init);if(url.includes('/lease/acquire')&&takes)await new Promise(resolve=>setTimeout(resolve,takes));if(route(url)==='save')docVersion=String((await reply.clone().json() as {version:string}).version);return reply}
    vi.spyOn(HTMLElement.prototype,'focus')
    view=render(page(true));await settle(()=>restoreButton()?.hasAttribute('disabled')===false)
   })
   afterEach(()=>{vi.mocked(HTMLElement.prototype.focus).mockRestore();bundle='b'.repeat(64)})
   const leave=()=>{fireEvent.pointerDown(screen.getByRole('button',{name:'Budget'}));view.rerender(page(false))}
   const comesBack=async()=>{view.rerender(page(true));await settle(()=>restoreButton()?.hasAttribute('disabled')===false);await advance(3_000);expect(restoreButton(),'offered again').toBeEnabled();expect(journal.discardRecovered).not.toHaveBeenCalled()}
   it('still takes the keyboard and saves for a person who stays',async()=>{
    fireEvent.click(restoreButton()!);await settle(()=>saves()>0)
    expect(saves()).toBe(1);expect(focused()).toBeGreaterThan(0);expect(given).toBe(0)
   })
   it('gives up a Restore that waits for the end of editing',async()=>{
    fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle(()=>hint()&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/})))
    server.leaseTakes=4_000;fireEvent.click(screen.getByRole('button',{name:/^(Stop editing|Done)$/}));await settle(()=>restoreButton()?.hasAttribute('disabled')===false,40)
    expect(server.leaseTakes,'the answer is on its way').toBe(0)
    const before={taken,saved:saves(),focused:focused(),unlocks:unlocks()}
    fireEvent.click(restoreButton()!);await advance(250);leave()
    await advance(6_000);await settle(()=>false,40)
    expect({taken,saved:saves(),focused:focused(),unlocks:unlocks()}).toEqual(before)
    await comesBack();expect({taken,saved:saves(),focused:focused(),unlocks:unlocks()}).toEqual(before)
   })
   it('ends a take-over whose answer comes after that, and gives the edit access back',async()=>{
    takes=2_000;const opened=editors(),before=focused()
    fireEvent.click(restoreButton()!);await advance(500);expect(taken).toBe(1);leave()
    await advance(4_000);await settle(()=>false,40)
    expect(editors(),'no second editor').toBe(opened);expect({given,saved:saves(),focused:focused()-before,unlocks:unlocks()}).toEqual({given:1,saved:0,focused:0,unlocks:0})
    expect(screen.queryByRole('alert')).toBeNull();await comesBack();expect(taken).toBe(1);expect(saves()).toBe(0)
   })
   // The view that opens after Stop editing is there for a moment before the next document is. Clicked into, it would take
   // the keys and tell nobody.
   describe('while the document opens to view after Stop editing',()=>{
    let before:Element|null,seen:string[]
    const view2=()=>[...document.querySelectorAll('iframe')].find(at=>at!==before&&at.style.opacity!=='0')
    const locked=()=>view2()?.hasAttribute('inert')
    /** Every 10 ms, so that no moment of it is passed over. */
    const until=async(done:()=>boolean,ms=6_000)=>{for(let at=0;at<ms&&!done();at+=10){await advance(10);const now=view2();if(now)seen.push(now.hasAttribute('inert')?'locked':'open')}}
    beforeEach(async()=>{
     fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle(()=>hint()&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/})))
     before=frame();seen=[]
     server.leaseTakes=4_000;fireEvent.click(screen.getByRole('button',{name:/^(Stop editing|Done)$/}));await settle(()=>restoreButton()?.hasAttribute('disabled')===false,40)
     expect(server.leaseTakes,'the answer is on its way').toBe(0);expect(view2()).toBeUndefined()
    })
    it.each(['on its own','with a Restore that waits'] as const)('%s, it is locked for a person who leaves',async how=>{
     if(how==='with a Restore that waits'){fireEvent.click(restoreButton()!);await advance(250)}
     let outcome:NativeLeaveOutcome|undefined;void leaveRef.current!().then(answer=>{outcome=answer})
     await until(()=>outcome!==undefined);await advance(10);seen.push(locked()?'locked':'open')
     expect(outcome).toEqual({state:'left'});expect(new Set(seen)).toEqual(new Set(['locked']))
     // The page did not go after all.
     await advance(LEFT_STAYS_MS+100);expect(view2()).toBeDefined();expect(locked()).toBe(false)
    })
    it('is unlocked at once for a person who stays',async()=>{
     const staying=new AbortController();let outcome:NativeLeaveOutcome|undefined;void leaveRef.current!(undefined,staying.signal).then(answer=>{outcome=answer})
     await until(()=>locked()===true);expect(outcome).toBeUndefined();expect(locked()).toBe(true)
     staying.abort();await until(()=>outcome!==undefined,300)
     expect(outcome).toEqual({state:'unsaved',reason:'save-unconfirmed'});await advance(10);expect(locked()).toBe(false)
    })
    // One of the two orders has the one who stays answered last.
    it.each([0,1])('stays locked for one of two who ask at once when the other one stays (%i)',async stays=>{
     const staying=new AbortController();const answers:string[]=[]
     for(const who of [0,1]){void leaveRef.current!(undefined,who===stays?staying.signal:undefined).then(answer=>answers.push(answer.state));await advance(50)}
     await until(()=>locked()===true);staying.abort();await until(()=>answers.length===2,300)
     expect([...answers].sort()).toEqual(['left','unsaved']);expect(locked()).toBe(true)
     await advance(LEFT_STAYS_MS+100);expect(locked()).toBe(false)
    })
    // The third one asks after the first of two was answered, while the other one still waits.
    it.each((['left','unsaved'] as const).flatMap(first=>(['left','unsaved'] as const).flatMap(second=>(['left','unsaved'] as const).map(third=>[first,second,third] as const))))('decides for all who ask when a third one asks between two answers (%s, %s, then %s)',async(first,second,third)=>{
     const answers:(string|undefined)[]=[],stay=[0,1,2].map(()=>new AbortController()),answered=()=>answers.filter(Boolean).length
     const ask=(who:number)=>void leaveRef.current!(undefined,stay[who].signal).then(answer=>{answers[who]=answer.state})
     ask(0);await advance(50);ask(1)
     if(first==='unsaved')stay[0].abort()
     // Which of the two is answered first depends on the moment each one asked.
     await until(()=>answered()>0);expect(answered(),'the other one still waits').toBe(1)
     const one=answers[0]?0:1,other=1-one
     if(third==='unsaved')stay[2].abort()
     ask(2);if(second==='unsaved')stay[other].abort()
     await until(()=>answered()===3);expect([answers[one],answers[other],answers[2]]).toEqual([first,second,third])
     await until(()=>view2()!==undefined);await until(()=>false,100)
     if([first,second,third].every(answer=>answer==='unsaved')){expect(locked()).toBe(false);return}
     expect(new Set(seen)).toEqual(new Set(['locked']))
     await advance(LEFT_STAYS_MS+100);expect(locked()).toBe(false)
    })
    it('is unlocked at once for a person who was let go, asks again and stays',async()=>{
     const answers:string[]=[];void leaveRef.current!().then(answer=>answers.push(answer.state))
     await until(()=>answers.length===1);expect(locked()).toBe(true)
     const staying=new AbortController();staying.abort()
     void leaveRef.current!(undefined,staying.signal).then(answer=>answers.push(answer.state));await until(()=>answers.length===2,300)
     expect(answers).toEqual(['left','unsaved']);await advance(10);expect(locked()).toBe(false)
    })
    it('stays locked for its full time after the last of two who may leave one after the other',async()=>{
     const answers:string[]=[],ask=()=>void leaveRef.current!().then(answer=>answers.push(answer.state))
     ask();await until(()=>answers.length===1);expect(locked()).toBe(true)
     await advance(LEFT_STAYS_MS-100);expect(locked()).toBe(true)
     ask();await until(()=>answers.length===2,50);expect(answers).toEqual(['left','left'])
     // Past the end of the first one's time.
     await advance(LEFT_STAYS_MS-100);expect(locked()).toBe(true)
     await advance(200);expect(locked()).toBe(false)
    })
    it('is open from the first moment when nobody leaves',async()=>{
     await until(()=>view2()!==undefined);await until(()=>false,300)
     expect(new Set(seen)).toEqual(new Set(['open']))
    })
   })
   // A Word document stays on top until it has answered whether it may be left: that waits for what is under way.
   it.each(['waits for the end of editing','is under way'] as const)('is left at once when asked to while a Restore %s',async when=>{
    if(when==='is under way')takes=2_000
    else{
     fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle(()=>hint()&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/})))
     server.leaseTakes=4_000;fireEvent.click(screen.getByRole('button',{name:/^(Stop editing|Done)$/}));await settle(()=>restoreButton()?.hasAttribute('disabled')===false,40)
    }
    const before={saved:saves(),focused:focused(),unlocks:unlocks()},held=taken-given;let outcome:NativeLeaveOutcome|undefined
    fireEvent.click(restoreButton()!);await advance(250);fireEvent.pointerDown(screen.getByRole('button',{name:'Budget'}))
    void leaveRef.current!().then(answer=>{outcome=answer})
    await advance(1_000);expect(outcome,'the answer is on its way').toBeUndefined()
    await settle(()=>outcome!==undefined,400);await settle(()=>false,20)
    expect(outcome).toEqual({state:'left'});expect({saved:saves(),focused:focused(),unlocks:unlocks()}).toEqual(before);expect(taken-given,'no edit access is kept').toBe(when==='is under way'?0:held)
    expect(journal.discardRecovered).not.toHaveBeenCalled()
   })
   // The edit access was granted, and the very next question about it fails: an open document would go on renewing it.
   describe.each(['Restore','Restore, and leaves','Edit'] as const)('the answer after the grant is lost for a person who presses %s',what=>{
    it.each([true,false])('gives the edit access back (confirmed: %s)',async confirmed=>{
     const answer=m.server;let lost=0,refused=0
     m.server=async(input,init)=>{const url=String(input)
      if(taken===1&&route(url)==='lease'&&!lost){lost++;await new Promise(answered=>setTimeout(answered,500));throw TypeError('Failed to fetch')}
      if(!confirmed&&url.includes('/lease/release')){refused++;return json({error:'busy'},503)}
      return answer(input,init)}
     const before={focused:focused(),opened:editors()}
     fireEvent.click(what==='Edit'?screen.getByRole('button',{name:'Edit'}):restoreButton()!)
     await settle(()=>lost>0,100);if(what==='Restore, and leaves')leave()
     await settle(()=>(confirmed?given:refused)>0,100);await settle(()=>false,20)
     expect({taken,lost,given,refused}).toEqual({taken:1,lost:1,given:confirmed?1:0,refused:confirmed?0:1})
     expect({saved:saves(),unlocks:unlocks(),focused:focused(),opened:editors()}).toEqual({saved:0,unlocks:0,...before})
     if(confirmed&&what==='Restore, and leaves')expect(screen.queryByRole('alert')).toBeNull()
     else expect(screen.getByRole('alert')).toHaveTextContent('Taking over editing did not finish.')
    })
   })
   it('finishes one whose editor is open already without the keyboard, and stops editing at once',async()=>{
    const opened=editors(),before=focused()
    fireEvent.click(restoreButton()!);await settle(()=>editors()>opened);leave()
    await settle(()=>given>0);await settle(()=>false,40)
    expect(focused()).toBe(before);expect(given).toBe(1);expect(saves()).toBe(1)
    view.rerender(page(true));await settle(()=>Boolean(screen.queryByRole('button',{name:'Edit'})))
    expect(screen.getByRole('button',{name:'Edit'})).toBeEnabled();expect(focused()).toBe(before)
   })
   it('does not ask again by itself for the edit access of an earlier session',async()=>{
    leaseNow=()=>({...vacant(),holder:{...holder,live:false},expires_at:new Date(Date.now()+5_000).toISOString()});await act(async()=>server.push('lease',leaseNow()))
    const answer=actionNow;actionNow=url=>url.includes('/lease/acquire')?(taken++,json({error:'held'},409)):answer(url)
    fireEvent.click(restoreButton()!);await settle(()=>taken>0);await advance(500);const asked=taken;leave()
    await advance(20_000);expect(taken).toBe(asked);expect(saves()).toBe(0)
   })
   it('leaves the keyboard where the person went meanwhile, and restores all the same',async()=>{
    takes=1_000;const before=focused()
    fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle(()=>hint()&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/})));const typed=focused();expect(typed).toBeGreaterThan(before)
    server.leaseTakes=4_000;fireEvent.click(screen.getByRole('button',{name:/^(Stop editing|Done)$/}));await settle(()=>restoreButton()?.hasAttribute('disabled')===false,40)
    const saved=saves();fireEvent.click(restoreButton()!);await advance(250);fireEvent.pointerDown(screen.getByRole('button',{name:'Budget'}))
    await advance(6_000);await settle(()=>saves()>saved);expect(saves()).toBe(saved+1);expect(focused()).toBe(typed)
   })
  })
  it('is not offered to a person who may not edit any more',async()=>{
   await editing()
   leaseNow=()=>({...vacant(),can_edit:false})
   await act(async()=>server.push('lease',{...vacant(),can_edit:false}));await settle(()=>!hint())
   expect(hint()).toBe(false);if(restoreButton())expect(restoreButton()).toBeDisabled()
  })
 })
 it('says at once that this browser keeps unsaved changes, with when, and offers Restore',async()=>{
  leaseNow=vacant;m.peek.mockResolvedValue([kept()])
  show()
  await settle(()=>barText().includes('Copy from'))
  expect(barText()).toMatch(/Copy from \d{1,2}:\d{2}:\d{2}.*Some of your latest changes may be missing, also ones typed before that time\. The last word or value may be only partly there/)
  expect(screen.getByRole('button',{name:'Restore'})).toBeEnabled()
  expect(screen.getByRole('button',{name:'Restore my changes'})).toBeInTheDocument()
  // Nothing was opened for writing, and nothing erased.
  expect(m.journal).not.toHaveBeenCalled();expect(journal.discardRecovered).not.toHaveBeenCalled()
 })
 it('says nothing for a kept draft the server already holds',async()=>{
  leaseNow=vacant;m.peek.mockResolvedValue([kept({bytes:Uint8Array.from(atob(bytes),c=>c.charCodeAt(0))})])
  show()
  await advance(2_000);await settle(()=>false,40)
  expect(barText()).not.toContain('unsaved changes')
 })
 it('a session whose lease went to someone else says who edits now and that the changes are kept',async()=>{
  leaseNow=jana;m.peek.mockResolvedValue([kept()])
  show()
  await settle(()=>barText().includes('Jana is editing now · your changes are kept'))
  expect(barText()).toContain('Jana is editing now · your changes are kept')
  expect(screen.getByRole('button',{name:'Restore my changes'})).toBeDisabled()
  expect(screen.queryByRole('button',{name:'Restore'})).toBeNull()
 })
})
describe('Restore',()=>{
 it('on the same base version opens the draft in the editor and saves it',async()=>{
  leaseNow=vacant;const row=kept();m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  leaseNow=mineLease
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await settle(()=>saves()>0&&journal.discardRecovered.mock.calls.length>0)
  expect(m.confirmNewer).not.toHaveBeenCalled()
  // The editor opened on the kept bytes, not the server's.
  expect(saves()).toBe(1);expect(journal.discardRecovered).toHaveBeenCalledWith(row)
  await settle(()=>/Saved/.test(barText()))
  expect(barText()).toMatch(/Saved/)
 })
 it('over a newer version asks first; No keeps the draft and saves nothing, Yes saves it on top',async()=>{
  leaseNow=vacant;docVersion='2';const row=kept();m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await advance(2_000)
  expect(m.confirmNewer).toHaveBeenCalledWith('1','2','unknown',false);expect(saves()).toBe(0);expect(server.count('action')).toBe(0)
  expect(screen.getByRole('button',{name:'Restore my changes'})).toBeInTheDocument()
  m.confirmNewer.mockResolvedValue(true);leaseNow=mineLease
  fireEvent.click(screen.getByRole('button',{name:'Restore my changes'}))
  await settle(()=>saves()>0&&journal.discardRecovered.mock.calls.length>0)
  expect(saves()).toBe(1);expect(journal.discardRecovered).toHaveBeenCalledWith(row)
 })
 it('says that history is turned off when it asks, and asks once however often Restore is clicked',async()=>{
  leaseNow=vacant;docVersion='2';const row=kept();m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  const answer=m.server
  m.server=async(input,init)=>String(input).includes('/document/versions?')?new Response('{"error":"native version history is not enabled","code":"version_history_off"}',{status:404}):answer(input,init)
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  const button=screen.getByRole('button',{name:'Restore'})
  fireEvent.click(button);fireEvent.click(button)
  await settle(()=>m.confirmNewer.mock.calls.length>0)
  await advance(500)
  expect(m.confirmNewer.mock.calls).toEqual([['1','2','off',false]])
 })
 it('asks again when somebody saved while the person decided, and saves nothing on No',async()=>{
  leaseNow=vacant;docVersion='2';const row=kept();m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  actionNow=leaseByAction
  m.confirmNewer.mockImplementationOnce(async()=>{docVersion='3';return true}).mockResolvedValueOnce(false)
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await settle(()=>m.confirmNewer.mock.calls.length>1)
  expect(m.confirmNewer.mock.calls).toEqual([['1','2','unknown',false],['1','3','unknown',false]])
  await advance(2_000)
  expect(saves()).toBe(0);expect(journal.discardRecovered).not.toHaveBeenCalled()
 })
 it('counts the answer when the reader moved to a newer version while the question was open',async()=>{
  leaseNow=vacant;docVersion='2';const row=kept();m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  actionNow=leaseByAction
  let answer!:(yes:boolean)=>void
  m.confirmNewer.mockImplementationOnce(()=>new Promise<boolean>(resolve=>{answer=resolve})).mockResolvedValueOnce(true)
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await settle(()=>m.confirmNewer.mock.calls.length>0)
  // Somebody saves; the lease event makes the reader open the new version behind the question.
  const readers=m.port.mock.calls.length
  docVersion='3';server.push('lease',vacant())
  await settle(()=>m.port.mock.calls.length>readers);await advance(500)
  expect(m.port.mock.calls.length).toBeGreaterThan(readers)
  await act(async()=>{answer(true)})
  await settle(()=>saves()>0&&journal.discardRecovered.mock.calls.length>0)
  expect(m.confirmNewer.mock.calls).toEqual([['1','2','unknown',false],['1','3','unknown',false]])
  expect(saves()).toBe(1);expect(journal.discardRecovered).toHaveBeenCalledWith(row)
 })
 it('does not ask again, and saves nothing, when giving the edit access back was not confirmed',async()=>{
  leaseNow=vacant;docVersion='2';const row=kept();m.peek.mockResolvedValue([row]);journal.recovery.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  // The server still names this editor as the holder after the release.
  actionNow=()=>{leaseNow=mineLease;return json(mineLease())}
  m.confirmNewer.mockImplementationOnce(async()=>{docVersion='3';return true})
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await settle(()=>Boolean(screen.queryByText(/Editing could not be released with confirmation/)))
  expect(screen.getByText(/Editing could not be released with confirmation/)).toBeInTheDocument()
  expect(m.confirmNewer).toHaveBeenCalledOnce();expect(saves()).toBe(0);expect(journal.discardRecovered).not.toHaveBeenCalled()
 })
})
describe('a lost network',()=>{
 it('keeps the editor on screen read-only with the offline bar, and on reconnect re-saves the change',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  await goOffline()
  act(()=>options.at(-1)!.onChanged('typed','doc'))
  await untilKept()
  expect(barText()).toContain('Offline. Typing is paused. Your earlier changes are kept in this browser.')
  expect(barText()).not.toContain('Not connected')
  // Still on screen; the editor itself is read-only.
  const port=m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}
  expect(contentVisible()).toBe(true);expect(port.setReadOnly.mock.calls.at(-1)?.[0]).toBe(true)
  const offlineSaves=saves()
  // While away the lease lapsed; nobody took it.
  leaseNow=vacant
  await comeBack()
  leaseNow=mineLease
  await settle(()=>saves()>offlineSaves&&/Saved/.test(barText()),600)
  expect(saves()).toBeGreaterThan(offlineSaves)
  // A fresh take-over that opened the kept draft (read from the journal before mounting), then saved it.
  expect(server.count('action')).toBe(2);expect(journal.recovery).toHaveBeenCalledTimes(2)
  expect(barText()).toMatch(/Saved/);expect(barText()).not.toContain('Offline')
  expect((m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]).toBe(false)
 })
 it('only offers a copy from before the tab was away when the network goes while access is being checked again',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  server.posts=503
  act(()=>options.at(-1)!.onChanged('typed','doc'));await settle(()=>journal.persist.mock.calls.length>0)
  const visibility=vi.spyOn(document,'visibilityState','get').mockReturnValue('hidden')
  try{
   act(()=>{document.dispatchEvent(new Event('visibilitychange'))});await advance(500)
   server.stall.add('document')
   visibility.mockReturnValue('visible');act(()=>{document.dispatchEvent(new Event('visibilitychange'))})
   await settle(()=>!contentVisible(),40)
   expect(contentVisible(),'access is being checked: what is typed now is not kept').toBe(false)
   const copies=journal.persist.mock.calls.length
   server.stall.clear();await goOffline();await untilKept()
   expect(barText()).toContain('Offline. Typing is paused.');expect(barText(),'an older copy is not called these changes').not.toContain('kept in this browser')
   expect(journal.persist,'no new copy was made').toHaveBeenCalledTimes(copies)
   server.posts=0
   const offlineSaves=saves();leaseNow=vacant
   await comeBack();leaseNow=mineLease
   await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore my changes'})),600);await advance(5_000)
   expect(screen.getByRole('button',{name:'Restore my changes'})).toBeInTheDocument()
   expect(saves(),'the older copy is not saved by itself').toBe(offlineSaves);expect(server.count('action')).toBe(1)
  }finally{visibility.mockRestore()}
 })
 it('only offers the copy of an editor that was locked before the network went',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  server.posts=503
  act(()=>options.at(-1)!.onChanged('typed','doc'));await settle(()=>journal.persist.mock.calls.length>0)
  // Somebody else takes the document over: this editor is captured and locked, well before the loss.
  leaseNow=jana;server.push('lease',jana())
  await settle(()=>(m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]===true);await advance(1_000)
  const offlineSaves=saves()
  await goOffline();await advance(20_000)
  server.posts=0;leaseNow=vacant
  await comeBack();leaseNow=mineLease
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore my changes'})),600);await advance(5_000)
  expect(screen.getByRole('button',{name:'Restore my changes'})).toBeInTheDocument()
  expect(saves(),'the older copy is not saved by itself').toBe(offlineSaves);expect(server.count('action')).toBe(1)
 })
 it.each(['refused','taken over','taken over while the copy was being made'])('only offers the copy when the server had answered before the network went (%s)',async(how)=>{
  await edit()
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  server.posts=503
  act(()=>options.at(-1)!.onChanged('typed','doc'));await settle(()=>journal.persist.mock.calls.length>0)
  const port=m.port.mock.results.at(-1)!.value as {setReadOnly:Mock;snapshot:Mock},locked=()=>frame()!.hasAttribute('inert')||port.setReadOnly.mock.calls.at(-1)?.[0]===true,asked=server.count('lease')
  if(how==='refused')leaseNow=()=>json({error:'native Craft access denied'},403)
  else server.leaseTakes=7_000
  if(how.endsWith('being made')){const now=port.snapshot.getMockImplementation()!;port.snapshot.mockImplementation(async(...args:unknown[])=>{await new Promise(resolve=>setTimeout(resolve,4_000));return now(...args)})}
  // The lease lapses, the page asks and stops the input: for the refusal, or because the answer takes too long.
  await settle(()=>locked(),1_500);expect(locked()).toBe(true);expect(server.count('lease')).toBeGreaterThan(asked)
  if(how!=='refused'){leaseNow=jana;await advance(2_500)}
  // The last save may still be asked about while the copy is made; from here on nothing may be written.
  await goOffline();await advance(20_000);const offlineSaves=saves()
  server.posts=0;leaseNow=vacant
  await comeBack();leaseNow=mineLease
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore my changes'})),600);await advance(5_000)
  expect(screen.getByRole('button',{name:'Restore my changes'})).toBeInTheDocument()
  expect(saves(),'the older copy is not saved by itself').toBe(offlineSaves);expect(server.count('action')).toBe(1)
 })
 it('puts the work back by itself when the lease lapsed only because nothing came back',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  for(const name of ['save','reauthorize','lease','proposals','document'] as const)server.stall.add(name)
  act(()=>options.at(-1)!.onChanged('typed','doc'));await settle(()=>journal.persist.mock.calls.length>0)
  const port=m.port.mock.results.at(-1)!.value as {setReadOnly:Mock},locked=()=>frame()!.hasAttribute('inert')||port.setReadOnly.mock.calls.at(-1)?.[0]===true
  await settle(locked,1_500);expect(locked()).toBe(true)
  await goOffline();await advance(20_000);const offlineSaves=saves()
  server.stall.clear();leaseNow=vacant
  await comeBack();leaseNow=mineLease
  await settle(()=>saves()>offlineSaves,900)
  expect(saves()).toBeGreaterThan(offlineSaves)
 })
 it('says of a Word document, not of a Sheet, that it is hidden after a minute',async()=>{
  await edit();await goOffline();await advance(61_000)
  expect(document.body.textContent).toContain('Offline for over a minute, so the document is hidden until the connection is back.')
  expect(document.body.textContent).not.toMatch(/\bSheet\b/)
 })
 it('when someone saved meanwhile keeps the draft and offers Restore my changes instead of saving',async()=>{
  await edit()
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  await goOffline()
  act(()=>options.at(-1)!.onChanged('typed','doc'))
  await untilKept()
  expect(contentVisible()).toBe(true)
  const offlineSaves=saves()
  leaseNow=vacant;docVersion='2'
  await comeBack()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore my changes'})),600)
  expect(screen.getByRole('button',{name:'Restore my changes'})).toBeInTheDocument()
  await advance(5_000)
  expect(saves()).toBe(offlineSaves);expect(journal.discardRecovered).not.toHaveBeenCalled();expect(server.count('action')).toBe(1)
  expect(barText()).toMatch(/Copy from \d{1,2}:\d{2}:\d{2}.*Some of your latest changes may be missing, also ones typed before that time\. The last word or value may be only partly there/);expect(barText()).not.toContain('Offline')
 })
})
describe('the kept copy of changes that went back into the editor',()=>{
 // Saves go through the scripted server, not jsdom's XMLHttpRequest upload.
 beforeEach(()=>{vi.stubGlobal('XMLHttpRequest',undefined)})
 /** The browser's draft storage: a row per editor, and nothing is removed through a journal that was closed. */
 function draftStore(...first:NativeRecovery[]){
  const rows=new Map(first.map(row=>[row.source!.id,row]));let opened=0
  m.journal.mockImplementation(async()=>{
   const id=`editor-${++opened}`;let open=true
   const own={...journal,
    persist:vi.fn(async(draft:NativeDraft)=>{await journal.persist(draft);rows.set(id,{draft,actions:['compare','copy'],source:{id,snapshot:draft.editorRevision},savedAt:Date.now()})}),
    confirm:vi.fn(async(draft:NativeDraft)=>{if(rows.get(id)?.draft.editorRevision===draft.editorRevision)rows.delete(id)}),
    recovery:vi.fn(async()=>[...rows.values()].filter(row=>row.source!.id!==id)),
    discardRecovered:vi.fn(async(row:NativeRecovery)=>{if(!open)throw Error('closed');rows.delete(row.source!.id)}),
    close:vi.fn(async()=>{open=false})}
   return own
  })
  return rows
 }
 async function restore(row:NativeRecovery){
  leaseNow=vacant;m.peek.mockResolvedValue([row])
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  leaseNow=mineLease
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
 }
 it('goes when the server has it, although the person typed on while it was being saved',async()=>{
  const row=kept(),rows=draftStore(row),answer=m.server
  let typed=false
  m.server=async(input,init)=>{
   const reply=await answer(input,init)
   if(route(String(input))==='save'&&!typed){typed=true;act(()=>options.at(-1)!.onChanged('typed on','doc'))}
   return reply
  }
  await restore(row)
  await settle(()=>saves()>0);await advance(1_000)
  expect(typed).toBe(true)
  expect(rows.has('row-1')).toBe(false)
 })
 it('stays while neither the server nor this browser holds the work anywhere else',async()=>{
  const row=kept(),rows=draftStore(row)
  journal.persist.mockRejectedValue(new DOMException('full','QuotaExceededError'));server.posts=503
  await restore(row)
  await settle(()=>saves()>0);await advance(10_000)
  expect(saves()).toBeGreaterThan(0)
  expect(rows.has('row-1')).toBe(true)
 })
 it.each([['user:human',true],['user:jana',false]])('asks naming the person only for their own newer version (%s)',async(actorId,own)=>{
  leaseNow=vacant;docVersion='3';m.peek.mockResolvedValue([kept()])
  const answer=m.server
  m.server=async(input,init)=>String(input).includes('/document/versions?')?json({currentVersion:'3',truncated:false,versions:[{version:'3',createdAt:'2026-12-26T18:00:00Z',current:true,author:{actorId,kind:'human',displayName:'P'}}]}):answer(input,init)
  show()
  await settle(()=>Boolean(screen.queryByRole('button',{name:'Restore'})))
  fireEvent.click(screen.getByRole('button',{name:'Restore'}))
  await settle(()=>m.confirmNewer.mock.calls.length>0)
  expect(m.confirmNewer.mock.calls).toEqual([['1','3','on',own]])
 })
})
// D14 (2026-12-17, round 5): after an outage with nothing unsaved, a tab that was editing edits again,
// when the document is still on that version and nobody else took it; otherwise it stays plainly view only.
describe('back after a lost network with nothing unsaved',()=>{
 // The editor renders exactly the server version and nothing was typed: its capture is that version.
 beforeEach(()=>{
  const base=m.port.getMockImplementation()!,server=Uint8Array.from(atob(bytes),c=>c.charCodeAt(0))
  m.port.mockImplementation((o:NativeEditorPortOptions)=>{const p=base(o) as {bootstrap:Mock;snapshot:Mock};const clean={bytes:server,editorRevision:'initial',documentId:'doc',nativeState:'n1'};p.bootstrap.mockResolvedValue(clean);p.snapshot.mockResolvedValue(clean);return p})
 })
 async function offlineClean(){
  const asked=server.count('sessions')
  await goOffline()
  const readOnly=()=>(m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]===true
  for(let i=0;i<40&&!(readOnly()&&barText().includes('Offline. Typing is paused.'));i++)await settle(()=>false,25)
  expect(barText()).toContain('Offline. Typing is paused.');expect(barText()).not.toContain('kept in this browser')
  // Word is locked once its lease lapses. The connection itself is given up a little later, when it is opened anew.
  await settle(()=>server.count('sessions')>asked,1_500);expect(server.count('sessions')).toBeGreaterThan(asked)
 }
 it('reopens a Word reader after a lease event needs a read while offline',async()=>{
  leaseNow=vacant
  show()
  await settle(()=>contentVisible()&&Boolean(server.stream))
  expect(contentVisible()).toBe(true)
  const opened=server.count('sessions'),reads=server.count('document')
  // An agent takes the lease. Its event is already buffered but the read fails.
  online=false;server.reachable=false
  server.push('lease',vacant())
  await settle(()=>server.count('document')>reads)
  expect(server.count('document')).toBeGreaterThan(reads)
  act(()=>{window.dispatchEvent(new Event('offline'))})
  await advance(200)
  docVersion='2'
  await comeBack()
  await settle(()=>server.count('sessions')>opened&&contentVisible()&&options.at(-1)?.scope.baseVersion==='2')
  expect(server.count('sessions')).toBeGreaterThan(opened)
  expect(contentVisible()).toBe(true)
  expect(options.at(-1)?.scope.baseVersion).toBe('2')
  expect(saves()).toBe(0)
 })
 // The lease is back before its editor has opened: editing is back once that editor takes input.
 const unlocked=()=>(m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]===false&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/}))
 it('takes the editing back by itself, without a save',async()=>{
  await edit()
  await offlineClean()
  leaseNow=vacant
  await comeBack()
  leaseNow=mineLease
  await settle(()=>server.count('action')>1&&unlocked(),600)
  expect(server.count('action')).toBe(2)
  expect(screen.getByRole('button',{name:/^(Stop editing|Done)$/})).toBeInTheDocument()
  expect((m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]).toBe(false)
  expect(saves()).toBe(0)
 })
 // D15: the lease is still this tab's earlier session's (its stream closed with the network) until it lapses,
 // and the server refuses a take-over before then. The bar says editing is being resumed, and nothing is
 // asked before the lapse, so nothing is refused.
 it('while the earlier session lapses says it is resuming, and takes it back at the lapse without a refusal',async()=>{
  await edit()
  await offlineClean()
  const lapse=Date.now()+10_000
  const ended=()=>({can_edit:true,holder:{...holder,live:false},mine:false,generation:'7',can_write:false,acquired_at:new Date().toISOString(),expires_at:new Date(lapse).toISOString(),handoff_requested_by:[]})
  let refused=0,taken=false
  leaseNow=()=>taken?mineLease():Date.now()<lapse?ended():vacant()
  actionNow=()=>{if(Date.now()<lapse){refused++;return json({error:'native editor lease changed'},409)}taken=true;return json(mineLease())}
  const actions=server.count('action')
  await comeBack()
  await settle(()=>barText().includes('Reconnecting · resuming editing…'),300)
  expect(barText()).toContain('Reconnecting · resuming editing…')
  expect(barText()).not.toContain('View only')
  expect(screen.queryByText(/Your earlier session ends in a moment/)).toBeNull()
  expect(screen.queryByRole('button',{name:/^(Take over editing|Edit)$/})??{disabled:true}).toHaveProperty('disabled',true)
  await settle(()=>unlocked(),1_200)
  expect(screen.getByRole('button',{name:/^(Stop editing|Done)$/})).toBeInTheDocument()
  expect(refused,'nothing is asked before the earlier session lapsed').toBe(0)
  expect(server.count('action')-actions).toBe(1)
  expect(barText()).not.toContain('Reconnecting')
  expect(saves()).toBe(0)
 })
 it('inside the Artifacts frame the header says it is reconnecting while the editing is resumed',async()=>{
  await edit(true)
  await offlineClean()
  expect(chip()).toBe('Status: Offline. Typing is paused.')
  const lapse=Date.now()+10_000
  const ended=()=>({can_edit:true,holder:{...holder,live:false},mine:false,generation:'7',can_write:false,acquired_at:new Date().toISOString(),expires_at:new Date(lapse).toISOString(),handoff_requested_by:[]})
  leaseNow=()=>Date.now()<lapse?ended():vacant()
  await comeBack()
  await settle(()=>chip()==='Status: Reconnecting…',300)
  expect(chip()).toBe('Status: Reconnecting…')
 })
 it('stays view only when the document moved on meanwhile',async()=>{
  await edit()
  await offlineClean()
  leaseNow=vacant;docVersion='2'
  await comeBack()
  await settle(()=>false,200)
  expect(server.count('action')).toBe(1)
  expect(screen.queryByRole('button',{name:/^(Stop editing|Done)$/})).toBeNull()
  expect(barText()).not.toContain('Offline')
 })
 it('stays view only when someone else took the editing meanwhile',async()=>{
  await edit()
  await offlineClean()
  leaseNow=jana
  await comeBack()
  await settle(()=>false,200)
  expect(server.count('action')).toBe(1)
  expect(barText()).toContain('Jana')
 })
})
// D13 (2026-12-17, round 5): a slow save says "saving…" until it is answered, also when the person types on.
describe('a save still on its way',()=>{
 it('keeps saying saving… while it runs, through a further edit',async()=>{
  vi.stubGlobal('XMLHttpRequest',undefined)
  await edit()
  server.stall.add('save')
  act(()=>options.at(-1)!.onChanged('typed','doc'))
  await settle(()=>barText().includes('Editing · saving…'),100)
  expect(barText()).toContain('Editing · saving…')
  act(()=>options.at(-1)!.onChanged('typed-more','doc'))
  await advance(3_000)
  expect(barText()).toContain('Editing · saving…')
  expect(barText()).not.toContain('not saved yet')
 })
})

// Writes and renewals fail while everything else goes on: a server that is starting again, a proxy in trouble.
describe('Word through an outage of writes',()=>{
 it.each([['a short one',20_000],['one longer than the access may stay unconfirmed',90_000]])('keeps the text of a person who pressed Back and stayed: %s',async(_,lasts)=>{
  m.confirmLeave.mockResolvedValue(false)
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled leaveRef={guard.leaveRef} onStatus={guard.onStatus}/>}</DocumentLeaveGuard>)
  await advance(50);server.push('lease',mineLease());await advance(50)
  fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}))
  await settle(()=>contentVisible()&&server.count('action')>0&&!screen.queryByRole('button',{name:/^(Take over editing|Edit)$/}))
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  server.posts=503;act(()=>options.at(-1)!.onChanged('typed','doc'));await advance(200)
  const retry=vi.fn();let now=true;act(()=>{now=navigationAllowed(retry)})
  await advance(lasts)
  expect(now).toBe(false);expect(m.confirmLeave).toHaveBeenCalled();expect(retry).not.toHaveBeenCalled()
  // Past the bound it was hidden, and shown again only by a fresh admission.
  expect(contentVisible()).toBe(true);expect(server.count('sessions')>1).toBe(lasts>60_000)
  expect(screen.queryByText(/The connection was closed|connection to the editor ended/)).toBeNull()
  const failed=saves();server.posts=0
  await advance(30_000);await settle(()=>saves()>failed&&/Saved/.test(barText()),600)
  expect(saves()).toBeGreaterThan(failed);expect(barText()).toMatch(/Saved/);expect(contentVisible()).toBe(true)
 })
})
/** At 5 s the stream breaks and its recovery asks for the access; that answer is on its way for 26 s. */
async function sharedAnswer(how:string){
 await advance(5_000);server.renewalTakes=26_000;server.dropStream();await advance(1_000)
 expect(server.count('reauthorize')).toBe(1)
 // From here on nothing confirms the access: read was taken away, and no answer says so.
 for(const name of ['lease','document','sessions'] as const)server.stall.add(name)
 if(how==='503')server.posts=503;else server.stall.add('reauthorize')
}
describe('an answer shared with the recovery of the stream',()=>{
 it.each([['reader','503'],['reader','stall'],['editor','503'],['editor','stall']])('counts from when it was asked for (%s, %s)',async(who,how)=>{
  if(who==='reader'){leaseNow=vacant;show();await settle(()=>contentVisible()&&Boolean(server.stream))}else await edit()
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
 const wake=async()=>{act(()=>options.at(-1)!.onChanged('typed','doc'));await advance(100);server.calls.length=0;vi.setSystemTime(Date.now()+10*60_000);await advance(1_000)}
 it('hides at once, asks, and goes on in the same editor with what was typed',async()=>{
  await edit();server.renewalTakes=2_000;server.stall.add('document');const before=frame(),opened=options.length
  await wake();expect(contentVisible()).toBe(false);expect(server.count('reauthorize')).toBe(1)
  await advance(4_000);expect(contentVisible()).toBe(false)
  // A fresh read is what shows it again.
  server.stall.clear();await advance(15_000);await settle(()=>contentVisible()&&server.count('save')>0,200)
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
   server.calls.length=0;act(()=>{options.at(-1)!.onChanged('typed','doc');document.dispatchEvent(new Event('visibilitychange'))})
   if(outage)server.posts=503
   await advance(45_000);expect(server.count('save')).toBe(0)
   server.posts=0;visibility.mockReturnValue('visible');release();act(()=>{document.dispatchEvent(new Event('visibilitychange'))})
   await advance(5_000);await settle(()=>server.count('save')>0&&contentVisible(),200)
   expect(server.count('save')).toBeGreaterThan(0);expect(contentVisible()).toBe(true)
   expect(screen.queryByText(/original editor stays locked/)).toBeNull();expect(server.count('sessions')).toBe(0)
  }finally{visibility.mockRestore()}
 })
})

/** Only the server is gone: the browser stays online and says nothing when the server is back. */
describe('Word after the server was gone and the network was not',()=>{
 /** Every request that saves or asks about a save, in order. */
 let writes:Array<{ask:boolean;attempt:string}>=[]
 /** What the server says when asked about a save whose outcome is not known. */
 let landed=true
 beforeEach(()=>{
  writes=[];landed=true
  // Saves go through the scripted server, not jsdom's XMLHttpRequest upload.
  vi.stubGlobal('XMLHttpRequest',undefined)
  const answer=m.server
  m.server=async(input,init)=>{
   if(route(String(input))==='save'){
    const ask=String(input).includes('document/reconcile')
    writes.push({ask,attempt:String(JSON.parse(String(init.body)).attemptId)})
    if(ask&&!landed&&server.reachable&&!server.posts){server.calls.push('save');return json({error:'absent'},410)}
   }
   return answer(input,init)
  }
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
 })
 /** Long enough for every retry to be waiting for most of a minute. */
 const OUTAGE_MS=100_000
 const type=()=>act(()=>options.at(-1)!.onChanged('typed','doc'))
 /** Milliseconds until it holds, or the limit. */
 async function until(ready:()=>boolean,limit:number){const from=Date.now();while(!ready()&&Date.now()-from<limit){await advance(100);await new Promise(resolve=>realTimeout(resolve,2))}return Date.now()-from}
 const saved=()=>/Saved/.test(barText())&&contentVisible()

 it.each([true,false])('asks about the save with no known outcome within seconds; it landed: %s',async(did)=>{
  await edit();landed=did
  server.posts=503;type();await advance(45_000)
  expect(barText()).not.toMatch(/Saved/);const before=writes.length,first=writes[0]!.attempt
  server.posts=0
  expect(await until(saved,60_000)).toBeLessThan(10_000)
  const after=writes.slice(before)
  // The first thing sent is the question about that very save; it is saved anew only when it never landed.
  expect(after[0]).toEqual({ask:true,attempt:first})
  expect(after.filter(write=>!write.ask)).toHaveLength(did?0:1)
  expect(after.filter(write=>write.ask)).toHaveLength(1)
 })
 it('saves what was typed within seconds once the server answers another request again',async()=>{
  await edit()
  type();server.reachable=false;server.dropStream();await advance(OUTAGE_MS)
  expect(barText()).not.toMatch(/Saved/)
  server.reachable=true;await (await import('@/lib/api-fetch')).apiFetch('/api/v1/chats',{})
  expect(await until(saved,60_000)).toBeLessThan(10_000)
 })
 it('is not misled by a proxy that answers other requests during the outage, and saves within seconds of the real return',async()=>{
  await edit()
  const {apiFetch}=await import('@/lib/api-fetch'),answer=m.server;let down=true,turn=0
  // The documents get 503; other requests get 503 and the proxy's own page in turn.
  m.server=async(input,init)=>!down?answer(input,init):route(String(input))!=='other'?new Response('starting',{status:503}):++turn%2?new Response('starting',{status:503}):new Response('<html>')
  type();server.dropStream()
  // Every retry by itself is far apart at the end of this.
  for(let i=0;i<OUTAGE_MS/2_000;i++){await advance(2_000);await apiFetch('/api/v1/chats',{})}
  expect(barText()).not.toMatch(/Saved/)
  down=false;await apiFetch('/api/v1/chats',{})
  expect(await until(saved,60_000)).toBeLessThan(5_000)
 })
 it.each([['a server that never names itself','bare'],['the server itself, which names itself','own']])('only offers the copy when the 503 may be or is the word of %s',async(_,kind)=>{
  landed=false;const answer=m.server;let down=false
  m.server=async(input,init)=>{
   if(down)return kind==='own'?json({error:'busy'},503):new Response('starting',{status:503})
   const response=await answer(input,init);if(kind==='bare')response.headers.delete('X-Crewship-Server-Version');return response
  }
  await edit()
  down=true;type();await settle(()=>journal.persist.mock.calls.length>0);server.dropStream();await advance(OUTAGE_MS)
  const before=writes.filter(write=>!write.ask).length;expect(barText()).not.toMatch(/Saved/)
  leaseNow=vacant;down=false;await (await import('@/lib/api-fetch')).apiFetch('/api/v1/chats',{});await advance(1_000);leaseNow=mineLease
  // Without its header the page cannot tell that the server is back, and only asks again at its own pace.
  await until(()=>Boolean(screen.queryByRole('button',{name:'Restore my changes'})),90_000);await advance(5_000)
  expect(screen.getByRole('button',{name:'Restore my changes'})).toBeInTheDocument()
  expect(writes.filter(write=>!write.ask).length,'the copy is not saved by itself').toBe(before);expect(server.count('action')).toBe(1)
 })
 it('shows and saves nothing when the access was taken away meanwhile',async()=>{
  await edit()
  type();server.reachable=false;server.dropStream();await advance(OUTAGE_MS)
  const before=writes.length
  server.reachable=true;server.state='read-lost';await (await import('@/lib/api-fetch')).apiFetch('/api/v1/chats',{})
  await advance(30_000)
  expect(contentVisible()).toBe(false);expect(writes.slice(before).filter(write=>!write.ask)).toEqual([])
  expect(barText()).not.toMatch(/Saved/)
 })
 it('sends nothing more from a hidden tab, and saves soon after it is shown',async()=>{
  await edit()
  type();server.reachable=false;server.dropStream();await advance(OUTAGE_MS)
  const visibility=vi.spyOn(document,'visibilityState','get').mockReturnValue('hidden')
  try{
   server.reachable=true;const before=server.calls.length
   await (await import('@/lib/api-fetch')).apiFetch('/api/v1/chats',{});await advance(3_000)
   expect(server.calls.length-before).toBe(1)
   visibility.mockReturnValue('visible');act(()=>{document.dispatchEvent(new Event('visibilitychange'))})
   expect(await until(saved,60_000)).toBeLessThan(10_000)
  }finally{visibility.mockRestore()}
 })
})

describe('an editor that goes out of sight while somebody types in it',()=>{
 let place:(next:{seen?:boolean;hidden?:boolean})=>void
 function Placed(){
  const [at,setAt]=useState<{seen?:boolean;hidden?:boolean}>({});place=setAt
  return <DocumentOnScreen.Provider value={at.seen!==false}><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled editorHidden={at.hidden}/></DocumentOnScreen.Provider>
 }
 async function typing(){
  render(<Placed/>);await advance(50);server.push('lease',mineLease());await advance(50)
  fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}))
  await settle(()=>contentVisible()&&server.count('action')>0&&!screen.queryByRole('button',{name:/^(Take over editing|Edit)$/}))
  act(()=>frame()!.focus());expect(document.activeElement).toBe(frame())
  act(()=>options.at(-1)!.onChanged('typed','doc'))
 }
 it.each([['its panel is closed',{seen:false}],['only the text is shown',{hidden:true}]] as const)('takes no more keys when %s, and what was typed is saved',async(_,away)=>{
  await typing();const typedIn=frame(),before=saves()
  act(()=>place(away))
  expect(frame()).toBe(typedIn);expect(document.activeElement).toBe(document.body)
  await settle(()=>saves()>before,600);expect(saves()).toBe(before+1)
  // Shown again, it waits for a click like any other part of the page.
  act(()=>place({}));await advance(500);expect(frame()).toBe(typedIn);expect(document.activeElement).toBe(document.body)
 })
 it('leaves the keyboard in another field alone',async()=>{
  await typing();const field=document.body.appendChild(document.createElement('input'))
  try{act(()=>field.focus());act(()=>place({seen:false}));expect(document.activeElement).toBe(field)}finally{field.remove()}
 })
 it('does not get the keyboard back after an outage while it is out of sight',async()=>{
  await typing();await goOffline();await untilKept()
  act(()=>place({seen:false}))
  leaseNow=vacant;await comeBack();leaseNow=mineLease;await settle(()=>server.count('action')>1&&/Saved/.test(barText()),600)
  expect(document.activeElement).not.toBe(frame())
 })
})

describe('typing into a Word document that a lost network locked',()=>{
 const PAUSED='Offline. Typing is paused.',LOST='What you typed while editing was paused was not entered.'
 const told=()=>screen.queryAllByText(LOST).length,locked=()=>barText().includes(PAUSED)
 const type=()=>act(()=>{fireEvent.keyDown(document.activeElement!,{key:'x'})})
 const back=async()=>{await comeBack();await settle(()=>Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/}))&&!barText().includes('Offline'),900);await advance(400)}
 const writable=()=>(m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]===false
 it('says nothing of a pause while it can still be typed in, and says it from the moment it locks',async()=>{
  await edit();act(()=>options.at(-1)!.onChanged('r1','doc'))
  // The browser says offline; the open stream stays silent, so Word goes on until its lease lapses.
  online=false;server.reachable=false;act(()=>{window.dispatchEvent(new Event('offline'))})
  let before=0
  for(let i=0;i<240&&!locked();i++){expect(writable()).toBe(true);before++;await advance(250)}
  expect(before).toBeGreaterThan(4);expect(locked()).toBe(true)
  await advance(500);expect(writable()).toBe(false)
  type();expect(told()).toBe(0)
  await back();expect(told()).toBe(1);expect(locked()).toBe(false)
  await advance(9000);expect(told()).toBe(0)
 })
 it('says so from the lock on also when the browser goes on saying that it is online',async()=>{
  await edit();act(()=>options.at(-1)!.onChanged('r1','doc'))
  for(const name of ['save','reauthorize','lease','proposals','document'] as const)server.stall.add(name)
  // Its input is shut before the editor confirms that it is read-only: the copy is made in between.
  const shut=()=>frame()!.hasAttribute('inert')
  await settle(shut,1_500);expect(shut()).toBe(true);expect(locked()).toBe(true);type()
  // The sentence about the copy waits for the copy.
  await settle(()=>barText().includes('Your earlier changes are kept in this browser.'),1_500)
  expect(barText()).toContain('Your earlier changes are kept in this browser.')
  // Requests that already hang stay unanswered: it goes on saying so until the server has confirmed the access.
  server.stall.clear();await settle(()=>!locked(),2_500);await advance(400)
  expect(barText()).not.toContain('Offline');expect(told()).toBe(1)
 })
 it('tells of keys pressed after a click into the locked document too',async()=>{
  await edit();await goOffline();await settle(()=>locked()&&!writable(),1_500);expect(locked()&&!writable()).toBe(true)
  await act(async()=>{frame()!.tabIndex=0;frame()!.focus();window.dispatchEvent(new Event('blur'))});await advance(20)
  expect(document.activeElement).not.toBe(frame())
  type();await back();expect(told()).toBe(1)
 })
 it('says nothing about lost typing when nobody typed, or typed into the chat',async()=>{
  const chat=document.body.appendChild(document.createElement('textarea'))
  try{
   await edit();await goOffline();chat.focus();await settle(locked,1_500);expect(locked()).toBe(true);type()
   await back();expect(told()).toBe(0);expect(locked()).toBe(false)
  }finally{chat.remove()}
 })
 it('puts the removed access before everything else',async()=>{
  await edit();await goOffline();await settle(locked,1_500);expect(locked()).toBe(true);type()
  server.state='read-lost';await comeBack();await settle(()=>Boolean(screen.queryByText('You no longer have access to this document.')),600);await advance(1000)
  expect(screen.getByText('You no longer have access to this document.')).toBeInTheDocument()
  expect(told()).toBe(0);expect(locked()).toBe(false)
 })
})
describe('the keyboard of a Word document through a lost network',()=>{
 const note=()=>document.querySelector('[data-craft-banner="click-to-type"]')
 const writing=()=>(m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]===false&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/}))
 const escapes=()=>{const heard=vi.fn((event:KeyboardEvent)=>!event.defaultPrevented);document.addEventListener('keydown',heard);fireEvent.keyDown(document.activeElement??document.body,{key:'Escape'});document.removeEventListener('keydown',heard);return heard.mock.results.some(result=>result.value===true)}
 async function away(){
  await edit();act(()=>frame()!.focus());expect(document.activeElement).toBe(frame())
  journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  await goOffline();act(()=>options.at(-1)!.onChanged('typed','doc'));await untilKept()
 }
 async function back(){leaseNow=vacant;await comeBack();leaseNow=mineLease;await settle(()=>server.count('action')>1&&writing()&&/Saved/.test(barText()),600);expect(writing()).toBe(true)}
 it('is given back with a word to click once it can be written in again; Escape closes nothing before that',async()=>{
  await away();const before=frame();expect(document.activeElement).not.toBe(before);expect(escapes()).toBe(false)
  await advance(61_000);expect(escapes()).toBe(false)
  await back()
  expect(frame()).not.toBe(before);expect(document.activeElement).toBe(frame())
  expect(note()).toHaveTextContent('Click or tap in the text to continue typing.')
 })
 it('stays with somebody who went to another field meanwhile',async()=>{
  await away();const field=document.body.appendChild(document.createElement('input'))
  try{act(()=>field.focus());await back();expect(document.activeElement).toBe(field);expect(note()).toHaveTextContent('')}finally{field.remove()}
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
describe('going on in Word right after Keep editing',()=>{
 const LOST='What you typed while editing was paused was not entered.',told=()=>screen.queryAllByText(LOST).length
 /** Pressed Back, the save failed, and the question was answered with Keep editing. The question holds the keyboard for `fades` ms more. */
 async function stayed(fades:number){
  render(<DocumentLeaveGuard>{guard=><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled leaveRef={guard.leaveRef} onStatus={guard.onStatus}/>}</DocumentLeaveGuard>)
  await advance(50);server.push('lease',mineLease());await advance(50)
  fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}))
  await settle(()=>contentVisible()&&server.count('action')>0&&!screen.queryByRole('button',{name:/^(Take over editing|Edit)$/}))
  server.posts=503;act(()=>options.at(-1)!.onChanged('typed','doc'));await advance(200)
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
 it('a press in the chat leaves the keyboard there',async()=>{
  await stayed(800);press(900);await advance(2_000)
  expect(document.activeElement).not.toBe(frame());expect(told()).toBe(0)
 })
})

describe('a Word document while the network is away and right after it is back',()=>{
 const NOT_YET='Offline · not saved yet',OLDER='Offline · a copy is in this browser. Recent changes may be missing.',KEPT='Offline · your changes are kept in this browser'
 const said=()=>[NOT_YET,OLDER,KEPT].filter(text=>barText().includes(text)).join('+')
 /** The connection is gone and the first change is confirmed in this browser. */
 const withFirstCopy=async()=>{
  await edit();online=false;server.reachable=false;act(()=>{window.dispatchEvent(new Event('offline'))})
  act(()=>options.at(-1)!.onChanged('r1','doc'));expect(said()).toBe(NOT_YET)
  await settle(()=>said()===KEPT,200);expect(said()).toBe(KEPT)
 }
 it('says it aloud once, and what the document is ready for once the network is back',async()=>{
  await withFirstCopy()
  const aloud=(text:string)=>[...document.querySelectorAll('[aria-live="polite"],[role="status"]')].filter(at=>at.textContent!.includes(text)).length,hidden=()=>document.querySelector('div.sr-only[role="status"]')!
  expect(aloud(KEPT)).toBe(1);expect(hidden()).toHaveAttribute('data-save-phase')
  server.dropStream();await untilKept()
  expect(document.querySelector('[data-slot="craft-status-text"]')).toHaveTextContent('Offline. Typing is paused.');expect(aloud('Offline. Typing is paused.')).toBe(1)
  await comeBack();await settle(()=>hidden().textContent!.includes('Ready to edit'),600)
  expect(aloud('Offline')).toBe(0);expect(hidden()).toHaveTextContent('Ready to edit')
 })
 it('calls the changes kept only while the newest one is confirmed in this browser',async()=>{
  await withFirstCopy()
  let wrote!:()=>void
  journal.persist.mockImplementationOnce(()=>new Promise<void>(resolve=>{wrote=resolve}))
  const before=journal.persist.mock.calls.length
  act(()=>options.at(-1)!.onChanged('r2','doc'));expect(said()).toBe(OLDER)
  await settle(()=>journal.persist.mock.calls.length>before,200);expect(journal.persist.mock.calls.length).toBe(before+1)
  await advance(1_000);expect(said()).toBe(OLDER)
  await act(async()=>{wrote()})
  await settle(()=>said()===KEPT,400);expect(said()).toBe(KEPT)
 })
 it('warns at once when the newest change could not be kept',async()=>{
  await withFirstCopy()
  journal.persist.mockImplementation(async()=>{throw new Error('storage')})
  act(()=>options.at(-1)!.onChanged('r2','doc'));expect(said()).toBe(OLDER)
  await settle(()=>said()!==OLDER,100)
  expect(said()).toBe(NOT_YET);expect(screen.getByText("This browser can't keep your changes. Keep this page open.")).toBeInTheDocument()
 })
 it('does not flicker while somebody goes on typing',async()=>{
  await withFirstCopy()
  const seen:string[]=[],look=()=>{if(seen.at(-1)!==said())seen.push(said())}
  for(let i=2;i<42;i++){if(i%4===2)act(()=>options.at(-1)!.onChanged('r'+i,'doc'));look();await advance(200);await new Promise(resolve=>realTimeout(resolve,2));look()}
  expect(seen).toEqual([OLDER])
  await settle(()=>said()===KEPT,400);expect(said()).toBe(KEPT)
 })
 it.each([100,1_200,5_000])('takes the editing back by itself when the network returns %s ms after the lock',async after=>{
  // The lease outlives the wait for the lost connection, which then is what locks the document.
  leaseDurationMs=60_000
  await edit();journal.recovery.mockImplementation(async()=>journal.persist.mock.calls.map(([draft]):NativeRecovery=>({draft,actions:['compare','copy'],source:{id:'own',snapshot:'s'},savedAt:Date.now()})).slice(-1))
  act(()=>options.at(-1)!.onChanged('r1','doc'));await goOffline()
  await settle(()=>barText().includes('Offline. Typing is paused.'),2_000);expect(barText()).toContain('Offline. Typing is paused.')
  await advance(after);const granted=server.count('action');leaseNow=vacant;actionNow=leaseByAction
  await comeBack()
  await settle(()=>server.count('action')>granted&&Boolean(screen.queryByRole('button',{name:/^(Stop editing|Done)$/}))&&!/Reconnecting|Offline/.test(barText()),1_000)
  expect(screen.getByRole('button',{name:/^(Stop editing|Done)$/})).toBeEnabled();expect(barText()).not.toMatch(/Reconnecting|Offline|View only/)
  expect((m.port.mock.results.at(-1)!.value as {setReadOnly:Mock}).setReadOnly.mock.calls.at(-1)?.[0]).toBe(false)
 })
})
