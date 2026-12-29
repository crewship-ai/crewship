import {webcrypto} from 'node:crypto'
import {act,cleanup,render,screen,fireEvent} from '@testing-library/react'
import {afterEach,beforeEach,describe,expect,it,vi} from 'vitest'
import * as readLoss from '@/lib/mooring/native-read-loss'
import type {NativeDocumentClient} from '@/lib/mooring/native-document-client'
import type {NativeEditorPort,NativeEditorPortOptions,NativeStructuredPort} from '@/lib/mooring/native-editor-port'
import {NativeCraftEditorHost} from '../native-craft-editor-host'

const mock=vi.hoisted(()=>({word:vi.fn(),client:vi.fn(),port:vi.fn(),journal:vi.fn(),frames:true,arrival:undefined as ((arriving:boolean)=>void)|undefined}))
vi.mock('@/lib/mooring/native-document-client',async()=>({...await vi.importActual('@/lib/mooring/native-document-client'),createNativeDocumentClient:mock.client}))
vi.mock('@/lib/word-download',async original=>({...await original<typeof import('@/lib/word-download')>(),downloadWord:mock.word}))
vi.mock('@/lib/mooring/native-editor-port',()=>({createNativeEditorPort:mock.port}))
vi.mock('../native-craft-agent-start',()=>({NativeCraftAgentStart:()=>null}))
vi.mock('@/lib/mooring/native-draft',async()=>({...await vi.importActual('@/lib/mooring/native-draft'),openNativeDraftJournal:mock.journal}))
vi.mock('../workbook-editor-host',()=>({editorFrameSupported:()=>mock.frames,createEditorFrame:(doc:Document,src:string,onLoad:()=>void,onCodeArrival?:(arriving:boolean)=>void)=>{
 mock.arrival=onCodeArrival
 const frame=doc.createElement('iframe');frame.srcdoc='';frame.src=src;frame.setAttribute('sandbox','allow-scripts');frame.setAttribute('credentialless','');queueMicrotask(onLoad);return frame
}}))
const {createNativeEditorPort}=await vi.importActual<typeof import('@/lib/mooring/native-editor-port')>('@/lib/mooring/native-editor-port')
const bytes=new TextEncoder().encode('{"diagnostic":"synthetic document, no user content"}')
let client:ReturnType<typeof makeClient>
let requests:string[],received:string[],engineReady:boolean,delay:number,stallAt:number|undefined,unlockDelay:number|undefined
let closed=vi.fn<()=>void>()
let hashes:Promise<ArrayBuffer>[]
let stream:Parameters<NativeDocumentClient['events']>[1]|undefined
let adapters:NativeEditorPort[],optionsSeen:NativeEditorPortOptions[],hangBootstrap:boolean,readyDelay:number,hangDigest:boolean,openError:string|undefined,exportSize:number|undefined,exportError:string|undefined
const vacant={can_edit:true,holder:null,mine:false,generation:null,can_write:false,acquired_at:null,expires_at:null,handoff_requested_by:[]}
const holder={actor_id:'diagnostic-human',display_name:'QA',kind:'human'}
function owned(){return {...vacant,holder,mine:true,generation:'1',can_write:true,expires_at:new Date(Date.now()+15000).toISOString()}}
function journal(){return {persist:vi.fn(),confirm:vi.fn(),discardRecovered:vi.fn(),recovery:vi.fn().mockResolvedValue([]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn(),eraseOwnRow:vi.fn()}}

const digest=webcrypto.subtle.digest.bind(webcrypto.subtle)
function makeClient(applicationId:'wordcraft'|'gridcraft'){
 return {
  open:vi.fn().mockResolvedValue({sessionId:'diagnostic-session',applicationId}),
  read:vi.fn().mockResolvedValue({version:'1',bytes,applicationId,enginePin:'a'.repeat(64),editorBundle:'b'.repeat(64),editorURL:`https://editor.example/b/${'b'.repeat(64)}/index.html`,quota:{usedBytes:'1',limitBytes:'9999',warning:false,retention:'keep-all'}}),
  lease:vi.fn().mockResolvedValue({can_edit:true,holder:null,mine:false,generation:null,can_write:false,acquired_at:null,expires_at:null,handoff_requested_by:[]}),
  events:vi.fn((_signal:AbortSignal,callback:Parameters<NativeDocumentClient['events']>[1])=>{stream=callback;return new Promise<void>(()=>{})}),reauthorize:vi.fn().mockResolvedValue(true),proposals:vi.fn().mockResolvedValue([]),close:vi.fn(),leaseAction:vi.fn(),save:vi.fn(),
 }
}
async function tick(ms:number){let remaining=ms;do{const step=Math.min(100,remaining);await act(async()=>{await vi.advanceTimersByTimeAsync(step);await Promise.all(hashes)});remaining-=step}while(remaining>0)}
async function mount(applicationId:'wordcraft'|'gridcraft'){
 client=makeClient(applicationId);mock.client.mockReturnValue(client)
 const ui=render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled />)
 await tick(0);return ui
}
beforeEach(()=>{
 vi.useFakeTimers();vi.stubGlobal('crypto',webcrypto);hashes=[]
 vi.spyOn(webcrypto.subtle,'digest').mockImplementation((algorithm,data)=>{if(hangDigest)return new Promise<ArrayBuffer>(()=>{});const hash=digest(algorithm,data);hashes.push(hash);return hash})
 requests=[];received=[];closed=vi.fn<()=>void>();engineReady=true;delay=8000;stallAt=undefined;unlockDelay=undefined;stream=undefined;adapters=[];optionsSeen=[];hangBootstrap=false;readyDelay=0;hangDigest=false;openError=undefined;exportSize=undefined;exportError=undefined;mock.journal.mockResolvedValue(journal())
 mock.port.mockImplementation((options:NativeEditorPortOptions)=>{
  const app=options.applicationId;optionsSeen.push(options)
  let document='welcome'
  const wire:NativeStructuredPort={onmessage:null,start:vi.fn(),close:closed,postMessage(raw){
   const request=raw as Record<string,unknown>;requests.push(request.type as string)
   setTimeout(()=>{
    received.push(request.type as string)
    if(request.type===`${app}:set-access`){wire.onmessage?.({data:{type:`${app}:access`,requestId:request.requestId,readOnly:request.readOnly}})}
    else if(request.type===`${app}:open`&&openError!==undefined){wire.onmessage?.({data:{type:`${app}:opened`,requestId:request.requestId,error:openError}})}
    else if(request.type===`${app}:open`){document='imported';wire.onmessage?.({data:{type:`${app}:opened`,requestId:request.requestId,document,revision:'1'}})}
    else if(document==='imported'&&exportError!==undefined)wire.onmessage?.({data:{type:app==='wordcraft'?'wordcraft:snapshot-result':'gridcraft:native-exported',requestId:request.requestId,error:exportError}})
    else wire.onmessage?.({data:{type:app==='wordcraft'?'wordcraft:snapshot-result':'gridcraft:native-exported',requestId:request.requestId,document,revision:'1',bytes:document==='imported'&&exportSize!==undefined?new ArrayBuffer(exportSize):bytes.slice().buffer}})
   },requests.length===stallAt?10001:request.type===`${app}:set-access`&&request.readOnly===false?unlockDelay??delay:delay)
  }}
  // Synthetic engine transport; real adapter, RPC deadlines, import barrier,
  // document identity verification and host lifecycle run without modification.
  const frame={postMessage(){if(engineReady){const ready=()=>wire.onmessage?.({data:{type:`${app}:ready`,version:'diagnostic',accessProtocol:1,readOnly:true}});if(readyDelay)setTimeout(ready,readyDelay);else queueMicrotask(ready)}}}
  const port=createNativeEditorPort({...options,frame,createChannel:()=>({port1:wire,port2:{}})})
  adapters.push(port);vi.spyOn(port,'setReadOnly');if(hangBootstrap)vi.spyOn(port,'bootstrap').mockReturnValue(new Promise(()=>{}));else vi.spyOn(port,'bootstrap')
  queueMicrotask(()=>port.handleWindowMessage({source:frame,origin:'null',data:{type:`${app}:hello`,protocol:1,bundle:options.bundle}}))
  return port
 })
})
afterEach(()=>{cleanup();vi.useRealTimers();vi.unstubAllGlobals();vi.restoreAllMocks();vi.clearAllMocks()})

describe('a browser without isolated frames',()=>{
 afterEach(()=>{mock.frames=true})
 it.each(['wordcraft','gridcraft'] as const)('says where %s opens instead of calling the document unsafe',async app=>{
  mock.frames=false;await mount(app)
  expect(screen.getByRole('alert')).toHaveTextContent('Sheets and Word documents open in Chrome or Edge on a computer')
  expect(screen.queryByText(/cannot be opened safely/)).not.toBeInTheDocument()
  // Nothing was lost: no red status above the sentence that says what to do.
  expect(screen.queryByText('Not connected')).not.toBeInTheDocument()
  expect(document.querySelector('iframe')).toBeNull();expect(client.leaseAction).not.toHaveBeenCalled()
 })
 it.each(['wordcraft','gridcraft'] as const)('over plain http says that %s needs https, and opens no editor',async app=>{
  vi.stubGlobal('crypto',{getRandomValues:webcrypto.getRandomValues.bind(webcrypto)});await mount(app)
  expect(screen.getByRole('alert')).toHaveTextContent('Sheets and Word documents need a secure address (https). Ask your administrator to turn on https for this server.')
  expect(document.querySelector('iframe')).toBeNull();expect(client.leaseAction).not.toHaveBeenCalled()
  expect(screen.queryAllByRole('button',{name:'Download as Excel file'})).toHaveLength(app==='gridcraft'?1:0)
 })
 it('asks again before it gives out a file whose answer was held up while the computer slept',async()=>{
  mock.frames=false;await mount('gridcraft')
  let release!:(value:unknown)=>void,yes!:(value:boolean)=>void
  const file=Object.assign(makeClient('gridcraft'),{exportXlsx:vi.fn(()=>new Promise(resolve=>{release=resolve})),reauthorize:vi.fn(()=>new Promise<boolean>(resolve=>{yes=resolve}))})
  mock.client.mockReturnValue(file)
  const create=vi.spyOn(URL,'createObjectURL').mockReturnValue('blob:plan');vi.spyOn(HTMLAnchorElement.prototype,'click').mockImplementation(()=>{})
  fireEvent.click(screen.getByRole('button',{name:'Download as Excel file'}));await tick(0)
  vi.setSystemTime(Date.now()+10*60_000);await act(async()=>release({blob:new Blob(['PK']),filename:'Plan.xlsx',version:'4'}));await tick(0)
  expect(file.reauthorize).toHaveBeenCalledOnce();expect(create).not.toHaveBeenCalled()
  await act(async()=>yes(true));await tick(0);expect(create).toHaveBeenCalledOnce()
 })
 it.each([[true,1],[false,0]] as const)('asks again before it gives out a Word file that was held up while the computer slept (may read: %s)',async(may,given)=>{
  mock.frames=false;await mount('wordcraft')
  let release!:(value:unknown)=>void;mock.word.mockImplementationOnce(()=>new Promise(resolve=>{release=resolve}))
  const own=makeClient('wordcraft');if(!may)own.open.mockRejectedValue(Error('refused'));mock.client.mockReturnValue(own)
  const create=vi.spyOn(URL,'createObjectURL').mockReturnValue('blob:plan');vi.spyOn(HTMLAnchorElement.prototype,'click').mockImplementation(()=>{})
  fireEvent.click(screen.getByRole('button',{name:'Download as Word file'}));await tick(0);expect(own.open).not.toHaveBeenCalled()
  vi.setSystemTime(Date.now()+10*60_000);await act(async()=>release({blob:new Blob(['PK']),filename:'Plan.docx',version:'4',loss:[]}));await tick(0)
  expect(own.open).toHaveBeenCalledOnce();expect(own.close).toHaveBeenCalled();expect(create).toHaveBeenCalledTimes(given)
  expect(screen.getByText(may?'Downloaded version 4 as .docx.':'Nothing was downloaded, because your access could not be checked. Try again.')).toBeInTheDocument()
 })
 it('still gives the Sheet as a file, over a connection of its own',async()=>{
  mock.frames=false;await mount('gridcraft');const first=client
  const file=Object.assign(makeClient('gridcraft'),{exportXlsx:vi.fn().mockResolvedValue({blob:new Blob(['PK']),filename:'Plan.xlsx',version:'4'})})
  mock.client.mockReturnValue(file)
  const create=vi.spyOn(URL,'createObjectURL').mockReturnValue('blob:plan')
  // Following the link would leave this page and take the later tests with it.
  const click=vi.spyOn(HTMLAnchorElement.prototype,'click').mockImplementation(()=>{})
  fireEvent.click(screen.getByRole('button',{name:'Download as Excel file'}));await tick(0)
  expect(create).toHaveBeenCalledOnce();expect(click).toHaveBeenCalledOnce();expect(screen.getByText('Downloaded version 4 as .xlsx.')).toBeInTheDocument()
  expect(file.open).toHaveBeenCalledOnce();expect(file.close).toHaveBeenCalled();expect(file.leaseAction).not.toHaveBeenCalled();expect(first.close).toHaveBeenCalled()
 })
 it('still gives Word as a file',async()=>{
  mock.frames=false;await mount('wordcraft')
  expect(screen.queryByRole('button',{name:'Download as Excel file'})).not.toBeInTheDocument()
  mock.word.mockResolvedValueOnce({blob:new Blob(['PK']),filename:'Plan.docx',version:'4',loss:[]})
  vi.spyOn(URL,'createObjectURL').mockReturnValue('blob:plan')
  const click=vi.spyOn(HTMLAnchorElement.prototype,'click').mockImplementation(()=>{})
  fireEvent.click(screen.getByRole('button',{name:'Download as Word file'}));await tick(0)
  expect(click).toHaveBeenCalledOnce();expect(screen.getByText('Downloaded version 4 as .docx.')).toBeInTheDocument()
  expect(client.leaseAction).not.toHaveBeenCalled()
 })
})

describe('native startup budgets with the real capability adapter',()=>{
 it.each(['wordcraft','gridcraft'] as const)('allows each progressing %s import RPC its own bounded deadline',async app=>{
  await mount(app)
  expect(requests).toHaveLength(1)
  await tick(8000);expect(requests).toHaveLength(2)
  await tick(8000);expect(requests).toHaveLength(3)
  // Each RPC responds in 8s (<10s), but their serial total is 24s (>20s).
  await tick(8000)
  expect(received).toHaveLength(3)
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  expect(screen.getByRole('button',{name:/^(Take over editing|Edit)$/})).toBeEnabled()
  expect(client.events).toHaveBeenCalledOnce()
  expect(client.leaseAction).not.toHaveBeenCalled();expect(client.save).not.toHaveBeenCalled()
  expect(closed).not.toHaveBeenCalled()
 })
 it('waits for the editor to download on a slow line, then gives it 20s to answer',async()=>{
  engineReady=false;await mount('wordcraft');act(()=>mock.arrival?.(true));await tick(90000)
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  act(()=>mock.arrival?.(false));await tick(19000)
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  await tick(1000)
  expect(screen.getByRole('alert')).toHaveTextContent('The editor did not connect safely')
  // A late word about the download brings nothing back.
  act(()=>mock.arrival?.(true));expect(document.querySelector('iframe')).toBeNull()
 },20000)
 it('does not wait for a download without end',async()=>{
  engineReady=false;await mount('gridcraft');act(()=>mock.arrival?.(true));await tick(180000)
  expect(screen.getByRole('alert')).toHaveTextContent('The editor did not connect safely')
 },20000)
 it('still stops a frame that never becomes ready after 20s',async()=>{
  engineReady=false;await mount('wordcraft');await tick(20000)
  expect(screen.getByRole('alert')).toHaveTextContent('The editor did not connect safely')
  expect(screen.getByRole('alert')).toHaveTextContent('Reload the page to try again')
  expect(screen.getByText('Editor disconnected')).toBeInTheDocument()
  expect(screen.queryByText(/draft kept/i)).not.toBeInTheDocument()
  expect(document.querySelector('iframe')).toBeNull();expect(client.save).not.toHaveBeenCalled()
 })
 it.each([['wordcraft',1],['wordcraft',2],['wordcraft',3],['gridcraft',1],['gridcraft',2],['gridcraft',3]] as const)('still stops a ready %s engine whose RPC %s exceeds 10s',async(app,stage)=>{
  stallAt=stage;await mount(app)
  for(let n=1;n<stage;n++)await tick(8000)
  await tick(10000)
  expect(screen.getByRole('alert')).toHaveTextContent(`This ${app==='gridcraft'?'workbook':'document'} took too long to open in the editor`)
  expect(document.querySelector('iframe')).toBeNull();expect(client.save).not.toHaveBeenCalled()
 })
 it('closes monitoring and never grants custody after unmount during import',async()=>{
  await mount('wordcraft');await tick(8000);expect(requests).toHaveLength(2)
  cleanup();await tick(16000)
  expect(client.close).toHaveBeenCalled();expect(client.leaseAction).not.toHaveBeenCalled();expect(client.save).not.toHaveBeenCalled();expect(closed).toHaveBeenCalledOnce()
 })
})


describe('authority and cancellation throughout slow initialization',()=>{
 it.each(['read','write'] as const)('retires %s authority during import before any document is exposed',async right=>{
  await mount('wordcraft');await tick(8000)
  expect(client.events).toHaveBeenCalledOnce()
  const frame=document.querySelector('iframe')!
  expect(frame).toHaveStyle({opacity:'0'});expect(frame).toHaveAttribute('inert')
  act(()=>stream?.('session_retired',right==='read'?{draft:'purge',reason:'authority_changed'}:{draft:'retain',reason:'write_revoked'}))
  await tick(900)
  expect(document.querySelector('iframe')).toBeNull();expect(client.open).toHaveBeenCalledOnce()
  await tick(15100)
  // Without read nothing opens again. With read, only a new opening may: the ended import never shows the document.
  expect(client.open).toHaveBeenCalledTimes(right==='read'?1:2);expect(frame.isConnected).toBe(false)
  if(right==='read')expect(document.querySelector('iframe')).toBeNull()
  expect(client.leaseAction).not.toHaveBeenCalled();expect(client.save).not.toHaveBeenCalled();expect(mock.journal).not.toHaveBeenCalled()
  expect(screen.queryByText(/^Saved/)).not.toBeInTheDocument()
 })
 it('checks current authority after import before revealing the hidden frame',async()=>{
  await mount('wordcraft');await tick(16000)
  client.lease.mockRejectedValue(Error('admission retired while importing'))
  await tick(8000)
  expect(document.querySelector('iframe')).toBeNull()
  expect(screen.getByRole('alert')).toHaveTextContent('The document cannot be opened safely')
  expect(client.save).not.toHaveBeenCalled();expect(mock.journal).not.toHaveBeenCalled()
 })
 it('bounds the whole frame startup even when the bootstrap promise ignores cancellation',async()=>{
  hangBootstrap=true;await mount('wordcraft');await tick(50000)
  expect(document.querySelector('iframe')).toBeNull();expect(screen.getByRole('alert')).toHaveTextContent('The document cannot be opened safely')
  expect(client.close).toHaveBeenCalled();expect(client.save).not.toHaveBeenCalled()
 })
 it('bounds initial admission even when the transport never answers',async()=>{
  client=makeClient('wordcraft');client.open.mockReturnValue(new Promise(()=>{}));mock.client.mockReturnValue(client)
  render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled />)
  await tick(60000)
  expect(screen.getByRole('alert')).toHaveTextContent('The document cannot be opened safely')
  expect(client.close).toHaveBeenCalled();expect(client.read).not.toHaveBeenCalled();expect(document.querySelector('iframe')).toBeNull()
 })
 it.each(['human','page','workspace'] as const)('ignores a late import from a replaced %s scope',async changed=>{
  client=makeClient('wordcraft');const old=client;mock.client.mockReturnValue(old)
  const ui=render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled />)
  await tick(8000);const oldFrame=document.querySelector('iframe'),oldOptions=optionsSeen[0]
  const fresh=makeClient('wordcraft');mock.client.mockReturnValue(fresh)
  ui.rerender(<NativeCraftEditorHost workspaceId={changed==='workspace'?'next-workspace':'diagnostic-workspace'} pageId={changed==='page'?'next-page':'diagnostic-page'} humanId={changed==='human'?'next-human':'diagnostic-human'} enabled />)
  await tick(0);const newFrame=document.querySelector('iframe')
  expect(newFrame).not.toBe(oldFrame)
  act(()=>{oldOptions.onReady?.('late');oldOptions.onChanged('late','old-document')})
  await tick(16000)
  expect(document.querySelector('iframe')).toBe(newFrame);expect(newFrame).toHaveStyle({opacity:'0'})
  await tick(8000)
  expect(document.querySelector('iframe')).toBe(newFrame);expect(newFrame).not.toHaveStyle({opacity:'0'})
  expect(old.close).toHaveBeenCalledOnce();expect(old.save).not.toHaveBeenCalled();expect(fresh.save).not.toHaveBeenCalled()
 })
 it.each(['expired','handoff'] as const)('never unlocks a writer whose lease %s during slow import',async loss=>{
  await mount('wordcraft');await tick(24000)
  client.leaseAction.mockImplementation(async()=>{const proof=owned();client.lease.mockResolvedValue(proof);return proof})
  fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}));await tick(8000)
  if(loss==='handoff'){
   const next={...vacant,holder:{...holder,actor_id:'other-person'},generation:'2',can_write:false,expires_at:new Date(Date.now()+15000).toISOString()}
   client.lease.mockResolvedValue(next);act(()=>stream?.('lease',next))
  }
  await tick(16000)
  // Fake time alone does not finish the dynamic imports on a loaded runner. The
  // writer stays locked in every step, however long the refusal takes to show.
  for(let step=0;step<30&&!screen.queryByRole('alert');step++)await tick(1000)
  expect(adapters.flatMap(port=>vi.mocked(port.setReadOnly).mock.calls).some(([readOnly])=>readOnly===false)).toBe(false)
  expect(client.lease).toHaveBeenCalled();expect(screen.getByRole('alert')).toBeInTheDocument()
  expect(client.save).not.toHaveBeenCalled();expect(screen.queryByText(/^Saved/)).not.toBeInTheDocument()
 })
 // The editor opened slowly and is still busy when it is asked to turn writable: together
 // longer than the 60 s the take-over has, though every step kept its own limit.
 it.each([['answers late',28000,true],['never answers',10*60_000,false]] as const)('an editor that %s to the switch to writing',async(_label,late,opens)=>{
  delay=9900;await mount('wordcraft');await tick(29700)
  const renewed=()=>{const proof=owned();client.lease.mockImplementation(async()=>owned());return proof}
  client.leaseAction.mockImplementation(async()=>renewed());unlockDelay=late
  const unlocks=()=>adapters.flatMap(port=>vi.mocked(port.setReadOnly).mock.calls).filter(([readOnly])=>readOnly===false).length
  const serverRenews=async(ms:number)=>{for(let past=0;past<ms;past+=1000){act(()=>stream?.('lease',owned()));await tick(1000)}}
  fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}))
  for(let second=0;second<60&&!unlocks();second++)await serverRenews(1000)
  expect(unlocks()).toBe(1)
  await serverRenews(27000)
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();expect(document.querySelector('iframe')).not.toBeNull()
  await serverRenews(5000)
  if(opens){
   expect(screen.queryByRole('alert')).not.toBeInTheDocument();expect(screen.getByText('Ready to edit')).toBeInTheDocument()
  }else{
   // Three times the 29.7 s it took to open, then it counts as dead.
   await serverRenews(60000)
   expect(screen.getByRole('alert')).toHaveTextContent('The connection to the editor ended');expect(screen.queryByText('Ready to edit')).not.toBeInTheDocument()
  }
  expect(client.save).not.toHaveBeenCalled()
 })
 it('ignores save/change signals until import and current authority both finish',async()=>{
  await mount('wordcraft');await tick(16000)
  act(()=>{optionsSeen[0].onChanged('premature','imported');optionsSeen[0].onSaveRequest({documentId:'imported',editorRevision:'premature'})})
  expect(client.save).not.toHaveBeenCalled();expect(mock.journal).not.toHaveBeenCalled();expect(screen.queryByText(/^Saved/)).not.toBeInTheDocument()
  await tick(8000);expect(client.save).not.toHaveBeenCalled()
 })
})


describe('startup limits and fail-closed admission',()=>{
 it('accepts a verified ready at 19.9s and three 9.9s replies within the 50s frame cap',async()=>{
  readyDelay=19900;delay=9900;await mount('wordcraft');await tick(49600)
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();expect(document.querySelector('iframe')).not.toHaveStyle({opacity:'0'})
  expect(client.lease).toHaveBeenCalledTimes(2);expect(client.events).toHaveBeenCalledOnce();expect(client.save).not.toHaveBeenCalled()
 })
 it('keeps a hung snapshot hash inside the existing 10s RPC deadline',async()=>{
  hangDigest=true;await mount('wordcraft');await tick(10000)
  expect(screen.getByRole('alert')).toHaveTextContent('This document took too long to open in the editor');expect(document.querySelector('iframe')).toBeNull()
  expect(requests).toEqual(['wordcraft:snapshot']);expect(client.save).not.toHaveBeenCalled()
 })
 it('bounds final authority checking even when its response never arrives',async()=>{
  await mount('wordcraft');await tick(16000);client.lease.mockReturnValue(new Promise(()=>{}))
  await tick(34000)
  expect(screen.getByRole('alert')).toHaveTextContent('The document cannot be opened safely');expect(document.querySelector('iframe')).toBeNull()
  expect(client.save).not.toHaveBeenCalled();expect(mock.journal).not.toHaveBeenCalled()
 })
 it('retires a generic admission during import without reviving it on late completion',async()=>{
  // Reopening waits for the draft read check. Keep its reply under this test's
  // control instead of racing a real draft-key request against the fake clock.
  let answer!:(lost:boolean)=>void
  const pending=new Promise<boolean>(resolve=>{answer=resolve})
  const check=vi.spyOn(readLoss,'verifyNativeReadLoss').mockReturnValueOnce(pending)
  await mount('wordcraft');await tick(8000)
  const ended=document.querySelector('iframe'),admissions=mock.client.mock.calls.length
  act(()=>stream?.('session_retired',{draft:'retain',reason:'authority_changed'}));await tick(900)
  expect(document.querySelector('iframe')).toBeNull();expect(client.close).toHaveBeenCalled()
  expect(check).toHaveBeenCalledOnce()
  await tick(1200) // Past the first retry window, still waiting for the answer.
  expect(mock.client.mock.calls.length).toBe(admissions)
  answer(false)
  // Only a new admission may show the document again; the ended import never does.
  await tick(13900)
  expect(mock.client.mock.calls.length).toBe(admissions+1)
  expect(ended).not.toBeNull();expect(ended!.isConnected).toBe(false)
  expect(screen.queryByText(/draft kept/i)).not.toBeInTheDocument();expect(client.save).not.toHaveBeenCalled()
 })
 it('retires a refused metadata stream before importing or exposing a document',async()=>{
  client=makeClient('wordcraft');client.events.mockRejectedValue(Error('stream refused'));mock.client.mockReturnValue(client)
  render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled />)
  await tick(24000)
  expect(document.querySelector('iframe')).toBeNull();expect(client.close).toHaveBeenCalled();expect(client.save).not.toHaveBeenCalled()
  expect(screen.queryByText(/draft kept/i)).not.toBeInTheDocument()
 })
 it('retires failed current-identity reauthorization while a slow import is pending',async()=>{
  readyDelay=19900;delay=9900;await mount('wordcraft');client.reauthorize.mockRejectedValue(Error('identity retired'))
  await tick(31000)
  expect(client.reauthorize).toHaveBeenCalledOnce();expect(document.querySelector('iframe')).toBeNull();expect(client.save).not.toHaveBeenCalled()
  expect(screen.queryByText(/draft kept/i)).not.toBeInTheDocument()
 })
 it('never claims a captured draft for a viewer disconnected after bootstrap',async()=>{
  await mount('wordcraft');await tick(24000)
  act(()=>stream?.('session_retired',{draft:'retain',reason:'authority_changed'}));await tick(0)
  expect(screen.getByText('Editor disconnected')).toBeInTheDocument();expect(screen.queryByText(/draft kept/i)).not.toBeInTheDocument()
  expect(mock.journal).not.toHaveBeenCalled();expect(client.save).not.toHaveBeenCalled()
 })
})


it('ignores a delayed final authority reply after the page admission is replaced',async()=>{
 const ui=await mount('wordcraft'),previous=client
 await tick(16000)
 let resolve!:(value:typeof vacant)=>void
 previous.lease.mockReturnValue(new Promise<typeof vacant>(done=>{resolve=done}))
 await tick(8000);expect(previous.lease).toHaveBeenCalledTimes(2)
 const next=makeClient('wordcraft');mock.client.mockReturnValue(next)
 ui.rerender(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="next-page" humanId="diagnostic-human" enabled />)
 await tick(0);const frame=document.querySelector('iframe')
 await act(async()=>resolve(vacant));await tick(24000)
 expect(document.querySelector('iframe')).toBe(frame);expect(frame).not.toHaveStyle({opacity:'0'})
 expect(next.close).not.toHaveBeenCalled();expect(previous.save).not.toHaveBeenCalled();expect(next.save).not.toHaveBeenCalled()
 await tick(30000);expect(document.querySelector('iframe')).toBe(frame);expect(screen.queryByRole('alert')).not.toBeInTheDocument()
})
it('stops before document delivery if the initial stream immediately reports read loss',async()=>{
 client=makeClient('wordcraft');client.events.mockImplementation((_signal,callback)=>{callback('session_retired',{draft:'purge',reason:'authority_changed'});return new Promise<void>(()=>{})});mock.client.mockReturnValue(client)
 render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled />)
 await tick(24000)
 expect(document.querySelector('iframe')).toBeNull();expect(client.read).not.toHaveBeenCalled();expect(requests).toHaveLength(0)
 expect(screen.getByRole('status')).toHaveTextContent('Read access was removed')
})


it('bounds an acquisition that never answers without reviving the prior read-only frame',async()=>{
 await mount('wordcraft');await tick(24000)
 client.leaseAction.mockReturnValue(new Promise(()=>{}))
 fireEvent.click(screen.getByRole('button',{name:/^(Take over editing|Edit)$/}));await tick(60000)
 expect(document.querySelector('iframe')).toBeNull();expect(client.close).toHaveBeenCalled();expect(client.save).not.toHaveBeenCalled();expect(mock.journal).not.toHaveBeenCalled()
 expect(screen.getByRole('alert')).toHaveTextContent('The document cannot be opened safely')
})

describe('opening a large workbook',()=>{
 const MiB=1024*1024
 async function mountLarge(size:number){
  client=makeClient('gridcraft');const read=await client.read();client.read.mockResolvedValue({...read,bytes:new Uint8Array(size).fill(32)});mock.client.mockReturnValue(client)
  render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled />)
  await tick(0)
 }
 it('names an open that ran out of time and logs that cause as a code',async()=>{
  const warn=vi.spyOn(console,'warn').mockImplementation(()=>{})
  stallAt=2;await mount('gridcraft');await tick(8000);await tick(10000)
  expect(screen.getByRole('alert')).toHaveTextContent('This workbook took too long to open in the editor')
  expect(warn).toHaveBeenCalledWith('native_bootstrap_failed cause=native_request_timeout')
  expect(document.querySelector('iframe')).toBeNull();expect(client.save).not.toHaveBeenCalled()
 })
 it('logs an editor refusal as a code, never its text',async()=>{
  const warn=vi.spyOn(console,'warn').mockImplementation(()=>{})
  openError="Sheet 'Synthetic' cell B2: value not accepted";await mount('gridcraft');await tick(8000);await tick(8000)
  expect(screen.getByRole('alert')).toHaveTextContent('The document cannot be opened safely')
  expect(screen.getByRole('alert')).not.toHaveTextContent('took too long')
  // The sentence, shortened and without what it quotes: a quote may be document content.
  expect(warn).toHaveBeenCalledWith('native_bootstrap_failed cause=editor_error text="Sheet … cell B2: value not accepted"')
  expect(warn.mock.calls.flat().join(' ')).not.toContain('Synthetic')
 })
 it('says when the opened workbook is larger than a Sheet can hold',async()=>{
  const warn=vi.spyOn(console,'warn').mockImplementation(()=>{})
  exportSize=32*MiB+1;await mount('gridcraft');await tick(8000);await tick(8000);await tick(8000)
  expect(screen.getByRole('alert')).toHaveTextContent('This workbook is larger than the 32 MiB a Sheet can hold')
  expect(warn).toHaveBeenCalledWith('native_bootstrap_failed cause=native_document_too_large')
  expect(document.querySelector('iframe')).toBeNull();expect(client.save).not.toHaveBeenCalled()
 })
 it('names the editor refusing the opened workbook at 32 MiB',async()=>{
  const warn=vi.spyOn(console,'warn').mockImplementation(()=>{})
  exportError='Native validation accepts at most 32 MiB.';await mount('gridcraft');await tick(8000);await tick(8000);await tick(8000)
  expect(screen.getByRole('alert')).toHaveTextContent('This workbook is larger than the 32 MiB a Sheet can hold')
  expect(warn).toHaveBeenCalledWith('native_bootstrap_failed cause=native_document_too_large')
 })
 it('shortens a long editor sentence in the log',async()=>{
  const warn=vi.spyOn(console,'warn').mockImplementation(()=>{})
  openError='x'.repeat(300);await mount('gridcraft');await tick(8000);await tick(8000)
  const line=warn.mock.calls.flat().find(v=>String(v).startsWith('native_bootstrap_failed'))!
  expect(line).toBe(`native_bootstrap_failed cause=editor_error text="${'x'.repeat(80)}…"`)
 })
 it('keeps the usual 10s import deadline for a small workbook, without a large-workbook note',async()=>{
  await mount('gridcraft');await tick(0)
  expect(adapters[0].bootstrap).toHaveBeenCalledWith(expect.any(Uint8Array),expect.any(AbortSignal),10000)
  expect(screen.queryByText(/Opening a large workbook/)).not.toBeInTheDocument()
 })
 it('says a large workbook is opening until it is ready',async()=>{
  await mountLarge(20*MiB)
  expect(screen.getByText('Opening a large workbook… this can take a few minutes.')).toBeInTheDocument()
  await tick(8000);await tick(8000);await tick(8000)
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();expect(document.querySelector('iframe')).not.toHaveStyle({opacity:'0'})
  expect(screen.queryByText(/Opening a large workbook/)).not.toBeInTheDocument()
 })
 it('drops the large-workbook note when the open fails',async()=>{
  hangBootstrap=true;await mountLarge(20*MiB);await tick(170000)
  expect(screen.getByRole('alert')).toHaveTextContent('Opening timed out')
  expect(screen.queryByText(/Opening a large workbook/)).not.toBeInTheDocument()
 })
 it('gives each import step 2s more per MiB, and stretches the startup caps to match',async()=>{
  hangBootstrap=true;await mountLarge(20*MiB)
  expect(adapters[0].bootstrap).toHaveBeenCalledWith(expect.any(Uint8Array),expect.any(AbortSignal),50000)
  // 20s for the frame plus three import steps of 50s: past both the 50s cap and the 60s admission deadline.
  await tick(169000)
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();expect(document.querySelector('iframe')).not.toBeNull()
  await tick(1000)
  expect(screen.getByRole('alert')).toHaveTextContent('Opening timed out');expect(document.querySelector('iframe')).toBeNull()
 })
})
