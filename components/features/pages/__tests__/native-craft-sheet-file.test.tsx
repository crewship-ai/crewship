import {browserSortLanguage} from '@/lib/mooring/sheet-actions'
import type {NativeDraft} from '@/lib/mooring/native-draft'
import {NativeSaveError,type NativeSaveRequest} from '@/lib/mooring/single-editor-save'
import type {NativeDocumentClient} from '@/lib/mooring/native-document-client'
import type {NativeVersionList} from '@/lib/mooring/native-versions'
// A Sheet whose stored document is the workbook file itself (mooring protocol 2): the host
// opens the file as it is, says when values are Excel's, asks before the first edit what
// saving here would change, and offers the original file (version 1) for download.
import {createHash,webcrypto} from 'node:crypto'
import {GRIDCRAFT_INPUT_PATCHES} from '@/lib/mooring/gridcraft-input-builds'
import {act,cleanup,fireEvent,render,screen,within} from '@testing-library/react'
import {afterEach,beforeEach,describe,expect,it,vi} from 'vitest'
import type {GridcraftNativePortOptions} from '@/lib/mooring/gridcraft-native-port'
import type {NativeEditorPort,NativeStructuredPort} from '@/lib/mooring/native-editor-port'
import {SHEET_ADOPT_VERSION_CAPABILITY,SHEET_HEAD_RANGES_CAPABILITY,SHEET_REALTIME_CAPABILITIES,type SheetRealtimeCapability} from '@/lib/mooring/sheet-realtime'
import {noteCraftAgentCall} from '@/lib/craft-agent-activity'
import {publishAgentVersion} from '@/lib/mooring/native-agent-version'
import {requestSheetUndo} from '@/lib/mooring/native-undo'
import {suspendOtherDocumentDrafts} from '@/lib/document-queue'
import {PendingSheetDraftCapture} from '@/lib/local-draft-seal'
import type * as React from 'react'
import {NativeCraftEditorHost,type NativeLeaveOutcome,fidelityPartsText,nativeOpenBudget,sheetWarningText,workbookFile} from '../native-craft-editor-host'
// The editor and the server run the same engine build unless a test says otherwise.
const ENGINE_BUILD='0.19.1+59f6b6c14a37 patch '+'d'.repeat(64)
let serverBuild:string|undefined=ENGINE_BUILD

const mock=vi.hoisted(()=>({client:vi.fn(),gridcraft:vi.fn(),legacy:vi.fn(),journal:vi.fn(),confirmStop:vi.fn<()=>Promise<boolean>>()}))
vi.mock('@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet',()=>({confirmStopEditingUnsaved:mock.confirmStop}))
vi.mock('@/lib/mooring/native-document-client',()=>({createNativeDocumentClient:mock.client}))
vi.mock('@/lib/mooring/native-editor-port',async()=>({...await vi.importActual('@/lib/mooring/native-editor-port'),createNativeEditorPort:mock.legacy}))
vi.mock('@/lib/mooring/gridcraft-native-port',()=>({createGridcraftNativePort:mock.gridcraft}))
vi.mock('../native-craft-agent-start',()=>({NativeCraftAgentStart:()=>null}))
// Compare reads cells of real workbook files; these tests carry stand-in bytes, so the values are given here.
const cellValues=vi.hoisted(()=>({fail:false,percent:false,mine:new Map<string,unknown>(),agent:new Map<string,unknown>(),of:undefined as ((bytes:Uint8Array)=>Map<string,unknown>)|undefined,ids:undefined as ((bytes:Uint8Array)=>Map<string,string>)|undefined}))
vi.mock('../sheet-conflict-cells',async()=>{
 const actual=await vi.importActual<typeof import('../sheet-conflict-cells')>('../sheet-conflict-cells')
 const readConflictValues=(bytes:Uint8Array)=>{if(cellValues.fail)throw Error('part too large');if(cellValues.of)return cellValues.of(bytes);return bytes[0]===0x50?cellValues.mine:cellValues.agent}
 const readConflictCells=(bytes:Uint8Array,cells:{sheet:string;cell:string}[])=>({values:readConflictValues(bytes),entry:new Map(cells.map(cell=>[actual.cellKey(cell),cellValues.percent?'percent' as const:'plain' as const]))})
 return {...actual,readConflictValues,readConflictCells,readSheetIds:(bytes:Uint8Array)=>cellValues.ids?cellValues.ids(bytes):actual.readSheetIds(bytes)}
})
// The array formulas are read from real workbook files too, see sheet-array-formulas.test.ts.
const arrays=vi.hoisted(()=>({found:null as {cells:string[];count:number}|null,wait:undefined as Promise<void>|undefined}))
vi.mock('../sheet-array-formulas',async()=>({...await vi.importActual('../sheet-array-formulas'),readArrayFormulas:async()=>{await arrays.wait;return arrays.found}}))
// So are the cells a save changed, see sheet-entry-notice.test.ts.
const entries=vi.hoisted(()=>({read:vi.fn(),touched:undefined as string[]|undefined}))
vi.mock('../sheet-entry-notice',async()=>({...await vi.importActual('../sheet-entry-notice'),readEntries:entries.read}))
// The host's own requests go to the stubbed fetch, as the network of this test.
vi.mock('@/lib/api-fetch',()=>({apiFetch:(input:RequestInfo|URL,init?:RequestInit)=>fetch(input,init)}))
vi.mock('@/lib/mooring/native-draft',async()=>({...await vi.importActual('@/lib/mooring/native-draft'),openNativeDraftJournal:mock.journal}))
vi.mock('../workbook-editor-host',()=>({editorFrameSupported:()=>true,createEditorFrame:(doc:Document,src:string,onLoad:()=>void)=>{
 const frame=doc.createElement('iframe');frame.srcdoc='';frame.src=src;frame.setAttribute('sandbox','allow-scripts');frame.setAttribute('credentialless','');queueMicrotask(onLoad);return frame
}}))
const {createGridcraftNativePort}=await vi.importActual<typeof import('@/lib/mooring/gridcraft-native-port')>('@/lib/mooring/gridcraft-native-port')

const workbook=new Uint8Array([0x50,0x4b,3,4,1,2,3])
const vacant={can_edit:true,holder:null,mine:false,generation:null,can_write:false,acquired_at:null,expires_at:null,handoff_requested_by:[]}
const owned={...vacant,holder:{actor_id:'user:diagnostic-human',display_name:'QA',kind:'human'},mine:true,generation:'1',can_write:true,acquired_at:'2026-01-01T00:00:00Z',expires_at:'2099-01-01T00:00:00Z'}
let refuseFile=false,refuse:Array<{code:string;count:number;part?:string;element?:string;check?:string}>|null,wires:NativeStructuredPort[],revision:string,sent:Array<Record<string,unknown>>,opened:{calculated:boolean;warnings:Array<{code:string;count:number}>},adapters:NativeEditorPort[],seen:GridcraftNativePortOptions[]
// What the server says about the formula results; undefined: this server cannot say.
let calculation:ReturnType<typeof vi.fn<NonNullable<NativeDocumentClient['calculation']>>>|undefined
let rejectActionOpen=false,legacySource=false
// How long the editor takes to turn writable.
let unlockDelay=0
// An editor that counts typed input: how much of it still waits, and the saves that wait for it.
let countsTyped=false,typedWaits=false,heldSaves:Array<()=>void>=[]
let lineHandler: NativeDocumentClient['sheetAction']
function makeClient(format:'xlsx'|'xlsm'){
 return {
  sheetAction:lineHandler,
  ...(calculation?{calculation}:{}),restore:vi.fn<NativeDocumentClient['restore']>(),
  open:vi.fn().mockResolvedValue({sessionId:'diagnostic-session',applicationId:'gridcraft'}),
  read:vi.fn().mockResolvedValue({version:'3',bytes:workbook,applicationId:'gridcraft',...(legacySource?{legacySource}:{}),...(serverBuild?{engineBuild:serverBuild}:{}),format,fileName:`Plan.${format}`,size:String(workbook.length),contentHash:'sha256:'+'0'.repeat(64),enginePin:'a'.repeat(64),editorBundle:'b'.repeat(64),editorURL:`https://editor.example/b/${'b'.repeat(64)}/index.html`,quota:{usedBytes:'1',limitBytes:'9999',warning:false,retention:'keep-all'}}),
  lease:vi.fn().mockResolvedValue(vacant),leaseAction:vi.fn<NativeDocumentClient['leaseAction']>(async()=>vacant),
  undo:vi.fn<NativeDocumentClient["undo"]>(),
  versions:vi.fn<NativeDocumentClient['versions']>().mockResolvedValue(null as unknown as NativeVersionList),
  events:vi.fn<NativeDocumentClient['events']>(()=>new Promise<void>(()=>{})),reauthorize:vi.fn().mockResolvedValue(true),proposals:vi.fn().mockResolvedValue([]),close:vi.fn(),save:vi.fn(),
  exportXlsx:vi.fn(async(_signal:AbortSignal,version?:string)=>({blob:new Blob(['PK']),filename:`Plan.${format}`,version:version??'3'})),
 }
}
let realtimeCapabilities: boolean | readonly SheetRealtimeCapability[]
let adoptRefusal: "head_range_conflict" | "too_large" | "stale_base" | undefined
let adoptDelay=0
// How long the editor takes to answer a save request.
let saveDelay:(()=>number)|undefined
// Editors after the first mark their own files (5 in place of 4), and report a change they were told to make.
let laterEditors=false
// What the editor answers to a version it should take in place.
let adoptVersionRefusal:((version:string)=>string|undefined)|undefined,adoptVersionDirty=false
let executed:Record<string,unknown>|null=null
// Whether a cell is being typed in, as the editor answers a write to a sheet that does not exist; undefined: it does not answer.
let cellOpenNow:boolean|undefined
let client:ReturnType<typeof makeClient>
// The chat's Back asks the host's leave routine through this ref.
let leaveRef:React.MutableRefObject<(()=>Promise<NativeLeaveOutcome>)|null>|undefined
// Fake timers, as in native-craft-startup: the host's deadlines and polls advance with the test, and hashes it started settle in between.
const digest=webcrypto.subtle.digest.bind(webcrypto.subtle)
let hashes:Promise<ArrayBuffer>[],network:ReturnType<typeof vi.fn>
// A settled hash can start the next one (a capture is hashed, then saved and hashed again): wait until no new hash
// starts, as a slow runner's WebCrypto thread pool otherwise leaves the later ones running after the step.
async function hashesDone(){let seen;do{seen=hashes.length;await Promise.all(hashes);await vi.advanceTimersByTimeAsync(0)}while(hashes.length>seen)}
async function settle(ms=500){let remaining=ms;do{const step=Math.min(100,remaining);await act(async()=>{await vi.advanceTimersByTimeAsync(step);await hashesDone()});remaining-=step}while(remaining>0)}
// The status bar's More menu: Radix opens it on pointer down; the clock is fake.
async function openMore(){fireEvent.pointerDown(screen.getByRole('button',{name:'More'}),{button:0,ctrlKey:false});await settle(100)}
async function moreItem(name:string){await openMore();fireEvent.click(screen.getByRole('menuitem',{name}));await settle(100)}
async function mount(format:'xlsx'|'xlsm'='xlsx',toolbar?:HTMLElement,realtimeChatId?:string, generation?:string, versions?:NativeVersionList,extra:{agentName?:string}={},canEdit=true){
 client=makeClient(format);mock.client.mockReturnValue(client)
 if(!canEdit)client.lease.mockResolvedValue({...vacant,can_edit:false})
 if(versions)client.versions.mockResolvedValue(versions)
 if(generation){
  client.open.mockResolvedValue({sessionId:'diagnostic-session',applicationId:'gridcraft',realtime:{canWrite:true,generation:'1'}})
  client.lease.mockResolvedValue({realtime_sheet:true,can_edit:true,can_write:true,holder:null,generation})
 }
 const warn=vi.spyOn(console,'warn')
 const view=render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled realtimeChatId={realtimeChatId} {...extra} {...(leaveRef?{leaveRef}:{})} {...(toolbar?{toolbar,historyHref:'/artifacts/diagnostic-page'}:{})} />)
 await settle()
 // A start that failed says which step refused, as codes only: show them instead of a missing button.
 expect(warn.mock.calls.flat().map(String).filter(line=>line.startsWith('native_')),'native start codes').toEqual([])
 expect(screen.queryByRole('alert'),'no refusal while opening').toBeNull()
 expect(document.querySelector('iframe'),'the editor frame is mounted').not.toBeNull()
 expect(sent.map(m=>m.type),'what the host sent the editor').toContain('gridcraft:open')
 return view
}
beforeEach(()=>{
 vi.useFakeTimers();vi.stubGlobal('crypto',webcrypto);hashes=[]
 vi.spyOn(webcrypto.subtle,'digest').mockImplementation((algorithm,data)=>{const hash=digest(algorithm,data);hashes.push(hash);return hash})
 // No network here: a draft key the journal might ask for is simply not given.
 network=vi.fn(async()=>new Response(null,{status:404}));vi.stubGlobal('fetch',network)
 rejectActionOpen=false;legacySource=false;unlockDelay=0;countsTyped=false;typedWaits=false;heldSaves=[];lineHandler=undefined;calculation=undefined;entries.read.mockReset().mockResolvedValue(null);entries.touched=undefined;arrays.found=null;arrays.wait=undefined;cellValues.fail=false;cellValues.percent=false;cellValues.of=undefined;cellValues.ids=undefined;cellOpenNow=undefined;refuse=null;refuseFile=false;leaveRef=undefined;realtimeCapabilities=false;adoptRefusal=undefined;adoptDelay=0;saveDelay=undefined;laterEditors=false;adoptVersionRefusal=undefined;adoptVersionDirty=false;executed=null;wires=[];revision='1';sent=[];adapters=[];seen=[];opened={calculated:false,warnings:[]}
 mock.journal.mockResolvedValue({persist:vi.fn(),confirm:vi.fn(),discardRecovered:vi.fn(),recovery:vi.fn().mockResolvedValue([]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn().mockResolvedValue(undefined),eraseOwnRow:vi.fn()})
 mock.legacy.mockImplementation(()=>{throw Error('a workbook file never opens through the native JSON port')})
 mock.gridcraft.mockImplementation((options:GridcraftNativePortOptions)=>{
  seen.push(options)
  const wire:NativeStructuredPort={onmessage:null,start:vi.fn(),close:vi.fn(),postMessage(raw){
   const m=raw as Record<string,unknown>;sent.push(m)
   setTimeout(()=>{
    if(m.type==='gridcraft:save-request'&&typedWaits){heldSaves.push(()=>wire.onmessage?.({data:{type:'gridcraft:save',requestId:m.requestId,document:'doc',revision,name:'Plan.xlsx',format:'xlsx',bytes:new Uint8Array([0x50,0x4b,3,4,Number(revision)]).buffer}}));return}
    if(m.type==='gridcraft:copy-request'){wire.onmessage?.({data:{type:'gridcraft:copy',requestId:m.requestId,document:'doc',revision,name:'Plan.xlsx',format:'xlsx',bytes:new Uint8Array([0x50,0x4b,3,4,Number(revision)]).buffer,touched:'unknown',complete:!typedWaits}});return}
    if(m.type==='gridcraft:set-access')wire.onmessage?.({data:{type:'gridcraft:access',requestId:m.requestId,readOnly:m.readOnly}})
    else if(m.type==='gridcraft:adopt-merged'&&adoptRefusal){
     revision='3'
     wire.onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}})
     wire.onmessage?.({data:{type:'gridcraft:merged-adopted',requestId:m.requestId,code:adoptRefusal,error:'late edit'}})
    }
    else if(m.type==='gridcraft:adopt-merged')wire.onmessage?.({data:{type:'gridcraft:merged-adopted',requestId:m.requestId,captureId:m.captureId,document:'doc',revision:'4',savedRevision:'saved-4',version:m.version,dirty:false}})
    // Revisions only grow: the person's cells kept on top are the newest one.
    else if(m.type==='gridcraft:adopt-version'){if(adoptVersionDirty)revision='9';wire.onmessage?.({data:{type:'gridcraft:version-adopted',requestId:m.requestId,...(adoptVersionRefusal?.(m.version as string)?{code:adoptVersionRefusal(m.version as string),error:'kept'}:{document:'doc',revision:'9',savedRevision:'saved-9',dirty:adoptVersionDirty})}})}
    else if(m.type==='gridcraft:execute'&&m.keep==='human'&&cellOpenNow!==undefined)wire.onmessage?.({data:{type:'gridcraft:executed',requestId:m.requestId,code:cellOpenNow?'busy':'not_replayable',error:'kept'}})
    else if(m.type==='gridcraft:execute'&&executed){
     if(laterEditors&&typeof executed.revision==='string'){revision=executed.revision;wire.onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}})}
     wire.onmessage?.({data:{type:'gridcraft:executed',requestId:m.requestId,...executed}})
    }
    else if(m.type==='gridcraft:save-request'&&refuse)wire.onmessage?.({data:{type:'gridcraft:save',requestId:m.requestId,code:'fidelity_loss',error:"would drop charts in 'Q3'",parts:refuse,...(refuseFile?{bytes:new Uint8Array([0x50,0x4b,9,9]).buffer}:{})}})
    else if(m.type==='gridcraft:save-request')wire.onmessage?.({data:{type:'gridcraft:save',requestId:m.requestId,document:'doc',revision,name:'Plan.xlsx',format:'xlsx',bytes:new Uint8Array([0x50,0x4b,3,laterEditors&&wires.indexOf(wire)>0?5:4,Number(revision)]).buffer,...(entries.touched?{touched:entries.touched}:{})}})
    else if(m.type==='gridcraft:open'&&rejectActionOpen)wire.onmessage?.({data:{type:'gridcraft:opened',requestId:m.requestId,code:'open_failed',error:'invalid'}})
    else if(m.type==='gridcraft:open')wire.onmessage?.({data:{type:'gridcraft:opened',requestId:m.requestId,document:'doc',revision:'1',format:(m.name as string).endsWith('.xlsm')?'xlsm':'xlsx',calculated:opened.calculated,warnings:opened.warnings}})
   },m.type==='gridcraft:set-access'&&m.readOnly===false?unlockDelay:m.type==='gridcraft:adopt-merged'?adoptDelay:m.type==='gridcraft:save-request'?saveDelay?.()??0:0)
  }}
  wires.push(wire)
  const frame={postMessage(){queueMicrotask(()=>wire.onmessage?.({data:{type:'gridcraft:ready',version:'diagnostic',accessProtocol:1,readOnly:true,build:countsTyped?ENGINE_BUILD.replace(/ patch .*$/,'')+` patch ${GRIDCRAFT_INPUT_PATCHES[0]}`:ENGINE_BUILD,...(realtimeCapabilities?{capabilities:realtimeCapabilities===true?SHEET_REALTIME_CAPABILITIES:realtimeCapabilities}:{})}}))}}
  const port=createGridcraftNativePort({...options,frame,createChannel:()=>({port1:wire,port2:{}})})
  adapters.push(port)
  queueMicrotask(()=>port.handleWindowMessage({source:frame,origin:'null',data:{type:'gridcraft:hello',protocol:2,bundle:options.bundle}}))
  return port
 })
})
afterEach(()=>{cleanup();vi.useRealTimers();vi.unstubAllGlobals();vi.restoreAllMocks();vi.clearAllMocks()})

const presenceFrames=()=>sent.filter(message=>message.type==='gridcraft:presence')
const presenceEvent=(op_id:string,a1:string,kind?:'read'|'write')=>({
 op_id,run_id:'run-1',agent:{id:'agent-1',name:'Morgan'},kind,phase:'started',ranges:[{sheet:'Data',a1}],ttl_ms:1500,
})

describe('agent presence in a chat workbook',()=>{
 it.each(['toolbar','footer','standalone'])('shows only the opened version to readers and removes live activity on downgrade in the %s',async surface=>{
  const bar=surface==='toolbar'?document.createElement('div'):undefined
  if(bar)document.body.append(bar)
  const chat=surface==='standalone'?undefined:'chat-1'
  let end=()=>{}
  try{
   end=noteCraftAgentCall('diagnostic-page','chart',{tool:'insert_chart',params:{},agentName:'Morgan'},'diagnostic-workspace')
   await mount('xlsx',bar,chat,undefined,undefined,{agentName:'Morgan'},false)
   const receive=client.events.mock.calls[0][1]
   const line=bar??screen.getByTestId('agent-line')
   const reader=()=>{
    expect(line).toHaveTextContent('Showing version 3')
    expect(line).not.toHaveTextContent(/Morgan|adding a chart|editing…/)
    expect(line.querySelector('[data-testid="agent-working"],[data-testid="sheet-agent-presence"],[data-testid="agent-change-note"]')).toBeNull()
   }
   reader()
   await act(async()=>receive('lease',vacant))
   expect(line).toHaveTextContent('Morgan is adding a chart…')
   if(chat)act(()=>receive('sheet_agent_presence',presenceEvent('write-1','B8','write')))
   await act(async()=>receive('lease',{...vacant,can_edit:false}))
   reader()
   act(()=>end())
   reader()
  }finally{act(()=>end());bar?.remove()}
 })

 it('keeps the editor focused and a write highlight stable while reads change range or end',async()=>{
  realtimeCapabilities=true
  await mount('xlsx',undefined,'chat-1','1')
  const receive=client.events.mock.calls[0][1]
  const frame=document.querySelector('iframe')!
  frame.focus()
  expect(frame).toHaveFocus()
  const write=presenceEvent('write-1','B8','write')
  const read=presenceEvent('read-1','B1:B50','read')
  act(()=>receive('sheet_agent_presence_snapshot',{operations:[write,read]}))
  // A write is said as well as marked, and wins over a read.
  expect(screen.getByTestId('sheet-agent-presence')).toHaveTextContent('Morgan is changing cell Data!B8…')
  expect(presenceFrames().at(-1)).toMatchObject({
   actors:[{activityId:'write-1',ranges:[{sheet:'Data',a1:'B8'}]}],
  })

  const paintCount=presenceFrames().length
  act(()=>receive('sheet_agent_presence',{...read,phase:'updated',ranges:[{sheet:'Data',a1:'B8'}]}))
  act(()=>receive('sheet_agent_presence',{...read,phase:'ended',ranges:[],ttl_ms:0}))
  expect(presenceFrames()).toHaveLength(paintCount)
  expect(screen.getByTestId('sheet-agent-presence')).toHaveTextContent('Morgan is changing cell Data!B8…')
  expect(frame).toHaveFocus()

  act(()=>receive('sheet_agent_presence',presenceEvent('write-2','D5','write')))
  // An ended write keeps its cells marked a few seconds: the new values reach the editor only after the commit.
  act(()=>receive('sheet_agent_presence',{...write,phase:'ended',ranges:[],ttl_ms:0}))
  expect(presenceFrames().at(-1)?.actors).toEqual([expect.objectContaining({activityId:'write-1',ranges:[{sheet:'Data',a1:'B8'}]}),expect.objectContaining({activityId:'write-2'})])
  // The committed version's snapshot does not take the lingering mark away.
  act(()=>receive('sheet_agent_presence_snapshot',{operations:[presenceEvent('write-2','D5','write')],committed_version:'2'}))
  expect(presenceFrames().at(-1)?.actors).toEqual([expect.objectContaining({activityId:'write-1'}),expect.objectContaining({activityId:'write-2'})])
  await settle(1500)
  expect(presenceFrames().at(-1)?.actors).toEqual([expect.objectContaining({activityId:'write-1'})])
  await settle(2600)
  expect(presenceFrames().at(-1)).toMatchObject({actors:[]})
  expect(screen.queryByTestId('sheet-agent-presence')).toBeNull()
 })

 it('says nothing for legacy presence without its kind, and clears text it and active highlights on read revocation',async()=>{
  realtimeCapabilities=true
  await mount('xlsx',undefined,'chat-1','1')
  const receive=client.events.mock.calls[0][1]
  act(()=>receive('sheet_agent_presence',presenceEvent('legacy-1','B8')))
  expect(screen.queryByTestId('sheet-agent-presence')).toBeNull()
  expect(presenceFrames().at(-1)).toMatchObject({actors:[]})
  act(()=>receive('sheet_agent_presence',presenceEvent('write-1','D5','write')))
  expect(presenceFrames().at(-1)).toMatchObject({actors:[{activityId:'write-1'}]})
  expect(screen.getByTestId('sheet-agent-presence')).toHaveTextContent('Morgan is changing cell Data!D5…')

  await act(async()=>receive('session_retired',{delivery:'stopped',draft:'purge',reason:'read_revoked'}))
  act(()=>receive('sheet_agent_presence',presenceEvent('late-1','B8','read')))
  expect(screen.queryByTestId('sheet-agent-presence')).toBeNull()
  expect(presenceFrames().at(-1)).toMatchObject({actors:[]})
  expect(document.querySelector('iframe')).toBeNull()
 })

 it.each([['on its own',undefined],['beside its chat','chat-1']])('names the Sheet when reading it was taken away, %s',async(_where,chat)=>{
  if(chat)realtimeCapabilities=true
  await mount('xlsx',undefined,chat,chat&&'1')
  await act(async()=>client.events.mock.calls[0][1]('session_retired',{delivery:'stopped',draft:'purge',reason:'read_revoked'}))
  expect(screen.getByText('You no longer have access to this Sheet.').closest('[role="alert"]')).not.toBeNull()
  expect(screen.queryByText(/latest changes/)).toBeNull();expect(document.querySelector('iframe')).toBeNull()
 })

 it('names the current Craft operation only on its own realtime Sheet',async()=>{
  realtimeCapabilities=true
  await mount('xlsx',undefined,'chat-1','1',undefined,{agentName:'Morgan'})
  const receive=client.events.mock.calls[0][1]
  const label=()=>screen.getByTestId('sheet-agent-presence')
  const call={tool:'insert_chart',params:{},agentName:'Morgan'}
  let end=()=>{},other=()=>{}
  try{
   act(()=>{other=noteCraftAgentCall('other-page','other',call, "diagnostic-workspace")})
   expect(screen.queryByTestId('sheet-agent-presence')).toBeNull()
   act(()=>{end=noteCraftAgentCall('diagnostic-page','chart',call, "diagnostic-workspace")})
   expect(label()).toHaveTextContent('Morgan is adding a chart…')
   act(()=>receive('sheet_agent_presence',presenceEvent('write-1','B8','write')))
   expect(label()).toHaveTextContent('Morgan is adding a chart…')
   expect(presenceFrames().at(-1)).toMatchObject({actors:[{activityId:'write-1'}]})
   act(()=>end())
   expect(label()).toHaveTextContent('Morgan is changing cell Data!B8…')
   act(()=>{end=noteCraftAgentCall('diagnostic-page','cell',{...call,tool:'set_cell'}, "diagnostic-workspace")})
   expect(label()).toHaveTextContent('Morgan is writing a cell…')
   await act(async()=>receive('session_retired',{delivery:'stopped',draft:'purge',reason:'read_revoked'}))
   expect(screen.queryByTestId('sheet-agent-presence')).toBeNull()
  }finally{act(()=>{end();other()})}
 })

 it.each([
  ['read',['B1:B50'],false,'Morgan is reading cells Data!B1:B50…'],
  ['write',['B8','D5','F1:F3'],false,'Morgan is changing cells Data!B8, Data!D5 and more…'],
  ['write',['B8'],true,'Morgan is changing cells Data!B8 and more…'],
  ['write',[],false,undefined],
 ] as const)('says the cells the server names for a %s of %j, or nothing',async(kind,cells,truncated,text)=>{
  realtimeCapabilities=true
  await mount('xlsx',undefined,'chat-1','1')
  act(()=>client.events.mock.calls[0][1]('sheet_agent_presence',{...presenceEvent('op-1','A1',kind),ranges:cells.map(a1=>({sheet:'Data',a1})),truncated}))
  if(text)expect(screen.getByTestId('sheet-agent-presence')).toHaveTextContent(text)
  else expect(screen.queryByTestId('sheet-agent-presence')).toBeNull()
 })

 it.each([
  ['without characters that turn the text','Mor\u202egan\u2028Lee','Morgan Lee is changing cell Data!B8…'],
  ['of bounded length','M'.repeat(100),`${'M'.repeat(60)}… is changing cell Data!B8…`],
  ['that is only such characters','\u202e\u200b','The agent is changing cell Data!B8…'],
 ])('names an agent %s',async(_,name,text)=>{
  await mount('xlsx',undefined,'chat-1')
  const event=presenceEvent('write-1','B8','write')
  act(()=>client.events.mock.calls[0][1]('sheet_agent_presence',{...event,agent:{...event.agent,name}}))
  expect(screen.getByTestId('sheet-agent-presence').textContent).toBe(text)
 })

 it('keeps write presence visible as text if the editor cannot paint ranges',async()=>{
  await mount('xlsx',undefined,'chat-1')
  const receive=client.events.mock.calls[0][1]
  act(()=>receive('sheet_agent_presence',presenceEvent('write-1','B8','write')))
  expect(screen.getByTestId('sheet-agent-presence')).toHaveTextContent('Morgan is changing cell Data!B8…')
  expect(presenceFrames()).toEqual([])
 })
})

describe('a Sheet stored as its workbook file',()=>{
 it('opens the stored file as it is, under its own name, without recalculating, and nothing else',async()=>{
  await mount()
  expect(seen[0]).toMatchObject({fileName:'Plan.xlsx'})
  const open=sent.find(m=>m.type==='gridcraft:open')!
  expect(open).toMatchObject({name:'Plan.xlsx',calculate:false,autoFit:false})
  expect(new Uint8Array(open.bytes as ArrayBuffer)).toEqual(workbook)
  expect(sent.map(m=>m.type)).not.toContain('gridcraft:export-native')
  expect(document.querySelector('iframe')).not.toHaveStyle({opacity:'0'})
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
 })
 it('says the values are the ones saved in the file, and promises no recalculation',async()=>{
  await mount()
  // The status bar's info button carries the note; its facts open on a click.
  expect(screen.getByRole('button',{name:'Values saved in the file (not recalculated)'})).toBeInTheDocument()
  // "recalculated" is said only of a real calculation: the open did none.
  expect(document.body.textContent?.replace('(not recalculated)','')).not.toMatch(/recalculat/i)
 })
 // The saved values say in one sentence what they mean, on hover and on keyboard focus.
 it('explains the saved values in one sentence behind the info button',async()=>{
  await mount()
  fireEvent.click(screen.getByRole('button',{name:'Values saved in the file (not recalculated)'}))
  await settle(100)
  expect(screen.getByRole('dialog')).toHaveTextContent('Values come from the saved file and are recalculated after your first change.')
 })
 it('does not say so when the editor calculated the workbook',async()=>{
  opened.calculated=true;await mount()
  expect(screen.queryByText(/Values saved in the file/)).not.toBeInTheDocument()
  expect(screen.queryByRole('button',{name:/Values saved in the file/})).not.toBeInTheDocument()
 })
 it('opens a chat workbook without taking custody and keeps the old editor read only',async()=>{
  const toolbar=document.createElement('div')
  document.body.append(toolbar)
  try{
   opened.warnings=[{code:'vba_preserved',count:1}]
   await mount('xlsm',toolbar,'chat-1')
   act(()=>wires[0].onmessage?.({data:{type:'gridcraft:edit-attempt',document:'doc',kind:'key'}}))
   await settle()
   expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
   expect(within(toolbar).queryByRole('button',{name:'Edit'})).not.toBeInTheDocument()
   expect(client.leaseAction).not.toHaveBeenCalled()
   expect(sent.some(message=>message.type==='gridcraft:set-access'&&message.readOnly===false)).toBe(false)
  }finally{toolbar.remove()}
 })
 it.each([
  { generation:'1', capabilities:true, writable:true },
  { generation:'2', capabilities:true, writable:false },
  { generation:'1', capabilities:false, writable:false },
  { generation:'1', capabilities:SHEET_REALTIME_CAPABILITIES.filter(capability=>capability!==SHEET_HEAD_RANGES_CAPABILITY), writable:false },
 ])('admits automatic chat editing only with the matching server generation and editor capabilities ($generation, $capabilities)',async({generation,capabilities,writable})=>{
  realtimeCapabilities=capabilities
  await mount('xlsx',undefined,'chat-1',generation)
  expect(mock.client).toHaveBeenCalledWith({workspaceId:'diagnostic-workspace',pageId:'diagnostic-page',chatId:'chat-1'})
  expect(sent.some(message=>message.type==='gridcraft:set-access'&&message.readOnly===false)).toBe(writable)
  expect(client.leaseAction).not.toHaveBeenCalled()
  expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
 })
 it('catches up from the durable Sheet stream and offers the original bytes after an overlap',async()=>{
  realtimeCapabilities=true
  const ranges=[{sheet:'Data',a1:'B2:B258'}]
  const archiveConflict=vi.fn(async(draft:NativeDraft)=>({draft,overlap:ranges,actions:['compare','copy']}))
  mock.journal.mockResolvedValueOnce({persist:vi.fn(),confirm:vi.fn(),archiveConflict,discardRecovered:vi.fn(),recovery:vi.fn().mockResolvedValue([]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn()})
  await mount('xlsx',undefined,'chat-1','1')
  const canonical=Buffer.from([80,75,3,4,99])
  const hash='sha256:'+createHash('sha256').update(canonical).digest('hex')
  client.save.mockImplementation(async(request:NativeSaveRequest)=>{
   const {bytes: _bytes,attemptId,...scope}=request
   return {kind:'merged',submitted:{attempt_id:attemptId,base_version:'3',editor_revision:request.editorRevision,content_hash:request.contentHash},
    receipt:{...scope,baseVersion:'4',version:'4',unchanged:true,contentHash:hash,candidateHash:hash,durability:'node',phase:'committed',issuedBy:'crewship'},
    head_content_hash:hash,bytes:canonical.toString('base64'),overlap:ranges,agent_ranges:ranges,head_ranges:[]}
  })
  revision='2'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  const receive=client.events.mock.calls[0][1]
  act(()=>receive('sheet_agent_presence_snapshot',{operations:[],committed_version:'3'}))
  await settle(1500)
  expect(client.save).not.toHaveBeenCalled()
  act(()=>receive('sheet_agent_presence_snapshot',{operations:[],committed_version:'4'}))
  await settle(1500)
  act(()=>receive('sheet_agent_presence_snapshot',{operations:[],committed_version:'4'}))
  await settle(1500)
  expect(client.save).toHaveBeenCalledOnce()
  expect(archiveConflict).toHaveBeenCalledWith(expect.objectContaining({bytes:Uint8Array.of(80,75,3,4,2)}),ranges,expect.any(Number))
  expect(sent.some(message=>message.type==='gridcraft:adopt-merged')).toBe(true)
  expect(sent.some(message=>message.type==='gridcraft:execute')).toBe(false)
  expect(screen.getByTestId('sheet-agent-conflict')).toHaveTextContent('The agent changed cells you also edited (Data!B2:B258). Your changes are kept.')
  expect(screen.getByRole('button',{name:'Download my copy'})).toBeEnabled()
  expect(screen.getByRole('button',{name:'Compare'})).toBeEnabled()
 })
 describe('a version of the agent that changes the workbook itself',()=>{
  type Kind='sheet'|'chart'|'cells'
  const refused=async()=>{throw new NativeSaveError('conflict')}
  const bytesOf=(version:string)=>Uint8Array.of(0x50,0x4b,3,4,77,Number(version))
  const hashOf=(version:string)=>'sha256:'+createHash('sha256').update(bytesOf(version)).digest('hex')
  // The server after versions 4, 5, …: it merges a save only across cell changes. The editor, as the released one
  // answers: a chart is taken in place and leaves it clean, a new sheet is not_replayable.
  function serve(kinds:Kind[]){
   const head=String(3+kinds.length)
   client.read.mockImplementation(async()=>({...await makeClient('xlsx').read(),version:head,bytes:bytesOf(head)}))
   Object.assign(client,{version:vi.fn(async(version:string)=>({version,bytes:bytesOf(version)}))})
   adoptVersionRefusal=version=>kinds[Number(version)-4]==='chart'?undefined:'not_replayable'
   client.save.mockImplementation(async(request:NativeSaveRequest)=>{
    if(kinds.slice(Number(request.baseVersion)-3).some(kind=>kind!=='cells'))return refused()
    const {bytes: _bytes,attemptId,...scope}=request
    return {kind:'merged',submitted:{attempt_id:attemptId,base_version:request.baseVersion,editor_revision:request.editorRevision,content_hash:request.contentHash},
     receipt:{...scope,baseVersion:head,version:head,unchanged:true,contentHash:hashOf(head),candidateHash:hashOf(head),durability:'node',phase:'committed',issuedBy:'crewship'},
     head_content_hash:hashOf(head),bytes:Buffer.from(bytesOf(head)).toString('base64'),overlap:[],agent_ranges:[{sheet:'Data',a1:'A1'}],head_ranges:[]}
   })
  }
  const announce=(version:string)=>act(()=>client.events.mock.calls[0][1]('sheet_agent_presence_snapshot',{operations:[],committed_version:version}))
  const TOOLS={sheet:'insert_sheet',chart:'insert_chart',cells:'write_range'}
  const craft=(version:string,kind:Kind,changes:{kind:string;target?:string;count?:number}[]=[])=>act(()=>publishAgentVersion({pageId:'diagnostic-page',version,craft:{type:'craft.agent_version',app:'gridcraft',pageId:'diagnostic-page',version,baseVersion:String(Number(version)-1),contentHash:hashOf(version),mode:kind==='cells'?'replay':'adopt_bytes',tool:TOOLS[kind],changes,agentId:'agent-1',runId:'run-1'}}))
  const quiet=()=>{
   expect(screen.queryByRole('button',{name:'Load the latest version'})).toBeNull()
   expect(screen.queryByText('Not saved')).toBeNull()
   // Where the change landed may be said; that it needs the person must not be.
   expect(screen.queryByText(/The agent changed (?!the workbook in )/)).toBeNull()
   expect(document.querySelectorAll('iframe')).toHaveLength(1)
   expect(document.querySelector('iframe')).not.toHaveAttribute('inert')
   expect(sent.filter(m=>m.type==='gridcraft:set-access').at(-1)).toMatchObject({readOnly:false})
  }
  const opens=()=>sent.filter(m=>m.type==='gridcraft:open').length
  beforeEach(()=>{realtimeCapabilities=[...SHEET_REALTIME_CAPABILITIES,SHEET_ADOPT_VERSION_CAPABILITY];entries.touched=[];cellOpenNow=false})
  // The stream names the version and then the change; the chat's own answer may bring the change before both.
  const orders={stream:(v:string,k:Kind)=>{announce(v);craft(v,k)},'answer first':(v:string,k:Kind)=>{craft(v,k);announce(v)}}
  it.each(Object.keys(orders) as (keyof typeof orders)[])('opens a new sheet in an untouched editor without a word, and edits go on (%s)',async order=>{
   await mount('xlsx',undefined,'chat-1','1')
   serve(['sheet']);orders[order]('4','sheet')
   await settle(4000)
   quiet();expect(client.save).not.toHaveBeenCalled();expect(opens()).toBe(2)
  })
  it.each(Object.keys(orders) as (keyof typeof orders)[])('takes a chart in place in an untouched editor (%s)',async order=>{
   await mount('xlsx',undefined,'chat-1','1')
   serve(['chart']);orders[order]('4','chart')
   await settle(4000)
   quiet();expect(client.save).not.toHaveBeenCalled();expect(opens()).toBe(1)
   expect(sent.filter(m=>m.type==='gridcraft:adopt-version')).toHaveLength(1)
  })
  it.each([300,3000,5000].flatMap(gap=>Object.keys(orders).map(order=>[gap,order as keyof typeof orders] as const)))('ends on the newest version after a chart, a new sheet and cells on it, %s ms apart (%s)',async(gap,order)=>{
   await mount('xlsx',undefined,'chat-1','1')
   const kinds:Kind[]=['chart','sheet','cells']
   for(let i=0;i<kinds.length;i++){serve(kinds.slice(0,i+1));orders[order](String(4+i),kinds[i]);await settle(gap)}
   await settle(12000)
   quiet()
   const reads=client.read.mock.calls.length,saves=client.save.mock.calls.length
   orders[order]('6','cells')
   await settle(4000)
   expect(client.read.mock.calls.length,'version 6 is what is open').toBe(reads)
   expect(client.save.mock.calls.length).toBe(saves)
  })
  it('names the cells an agent wrote once the open editor has them, and stays silent about a version it does not show',async()=>{
   await mount('xlsx',undefined,'chat-1','1')
   const wrote=[{kind:'cells',target:"'Data'!B2:B9",count:8}],note=()=>screen.queryByTestId('agent-change-note')
   craft('3','cells',wrote);expect(note()).toBeNull()
   serve(['cells']);craft('4','cells',wrote);expect(note()).toBeNull()
   announce('4');await settle(4000)
   expect(note()).toHaveTextContent('The agent wrote cells in Data!B2:B9.')
   quiet();expect(opens()).toBe(1)
   await settle(12000)
   expect(note()).toBeNull()
  })
  it('hides the saved change immediately when edit access ends',async()=>{
   await mount('xlsx',undefined,'chat-1','1')
   serve(['cells']);craft('4','cells',[{kind:'cells',target:"'Data'!B2:B9",count:8}])
   announce('4');await settle(4000)
   expect(screen.getByTestId('agent-change-note')).toHaveTextContent('Data!B2:B9')
   act(()=>client.events.mock.calls[0][1]('lease',{realtime_sheet:true,can_edit:false,can_write:false,holder:null,generation:null}))
   expect(screen.queryByTestId('agent-change-note')).toBeNull()
   expect(screen.queryByText(/Data!B2:B9/)).toBeNull()
  })
  describe('what is said about a change belongs to the version on the screen',()=>{
   const at=(target:string)=>[{kind:'cells',target,count:1}],note=()=>screen.queryByTestId('agent-change-note')
   it('a late result about an earlier version says nothing and leaves the current one',async()=>{
    await mount('xlsx',undefined,'chat-1','1')
    serve(['cells','cells']);announce('5');await settle(4000)
    craft('4','cells',at("'Old name'!B2"));await settle(100)
    expect(note()).toBeNull()
    craft('5','cells',at("'Data'!C3"));await settle(100)
    expect(note()).toHaveTextContent('The agent wrote cells in Data!C3.')
   })
   it('a late result does not take a valid one away',async()=>{
    await mount('xlsx',undefined,'chat-1','1')
    serve(['cells','cells']);craft('5','cells',at("'Data'!C3"));announce('5');await settle(4000)
    expect(note()).toHaveTextContent('Data!C3')
    craft('4','cells',at("'Old name'!B2"));await settle(100)
    expect(note()).toHaveTextContent('Data!C3')
   })
   it.each(['a version nobody described','a save of the person'] as const)('leaves with its version: %s',async kind=>{
    await mount('xlsx',undefined,'chat-1','1')
    serve(['cells']);craft('4','cells',at("'Data'!B2"));announce('4')
    for(let i=0;i<40&&!note();i++)await settle(100)
    expect(note()).toHaveTextContent('Data!B2')
    if(kind==='a version nobody described'){serve(['cells','cells']);announce('5')}
    else{
     client.save.mockImplementation(async(request:NativeSaveRequest)=>{const {bytes: _bytes,attemptId: _attempt,...scope}=request;return {...scope,version:'5',candidateHash:request.contentHash,durability:'node',phase:'committed',issuedBy:'crewship'}})
     revision='9';act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
    }
    // Well before the note would go away by itself.
    for(let i=0;i<110&&note();i++)await settle(100)
    expect(note()).toBeNull()
    expect(client.save.mock.calls.at(-1)?.[0]).toMatchObject({baseVersion:'4'})
   })
  })
  it('opens the newest version when nothing said what changed and the server refuses the merge',async()=>{
   await mount('xlsx',undefined,'chat-1','1')
   serve(['sheet']);announce('4')
   await settle(6000)
   quiet();expect(client.save).toHaveBeenCalledOnce();expect(opens()).toBe(2)
  })
  it.each([true,false])('never replaces an editor that holds the person\'s change (reported before: %s)',async reported=>{
   entries.touched=['Data!B2']
   await mount('xlsx',undefined,'chat-1','1')
   serve(['sheet']);const frame=document.querySelector('iframe')
   if(reported){revision='2';act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))}
   orders.stream('4','sheet')
   await settle(6000)
   expect(opens()).toBe(1)
   expect(document.querySelector('iframe')).toBe(frame)
   expect(frame).not.toHaveAttribute('inert')
   expect(screen.getByRole('button',{name:'Download my changes'})).toBeEnabled()
  })
  describe('the person\'s unsaved cells over a new sheet',()=>{
   const rows=():Map<string,NativeDraft>=>kept
   let failing:()=>boolean,kept:Map<string,NativeDraft>,opened=0,values:Record<string,unknown>
   const discarded=vi.fn()
   const typed=(input:string)=>({text:input,input}),cell=(value:unknown)=>new Map([['Data\u0000B2',value]])
   // Version files are 6 bytes, ending in their number; an editor's own copy is 5, also after that editor is gone.
   const version=(bytes:Uint8Array)=>bytes.length===6?String(bytes[5]):bytes[3]===5?'opened':'mine'
   const written=()=>sent.filter(m=>m.type==='gridcraft:execute'&&m.keep===undefined).map(m=>JSON.parse(m.commands as string))
   const edit=(next:string)=>{revision=next;act(()=>wires.at(-1)!.onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))}
   beforeEach(()=>{
    laterEditors=true;failing=()=>false;kept=new Map();opened=0;discarded.mockReset();cellOpenNow=false;entries.touched=["'Data'!B2"];executed={document:'doc',revision:'3',applied:1}
    values={'mine':typed('=A2*2'),'3':null,'4':null,'5':null}
    // The editor that opened on the new version holds that version's cell until it is typed in.
    cellValues.of=bytes=>cell(version(bytes)!=='opened'?values[version(bytes)]:written().length?values.mine:null);cellValues.ids=()=>new Map([['Data','1']])
    // One stored row for each opened editor, as the browser keeps them; another editor's row is offered for recovery.
    mock.journal.mockImplementation(async()=>{
     const id=`row-${++opened}`
     return {persist:vi.fn(async(draft:NativeDraft)=>{if(failing())throw Error('storage');kept.set(id,draft)}),confirm:vi.fn(async()=>{kept.delete(id)}),
      discardRecovered:vi.fn(async(row:{source:{id:string}})=>{discarded(row.source.id);kept.delete(row.source.id)}),
      recovery:vi.fn(async()=>[...kept].filter(([row])=>row!==id).map(([row,draft])=>({draft,actions:['compare','copy'],source:{id:row,snapshot:'s'}}))),
      onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn(),eraseOwnRow:vi.fn()}
    })
   })
   const start=async(kinds:Kind[]=['sheet'])=>{
    await mount('xlsx',undefined,'chat-1','1');serve(kinds)
    const merge=client.save.getMockImplementation()!,head=String(3+kinds.length)
    client.save.mockImplementation(async(request:NativeSaveRequest,signal:AbortSignal)=>{
     if(request.baseVersion!==head)return merge(request,signal)
     const {bytes: _bytes,attemptId: _attempt,...scope}=request
     return {...scope,version:String(Number(head)+1),candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'}
    })
   }
   // Today's choice: the same editor with the person's text, and both ways on.
   const asked=(frame:Element|null)=>{
    expect(opens()).toBe(1);expect(written()).toEqual([])
    expect(document.querySelector('iframe')).toBe(frame);expect(frame).not.toHaveAttribute('inert')
    expect(screen.getByRole('button',{name:'Load the latest version'})).toBeEnabled()
    expect(screen.getByRole('button',{name:'Download my changes'})).toBeEnabled()
    expect(discarded).not.toHaveBeenCalled()
   }
   it.each(Object.keys(orders) as (keyof typeof orders)[])('opens the new sheet and types a finished cell in again, a formula as a formula (%s)',async order=>{
    await start();edit('2');orders[order]('4','sheet')
    await settle(6000)
    quiet();expect(opens()).toBe(2)
    expect(written()).toEqual([[{command:'cell.set',params:{cell:"'Data'!B2",input:'=A2*2'}}]])
    expect(client.save.mock.calls.at(-1)![0].baseVersion).toBe('4')
    // Saved, so the copy kept for the way over is gone and nobody is asked about it.
    expect(discarded).toHaveBeenCalledWith('row-1');expect(rows().size).toBe(0)
    expect(screen.queryByRole('button',{name:'Restore my changes'})).toBeNull()
   })
   it('leaves a cell being typed in alone, says only that a sheet is ready, and goes on when it is finished',async()=>{
    cellOpenNow=true
    await start();const frame=document.querySelector('iframe');edit('2');orders.stream('4','sheet')
    await settle(9000)
    quiet();expect(opens()).toBe(1);expect(document.querySelector('iframe')).toBe(frame)
    expect(screen.getByTestId('sheet-agent-presence')).toHaveTextContent('A new sheet is ready. Finish this cell to see it.')
    cellOpenNow=false;edit('3')
    await settle(6000)
    quiet();expect(opens()).toBe(2);expect(written()).toHaveLength(1)
    expect(screen.queryByText(/A new sheet is ready/)).toBeNull()
   })
   it('asks, as before, when the agent changed the same cell',async()=>{
    values['5']=typed('9')
    await start(['sheet','cells']);const frame=document.querySelector('iframe');edit('2')
    orders.stream('4','sheet');orders.stream('5','cells')
    await settle(9000)
    asked(frame)
   })
   it('asks when the name now belongs to another sheet',async()=>{
    cellValues.ids=bytes=>new Map([['Data',version(bytes)==='4'?'2':'1']])
    await start();const frame=document.querySelector('iframe');edit('2');orders.stream('4','sheet')
    await settle(9000)
    asked(frame)
   })
   it('asks when a cell can\'t be typed in again exactly',async()=>{
    values.mine={text:'007'}
    await start();const frame=document.querySelector('iframe');edit('2');orders.stream('4','sheet')
    await settle(9000)
    asked(frame)
   })
   it('asks when nothing said what one of the versions changed',async()=>{
    await start(['sheet','sheet']);const frame=document.querySelector('iframe');edit('2');orders.stream('4','sheet');announce('5')
    await settle(12000)
    asked(frame)
   })
   it('types a number into a percent cell so that it stays that number',async()=>{
    values.mine=typed('2.5');cellValues.percent=true
    await start();edit('2');orders.stream('4','sheet')
    await settle(6000)
    quiet();expect(opens()).toBe(2)
    expect(written()).toEqual([[{command:'cell.set',params:{cell:"'Data'!B2",input:'2.5E0'}}]])
   })
   it('brings the opened editor back and offers the kept copy when it made another number of the cell',async()=>{
    const [mine,wrong]=[typed('2.5'),typed('0.025')]
    cellValues.of=bytes=>cell(version(bytes)==='opened'?[null,wrong,null][written().length]:version(bytes)==='mine'?mine:null)
    await start();edit('2');orders.stream('4','sheet')
    await settle(6000)
    expect(opens()).toBe(2)
    expect(written().flat().map(command=>command.params.input)).toEqual(['2.5',''])
    expect(discarded).not.toHaveBeenCalled();expect(rows().size).toBe(1)
    expect(screen.getByRole('button',{name:'Restore my changes'})).toBeEnabled()
   })
   it.each([
    ['waits for the check before it saves',true,false],
    ['an access check that ends first does not let it save',true,true],
    ['closes without saving when neither value can be proven',false,false],
   ])('a check that takes longer than the autosave: %s',async(_,proven,returned)=>{
    values.mine=typed('2.5')
    if(!proven)cellValues.of=bytes=>cell(version(bytes)==='opened'?written().length?typed('0.025'):null:version(bytes)==='mine'?typed('2.5'):null)
    await start();edit('2');orders.stream('4','sheet')
    // The first answer after the value went in takes 12 s; the editor reports the edit at once.
    let slow=0
    saveDelay=()=>written().length&&!slow++?12_000:0
    for(let i=0;i<60&&!written().length;i++)await settle(100)
    expect(written()).toHaveLength(1)
    expect(document.querySelector('iframe'),'no key reaches it meanwhile').toHaveAttribute('inert')
    if(returned){await settle(1000);await act(async()=>{window.dispatchEvent(new Event('pageshow'))})}
    const saves=()=>client.save.mock.calls.filter(call=>call[0].baseVersion==='4')
    await settle(10_500)
    expect(saves()).toEqual([])
    await settle(15_000)
    if(proven){expect(saves().length).toBeGreaterThan(0);quiet();expect(rows().size).toBe(0);return}
    expect(saves()).toEqual([])
    expect(discarded).not.toHaveBeenCalled()
    expect([...rows().values()].map(draft=>draft.baseVersion),'only the copy from before').toEqual(['3'])
    expect(document.querySelector('iframe')).toBeNull()
    expect(document.body).toHaveTextContent('Your copy is still kept.')
   },30_000)
   it('offers the kept copy when this browser holds only a copy from before the cells were typed in',async()=>{
    await start();edit('2')
    // The editor opens on a version nobody has described yet: until that is told, it is open and waits.
    const read=client.read.getMockImplementation()!;let reads=0
    client.read.mockImplementation(async(...args)=>{const file=await read(...args);return reads++?{...file,version:'5',bytes:Uint8Array.of(...file.bytes.slice(0,5),5)}:file})
    orders.stream('4','sheet')
    for(let i=0;i<60&&opens()<2;i++)await settle(100)
    await settle(500)
    expect(written()).toEqual([])
    edit('2')
    failing=()=>written().length>0
    craft('5','cells')
    await settle(6000)
    expect(written()).toHaveLength(1)
    expect(kept.get('row-2')?.editorRevision,'the older copy').toBe('doc:2')
    expect(discarded).not.toHaveBeenCalled();expect(kept.has('row-1')).toBe(true)
    expect(screen.getByRole('button',{name:'Restore my changes'})).toBeEnabled()
   })
   // As edit_workbook announces it: the whole workbook, opened anew, with what it did to the addresses.
   const workbook=(version:string,...changes:{kind:string;target?:string;count?:number}[])=>act(()=>publishAgentVersion({pageId:'diagnostic-page',version,craft:{type:'craft.agent_version',app:'gridcraft',pageId:'diagnostic-page',version,baseVersion:String(Number(version)-1),contentHash:hashOf(version),mode:'reload',tool:'edit_workbook',changes,agentId:'agent-1',runId:'run-1'}}))
   const stays={kind:'addresses',target:'kept'},range={kind:'range',target:"'Costs'!A1:B5",count:10}
   it('carries the cells over a workbook changed in one call that moved no cell',async()=>{
    await start();edit('2');announce('4');workbook('4',stays,{kind:'sheet_added',target:'Costs'},range)
    await settle(6000)
    quiet();expect(opens()).toBe(2)
    expect(written()).toEqual([[{command:'cell.set',params:{cell:"'Data'!B2",input:'=A2*2'}}]])
    expect(rows().size).toBe(0)
   })
   it('opens such a workbook in an editor nobody touched and only names the changed cells',async()=>{
    entries.touched=[]
    await start();announce('4');workbook('4',{kind:'addresses',target:'moved'},range)
    await settle(6000)
    quiet();expect(opens()).toBe(2);expect(written()).toEqual([])
    expect(screen.getByTestId('agent-change-note')).toHaveTextContent('The agent changed the workbook in Costs!A1:B5.')
   })
   it.each([
    ['moved cells',[{kind:'addresses',target:'moved'},range]],
    ['deleted a sheet',[stays,{kind:'sheet_deleted',target:'Old'},range]],
    ['did not say',[range]],
   ])('asks when a workbook changed in one call %s',async(_,changes)=>{
    await start();const frame=document.querySelector('iframe');edit('2');announce('4');workbook('4',...changes)
    await settle(9000)
    asked(frame)
   })
   it('offers the kept copy when the opened editor doesn\'t take the cells',async()=>{
    executed={code:'invalid',error:'refused'}
    await start();edit('2');orders.stream('4','sheet')
    await settle(6000)
    expect(opens()).toBe(2);expect(discarded).not.toHaveBeenCalled();expect(rows().size).toBe(1)
    expect(screen.getByRole('button',{name:'Restore my changes'})).toBeEnabled()
   })
  })
  // A second after the change this browser has a copy of it: that is no save, and the chart is taken all the same.
  it.each([0,1400,4000])('keeps a chart under the person\'s unsaved cells, not as a refused save (%s ms after the change)',async later=>{
   entries.touched=['Data!B2'];adoptVersionDirty=true
   await mount('xlsx',undefined,'chat-1','1')
   serve(['chart'])
   client.save.mockImplementation(async(request:NativeSaveRequest)=>{
    if(request.baseVersion==='3')return refused()
    const {bytes: _bytes,attemptId: _attempt,...scope}=request
    return {...scope,version:'5',candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'}
   })
   revision='2'
   act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
   if(later)await settle(later)
   expect(sent.filter(m=>m.type==='gridcraft:save-request'),'the copy, and no save yet').toHaveLength(later?1:0)
   expect(client.save).not.toHaveBeenCalled()
   orders.stream('4','chart')
   await settle(4000)
   expect(sent.filter(m=>m.type==='gridcraft:adopt-version')).toHaveLength(1)
   expect(client.save.mock.calls.map(call=>call[0].baseVersion)).toEqual(['4'])
   expect(screen.queryByRole('button',{name:'Load the latest version'})).toBeNull()
   expect(document.querySelector('iframe'),'the save was confirmed to the editor').not.toHaveAttribute('inert')
  })
  it('takes a chart after a few seconds when the editor does not answer the copy\'s export, and lives through its late answer',async()=>{
   entries.touched=['Data!B2'];adoptVersionDirty=true
   await mount('xlsx',undefined,'chat-1','1')
   serve(['chart'])
   client.save.mockImplementation(async(request:NativeSaveRequest)=>{
    if(request.baseVersion==='3')return refused()
    const {bytes: _bytes,attemptId: _attempt,...scope}=request
    return {...scope,version:String(Number(request.baseVersion)+1),candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'}
   })
   // Within the time a workbook of this size has for its export (20 s).
   let exports=0
   saveDelay=()=>exports++===0?15000:0
   try{
    revision='2'
    act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
    await settle(1400)
    orders.stream('4','chart')
    await settle(1500)
    expect(sent.filter(m=>m.type==='gridcraft:adopt-version'),'it waits for the copy first').toHaveLength(0)
    await settle(4000)
    expect(sent.filter(m=>m.type==='gridcraft:adopt-version')).toHaveLength(1)
    expect(client.save.mock.calls.map(call=>call[0].baseVersion)).toEqual(['4'])
    await settle(30000)
    expect(screen.queryByRole('button',{name:'Load the latest version'})).toBeNull()
    expect(document.querySelector('iframe')).not.toHaveAttribute('inert')
    expect(client.save).toHaveBeenCalledTimes(1)
   }finally{saveDelay=undefined}
  })
 })
 it.each([
  ['puts the person\'s chosen values back as an unsaved change',false,true],
  ['puts a number back into a percent cell as that number',true,true],
  ['keeps the copy and the agent\'s value when the editor made another number of it',true,false],
 ['types nothing over a value the editor got since Compare read it',false,undefined],
 ])('A2: names the agent, never says Saved, and %s',async(_,percent,exact)=>{
  cellValues.percent=percent
  realtimeCapabilities=true
  const ranges=[{sheet:'Data',a1:'B2:B3'}]
  const discardRecovered=vi.fn(async()=>{})
  const archiveConflict=vi.fn(async(draft:NativeDraft)=>({draft,overlap:ranges,actions:['compare','copy'] as const,source:{id:'row-1',snapshot:'s'}}))
  mock.journal.mockResolvedValueOnce({persist:vi.fn(),confirm:vi.fn(),archiveConflict,discardRecovered,recovery:vi.fn().mockResolvedValue([]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn()})
  const statuses:Array<{agentConflicts?:number}>=[]
  client=makeClient('xlsx');mock.client.mockReturnValue(client)
  client.open.mockResolvedValue({sessionId:'diagnostic-session',applicationId:'gridcraft',realtime:{canWrite:true,generation:'1'}})
  client.lease.mockResolvedValue({realtime_sheet:true,can_edit:true,can_write:true,holder:null,generation:'1'})
  Object.assign(client,{version:vi.fn().mockRejectedValue(Error('not found'))})
  render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled realtimeChatId="chat-1" agentName="Riley" onStatus={status=>statuses.push(status)}/>)
  await settle()
  const canonical=Buffer.from([80,75,3,4,99])
  const hash='sha256:'+createHash('sha256').update(canonical).digest('hex')
  client.save.mockImplementation(async(request:NativeSaveRequest)=>{
   const {bytes: _bytes,attemptId,...scope}=request
   return {kind:'merged',submitted:{attempt_id:attemptId,base_version:'3',editor_revision:request.editorRevision,content_hash:request.contentHash},
    receipt:{...scope,baseVersion:'4',version:'4',unchanged:true,contentHash:hash,candidateHash:hash,durability:'node',phase:'committed',issuedBy:'crewship'},
    head_content_hash:hash,bytes:canonical.toString('base64'),overlap:ranges,agent_ranges:ranges,head_ranges:[]}
  })
  revision='2'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  const receive=client.events.mock.calls[0][1]
  act(()=>receive('sheet_agent_presence_snapshot',{operations:[],committed_version:'4'}))
  await settle(1500)
  act(()=>receive('sheet_agent_presence_snapshot',{operations:[],committed_version:'4'}))
  await settle(1500)
  expect(screen.getByTestId('sheet-agent-conflict')).toHaveTextContent('Riley changed cells you also edited (Data!B2:B3). Your changes are kept.')
  expect(statuses.at(-1)?.agentConflicts).toBe(1)
  // The person's values (their kept copy) and the agent's (the Sheet now): the editor's bytes start with PK.
  cellValues.mine=new Map([['Data\u0000B2',{text:'5',input:'5'}],['Data\u0000B3',{text:'a',input:'a'}]])
  cellValues.agent=new Map([['Data\u0000B2',{text:'9',input:'9'}],['Data\u0000B3',{text:'b',input:'b'}]])
  client.read.mockResolvedValueOnce({...await client.read(),bytes:Uint8Array.of(1,2,3)})
  fireEvent.click(screen.getByRole('button',{name:'Compare'}))
  await settle(100)
  const compare=screen.getByRole('region',{name:'Compare changes'})
  expect(within(compare).getByRole('columnheader',{name:'Riley’s'})).toBeInTheDocument()
  expect(compare.querySelector('[data-cell="Data!B2"]')).toHaveTextContent('—59')
  fireEvent.click(within(compare).getAllByRole('radio',{name:'Riley’s'})[1])
  executed={document:'doc',revision:'5',applied:1}
  const typedIn=()=>sent.filter(m=>m.type==='gridcraft:execute')
  // The editor took the agent's version: it holds the agent's values until one is typed over.
  cellValues.of=()=>typedIn().length!==1?cellValues.agent:exact?cellValues.mine:new Map([['Data\u0000B2',{text:'0.05',input:'0.05'}]])
  if(exact===undefined)cellValues.of=()=>new Map([['Data\u0000B2',{text:'77',input:'77'}]])
  fireEvent.click(within(compare).getByRole('button',{name:'Apply choices'}))
  await settle(500)
  const put=typedIn()
  if(exact===undefined){
   expect(put).toEqual([])
   expect(discardRecovered).not.toHaveBeenCalled()
   expect(compare).toHaveTextContent('Compare again before applying your choices.')
   expect(document.querySelector('iframe')).not.toHaveAttribute('inert')
   return
  }
  if(!exact){
   expect(put.map(m=>JSON.parse(m.commands as string)[0].params.input)).toEqual(['5E0','9E0'])
   expect(discardRecovered).not.toHaveBeenCalled()
   expect(compare).toHaveTextContent('Your copy is still kept.')
   return
  }
  expect(put).toHaveLength(1)
  expect(put[0]).toMatchObject({saved:false})
  expect(put[0]).not.toHaveProperty('keep')
  expect(JSON.parse(put[0].commands as string)).toEqual([{command:'cell.set',params:{cell:"'Data'!B2",input:percent?'5E0':'5'}}])
  expect(discardRecovered).toHaveBeenCalledOnce()
  expect(screen.queryByTestId('sheet-agent-conflict')).toBeNull()
  expect(statuses.at(-1)?.agentConflicts).toBeUndefined()
 })
 it('A2: a conflict met while typing in that cell is resolved in Compare: Keep all mine saves against the head, with one conflict notice',async()=>{
  realtimeCapabilities=true
  adoptRefusal='head_range_conflict'
  const ranges=[{sheet:'Data',a1:'H4'}]
  const discardRecovered=vi.fn(async()=>{})
  let archived=0
  const archiveConflict=vi.fn(async(draft:NativeDraft)=>({draft,overlap:ranges,actions:['compare','copy'] as const,source:{id:`row-${++archived}`,snapshot:'s'}}))
  mock.journal.mockResolvedValueOnce({persist:vi.fn(),confirm:vi.fn(),archiveConflict,discardRecovered,recovery:vi.fn().mockResolvedValue([]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn()})
  const statuses:Array<{agentConflicts?:number;dirty:boolean;phase?:string}>=[]
  client=makeClient('xlsx');mock.client.mockReturnValue(client)
  client.open.mockResolvedValue({sessionId:'diagnostic-session',applicationId:'gridcraft',realtime:{canWrite:true,generation:'1'}})
  client.lease.mockResolvedValue({realtime_sheet:true,can_edit:true,can_write:true,holder:null,generation:'1'})
  Object.assign(client,{version:vi.fn().mockRejectedValue(Error('not found'))})
  render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled realtimeChatId="chat-1" agentName="Riley" onStatus={status=>statuses.push(status)}/>)
  await settle()
  const canonical=Buffer.from([80,75,3,4,99])
  const hash='sha256:'+createHash('sha256').update(canonical).digest('hex')
  // The agent wrote H4 (version 4) while the person typed there: a save from version 3 is merged; one from 4 is plain.
  client.save.mockImplementation(async(request:NativeSaveRequest)=>{
   const {bytes: _bytes,attemptId,...scope}=request
   if(request.baseVersion!=='3')return {...scope,version:String(BigInt(request.baseVersion)+1n),candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'}
   return {kind:'merged',submitted:{attempt_id:attemptId,base_version:'3',editor_revision:request.editorRevision,content_hash:request.contentHash},
    receipt:{...scope,baseVersion:'4',version:'4',unchanged:true,contentHash:hash,candidateHash:hash,durability:'node',phase:'committed',issuedBy:'crewship'},
    head_content_hash:hash,bytes:canonical.toString('base64'),overlap:ranges,agent_ranges:ranges,head_ranges:ranges}
  })
  revision='2'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  act(()=>publishAgentVersion({pageId:'diagnostic-page',version:'4'}))
  await settle(1500)
  // The editor refused the merged version (the cell was still being typed in): Conflict, and only that notice.
  expect(screen.getByTestId('sheet-agent-conflict')).toHaveTextContent('Riley changed cells you also edited (Data!H4). Your changes are kept.')
  expect(document.querySelector('[data-save-reason]')).toHaveAttribute('data-save-reason','head_range_conflict')
  expect(screen.queryByRole('button',{name:'Load the latest version'})).toBeNull()
  expect(screen.queryByText('Review changes')).toBeNull()
  expect(client.save).toHaveBeenCalledOnce()
  // Typing on saves nothing while it is unresolved.
  revision='3'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  await settle(11_000)
  expect(client.save).toHaveBeenCalledOnce()
  // The person finished the cell; Compare reads their latest value from the editor and the agent's from the Sheet.
  adoptRefusal=undefined
  cellValues.mine=new Map([['Data\u0000H4',{text:'MINE-H4',input:'MINE-H4'}]])
  cellValues.agent=new Map([['Data\u0000H4',{text:'AGENT-H4',input:'AGENT-H4'}]])
  client.read.mockResolvedValueOnce({...await client.read(),bytes:Uint8Array.of(1,2,3)})
  fireEvent.click(screen.getByRole('button',{name:'Compare'}))
  await settle(100)
  const compare=screen.getByRole('region',{name:'Compare changes'})
  expect(compare.querySelector('[data-cell="Data!H4"]')).toHaveTextContent('MINE-H4AGENT-H4')
  // An edit after opening Compare invalidates the displayed choices.
  revision='4'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  fireEvent.click(within(compare).getByRole('button',{name:'Keep all mine'}))
  await settle(100)
  expect(compare).toHaveTextContent('Compare again before applying your choices.')
  expect(client.save).toHaveBeenCalledOnce()
  expect(discardRecovered).not.toHaveBeenCalled()
  client.read.mockResolvedValueOnce({...await client.read(),bytes:Uint8Array.of(1,2,3)})
  fireEvent.click(screen.getByRole('button',{name:'Compare'}))
  await settle(100)
  executed={document:'doc',revision:'5',applied:1}
  cellValues.of=()=>sent.some(m=>m.type==='gridcraft:execute')?cellValues.mine:cellValues.agent
  fireEvent.click(within(compare).getByRole('button',{name:'Keep all mine'}))
  await settle(500)
  // The editor took the merged head first, then the person's value went on top as an unsaved change.
  expect(client.save).toHaveBeenCalledTimes(2)
  expect(client.save.mock.calls[1][0]).toMatchObject({baseVersion:'3'})
  const types=sent.map(m=>m.type)
  expect(types.lastIndexOf('gridcraft:adopt-merged')).toBeLessThan(types.lastIndexOf('gridcraft:execute'))
  expect(JSON.parse(sent.filter(m=>m.type==='gridcraft:execute')[0].commands as string)).toEqual([{command:'cell.set',params:{cell:"'Data'!H4",input:'MINE-H4'}}])
  // Both kept copies of this one conflict are retired; nothing is left to decide.
  expect(discardRecovered).toHaveBeenCalledTimes(2)
  expect(screen.queryByTestId('sheet-agent-conflict')).toBeNull()
  expect(screen.queryByRole('region',{name:'Compare changes'})).toBeNull()
  revision='5'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  await settle(11_000)
  // The next save goes against the head and is confirmed.
  expect(client.save).toHaveBeenCalledTimes(3)
  expect(client.save).toHaveBeenLastCalledWith(expect.objectContaining({baseVersion:'4',editorRevision:'doc:5'}),expect.any(AbortSignal))
  expect(document.querySelector('[data-save-phase]')).toHaveAttribute('data-save-phase','saved')
  expect(statuses.at(-1)).toMatchObject({dirty:false,phase:'saved'})
  expect(statuses.at(-1)?.agentConflicts).toBeUndefined()
 })
 it('looks at the person\'s own cells after a save the server merged with the agent\'s, not at the merged file',async()=>{
  realtimeCapabilities=true;entries.touched=['Data!B2']
  mock.journal.mockResolvedValueOnce({persist:vi.fn(),confirm:vi.fn(),archiveConflict:vi.fn(async(draft:NativeDraft)=>({draft,overlap:[],actions:['compare','copy']})),discardRecovered:vi.fn(),recovery:vi.fn().mockResolvedValue([]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn()})
  await mount('xlsx',undefined,'chat-1','1')
  const canonical=Buffer.from([80,75,3,4,99]),hash='sha256:'+createHash('sha256').update(canonical).digest('hex')
  client.save.mockImplementation(async(request:NativeSaveRequest)=>{
   const {bytes: _bytes,attemptId,...scope}=request
   return {kind:'merged',submitted:{attempt_id:attemptId,base_version:'3',editor_revision:request.editorRevision,content_hash:request.contentHash},
    receipt:{...scope,baseVersion:'4',version:'4',unchanged:true,contentHash:hash,candidateHash:hash,durability:'node',phase:'committed',issuedBy:'crewship'},
    head_content_hash:hash,bytes:canonical.toString('base64'),overlap:[{sheet:'Data',a1:'C1:C2'}],agent_ranges:[{sheet:'Data',a1:'C1:C2'}],head_ranges:[]}
  })
  entries.read.mockResolvedValue({found:[{sheet:'Data',row:2,col:2,kind:'number',type:'1.5'},{sheet:'Data',row:2,col:3,kind:'number',type:'9.5'}],more:false,sheets:false})
  revision='2'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  const receive=client.events.mock.calls[0][1]
  for(const committed_version of ['3','4','4']){act(()=>receive('sheet_agent_presence_snapshot',{operations:[],committed_version}));await settle(1500)}
  expect(client.save).toHaveBeenCalledOnce()
  expect(entries.read).toHaveBeenCalledExactlyOnceWith(Uint8Array.of(80,75,3,4,2),['Data!B2'])
  expect(screen.getByText('B2 was saved as text, not as a number. Type 1.5 instead.'),'and nothing of C2, where the agent\'s value was kept').toBeVisible()
 })
 it('closing a realtime Sheet (or leaving its chat) inside the autosave wait saves at once and closes only once confirmed',async()=>{
  realtimeCapabilities=true
  leaveRef={current:null}
  await mount('xlsx',undefined,'chat-1','1')
  let answer!:(value:unknown)=>void
  client.save.mockImplementationOnce((request:NativeSaveRequest)=>new Promise(resolve=>{
   const {bytes: _bytes,attemptId: _attempt,...scope}=request
   answer=()=>resolve({...scope,version:'4',candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'})
  }))
  revision='2'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  await settle(500)
  expect(client.save).not.toHaveBeenCalled()
  let outcome:NativeLeaveOutcome|undefined
  void leaveRef.current!().then(result=>{outcome=result})
  await settle(500)
  // Long before the 10 s autosave: the save is on its way, and leaving waits for it.
  expect(client.save).toHaveBeenCalledOnce()
  expect(client.save.mock.calls[0][0]).toMatchObject({baseVersion:'3',editorRevision:'doc:2'})
  expect(outcome).toBeUndefined()
  answer(undefined)
  await settle(500)
  expect(outcome).toEqual({state:'left'})
  expect(sent).toContainEqual(expect.objectContaining({type:'gridcraft:save-ack',version:'4'}))
 })
 it('a Sheet nobody shares takes no typing right after it agreed to leave, says so, and can be looked at again when it stays',async()=>{
  leaveRef={current:null}
  await mount()
  client.leaseAction.mockImplementation(async(action:string)=>{const now=action==='acquire'?owned:vacant;client.lease.mockResolvedValue(now);return now})
  fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle()
  const frame=document.querySelector('iframe')!;expect(frame.hasAttribute('inert')).toBe(false)
  let outcome:NativeLeaveOutcome|undefined
  void leaveRef.current!().then(result=>{outcome=result})
  await settle(500)
  expect(outcome).toEqual({state:'released'})
  expect(frame.isConnected).toBe(true);expect(frame.hasAttribute('inert'),'another document may still hold the leaving').toBe(true)
  const chat=vi.fn();document.addEventListener('keydown',chat)
  try{frame.parentElement!.focus();fireEvent.keyDown(frame.parentElement!,{key:'x'})}finally{document.removeEventListener('keydown',chat)}
  expect(chat).not.toHaveBeenCalled()
  await settle(2_500)
  expect(document.querySelector('iframe')!.hasAttribute('inert')).toBe(false)
  expect(screen.getByText(/What you typed was not entered/)).toBeInTheDocument()
  // Editing starts anew from here, as before.
  fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle()
  expect(client.leaseAction.mock.calls.filter(c=>c[0]==='acquire')).toHaveLength(2)
  expect(document.querySelector('iframe')!.hasAttribute('inert')).toBe(false)
 })
 it.each(['leaving','Stop editing'])('a Sheet on its own page says that typing is paused as soon as a save locks it (%s), and that a key was not entered',async how=>{
  leaveRef={current:null}
  await mount()
  client.leaseAction.mockImplementation(async(action:string)=>{const now=action==='acquire'?owned:vacant;client.lease.mockResolvedValue(now);return now})
  fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle()
  const {NativeSaveError}=await import('@/lib/mooring/single-editor-save')
  let refuseSave!:()=>void;client.save.mockImplementation(()=>new Promise((_,reject)=>{refuseSave=()=>reject(new NativeSaveError('too_many_ranges'))}))
  const PAUSED='Saving changes. Typing is paused.',frame=document.querySelector('iframe')!,at=frame.parentElement!
  revision='2';act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  expect(screen.queryByText(PAUSED)).toBeNull()
  if(how==='leaving')act(()=>{void leaveRef!.current!()});else fireEvent.click(screen.getByRole('button',{name:'Stop editing'}))
  for(let i=0;i<20&&!frame.hasAttribute('inert');i++)await settle(10)
  expect(frame.hasAttribute('inert')).toBe(true);expect(screen.getByText(PAUSED)).toBeInTheDocument()
  await settle(5_000);expect(screen.getByText(PAUSED)).toBeInTheDocument()
  const {wasRefused}=await import('../document-handover'),key=new KeyboardEvent('keydown',{key:'x',bubbles:true,cancelable:true})
  at.focus();fireEvent(at,key);expect(wasRefused(key)).toBe(true);expect(key.defaultPrevented).toBe(true)
  await act(async()=>refuseSave());await settle(500)
  expect(screen.queryByText(PAUSED)).toBeNull();expect(screen.getByText(/What you typed was not entered/)).toBeInTheDocument()
 })
 it.each(['given back','not given back: the server failed'])('Stop editing goes on saying it after the save, until the edit access is %s',async how=>{
  await mount()
  client.save.mockImplementation(async(request:NativeSaveRequest)=>{const {bytes: _bytes,attemptId: _attempt,...scope}=request;return {...scope,version:'4',candidateHash:request.contentHash,durability:'node',phase:'committed',issuedBy:'crewship'}})
  let release!:()=>void;const held=new Promise<void>(resolve=>{release=resolve})
  client.leaseAction.mockImplementation(async(action:string)=>{if(action==='release'){await held;if(how!=='given back')throw Error('lease_transport')}const now=action==='acquire'?owned:vacant;client.lease.mockResolvedValue(now);return now})
  fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle()
  const PAUSED='Saving changes. Typing is paused.',at=document.querySelector('iframe')!.parentElement!
  revision='2';act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  fireEvent.click(screen.getByRole('button',{name:'Stop editing'}));await settle(1_000)
  expect(client.save).toHaveBeenCalledOnce();expect(client.leaseAction.mock.calls.at(-1)![0]).toBe('release')
  expect(screen.getByText(PAUSED)).toBeInTheDocument()
  at.focus();fireEvent.keyDown(at,{key:'x'})
  await act(async()=>release());await settle(1_000)
  expect(screen.queryByText(PAUSED)).toBeNull();expect(screen.getByText(/What you typed was not entered/)).toBeInTheDocument()
 })
 it('closing a realtime Sheet whose change cannot be saved now stays open and says so, for the person to decide',async()=>{
  realtimeCapabilities=true
  leaveRef={current:null}
  await mount('xlsx',undefined,'chat-1','1')
  const {NativeSaveError}=await import('@/lib/mooring/single-editor-save')
  client.save.mockRejectedValue(new NativeSaveError('too_many_ranges'))
  revision='2'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  let outcome:NativeLeaveOutcome|undefined
  void leaveRef.current!().then(result=>{outcome=result})
  await settle(1000)
  expect(client.save).toHaveBeenCalledOnce()
  expect(outcome).toMatchObject({state:'unsaved'})
  expect(sent.filter(m=>m.type==='gridcraft:set-access').at(-1)).toMatchObject({readOnly:false})
 })
 it('keeps a slow Undo adoption open for the next edit and save',async()=>{
  realtimeCapabilities=true
  adoptDelay=12_000
  await mount('xlsx',undefined,'chat-1','1')
  client.undo.mockResolvedValue(Response.json({version:'4',restored:1,skipped:0},{status:201}))
  const canonical=Buffer.from([80,75,3,4,99])
  const hash='sha256:'+createHash('sha256').update(canonical).digest('hex')
  client.save.mockImplementationOnce(async(request:NativeSaveRequest)=>{
   const {bytes: _bytes,attemptId,...scope}=request
   return {kind:'merged',submitted:{attempt_id:attemptId,base_version:'3',editor_revision:request.editorRevision,content_hash:request.contentHash},
    receipt:{...scope,baseVersion:'4',version:'4',unchanged:true,contentHash:hash,candidateHash:hash,durability:'node',phase:'committed',issuedBy:'crewship'},
    head_content_hash:hash,bytes:canonical.toString('base64'),overlap:[],agent_ranges:[],head_ranges:[{sheet:'Data',a1:'B8'}]}
  })
  const frame=document.querySelector('iframe')
  const undo=await requestSheetUndo('diagnostic-page','agent-operation')
  expect(undo).toBeInstanceOf(Response)
  const {version}=await (undo as Response).json()
  act(()=>publishAgentVersion({pageId:'diagnostic-page',version}))
  await settle(13_000)
  expect(wires[0].close).not.toHaveBeenCalled()
  expect(document.querySelector('[data-save-phase]')).toHaveAttribute('data-save-phase','saved')
  expect(document.querySelector('iframe')).toBe(frame)

  client.save.mockImplementationOnce(async(request:NativeSaveRequest)=>{
   const {bytes: _bytes,attemptId: _attempt,...scope}=request
   return {...scope,version:'5',candidateHash:request.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'}
  })
  revision='5'
  act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  await settle(11_000)
  expect(client.save).toHaveBeenLastCalledWith(expect.objectContaining({baseVersion:'4',editorRevision:'doc:5'}),expect.any(AbortSignal))
  expect(sent).toContainEqual(expect.objectContaining({type:'gridcraft:save-ack',version:'5',revision:'5'}))
  expect(document.querySelector('[data-save-phase]')).toHaveAttribute('data-save-phase','saved')
 })
 it.each(['too_large','head_range_conflict'] as const)('keeps the live revision available after an overlapping merge refusal and failed Compare (%s)',async code=>{
  realtimeCapabilities=true
  adoptRefusal=code
  const ranges=[{sheet:'Stock',a1:'B2'}]
  const persist=vi.fn(),readRecovery=vi.fn(),confirm=vi.fn()
  const archiveConflict=vi.fn(async({bytes:_submitted,...draft}:NativeDraft)=>({draft,overlap:ranges,actions:['compare','copy'] as const,source:{id:'submitted',snapshot:'s'},workbookHash:'submitted'}))
  mock.journal.mockResolvedValueOnce({persist,confirm,archiveConflict,readRecovery,discardRecovered:vi.fn(),recoveryIndex:vi.fn().mockResolvedValue([]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn()})
  await mount('xlsx',undefined,'chat-1','1')
  const bytes=new Uint8Array(code==='too_large'?80*1024*1024:5)
  bytes.set([80,75,3,4,99])
  const hash='sha256:'+createHash('sha256').update(bytes).digest('hex')
  client.save.mockImplementation(async(request:NativeSaveRequest)=>{
   const {bytes:_submitted,attemptId,...scope}=request
   return {kind:'merged',submitted:{attempt_id:attemptId,base_version:'3',editor_revision:request.editorRevision,content_hash:request.contentHash},
    receipt:{...scope,baseVersion:'4',version:'4',unchanged:true,contentHash:hash,candidateHash:hash,durability:'node',phase:'committed',issuedBy:'crewship'},
    head_content_hash:hash,bytes,overlap:ranges,agent_ranges:ranges,head_ranges:ranges}
  })
  const edit=(next:string)=>{revision=next;act(()=>wires[0].onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))}
  edit('2')
  act(()=>publishAgentVersion({pageId:'diagnostic-page',version:'4'}))
  await settle(1500)
  expect(archiveConflict).toHaveBeenCalledWith(expect.objectContaining({editorRevision:'doc:2'}),ranges,expect.any(Number))
  expect(persist).toHaveBeenLastCalledWith(expect.objectContaining({editorRevision:'doc:3'}),false,expect.any(Number))
  if(code==='too_large')expect(screen.getByRole('button',{name:'Load the latest version'})).toBeEnabled()
  edit('4')
  await settle(2500)
  expect(persist).toHaveBeenLastCalledWith(expect.objectContaining({editorRevision:'doc:4'}),false,expect.any(Number))
  cellValues.fail=true
  fireEvent.click(screen.getByRole('button',{name:'Compare'}))
  await settle()
  expect(screen.getByRole('region',{name:'Compare changes'})).toHaveTextContent('The values could not be read here.')
  fireEvent.click(screen.getByRole('button',{name:'Decide later'}))
  expect(readRecovery).not.toHaveBeenCalled()
  const create=URL.createObjectURL,revoke=URL.revokeObjectURL
  const download=vi.fn((_blob:Blob)=>'blob:live')
  URL.createObjectURL=download;URL.revokeObjectURL=vi.fn()
  vi.spyOn(HTMLAnchorElement.prototype,'click').mockImplementation(()=>{})
  try{
   edit('5')
   fireEvent.click(screen.getByRole('button',{name:'Download my changes'}))
   await settle()
   const reader=new FileReader()
   const contents=new Promise<ArrayBuffer>(resolve=>{reader.onload=()=>resolve(reader.result as ArrayBuffer)})
   reader.readAsArrayBuffer(download.mock.calls[0][0])
   expect(new Uint8Array(await contents)).toEqual(Uint8Array.of(80,75,3,4,5))
  }finally{URL.createObjectURL=create;URL.revokeObjectURL=revoke}
  edit('6')
  fireEvent.click(screen.getByRole('button',{name:'Load the latest version'}))
  await settle(1500)
  expect(persist).toHaveBeenLastCalledWith(expect.objectContaining({editorRevision:'doc:6',bytes:Uint8Array.of(80,75,3,4,6)}),true,expect.any(Number))
  expect(client.save).toHaveBeenCalledOnce()
  expect(confirm).not.toHaveBeenCalled()
  expect(sent.filter(m=>m.type==='gridcraft:open')).toHaveLength(2)
 },30_000)
 it.each(['head_range_conflict','too_large','stale_base'] as const)('protects edits made during merge after an editor refusal (%s)',async code=>{
  realtimeCapabilities=true
  adoptRefusal=code
  const persist=vi.fn()
  const confirm=vi.fn()
  mock.journal.mockResolvedValueOnce({persist,confirm,discardRecovered:vi.fn(),recovery:vi.fn().mockResolvedValue([]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn()})
  await mount('xlsx',undefined,'chat-1','1')
  const canonical=Buffer.from([80,75,3,4,99])
  const hash='sha256:'+createHash('sha256').update(canonical).digest('hex')
  client.save.mockImplementation(async(request:NativeSaveRequest)=>{
   const {bytes: _bytes,attemptId,...scope}=request
   return {kind:'merged',submitted:{attempt_id:attemptId,base_version:'3',editor_revision:request.editorRevision,content_hash:request.contentHash},
    receipt:{...scope,baseVersion:'4',version:'4',unchanged:true,contentHash:hash,candidateHash:hash,durability:'node',phase:'committed',issuedBy:'crewship'},
    head_content_hash:hash,bytes:canonical.toString('base64'),overlap:[],agent_ranges:[],head_ranges:[{sheet:'Data',a1:'C2'}]}
  })
  act(()=>publishAgentVersion({pageId:'diagnostic-page',version:'4'}))
  await settle(1500)
  expect(sent.find(message=>message.type==='gridcraft:adopt-merged')).toMatchObject({agentRanges:[],headRanges:[{sheet:'Data',a1:'C2'}]})
  expect(persist).toHaveBeenLastCalledWith(expect.objectContaining({editorRevision:'doc:3',bytes:Uint8Array.of(80,75,3,4,3)}),false,expect.any(Number))
  expect(confirm).not.toHaveBeenCalled()
  expect(screen.getByRole('alert')).toHaveTextContent(code==='head_range_conflict'?'The same cell changed elsewhere. Your edit is still here.':'The server saved a merged version. Load the latest version to see it and keep your local changes for comparison.')
  expect(screen.getByRole('button',{name:'Load the latest version'})).toBeEnabled()
  expect(screen.getByRole('button',{name:'Download my changes'})).toBeEnabled()
  expect(document.querySelector('[data-save-phase]')).toHaveAttribute('data-save-phase','draft')
 })
 it('names dropped workbook parts and shows one general warning before editing',async()=>{
  opened.warnings=['import_notice','vba_dropped','slicer_dropped','unknown_warning'].map(code=>({code,count:1}))
  await mount('xlsm')
  fireEvent.click(screen.getByRole('button',{name:'Edit'}))
  const dialog=screen.getByRole('alertdialog',{name:'Before you edit this workbook'})
  expect(dialog).toHaveTextContent('Macros (VBA) could not be loaded. Saving here leaves them out.')
  expect(dialog).toHaveTextContent('Slicers could not be loaded. Saving here leaves them out.')
  expect(dialog.textContent?.match(/Some parts of this workbook may be missing when you save it here/g)).toHaveLength(1)
  expect(dialog).not.toHaveTextContent(/import_notice|vba_dropped|slicer_dropped|unknown_warning/)
 })
 it('asks before the first edit what saving here would change, and takes over only when the person says so',async()=>{
  opened.warnings=[{code:'vba_preserved',count:1},{code:'unsupported_function_held',count:12}];await mount('xlsm')
  fireEvent.click(screen.getByRole('button',{name:'Edit'}))
  const dialog=screen.getByRole('alertdialog',{name:'Before you edit this workbook'})
  expect(dialog).toHaveTextContent('Macros (VBA) are kept exactly as they are. They never run here.')
  expect(dialog).toHaveTextContent('12 cells use Excel functions this editor does not calculate. They keep the value Excel calculated.')
  expect(dialog).toHaveTextContent('Percentages, dates and amounts save only in cells that already have that format')
  expect(vi.mocked(localStorage.setItem).mock.calls.some(([key])=>key.startsWith('crewship:sheet-saves-cells:'))).toBe(false)
  expect(dialog).toHaveTextContent('The file as it was uploaded stays as version 1')
  expect(client.leaseAction).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole('button',{name:'Keep reading'}))
  expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument();expect(client.leaseAction).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole('button',{name:'Edit'}))
  fireEvent.click(screen.getByRole('button',{name:'Edit anyway'}))
  await settle()
  expect(client.leaseAction.mock.calls.some(call=>call[0]==='acquire')).toBe(true)
 })
 it('names the array formulas before the first edit, also when nothing else is to be said',async()=>{
  arrays.found={cells:['Data!A6'],count:1};await mount()
  fireEvent.click(screen.getByRole('button',{name:'Edit'}))
  expect(screen.getByRole('alertdialog',{name:'Before you edit this workbook'})).toHaveTextContent("Data!A6 holds an array formula. A change that alters its result can't be saved here yet.")
  expect(client.leaseAction).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole('button',{name:'Edit anyway'}))
  await settle()
  expect(client.leaseAction.mock.calls.some(call=>call[0]==='acquire')).toBe(true)
 })
 it('waits for the look at the array formulas when Edit comes first, but not for long',async()=>{
  arrays.found={cells:['Data!A6'],count:1}
  let finish!:()=>void
  arrays.wait=new Promise(resolve=>{finish=resolve})
  await mount()
  fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle(300)
  expect(client.leaseAction).not.toHaveBeenCalled()
  finish();await settle(100)
  expect(screen.getByRole('alertdialog',{name:'Before you edit this workbook'})).toHaveTextContent('Data!A6')
  cleanup();sent=[]
  arrays.wait=new Promise(()=>{})
  await mount()
  fireEvent.click(screen.getByRole('button',{name:'Edit'}));await settle(3000)
  expect(client.leaseAction.mock.calls.some(call=>call[0]==='acquire')).toBe(true)
 })
 it('takes over at once when the workbook holds nothing the editor would change',async()=>{
  await mount()
  fireEvent.click(screen.getByRole('button',{name:'Edit'}))
  await settle()
  expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  expect(client.leaseAction).toHaveBeenCalled()
 })
 it('lists what the editor keeps as it is while reading',async()=>{
  opened.warnings=[{code:'external_links',count:2}];await mount()
  await moreItem('What this editor keeps')
  expect(screen.getByRole('dialog',{name:'What this editor keeps as it is in this workbook'})).toHaveTextContent('Links to other workbooks are kept, but their values are not updated here.')
 })
 it('downloads the original file, version 1, and names the format of an .xlsm',async()=>{
  const objectURL={create:URL.createObjectURL,revoke:URL.revokeObjectURL},click=Object.getOwnPropertyDescriptor(HTMLAnchorElement.prototype,'click')
  URL.createObjectURL=()=>'blob:diagnostic';URL.revokeObjectURL=()=>{};Object.defineProperty(HTMLAnchorElement.prototype,'click',{configurable:true,value(){}})
  try{
   await mount('xlsm')
   await openMore()
   expect(screen.getByRole('menuitem',{name:/^Download as \.xlsm/})).toBeInTheDocument()
   fireEvent.click(screen.getByRole('menuitem',{name:/^Download the original/}))
   await settle()
   expect(client.exportXlsx).toHaveBeenCalledWith(expect.any(AbortSignal),'1')
   expect(screen.getByText('Downloaded the original file (version 1) as .xlsm.')).toBeInTheDocument()
  }finally{URL.createObjectURL=objectURL.create;URL.revokeObjectURL=objectURL.revoke;if(click)Object.defineProperty(HTMLAnchorElement.prototype,'click',click);else delete (HTMLAnchorElement.prototype as {click?:unknown}).click}
 })
})

describe('workbook file helpers',()=>{
 it('recognises only a gridcraft xlsx or xlsm document and keeps its name with the right extension',()=>{
  const base={version:'1',bytes:workbook,enginePin:'a',editorBundle:'b',editorURL:'u',quota:{usedBytes:'1',limitBytes:'2',warning:false,retention:'keep-all'}}
  expect(workbookFile({...base,applicationId:'gridcraft',format:'xlsm',fileName:'Q3 plan.xlsm'} as never)).toEqual({format:'xlsm',fileName:'Q3 plan.xlsm'})
  expect(workbookFile({...base,applicationId:'gridcraft',format:'xlsx',fileName:'Q3 plan'} as never)).toEqual({format:'xlsx',fileName:'Q3 plan.xlsx'})
  expect(workbookFile({...base,applicationId:'gridcraft',format:'xlsx',fileName:'../x/y.xlsx'} as never)).toEqual({format:'xlsx',fileName:'Workbook.xlsx'})
  // A chat file whose stored document names no file: the editor shows the attachment's own name, never "Workbook".
  expect(workbookFile({...base,applicationId:'gridcraft',format:'xlsx'} as never,'sales-2026.xlsx')).toEqual({format:'xlsx',fileName:'sales-2026.xlsx'})
  expect(workbookFile({...base,applicationId:'gridcraft',format:'xlsx',fileName:'Plan.xlsx'} as never,'sales-2026.xlsx')).toEqual({format:'xlsx',fileName:'Plan.xlsx'})
  expect(workbookFile({...base,applicationId:'gridcraft'} as never)).toBeNull()
  expect(workbookFile({...base,applicationId:'wordcraft',format:'xlsx'} as never)).toBeNull()
 })
 it('gives a workbook file one open step by its compressed size',()=>{
  expect(nativeOpenBudget(3_580_000,'file')).toEqual({stepMs:44_000,totalMs:74_000})
  expect(nativeOpenBudget(60*1024*1024,'file').stepMs).toBe(180_000)
 })
 it('names the parts a save would drop in words, an unknown one by its code',()=>{
  expect(fidelityPartsText([{code:'charts',count:2},{code:'pivot_tables',count:1},{code:'vba_project',count:1}])).toBe('2 charts, 1 pivot table, the macros (VBA)')
  expect(fidelityPartsText([{code:'comments',count:1},{code:'slicer_caches',count:3}])).toBe('1 comment, 3 × slicer_caches')
  expect(fidelityPartsText([{code:'pivot_formats',count:4},{code:'pivot_formats',count:1}])).toBe('4 pivot table formats, 1 pivot table format')
  expect(fidelityPartsText([{code:'vba_project',count:1},{code:'vba_signature',count:1}])).toBe('the macros (VBA), the digital signature of the macros')
 })
 it('warns of possible loss without showing unknown codes',()=>{
  for(const code of ['import_notice','unknown_warning'])expect(sheetWarningText(code,1)).toBe('Some parts of this workbook may be missing when you save it here.')
  expect(sheetWarningText('encrypted_part_dropped',1)).toBe('1 encrypted part cannot be kept. Saving here leaves it out.')
 })
})

describe('saving a workbook file',()=>{
 it('suggests only supported browser languages for sorting',()=>{
  expect(['cs-CZ','sk-SK','en-GB','de-DE',''].map(browserSortLanguage)).toEqual(['cs','sk','en','',''])
 })
 // The server refused the row change, and the editor is asked to turn writable again. That takes a while,
 // and the server does not answer a question about the lease meanwhile.
 it.each([['lasts',60000,false],['ran out meanwhile',5900,true]] as const)('a refused row change: when the lease %s, the Sheet ends as it should',async(_name,left,locked)=>{
  entries.touched=[];opened.calculated=true;realtimeCapabilities=true
  lineHandler=async(_gen,_signal,request)=>request
   ?Response.json({error:'changed'},{status:409})
   :Response.json({version:'3',sheets:['Data'],actions:{insert_rows:{available:true}}})
  await editing()
  fireEvent.click(screen.getByRole('button',{name:'Rows & columns'}));await settle()
  fireEvent.change(screen.getByLabelText('Before row'),{target:{value:'2'}})
  const access=()=>sent.filter(m=>m.type==='gridcraft:set-access').map(m=>m.readOnly)
  const before=access().length
  client.lease.mockImplementation(()=>access().length>before+1?new Promise(()=>{}):Promise.resolve({...owned,expires_at:new Date(Date.now()+left).toISOString()}))
  unlockDelay=6000
  fireEvent.click(screen.getByRole('button',{name:'Save and insert'}));await settle(1000)
  expect(access().slice(before),'locked for the change, then asked to unlock').toEqual([true,false])
  await settle(5300)
  expect(access().at(-1)).toBe(locked)
 })
 it.each(['lease','chat','lost response' ,'newer head','bad hash','protected','refused save','open failed','undo','unsaved cell','delete','sort','large output','later cell'])('personal line action with %s',async scenario=>{
  entries.touched=[];opened.calculated=true;realtimeCapabilities=true
  let version='3'
  const bytes=scenario==='large output'?new Uint8Array(8*1024*1024+1):new Uint8Array([0x50,0x4b,3,4,8])
  const receipt={version:'4',baseVersion:'3',operationId:'lines:sha256:'+'1'.repeat(64),contentHash:'sha256:'+createHash('sha256').update(bytes).digest('hex')}
  const writes:unknown[]=[]
  lineHandler=async(_gen,_signal,request)=>{
   if(!request&&version==='4'&&scenario==='large output')return Response.json({version,sheets:[],actions:{}})
   if(!request)return Response.json({version,sheets:['Data','Other'],sortHints:{Data:{range:'A1:D20',header:true,headings:['Name','Tržby','City','Group']}},actions:{sort:{available:scenario==='sort'},insert_rows:{available:scenario!=='protected'},delete_columns:{available:scenario==='delete'}}})
   if(typeof request!=='string'){
    writes.push(request)
    if(request.action==='undo'){
     version='5'
     const snapshot=await client.read()
     client.read.mockResolvedValue({...snapshot,version,bytes:workbook})
     return Response.json({...receipt,baseVersion:'4',version,contentHash:'sha256:'+createHash('sha256').update(workbook).digest('hex')})
    }
    version='4'
    rejectActionOpen=scenario==='open failed'
    const snapshot=await client.read()
    client.read.mockResolvedValue({...snapshot,version:scenario==='newer head'?'5':'4',bytes:scenario==='bad hash'?workbook:bytes})
    if(scenario==='lost response')throw Error('offline')
   }
   return Response.json(receipt)
  }
  if(['lease','unsaved cell','later cell'].includes(scenario))await editing()
  else await mount('xlsx',undefined,'chat-1','1')
  const initialFrames=wires.length
  const previous=document.querySelector('iframe')!
  let overlap=false
  if(scenario==='large output'){
   const container=previous.parentElement!
   const append=container.append.bind(container)
   vi.spyOn(container,'append').mockImplementation((...nodes)=>{
    overlap=previous.isConnected
    append(...nodes)
   })
  }
  const button=screen.queryByRole('button',{name:'Rows & columns'})
  if(scenario==='protected'){expect(button).toBeNull();return}
  fireEvent.click(button!);await settle()
  if(scenario==='sort'){
   const change=(name:string,value:string)=>fireEvent.change(screen.getByLabelText(name),{target:{value}})
   change('Action','sort')
   expect(screen.getByLabelText('List range')).toHaveValue('A1:D20')
   expect(screen.getByLabelText('First row')).toHaveValue('yes')
   expect(screen.getByLabelText('Language of the data')).toHaveValue('en')
   expect(screen.getByRole('option',{name:'B – Tržby'})).toBeInTheDocument()
   expect(writes).toHaveLength(0)
   change('Sheet','Other')
   expect(screen.getByLabelText('List range')).toHaveValue('')
   expect(screen.getByLabelText('First row')).toHaveValue('')
   change('Sheet','Data')
   change('List range','a2:d20')
   expect(screen.getByLabelText('First row')).toHaveValue('')
   change('List range','a1:d20')
   change('First row','')
   change('Sort by column','B')
   const submit=screen.getByText('Save and sort')
   expect(submit).toBeDisabled()
   change('First row','yes')
   change('Language of the data','cs')
   change('Order','desc')
   fireEvent.click(screen.getByText('Add column'))
   change('Then by column','B')
   expect(submit).toBeDisabled()
   change('Then by column','E')
   expect(submit).toBeDisabled()
   change('Then by column','C')
   expect(screen.getByText(/Sort A2:D20/)).toBeVisible()
   fireEvent.click(submit);await settle(2000)
   expect(writes).toHaveLength(1)
   expect(writes[0]).toMatchObject({baseVersion:'3',action:'sort',sheet:'Data',range:'A1:D20',header:true,language:'cs',by:[{column:'B',order:'desc'},{column:'C',order:'asc'}]})
   expect(screen.getByText(/Saved. The Sheet reopened/)).toBeVisible()
   return
  }
  if(scenario==='delete'){
   fireEvent.change(screen.getByLabelText('Action'),{target:{value:'delete_columns'}})
   fireEvent.change(screen.getByLabelText('Delete columns'),{target:{value:'B:C'}})
   fireEvent.click(screen.getByText('Review deletion'));await settle()
   expect(writes).toHaveLength(0)
   fireEvent.click(screen.getByText('Confirm deletion'));await settle(2000)
   expect(writes[0]).toMatchObject({action:'delete_columns',range:'B:C'})
   return
  }
  if(scenario==='unsaved cell'){
   entries.touched=["'Data'!B2"];revision='2'
   act(()=>wires.at(-1)!.onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
  }
  fireEvent.change(screen.getByLabelText('Before row'),{target:{value:'2'}})
  if(scenario==='refused save')refuse=[{code:'outside_edit_scope',count:1}]
  fireEvent.click(screen.getByRole('button',{name:'Save and insert'}));await settle(2000)
  if(scenario==='unsaved cell'){expect(client.save).toHaveBeenCalledOnce();expect(writes).toHaveLength(0);return}
  if(scenario==='refused save'){expect(writes).toHaveLength(0);return}
  expect(writes,document.body.textContent??'').toHaveLength(1)
  expect(writes[0]).toMatchObject({baseVersion:'3',action:'insert_rows',sheet:'Data',range:'2',count:1})
  if(scenario==='bad hash'||scenario==='newer head'||scenario==='open failed'){
   expect(document.querySelector('iframe')).not.toBeNull()
   expect(screen.getByText('Refresh view')).toBeVisible()
   expect(sent.filter(m=>m.type==='gridcraft:set-access').at(-1)?.readOnly).toBe(true)
   return
  }
  expect(wires).toHaveLength(initialFrames+1)
  if(scenario==='large output')expect(overlap).toBe(false)
  expect(sent.filter(m=>m.type==='gridcraft:set-access').at(-1)?.readOnly).toBe(false)
  expect(screen.getByText(/Saved. The Sheet reopened/)).toBeVisible()
  if(scenario==='large output'){
   expect(screen.queryByText('Rows & columns')).toBeNull()
   fireEvent.click(screen.getByText('Undo last Sheet change'));await settle(2000)
   expect(writes[1]).toMatchObject({baseVersion:'4',action:'undo',undoOf:receipt.operationId})
   expect(screen.getByText('Change undone.')).toBeVisible()
  }
  if(scenario==='undo'){
   fireEvent.click(screen.getByText('Rows & columns'));await settle()
   fireEvent.click(screen.getByText('Undo last row or column change'));await settle(2000)
   expect(writes[1]).toMatchObject({baseVersion:'4',action:'undo',undoOf:receipt.operationId})
   expect(screen.getByText('Change undone.')).toBeVisible()
  }
  if(scenario==='later cell'){
   entries.touched=["'Data'!B3"];revision='2'
   act(()=>wires.at(-1)!.onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}}))
   await settle(12000)
   expect(client.save.mock.calls.at(-1)?.[0]).toMatchObject({baseVersion:'4'})
  }
 })
 async function editing(){
  await mount()
  client.leaseAction.mockImplementation(async(action:string)=>{if(action==='acquire')client.lease.mockResolvedValue(owned);return owned})
  client.save.mockImplementation(async(r:Record<string,unknown>)=>({...r,bytes:undefined,version:(BigInt(r.baseVersion as string)+1n).toString(),candidateHash:r.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'}))
  fireEvent.click(screen.getByRole('button',{name:'Edit'}))
  await settle()
  expect(sent.some(m=>m.type==='gridcraft:set-access'&&m.readOnly===false),'the editor was made writable').toBe(true)
 }
 const change=async()=>{revision=String(Number(revision)+1);await act(async()=>{wires.at(-1)!.onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}})})}
 // While editing is paused the dialog alone is announced; the bar is an alert again once the person went back.
 const pausedBar=()=>{
  const bar=document.querySelector<HTMLElement>('[data-craft-banner="fidelity-loss"],[data-craft-banner="formula-result"]')!
  expect(screen.queryByRole('alert')).toBeNull()
  expect(bar).not.toHaveTextContent(/Ctrl\+Z|Saving is tried again/)
  return bar
 }
 const goBack=()=>{
  const bar=pausedBar()
  fireEvent.click(screen.getByRole('button',{name:'Go back and undo'}))
  expect(screen.getByRole('alert')).toBe(bar)
  expect(bar).toHaveTextContent('Saving is tried again after your next change.')
  return bar
 }
 it('says once in this browser what a Sheet saves when there is nothing else to ask',async()=>{
  const seen=new Map<string,string>()
  vi.mocked(localStorage.getItem).mockImplementation(key=>seen.get(key)??null)
  vi.mocked(localStorage.setItem).mockImplementation((key,value)=>{seen.set(key,String(value))})
  try{
   await editing()
   const note=screen.getByRole('note'),more=within(note).getByRole('button',{name:'Learn more'})
   expect(note.textContent).toBe('Write decimals as 1.5 and dates as 2026-12-23. Learn moreGot it')
   expect(more).toHaveAttribute('aria-expanded','false')
   fireEvent.click(more)
   expect(more).toHaveAttribute('aria-expanded','true')
   for(const text of ['1,500 is read as 1500, and 5.6.2026 as May 6.','You can save text, numbers and formulas. Percentages, dates and amounts save only in cells that already have that format.',"New formatting and changes to rows, columns or sheets can't be saved yet."])expect(within(note).getByText(text)).toBeVisible()
   fireEvent.click(more)
   expect(note).not.toHaveTextContent('1,500')
   const read=()=>[...seen.keys()].some(key=>key.startsWith('crewship:sheet-saves-cells:'))
   expect(read(),'shown is not read').toBe(false)
   cleanup();sent=[];client.lease.mockResolvedValue(vacant)
   await editing()
   expect(screen.getByRole('note'),'so it is shown again').toBeInTheDocument()
   fireEvent.click(screen.getByRole('button',{name:'Got it'}))
   expect(screen.queryByRole('note')).toBeNull()
   expect(read()).toBe(true)
   cleanup();sent=[];client.lease.mockResolvedValue(vacant)
   await editing()
   expect(screen.queryByRole('note'),'not at every Edit').toBeNull()
  }finally{vi.mocked(localStorage.getItem).mockReset().mockReturnValue(null);vi.mocked(localStorage.setItem).mockReset()}
 })
 it('reports an unsaved structural edit to the chat instead of a pending save',async()=>{
  realtimeCapabilities=true
  const statuses:Array<{phase?:string;dirty:boolean}>=[]
  client=makeClient('xlsx');mock.client.mockReturnValue(client)
  client.open.mockResolvedValue({sessionId:'diagnostic-session',applicationId:'gridcraft',realtime:{canWrite:true,generation:'1'}})
  client.lease.mockResolvedValue({realtime_sheet:true,can_edit:true,can_write:true,holder:null,generation:'1'})
  render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled realtimeChatId="chat-1" agentName="Riley" onStatus={status=>statuses.push(status)}/>)
  await settle()
  refuse=[{code:'package_edit',count:1}]
  await change();await settle(11000)
  expect(screen.getByRole('alert')).toHaveTextContent('The agent can only see the last saved workbook')
  expect(statuses.at(-1)).toMatchObject({phase:'draft',dirty:true})
  expect(client.save).not.toHaveBeenCalled()
 })
 it('allows the session-end retry to persist the same frozen workbook locally',async()=>{
  await editing()
  await change()
  const journal=await mock.journal.mock.results.at(-1)!.value as {persist:ReturnType<typeof vi.fn>}
  journal.persist.mockRejectedValue(Error('storage busy'))
  try{
   const first=suspendOtherDocumentDrafts(null).catch(error=>error)
   await settle(2_000)
   expect(await first).toBeInstanceOf(PendingSheetDraftCapture)
   expect(document.querySelector('iframe')).not.toBeNull()
   expect(client.save).not.toHaveBeenCalled()

   journal.persist.mockResolvedValue(undefined)
   const second=suspendOtherDocumentDrafts(null)
   await settle(2_000)
   await second
   expect(journal.persist).toHaveBeenLastCalledWith(expect.objectContaining({format:'xlsx',editorRevision:'doc:2'}),true,expect.any(Number))
   expect(client.save).not.toHaveBeenCalled()
  }finally{
   journal.persist.mockResolvedValue(undefined)
   await suspendOtherDocumentDrafts('diagnostic-human')
  }
 })
 // Concurrent editing: the agent saves while the person has unsaved work in the open Sheet.
 it('adds the agent version to unsaved work, keeps the person\'s cells, names them, and saves on top of the agent',async()=>{
  await editing()
  await change()
  const HEAD='sha256:'+'c'.repeat(64)
  network.mockImplementation(async(input:RequestInfo|URL)=>String(input).includes('/craft/document/operations?')
   ?new Response(JSON.stringify({from:'3',to:'4',head:'4',head_content_hash:HEAD,replayable:true,versions:[{version:'4',base_version:'3',actor_kind:'agent',actor_name:'Morgan',operation_id:'op-1',engine_pin:'a'.repeat(64),calculate:'saved',replayable:true,ops:[{command:'edit.clearContents',params:{range:"'L'!B8:B577"}}],digest:null}]}),{status:200})
   :new Response(null,{status:404}))
  executed={document:'doc',revision:String(Number(revision)+1),applied:1,conflicts:[{sheet:'L',cell:'B9',agent:'',kept:'LN-0042'}]}
  await act(async()=>{publishAgentVersion({pageId:'diagnostic-page',version:'4'})})
  await settle(1000)
  const replay=sent.find(m=>m.type==='gridcraft:execute')
  expect(replay,'the agent log was replayed in the editor').toMatchObject({keep:'human',label:'Morgan: change',commands:JSON.stringify([{command:'edit.clearContents',params:{range:"'L'!B8:B577"}}])})
  expect(screen.getByTestId('agent-rebase-note')).toHaveTextContent("Morgan's change (version 4) is in your Sheet")
  expect(screen.getByTestId('agent-rebase-note')).toHaveTextContent("'L'!B9: kept “LN-0042”, Morgan wanted “”")
  await settle(12000)
  expect(client.save,'saved on top of the agent version').toHaveBeenCalled()
  expect(client.save.mock.calls.at(-1)![0]).toMatchObject({baseVersion:'4'})
  expect(screen.queryByText(/Reload the page/)).toBeNull()
 })
 it('waits 10 seconds after the last change, then saves the editor file as the workbook format',async()=>{
  await editing()
  await change();await settle(6000)
  await change();await settle(9000)
  expect(client.save,'no save while the person keeps typing, nor within 10 s of the last change').not.toHaveBeenCalled()
  await settle(2000)
  expect(client.save).toHaveBeenCalledTimes(1)
  expect(client.save.mock.calls[0][0]).toMatchObject({format:'xlsx',baseVersion:'3',editorRevision:'doc:3'})
  expect(sent.some(m=>m.type==='gridcraft:save-ack'&&m.version==='4'),'the editor hears which version it became').toBe(true)
 })
 it('says after a save, once, what it stored as text, until read or typed again',async()=>{
  const notice=()=>document.querySelector('[data-craft-banner="sheet-entries"] > div')
  const one=(row:number)=>({found:[{sheet:'Data',row,col:2,kind:'number',type:'1.5'}],more:false,sheets:false})
  await editing()
  entries.touched=['Data!B2'];entries.read.mockResolvedValue(one(2))
  const store=client.save.getMockImplementation()!;let confirm=()=>{}
  client.save.mockImplementationOnce(request=>new Promise(resolve=>{confirm=()=>resolve(store(request))}))
  await change();await settle(11_000)
  expect(client.save).toHaveBeenCalledTimes(1)
  expect(entries.read,'nothing is said of a save that is not confirmed').not.toHaveBeenCalled()
  confirm();await settle()
  expect(notice()).toHaveTextContent('B2 was saved as text, not as a number. Type 1.5 instead.')
  expect(notice()!.parentElement).toHaveAttribute('role','status')
  expect(client.save.mock.calls.at(-1)![0],'the save itself is as it was').toMatchObject({touched:['Data!B2']})
  entries.touched=['Data!B7'];entries.read.mockResolvedValue(one(7))
  await change();await settle(11_000)
  expect(document.querySelectorAll('[data-craft-banner="sheet-entries"] > div')).toHaveLength(1)
  expect(notice()).toHaveTextContent('B7 and B2 were saved as text')
  entries.touched=['Data!B2'];entries.read.mockResolvedValue(null)
  await change();await settle(11_000)
  expect(notice()).toHaveTextContent('B7 was saved as text')
  fireEvent.click(within(notice() as HTMLElement).getByRole('button',{name:'Got it'}))
  expect(notice()).toBeNull()
 })
 it('questions a date once, is quiet about the correction, and after Got it about dates but not about text',async()=>{
  const notice=()=>document.querySelector('[data-craft-banner="sheet-entries"] > div')
  const date=(row:number,back=false)=>({found:[{sheet:'Data',row,col:3,kind:'swapped',...(back?{shown:'5 June 2026',other:'6 May 2026',type:'2026-05-06'}:{shown:'6 May 2026',other:'5 June 2026',type:'2026-06-05'})}],more:false,sheets:false})
  const save=async(cell:string,found:unknown)=>{entries.touched=[`Data!${cell}`];entries.read.mockResolvedValue(found);await change();await settle(11_000)}
  await editing()
  await save('C4',date(4))
  expect(notice()).toHaveTextContent('C4 was saved as 6 May 2026. If you meant 5 June 2026, type 2026-06-05.')
  await save('C4',date(4,true))
  expect(notice(),'the advice was followed').toBeNull()
  await save('C5',date(5))
  expect(notice()).toHaveTextContent('C5 was saved as 6 May 2026.')
  fireEvent.click(within(notice() as HTMLElement).getByRole('button',{name:'Got it'}))
  expect(document.activeElement).toBe(document.querySelector('iframe'))
  await save('C6',date(6))
  expect(notice()).toBeNull()
  await save('B6',{found:[{sheet:'Data',row:6,col:2,kind:'number',type:'1.5'}],more:false,sheets:false})
  expect(notice()).toHaveTextContent('B6 was saved as text')
  entries.touched=undefined
  await change();await settle(11_000)
  expect(notice(),'nothing is claimed of cells the editor could not name').toBeNull()
 })
 it('shows the notice of a change saved by Stop editing, also when the look at it ends later',async()=>{
  const notice=()=>document.querySelector('[data-craft-banner="sheet-entries"] > div')
  await editing()
  let answer=(_:unknown)=>{}
  entries.touched=['Data!B2'];entries.read.mockImplementation(()=>new Promise(resolve=>{answer=resolve}))
  await change()
  fireEvent.click(screen.getByRole('button',{name:'Stop editing'}));await settle(3000)
  expect(client.leaseAction.mock.calls.some(c=>c[0]==='release')).toBe(true)
  expect(entries.read).toHaveBeenCalledTimes(1)
  answer({found:[{sheet:'Data',row:2,col:2,kind:'number',type:'1.5'}],more:false,sheets:false});await settle()
  expect(screen.getByRole('button',{name:'Edit'})).toBeVisible()
  expect(notice()).toHaveTextContent('B2 was saved as text, not as a number. Type 1.5 instead.')
 })
 it('saves on while the look at the cells takes its time or fails, and does not look when the cells are not known',async()=>{
  await editing()
  entries.touched=['Data!B2'];entries.read.mockImplementationOnce(()=>new Promise(()=>{}))
  await change();await settle(11_000)
  expect(client.save).toHaveBeenCalledTimes(1)
  expect(document.querySelector('[data-save-phase]')).toHaveAttribute('data-save-phase','saved')
  entries.touched=undefined
  await change();await settle(11_000)
  expect(client.save).toHaveBeenCalledTimes(2)
  expect(entries.read).toHaveBeenCalledTimes(1)
 })
 it('says which parts a save here would drop, keeps the changes unsaved, and asks again only for a newer revision',async()=>{
  await editing()
  refuse=[{code:'charts',count:2},{code:'pivot_tables',count:1}]
  await change();await settle(11000)
  const bar=goBack()
  expect(bar).toHaveTextContent('Saving here would drop parts of this workbook (2 charts, 1 pivot table). Your changes stay in the editor.')
  expect(bar).not.toHaveTextContent('Q3')
  expect(client.save).not.toHaveBeenCalled()
  expect(document.querySelector('[data-save-phase]')).toHaveTextContent('Unsaved draft')
  const asked=()=>sent.filter(m=>m.type==='gridcraft:save-request').length
  const once=asked()
  await settle(30000)
  expect(asked(),'the same revision is not asked again').toBe(once)
  refuse=null
  await change();await settle(11000)
  // A newer revision: once for the copy in this browser, once for the save.
  expect(asked()).toBe(once+2)
  expect(client.save).toHaveBeenCalledTimes(1)
  expect(screen.queryByText(/Saving here would drop parts/)).toBeNull()
 })
 it('a broken browser storage: sends nothing, says Not saved and why, asks before leaving, and saves by itself once it works again',async()=>{
  const sentence='This browser can\'t keep your changes. Keep this page open.'
  await editing()
  const journal=await mock.journal.mock.results.at(-1)!.value as {persist:ReturnType<typeof vi.fn>}
  journal.persist.mockRejectedValue(Object.assign(new Error('refused'),{name:'AbortError'}))
  await change();await settle(1500)
  const banner=()=>document.querySelector('[data-craft-banner="not-kept"]'),state=()=>document.querySelector('[data-slot=craft-status-text]')
  const said=()=>{expect(banner()).toHaveTextContent(sentence);expect(state()).toHaveTextContent(/^Not saved$/)}
  said()
  // Neither typing on nor the save that cannot go out takes it away in between.
  await change();said()
  await settle(500);said()
  await settle(11000);said()
  await settle(60000);said()
  expect(client.save).not.toHaveBeenCalled()
  const leave=new Event('beforeunload',{cancelable:true});window.dispatchEvent(leave)
  expect(leave.defaultPrevented,'the browser asks before the page is left').toBe(true)
  journal.persist.mockResolvedValue(undefined)
  await settle(61000)
  expect(client.save).toHaveBeenCalledTimes(1)
  expect(banner()).toBeNull()
  expect(state()).toHaveTextContent(/^Editing/)
 })
 it('a full browser storage: saves on the server without a copy, and says there is none until that is confirmed',async()=>{
  await editing()
  const journal=await mock.journal.mock.results.at(-1)!.value as {persist:ReturnType<typeof vi.fn>}
  journal.persist.mockRejectedValue(Object.assign(new Error('refused'),{name:'QuotaExceededError'}))
  await change();await settle(2000)
  const state=()=>document.querySelector('[data-slot=craft-status-text]')
  expect(state()).toHaveTextContent(/^Editing.* · no copy in this browser$/)
  expect(document.querySelector('[data-craft-banner="not-kept"]'),'no line that comes and goes with every save').toBeNull()
  expect(client.save).not.toHaveBeenCalled()
  await settle(9000)
  expect(client.save).toHaveBeenCalledTimes(1)
  expect(state()).toHaveTextContent(/^Editing · saved/)
  expect(state()).not.toHaveTextContent('no copy')
 })
 it.each([['before the save',0],['with a save without a copy on its way',10_100]])('without room for a copy handing over is refused and can be done again once there is (%s)',async(_,typedBefore)=>{
  await editing()
  const journal=await mock.journal.mock.results.at(-1)!.value as {persist:ReturnType<typeof vi.fn>}
  journal.persist.mockRejectedValue(Object.assign(new Error('refused'),{name:'QuotaExceededError'}))
  if(typedBefore){const store=client.save.getMockImplementation()!;client.save.mockImplementationOnce(async(...args)=>{await new Promise(resolve=>setTimeout(resolve,2000));return store(...args)})}
  await change();if(typedBefore)await settle(typedBefore)
  expect(client.save).toHaveBeenCalledTimes(typedBefore?1:0)
  await act(async()=>client.events.mock.calls[0][1]('lease',{...owned,handoff_requested_by:[{actor_id:'user:other',request_id:'request',display_name:'Jana',kind:'human'}]}))
  const handOver=()=>screen.getByRole('button',{name:/^(Hand over to Jana|Pass editing to Jana)$/}),handed=()=>client.leaseAction.mock.calls.filter(call=>call[0]==='handoff').length
  fireEvent.click(handOver());await settle(4000)
  expect(handed()).toBe(0)
  expect(document.querySelector('iframe'),'the person can go on').not.toHaveAttribute('inert')
  expect(handOver()).toBeEnabled()
  journal.persist.mockResolvedValue(undefined)
  fireEvent.click(handOver());await settle(4000)
  expect(handed()).toBe(1)
  expect(client.save,'the work is saved once').toHaveBeenCalledTimes(1)
 })
 it('a conflict without a copy in this browser: loading the latest version is not offered, it would lose the work',async()=>{
  await editing()
  const journal=await mock.journal.mock.results.at(-1)!.value as {persist:ReturnType<typeof vi.fn>}
  journal.persist.mockRejectedValue(Object.assign(new Error('refused'),{name:'QuotaExceededError'}))
  client.save.mockRejectedValue(new NativeSaveError('conflict'))
  await change();await settle(11000)
  const banner=()=>document.querySelector('[data-craft-banner="not-kept"]')
  expect(document.querySelector('[data-slot=craft-status-text]')).toHaveTextContent(/^Not saved$/)
  expect(banner()).toHaveTextContent('This browser has no room to keep your changes. Keep this page open and free some space.')
  expect(screen.getByRole('button',{name:'Download my changes'})).toBeEnabled()
  expect(screen.queryByRole('button',{name:'Load the latest version'})).toBeNull()
  const leave=new Event('beforeunload',{cancelable:true});window.dispatchEvent(leave)
  expect(leave.defaultPrevented,'the browser asks before the page is left').toBe(true)
  // Space again: the copy is made without a further change, and the button is back.
  journal.persist.mockResolvedValue(undefined)
  await settle(61000)
  expect(screen.getByRole('button',{name:'Load the latest version'})).toBeEnabled();expect(banner()).toBeNull()
  expect(client.save).toHaveBeenCalledTimes(1)
 })
 it('after a refusal says truthfully where the changes are, and asks before the page is left or reloaded',async()=>{
  // The editor gave no file, so nothing reached the draft journal: only the open editor holds the change.
  await editing()
  refuse=[{code:'pivot_formats',count:583}]
  await change();await settle(11000)
  const bar=pausedBar()
  expect(bar).toHaveTextContent('Saving here would drop parts of this workbook (583 pivot table formats). Your changes stay in the editor.')
  expect(bar).toHaveTextContent(/leaving or reloading this page loses them/)
  expect(bar).not.toHaveTextContent(/kept in this browser/)
  const leave=new Event('beforeunload',{cancelable:true});window.dispatchEvent(leave)
  expect(leave.defaultPrevented,'the browser asks before the page is left').toBe(true)
  expect(goBack()).toHaveTextContent(/leaving or reloading this page loses them/)
 })
 it('keeps the file of a refused save in this browser as an incomplete copy to download, never on the server',async()=>{
  // The refusal carries the file as it would be written.
  await editing()
  refuse=[{code:'pivot_formats',count:583}];refuseFile=true
  await change();await settle(11000)
  const journal=await mock.journal.mock.results.at(-1)!.value as {persist:ReturnType<typeof vi.fn>}
  const kept=journal.persist.mock.calls.map(([d])=>d as {lossy?:unknown;format?:string;bytes:Uint8Array}).filter(d=>d.lossy)
  expect(kept).toHaveLength(1)
  expect(kept[0]).toMatchObject({format:'xlsx',lossy:[{code:'pivot_formats',count:583}]})
  expect(Array.from(kept[0].bytes)).toEqual([0x50,0x4b,9,9])
  expect(client.save).not.toHaveBeenCalled()
  const bar=goBack()
  expect(bar).toHaveTextContent('Nothing was saved on the server. This browser keeps a copy of the file without those parts, to download only.')
  const leave=new Event('beforeunload',{cancelable:true});window.dispatchEvent(leave)
  expect(leave.defaultPrevented,'the editor still holds more than the incomplete copy').toBe(true)
 })
 it('loads only the requested recovery and drops a late download after the Sheet closes',async()=>{
  const draft={applicationId:'gridcraft',enginePin:'pin',baseVersion:'3',generation:'1',sessionId:'old',editorRevision:'doc:5',format:'xlsx' as const}
  const entries=['first','second'].map(id=>({draft,actions:['compare','copy'],source:{id,snapshot:id},workbookHash:id}))
  let finish!:()=>void
  const readRecovery=vi.fn(()=>new Promise<NativeDraft>(resolve=>{finish=()=>resolve({...draft,bytes:new Uint8Array([80,75,1])})}))
  const click=vi.spyOn(HTMLAnchorElement.prototype,'click').mockImplementation(()=>{})
  const create=URL.createObjectURL
  URL.createObjectURL=vi.fn(()=>'blob:workbook')
  try{
   mock.journal.mockResolvedValue({persist:vi.fn(),confirm:vi.fn(),discardRecovered:vi.fn(),recoveryIndex:vi.fn().mockResolvedValue(entries),readRecovery,onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn(),eraseOwnRow:vi.fn()})
   await editing()
   expect(readRecovery).not.toHaveBeenCalled()
   fireEvent.click(screen.getAllByRole('button',{name:'Keep a copy'})[1])
   expect(readRecovery).toHaveBeenCalledExactlyOnceWith(entries[1])
   cleanup()
   finish()
   await settle()
   expect(click).not.toHaveBeenCalled()
   expect(URL.createObjectURL).not.toHaveBeenCalled()
  }finally{URL.createObjectURL=create}
 })
 describe('with typed input still going into the Sheet',()=>{
  const input=async(typed:string,settled:string)=>act(async()=>{wires.at(-1)!.onmessage?.({data:{type:'gridcraft:input',document:'doc',typed,settled}})})
  const leaves=()=>{const leave=new Event('beforeunload',{cancelable:true});window.dispatchEvent(leave);return !leave.defaultPrevented}
  const persisted=async()=>((await mock.journal.mock.results.at(-1)!.value) as {persist:ReturnType<typeof vi.fn>}).persist.mock.calls.map(([d])=>d as NativeDraft)
  it('is unsaved from the first key and saved only once all of it is on the server',async()=>{
   countsTyped=true;await editing()
   expect(leaves()).toBe(true)
   typedWaits=true;await input('1','0')
   expect(leaves(),'the first key already counts').toBe(false)
   await change();await settle(1000)
   const rows=await persisted()
   expect(rows.length).toBeGreaterThan(0)
   expect(rows.at(-1)).toMatchObject({incomplete:true,format:'xlsx'})
   await settle(12_000)
   expect(client.save).not.toHaveBeenCalled()
   expect(leaves()).toBe(false)
   await change();typedWaits=false
   await act(async()=>{for(const give of heldSaves.splice(0))give()})
   await input('9','9');await settle(12_000)
   expect(client.save).toHaveBeenCalled()
   expect(leaves()).toBe(true)
  })
  it('is copied to this browser when the page is hidden, with no timer left to wait for',async()=>{
   countsTyped=true;await editing()
   typedWaits=true;await input('1','0');await change()
   const before=sent.filter(m=>m.type==='gridcraft:copy-request').length
   const state=vi.spyOn(document,'visibilityState','get').mockReturnValue('hidden')
   try{
    document.dispatchEvent(new Event('visibilitychange'))
    expect(sent.filter(m=>m.type==='gridcraft:copy-request')).toHaveLength(before+1)
   }finally{state.mockRestore()}
  })
  it('ends its session when the page closes with a change that is kept in this browser and not saved yet',async()=>{
   countsTyped=true;await editing()
   const endOnExit=vi.fn(()=>true),releaseOnExit=vi.fn(()=>true);Object.assign(client,{endOnExit,releaseOnExit})
   await change();await settle(2_000)
   expect((await persisted()).length).toBeGreaterThan(0)
   expect(client.save).not.toHaveBeenCalled()
   act(()=>{window.dispatchEvent(Object.assign(new Event('pagehide'),{persisted:false}))})
   expect(endOnExit).toHaveBeenCalledOnce()
   expect(releaseOnExit).not.toHaveBeenCalled()
  })
  const unwritten=async(text:string)=>act(async()=>{wires.at(-1)!.onmessage?.({data:{type:'gridcraft:unwritten',document:'doc',text}})})
  it('gives back typed text that a lock kept out of the Sheet, until it is copied',async()=>{
   const writeText=vi.fn().mockResolvedValue(undefined);Object.defineProperty(navigator,'clipboard',{configurable:true,value:{writeText}})
   try{
    countsTyped=true;await editing();await unwritten('88\n99')
    expect(screen.getByText(/The last text you typed is not in the Sheet/)).toBeInTheDocument()
    await settle(20_000)
    await act(async()=>{fireEvent.click(screen.getByRole('button',{name:'Copy text'}))})
    expect(writeText).toHaveBeenCalledExactlyOnceWith('88\n99')
    expect(screen.queryByRole('button',{name:'Copy text'})).toBeNull()
   }finally{Reflect.deleteProperty(navigator,'clipboard')}
  })
  it('keeps text that comes while the earlier one is being copied',async()=>{
   const done:Array<()=>void>=[],writeText=vi.fn((_text:string)=>new Promise<void>(resolve=>{done.push(resolve)}));Object.defineProperty(navigator,'clipboard',{configurable:true,value:{writeText}})
   try{
    countsTyped=true;await editing();await unwritten('first')
    fireEvent.click(screen.getByRole('button',{name:'Copy text'}))
    await unwritten('second')
    await act(async()=>{done[0]()})
    fireEvent.click(screen.getByRole('button',{name:'Copy text'}))
    expect(writeText.mock.calls.at(-1)![0]).toContain('second')
    await act(async()=>{done[1]()})
    expect(screen.queryByRole('button',{name:'Copy text'})).toBeNull()
   }finally{Reflect.deleteProperty(navigator,'clipboard')}
  })
  it('keeps no more than it can hold, and says that some is missing',async()=>{
   countsTyped=true;await editing()
   for(let i=0;i<4;i++)await unwritten('x'.repeat(60*1024))
   expect(screen.queryByText(/too much to keep/)).toBeNull()
   await unwritten('y'.repeat(60*1024))
   expect(screen.getByText(/too much to keep all of it/)).toBeInTheDocument()
   expect(screen.getByRole('button',{name:'Copy text'})).toBeInTheDocument()
   // What it gives back is exactly what it could keep, in the order it was typed.
   const writeText=vi.fn().mockResolvedValue(undefined);Object.defineProperty(navigator,'clipboard',{configurable:true,value:{writeText}})
   try{
    await act(async()=>{fireEvent.click(screen.getByRole('button',{name:'Copy text'}))})
    expect(writeText).toHaveBeenCalledOnce();const copied=writeText.mock.calls[0][0] as string
    expect(copied.length).toBeLessThanOrEqual(256*1024)
    expect(copied.replace(/\s/g,'').replace(/x/g,'')).toBe('');expect(copied.match(/x/g)).toHaveLength(4*60*1024)
   }finally{Reflect.deleteProperty(navigator,'clipboard')}
  })
  it('forgets that text when the session ends',async()=>{
   countsTyped=true;await editing();await unwritten('secret')
   expect(screen.getByRole('button',{name:'Copy text'})).toBeInTheDocument()
   try{
    await act(async()=>{void suspendOtherDocumentDrafts(null).catch(()=>{})});await settle(2_000)
    expect(screen.queryByRole('button',{name:'Copy text'})).toBeNull()
   }finally{await suspendOtherDocumentDrafts('diagnostic-human')}
  })
  it('an editor that does not count input is asked for nothing new',async()=>{
   await editing();await change();await settle(12_000)
   expect(sent.map(m=>m.type).filter(type=>type==='gridcraft:follow-input'||type==='gridcraft:copy-request')).toEqual([])
   expect(client.save).toHaveBeenCalled()
  })
 })
 it.each([
  ['nobody knows what it lacks',{},/^Copy from \d{1,2}:\d{2}:\d{2}.* · version 3Some of your latest changes may be missing, also ones typed before that time\. The last word or value may be only partly there\. To restore this copy, stop editing first\.$/],
  ['something was typed after it',{proven:false},/^Incomplete copy from \d{1,2}:\d{2}:\d{2}.* · version 3Some of your latest changes may be missing from this copy, also ones typed before that time\. The last word or value may be only partly there\. To restore this copy, stop editing first\.$/],
  ['it held everything typed by then',{proven:true},/^Local draft from \d{1,2}:\d{2}:\d{2}.* · version 3Later typing may be missing\. The last word or value may be only partly there\. To restore this copy, stop editing first\.$/],
 ])('says when a copy was made and what is not in it before it is put back, when %s',async(_name,proof,text)=>{
  const draft={applicationId:'gridcraft',enginePin:'pin',baseVersion:'3',generation:'1',sessionId:'old',editorRevision:'doc:5',format:'xlsx' as const,bytes:new Uint8Array([0x50,0x4b,1])}
  mock.journal.mockResolvedValue({persist:vi.fn(),confirm:vi.fn(),discardRecovered:vi.fn(),recovery:vi.fn().mockResolvedValue([{draft,actions:['compare','copy'],savedAt:Date.now()-60_000,...proof}]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn(),eraseOwnRow:vi.fn()})
  await editing();await settle(12_000)
  const row=screen.getByText(/^(Incomplete copy|Local draft|Copy) from .* · version 3/)
  expect(row.textContent).toMatch(text)
  expect(client.save,'never saved by itself').not.toHaveBeenCalled()
 })
 it('says that a kept copy may lack the latest changes before it is put back',async()=>{
  const draft={applicationId:'gridcraft',enginePin:'pin',baseVersion:'3',generation:'1',sessionId:'old',editorRevision:'doc:5',format:'xlsx' as const,bytes:new Uint8Array([0x50,0x4b,1]),incomplete:true as const}
  mock.journal.mockResolvedValue({persist:vi.fn(),confirm:vi.fn(),discardRecovered:vi.fn(),recovery:vi.fn().mockResolvedValue([{draft,actions:['compare','copy']}]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn(),eraseOwnRow:vi.fn()})
  await editing();await settle(12_000)
  expect(screen.getByText(/^Incomplete copy from your last session · version 3/)).toHaveTextContent('Some of your latest changes may be missing from this copy, also ones typed before that time.')
  expect(client.save,'never saved by itself').not.toHaveBeenCalled()
 })
 it('offers an incomplete copy kept from a refused save only for download, and names what it lacks',async()=>{
  const draft={applicationId:'gridcraft',enginePin:'pin',baseVersion:'3',generation:'1',sessionId:'old',editorRevision:'doc:5',format:'xlsx' as const,bytes:new Uint8Array([0x50,0x4b,1]),lossy:[{code:'pivot_formats',count:583},{code:'charts',count:2}]}
  mock.journal.mockResolvedValue({persist:vi.fn(),confirm:vi.fn(),discardRecovered:vi.fn(),recovery:vi.fn().mockResolvedValue([{draft,actions:['download']}]),onRetire:vi.fn(()=>()=>{}),close:vi.fn(),revokeRead:vi.fn(),eraseOwnRow:vi.fn()})
  // The journal, and so its recoveries, opens when this tab takes over editing.
  await editing()
  const row=screen.getByRole('group',{name:'Unsaved changes, incomplete file'})
  expect(row).toHaveTextContent('Unsaved changes on version 3, not saved: this copy lacks 583 pivot table formats, 2 charts')
  expect(row).toHaveTextContent('The stored version keeps every part.')
  expect(within(row).getAllByRole('button').map(b=>b.textContent)).toEqual(['Download incomplete copy'])
 })
 // A dependent formula turned into #VALUE! (or an empty value): the engine refuses to write that result yet.
 const FORMULA_RESULT={code:'formula_cache_type',count:1,part:'worksheet',element:'formula_cache',check:'cache_kind_compatible'}
 it('says in plain words that a formula result it cannot write kept the change unsaved, and saves the next change that it can',async()=>{
  await editing()
  refuse=[FORMULA_RESULT]
  await change();await settle(11000)
  expect(pausedBar()).toHaveTextContent('Not saved: a formula result changed to an error')
  const banner=goBack()
  expect(banner).toHaveTextContent("Not saved: a formula result changed to an error (such as #VALUE! or #N/A) or to an empty value, and this editor can't save that yet.")
  expect(banner).toHaveTextContent('Your changes are only in this editor, not on the server and not in this browser: leaving or reloading this page loses them.')
  expect(banner).toHaveTextContent('To save again, undo the change or enter a value the formula can use. First copy any values you typed after the change')
  expect(banner).not.toHaveTextContent(/formula_cache_type|would drop parts/)
  expect(screen.getByText('Not saved'),'the bar never says saved while the change is refused').toBeInTheDocument()
  expect(screen.queryByText(/^Editing · saved/)).toBeNull()
  expect(client.save).not.toHaveBeenCalled()
  const leave=new Event('beforeunload',{cancelable:true});window.dispatchEvent(leave)
  expect(leave.defaultPrevented,'the browser asks before the page is left').toBe(true)
  // Undo (a newer revision the engine can write): the session is not stuck and saves it.
  refuse=null
  await change();await settle(11000)
  expect(client.save).toHaveBeenCalledTimes(1)
  expect(screen.queryByText(/Not saved: a formula result/)).toBeNull()
  expect(screen.queryByText('Not saved')).toBeNull()
 })
 // The first refusal pauses editing until the person decides.
 const PAUSED={name:"Your last changes can't be saved"}
 const ARRAY_PART={code:'package_edit',count:1,part:'worksheet',element:'formula',check:'unsupported_attributes'}
 const inert=()=>document.querySelector('iframe')!.hasAttribute('inert')
 const released=()=>client.leaseAction.mock.calls.some(call=>call[0]==='release')
 it('pauses editing after a refused save and saves once the person went back and undid the change',async()=>{
  arrays.found={cells:['Data!A6'],count:1}
  await mount()
  client.leaseAction.mockImplementation(async(action:string)=>{if(action==='acquire')client.lease.mockResolvedValue(owned);return owned})
  client.save.mockImplementation(async(r:Record<string,unknown>)=>({...r,bytes:undefined,version:(BigInt(r.baseVersion as string)+1n).toString(),candidateHash:r.contentHash,durability:'node',issuedBy:'crewship',phase:'committed'}))
  fireEvent.click(screen.getByRole('button',{name:'Edit'}))
  fireEvent.click(screen.getByRole('button',{name:'Edit anyway'}));await settle()
  expect(inert()).toBe(false)
  refuse=[ARRAY_PART]
  await change();await settle(11000)
  expect(screen.getByRole('alertdialog',PAUSED)).toHaveTextContent('Data!A6 holds an array formula.')
  expect(inert(),'no more input reaches the editor').toBe(true)
  // One message at a time for a screen reader, and no advice that needs the paused editor.
  const banner=screen.getByText(/^Not saved\. Data!A6 holds an array formula/).closest('[data-craft-banner]')
  expect(banner).not.toHaveAttribute('role')
  expect(banner).not.toHaveTextContent('Saving is tried again')
  await settle(60_000)
  expect(inert(),'it stays so until the person decides').toBe(true)
  expect(released(),'and nobody else gets the lease').toBe(false)
  const leave=new Event('beforeunload',{cancelable:true});window.dispatchEvent(leave)
  expect(leave.defaultPrevented,'the browser asks before the page is left').toBe(true)

  // Undo takes later values with it: said before the person goes back, and still there while they undo.
  const undo=/First copy any values you typed after the change that can't be saved: undo removes them too\. Then click a cell and press Ctrl\+Z \(⌘Z on a Mac\)/
  expect(screen.getByRole('alertdialog',PAUSED)).toHaveTextContent(undo)
  expect(banner).not.toHaveTextContent('click a cell')
  fireEvent.click(screen.getByRole('button',{name:'Go back and undo'}))
  expect(screen.queryByRole('alertdialog')).toBeNull()
  expect(screen.getByText(/^Not saved\. Data!A6 holds an array formula/).closest('[data-craft-banner]')).toHaveTextContent(undo)
  expect(inert()).toBe(false)
  expect(screen.getByText(/^Not saved\. Data!A6 holds an array formula/).closest('[data-craft-banner]')).toHaveAttribute('role','alert')
  // One step back is not enough yet: the person is not stopped again.
  await change();await settle(11000)
  expect(screen.queryByRole('alertdialog')).toBeNull()
  expect(inert()).toBe(false)
  expect(client.save).not.toHaveBeenCalled()
  refuse=null
  await change();await settle(11000)
  expect(client.save).toHaveBeenCalledTimes(1)
  expect(screen.queryByText('Not saved')).toBeNull()
  // The next refusal is a new one.
  refuse=[{code:'package_edit',count:1}]
  await change();await settle(11000)
  expect(screen.getByRole('alertdialog',PAUSED)).toBeInTheDocument()
 })
 it('pauses again when saves are still refused two minutes after the person went back',async()=>{
  await editing()
  refuse=[{code:'package_edit',count:1,part:'workbook',element:'workbook',check:'non_cell_change'}]
  await change();await settle(11000)
  expect(screen.getByRole('alertdialog',PAUSED),'nothing about array formulas when they are not the reason').not.toHaveTextContent(/array|SORT/)
  expect(screen.getByRole('alertdialog',PAUSED)).toHaveTextContent('Only text, numbers and formulas can be saved here yet, not new formatting')
  fireEvent.click(screen.getByRole('button',{name:'Go back and undo'}))
  for(let i=0;i<5;i++){await change();await settle(20_000)}
  expect(screen.queryByRole('alertdialog'),'left alone while undoing').toBeNull()
  await settle(20_000)
  expect(screen.queryByRole('alertdialog'),'time alone does not pause it').toBeNull()
  await change();await settle(11000)
  expect(screen.getByRole('alertdialog',PAUSED)).toBeInTheDocument()
  expect(inert()).toBe(true)
  expect(released()).toBe(false)
 })
 it('discards refused changes only after a second question, and stays paused when the person declines',async()=>{
  await editing()
  refuse=[{...ARRAY_PART,element:'spill',check:'non_cell_change'}]
  await change();await settle(11000)
  expect(screen.getByRole('alertdialog',PAUSED)).toHaveTextContent('such as SORT or FILTER')
  mock.confirmStop.mockResolvedValue(false)
  fireEvent.click(screen.getByRole('button',{name:'Discard changes…'}));await settle(2000)
  expect(mock.confirmStop).toHaveBeenCalledTimes(1)
  expect(released()).toBe(false)
  expect(screen.getByRole('alertdialog',PAUSED)).toBeInTheDocument()
  expect(inert()).toBe(true)
  const reads=client.read.mock.calls.length
  mock.confirmStop.mockResolvedValue(true)
  client.leaseAction.mockImplementation(async()=>{client.lease.mockResolvedValue(vacant);return vacant})
  fireEvent.click(screen.getByRole('button',{name:'Discard changes…'}));await settle(2000)
  expect(released()).toBe(true)
  expect(client.read.mock.calls.length,'the saved version is opened again').toBeGreaterThan(reads)
  expect(screen.queryByRole('alertdialog')).toBeNull()
  expect(client.save).not.toHaveBeenCalled()
 })
 it('opens the reacquired generation after discarding a refused change',async()=>{
  await editing()
  refuse=[FORMULA_RESULT]
  await change();await settle(11000)
  mock.confirmStop.mockResolvedValue(true)
  const fresh={...owned,generation:'3'},before=adapters.length
  client.leaseAction.mockImplementationOnce(async()=>{client.lease.mockResolvedValue(fresh);return fresh})
  fireEvent.click(screen.getByRole('button',{name:'Stop editing'}))
  await settle(2000)
  expect(adapters.length).toBeGreaterThan(before)
  expect(sent.filter(m=>m.type==='gridcraft:set-access').at(-1)?.readOnly).toBe(false)
  expect(document.querySelector('iframe[inert]')).toBeNull()
  expect(client.save).not.toHaveBeenCalled()
 })
 it('reopens on confirmed discard after a lost release reply',async()=>{
  await editing()
  refuse=[FORMULA_RESULT]
  await change();await settle(11000)
  mock.confirmStop.mockResolvedValue(true)
  const opens=client.read.mock.calls.length
  client.leaseAction.mockImplementationOnce(async()=>{client.lease.mockResolvedValue(vacant);throw new TypeError('network')})
  fireEvent.click(screen.getByRole('button',{name:'Stop editing'}))
  await settle(2000)
  expect(mock.confirmStop).toHaveBeenCalledOnce()
  expect(client.leaseAction.mock.calls.filter(c=>c[0]==='release')).toHaveLength(1)
  expect(client.read.mock.calls.length).toBeGreaterThan(opens)
  expect(client.save).not.toHaveBeenCalled()
 })
 it('asks before Stop editing gives up a change the editor refused to save, and keeps editing unless the person says so',async()=>{
  await editing()
  refuse=[FORMULA_RESULT]
  await change();await settle(11000)
  mock.confirmStop.mockResolvedValue(false)
  fireEvent.click(screen.getByRole('button',{name:'Stop editing'}))
  await settle(2000)
  expect(mock.confirmStop).toHaveBeenCalledTimes(1)
  expect(client.leaseAction.mock.calls.some(c=>c[0]==='release'),'declined: the lease stays').toBe(false)
  expect(screen.getByRole('button',{name:'Stop editing'})).toBeInTheDocument()
  expect(screen.queryByText("Couldn’t confirm changes.")).toBeNull()
  expect(screen.getByText(/Not saved: a formula result/)).toBeInTheDocument()
  const opens=client.read.mock.calls.length
  mock.confirmStop.mockResolvedValue(true)
  client.leaseAction.mockImplementationOnce(async()=>{client.lease.mockResolvedValue(vacant);return vacant})
  fireEvent.click(screen.getByRole('button',{name:'Stop editing'}))
  await settle(2000)
  expect(mock.confirmStop).toHaveBeenCalledTimes(2)
  expect(client.leaseAction).toHaveBeenCalledWith('release',{generation:'1'},expect.any(AbortSignal))
  expect(client.save).not.toHaveBeenCalled()
  expect(client.read.mock.calls.length,'the editor reopens on the saved version').toBeGreaterThan(opens)
 })
 it('answers Back with unsaved work while a formula result is refused, so the chat asks before closing',async()=>{
  leaveRef={current:null}
  await editing()
  refuse=[FORMULA_RESULT]
  await change();await settle(11000)
  let outcome:NativeLeaveOutcome|undefined
  void leaveRef.current!().then(value=>{outcome=value})
  await settle(2000)
  expect(outcome,'refused by the editor, not merely unconfirmed').toEqual({state:'unsaved',reason:'save-refused'})
  expect(client.leaseAction.mock.calls.some(c=>c[0]==='release')).toBe(false)
  expect(document.querySelector('iframe'),'the editor stays open with the change').not.toBeNull()
 })
 it('saves before Stop editing without asking when nothing was refused',async()=>{
  await editing()
  await change()
  fireEvent.click(screen.getByRole('button',{name:'Stop editing'}))
  await settle(2000)
  expect(mock.confirmStop).not.toHaveBeenCalled()
  expect(client.save).toHaveBeenCalled()
  expect(client.leaseAction.mock.calls.some(c=>c[0]==='release')).toBe(true)
 })
 it('saves nothing when the workbook was taken over and left unedited',async()=>{
  await editing()
  await settle(15000)
  expect(client.save).not.toHaveBeenCalled()
 })
})

// In the panel beside the chat everything but the grid is one compact bar.
describe('a Sheet that could not be calculated',()=>{
 const versions:NativeVersionList={currentVersion:'3',truncated:false,versions:['3','2'].map(version=>({version,createdAt:`2026-01-0${version}T00:00:00Z`,author:{actorId:'human',kind:'human',displayName:'Editor'},current:version==='3',format:'xlsx'}))}
 const failure={state:'failed' as const,version:'3',canEdit:false,confirmed:false,canRetry:false,canConfirm:false,message:'Crewship cannot calculate this Sheet.'}
 const openHistory=async()=>{fireEvent.click(screen.getByRole('button',{name:'Version history (2)'}));await settle(100)}
 it('can still be restored to an earlier version, with a lease taken only for that',async()=>{
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>().mockResolvedValue({...failure,canRestore:true})
  await mount('xlsx',undefined,undefined,undefined,versions)
  client.leaseAction.mockResolvedValueOnce({...vacant,can_edit:false,holder:{actor_id:'user:diagnostic-human',display_name:'QA',kind:'human'},mine:true,generation:'7'})
  client.restore.mockResolvedValue({version:'4',durability:'node',issuedBy:'crewship',phase:'committed'})
  const first=client
  await openHistory()
  fireEvent.click(screen.getByRole('button',{name:'Restore'}));fireEvent.click(screen.getByRole('button',{name:'Restore as a new version'}));await settle()
  expect(first.leaseAction).toHaveBeenNthCalledWith(1,'acquire',{purpose:'restore'},expect.any(AbortSignal))
  expect(first.restore).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({generation:'7',baseVersion:'3',targetVersion:'2'}),expect.any(AbortSignal))
  expect(first.leaseAction).toHaveBeenNthCalledWith(2,'release',{generation:'7'},expect.any(AbortSignal))
  expect(mock.client.mock.calls.length,'the Sheet opens again').toBeGreaterThan(1)
  expect(screen.queryByRole('alert')).toBeNull()
 })
 it('says when a restore was not confirmed and gives the lease back',async()=>{
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>().mockResolvedValue({...failure,canRestore:true})
  await mount('xlsx',undefined,undefined,undefined,versions)
  client.leaseAction.mockResolvedValueOnce({...vacant,can_edit:false,holder:{actor_id:'user:diagnostic-human',display_name:'QA',kind:'human'},mine:true,generation:'7'})
  client.restore.mockRejectedValue(Error('lost'))
  await openHistory()
  fireEvent.click(screen.getByRole('button',{name:'Restore'}));fireEvent.click(screen.getByRole('button',{name:'Restore as a new version'}));await settle()
  expect(screen.getByRole('alert')).toHaveTextContent('Restoring the version was not confirmed.')
  expect(client.leaseAction).toHaveBeenLastCalledWith('release',{generation:'7'},expect.any(AbortSignal))
  expect(mock.client).toHaveBeenCalledOnce()
 })
 it('starts editing after Edit anyway once the server has prepared the file',async()=>{
  const asked={state:'incomplete' as const,version:'3',canEdit:false,confirmed:false,canRetry:false,canConfirm:true,message:'This workbook uses functions Crewship can\'t calculate.'},prepared={...asked,version:'4',canEdit:true,confirmed:true,canConfirm:false},preparing={...asked,state:'pending' as const,canConfirm:false}
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>().mockResolvedValue(asked)
  await mount()
  Object.assign(client,{decideCalculation:vi.fn(async()=>{calculation!.mockResolvedValueOnce(preparing).mockResolvedValue(prepared);return preparing})})
  fireEvent.click(screen.getByRole('button',{name:'Edit anyway'}));await settle()
  expect(client.leaseAction).not.toHaveBeenCalled()
  await settle(4000)
  expect(client.open).toHaveBeenCalledTimes(2)
  expect(client.leaseAction).toHaveBeenCalledWith('acquire',{},expect.any(AbortSignal))
 })
 it('offers no restore to somebody who may not edit it',async()=>{
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>().mockResolvedValue(failure)
  await mount('xlsx',undefined,undefined,undefined,versions);await openHistory()
  expect(screen.getByRole('button',{name:'Restore'})).toBeDisabled()
 })
})

describe('a Sheet beside the chat, with one bar above the grid',()=>{
 let bar:HTMLElement
 beforeEach(()=>{bar=document.createElement('div');bar.setAttribute('data-testid','panel-bar');document.body.append(bar)})
 afterEach(()=>bar.remove())
 // findBy* polls on real timers, and these tests run on fake ones: open, then let the clock run.
 const openMenu=async()=>{fireEvent.pointerDown(within(bar).getByRole('button',{name:'More for this Sheet'}),{button:0,ctrlKey:false});await settle(100)}
 const NOTE='Values saved in the file (not recalculated)'
 const SAVED_NOTE='The values are the ones saved in the file. They update once the Sheet is recalculated.'
 const change=async()=>{revision=String(Number(revision)+1);await act(async()=>{wires.at(-1)!.onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision,dirty:true}})})}
 // The badge and "Free" crowded the bar until it covered Expand; the note lives in the menu.
 it('keeps who edits and a menu in the bar, the saved-values note in the menu, and no explaining sentences beside the grid',async()=>{
  await mount('xlsx',bar)
  const toolbar=within(bar).getByRole('toolbar',{name:'Document editing'})
  expect(toolbar,'nobody editing needs no words').not.toHaveTextContent('Free')
  expect(within(bar).queryByText('Saved values'),'no badge in the bar').toBeNull()
  const section=screen.getByRole('region',{name:'GridCraft workbook'})
  for(const name of [/^Download/,'Publish preview','Edit'])expect(within(section).queryByRole('button',{name}),String(name)).toBeNull()
  expect(within(section).queryByText(NOTE)).toBeNull()
  await openMenu()
  const items=screen.getAllByRole('menuitem').map(i=>i.textContent)
  expect(items).toEqual(['Download .xlsx','Download original (version 1)','Version history'])
  expect(screen.getByRole('menu')).toHaveTextContent(SAVED_NOTE)
  expect(screen.getByRole('menuitem',{name:'Version history'})).toHaveAttribute('href','/artifacts/diagnostic-page')
 })
 it('opens realtime history in the chat after reopen and leaves restoration disabled until editing is ready',async()=>{
  const versions:NativeVersionList={currentVersion:'3',truncated:false,versions:[
   {version:'3',createdAt:'2026-01-03T00:00:00Z',author:{actorId:'human',kind:'human',displayName:'Editor'},current:true,format:'xlsx'},
   {version:'2',createdAt:'2026-01-02T00:00:00Z',author:{actorId:'human',kind:'human',displayName:'Editor'},current:false,format:'xlsx'},
  ]}
  for(let open=0;open<2;open++){
   const view=await mount('xlsx',bar,'chat-1',undefined,versions)
   await openMenu()
   const history=screen.getByRole('menuitem',{name:'Version history'})
   expect(history).not.toHaveAttribute('href')
   fireEvent.click(history)
   await settle(100)
   const dialog=screen.getByRole('dialog',{name:'Version history'})
   expect(within(dialog).getByText('Editing must be ready before you can restore a version.')).toBeVisible()
   expect(within(dialog).getByRole('button',{name:'Restore'})).toBeDisabled()
   expect(dialog).not.toHaveTextContent(/Take over editing|Stop editing|Hand back|Edit anyway|Keep reading/i)
   expect(client.leaseAction).not.toHaveBeenCalled()
   view.unmount()
  }
 })
 it('explains Edit in the bar in one sentence, on keyboard focus',async()=>{
  await mount('xlsx',bar)
  act(()=>within(bar).getByRole('button',{name:'Edit'}).focus())
  expect(screen.getByRole('tooltip')).toHaveTextContent('You start editing the workbook; the agent does not write to it meanwhile.')
 })
 it('explains the saved-values note in the menu in one sentence, on hover',async()=>{
  await mount('xlsx',bar)
  await openMenu()
  const note=within(screen.getByRole('menu')).getByText(SAVED_NOTE)
  fireEvent.pointerMove(note,{pointerType:'mouse'})
  await settle(400)
  expect(screen.getByRole('tooltip')).toHaveTextContent('Values come from the saved file and are recalculated after your first change.')
 })
 it('takes over from the bar, and says in the menu that a download leaves out unsaved changes',async()=>{
  await mount('xlsx',bar)
  client.leaseAction.mockImplementation(async(action:string)=>{if(action==='acquire')client.lease.mockResolvedValue(owned);return owned})
  fireEvent.click(within(bar).getByRole('button',{name:'Edit'}))
  await settle()
  expect(within(bar).getByRole('button',{name:'Stop editing'})).toBeInTheDocument()
  await change();await settle(200)
  await openMenu()
  expect(screen.getByRole('menuitem',{name:/^Download \.xlsx/})).toHaveTextContent('Last saved version, without unsaved changes')
  expect(screen.queryByText('The download is the last saved version; your unsaved changes are not in it.')).toBeNull()
 })
 it('says nothing about saved values once the editor calculated the workbook',async()=>{
  opened.calculated=true;await mount('xlsx',bar)
  await openMenu()
  expect(screen.getByRole('menu')).not.toHaveTextContent(SAVED_NOTE)
 })
 it('drops the saved-values note once the editor has calculated the whole workbook',async()=>{
  await mount('xlsx',bar)
  await act(async()=>{wires.at(-1)!.onmessage?.({data:{type:'gridcraft:changed',document:'doc',revision:'1',dirty:false,calculated:true}})})
  await settle(100)
  await openMenu()
  expect(screen.getByRole('menu')).not.toHaveTextContent(SAVED_NOTE)
 })
 // The agent changes the Sheet open beside the chat, and the person sees it there.
 it('while the agent edits, says so in the bar and opens each version the agent saves, without asking',async()=>{
  const agent={...vacant,holder:{actor_id:'agent:morgan',display_name:'Morgan',kind:'agent'},generation:'2',acquired_at:'2026-01-01T00:00:00Z',expires_at:'2099-01-01T00:00:00Z'}
  client=makeClient('xlsx');mock.client.mockReturnValue(client);client.lease.mockResolvedValue(agent)
  render(<NativeCraftEditorHost workspaceId="diagnostic-workspace" pageId="diagnostic-page" humanId="diagnostic-human" enabled toolbar={bar} historyHref="/a" />)
  await settle()
  expect(within(bar).getByRole('toolbar',{name:'Document editing'})).toHaveTextContent('Morgan is editing')
  // A name cut to "Fr…" said nothing; the bar shows who as an icon, named for every reader.
  expect(within(bar).getByTitle('Morgan is editing'),'the full name on hover').toBeInTheDocument()
  expect(within(bar).queryByRole('button',{name:'Edit'}),'nothing the person may not do').toBeNull()
  const opens=()=>sent.filter(m=>m.type==='gridcraft:open').length
  const before=opens()
  const read=await client.read.mock.results[0].value as Record<string,unknown>
  client.read.mockResolvedValue({...read,version:'4',bytes:new Uint8Array([0x50,0x4b,4,4]),contentHash:'sha256:'+'4'.repeat(64)})
  await act(async()=>{publishAgentVersion({pageId:'diagnostic-page',version:'4'})})
  await settle(1000)
  expect(opens(),'the agent version was opened').toBe(before+1)
  expect(sent.filter(m=>m.type==='gridcraft:open').at(-1)?.bytes).toBeDefined()
  expect(screen.queryByRole('alertdialog')).toBeNull()
  expect(screen.queryByText(/Reload the page/)).toBeNull()
 })
 it('offers Publish preview only when the server lets this person share',async()=>{
  await mount('xlsx',bar)
  await openMenu()
  expect(screen.getAllByRole('menuitem').length,'the menu opened').toBeGreaterThan(0)
  expect(screen.queryByRole('menuitem',{name:'Publish preview'})).toBeNull()
 })
})

describe('a Sheet calculated before anyone asked',()=>{
 const current={state:'current' as const,canEdit:true,confirmed:false,canRetry:false,canConfirm:false}
 it('opens again on the calculated version and starts editing, once',async()=>{
  realtimeCapabilities=true
  // The calculation ended between the read of version 3 and this question.
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>(async()=>{
   client.open.mockResolvedValue({sessionId:'diagnostic-session',applicationId:'gridcraft',realtime:{canWrite:true,generation:'1'}})
   client.lease.mockResolvedValue({realtime_sheet:true,can_edit:true,can_write:true,holder:null,generation:'1'})
   client.read.mockResolvedValue({...await client.read.mock.results[0].value,version:'4'})
   return {...current,version:'4'}
  })
  await mount('xlsx',document.createElement('div'),'chat-1');await settle(20000)
  expect(client.open).toHaveBeenCalledTimes(2);expect(client.read).toHaveBeenCalledTimes(2)
  expect(sent.filter(message=>message.type==='gridcraft:set-access').at(-1)).toMatchObject({readOnly:false})
 })
 it.each(['key','pointer'] as const)('outside a chat, as on a phone, does not say meanwhile that it cannot be edited, and says once it can that a key was not entered (%s)',async kind=>{
  let done=false
  const notice=()=>document.querySelector('[data-take-over-notice]')?.getAttribute('data-take-over-notice')
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>(async()=>done?{...current,version:'4'}:{state:'pending',version:'3',canEdit:false,confirmed:false,canRetry:false,canConfirm:false,message:'Calculating this Sheet. You can edit it when that is done.'})
  await mount('xlsx',undefined,undefined,undefined,undefined,{},false);await settle(500)
  expect(screen.getByText(/Calculating this Sheet/)).toBeInTheDocument()
  act(()=>(seen.at(-1) as unknown as {onEditAttempt(kind:'pointer'|'key'):void}).onEditAttempt(kind));await settle(200)
  expect(notice()).toBe('')
  done=true;client.lease.mockResolvedValue({...vacant,can_edit:true});client.read.mockResolvedValue({...await client.read.mock.results[0].value,version:'4'})
  let told=false;for(let i=0;i<200;i++){await settle(200);told||=notice()==='dropped'}
  expect(client.read.mock.calls.length,'the Sheet opened again').toBeGreaterThan(1);expect(told).toBe(kind==='key')
 })
 it('outside a chat, tells somebody who may not edit so meanwhile too, and asks nothing to be typed again',async()=>{
  let done=false
  const notice=()=>document.querySelector('[data-take-over-notice]')?.getAttribute('data-take-over-notice')
  network.mockImplementation(async()=>new Response(JSON.stringify({enabled:true,can_edit:false}),{status:200}))
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>(async()=>done?{...current,version:'4'}:{state:'pending',version:'3',canEdit:false,confirmed:false,canRetry:false,canConfirm:false,message:'Calculating this Sheet. You can edit it when that is done.'})
  await mount('xlsx',undefined,undefined,undefined,undefined,{},false);await settle(500)
  act(()=>(seen.at(-1) as unknown as {onEditAttempt(kind:'pointer'|'key'):void}).onEditAttempt('key'));await settle(200)
  expect(notice()).toBe('viewer');expect(network.mock.calls.filter(call=>String((call as unknown[])[0]).includes('/craft/availability'))).toHaveLength(1)
  // Even if the right arrives with the results: they were told, so nothing says later that the key was lost.
  done=true;client.lease.mockResolvedValue({...vacant,can_edit:true});client.read.mockResolvedValue({...await client.read.mock.results[0].value,version:'4'})
  let told=false;for(let i=0;i<200;i++){await settle(200);told||=notice()==='dropped'}
  expect(client.read.mock.calls.length,'the Sheet opened again').toBeGreaterThan(1);expect(told).toBe(false)
 })
 it('outside a chat, does not call somebody a viewer when their right could not be checked',async()=>{
  network.mockImplementation(async()=>new Response(JSON.stringify({enabled:false,can_edit:false}),{status:200}))
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>(async()=>({state:'pending',version:'3',canEdit:false,confirmed:false,canRetry:false,canConfirm:false,message:'Calculating this Sheet. You can edit it when that is done.'}))
  await mount('xlsx',undefined,undefined,undefined,undefined,{},false);await settle(500)
  act(()=>(seen.at(-1) as unknown as {onEditAttempt(kind:'pointer'|'key'):void}).onEditAttempt('pointer'));await settle(200)
  expect(network.mock.calls.some(call=>String((call as unknown[])[0]).includes('/craft/availability'))).toBe(true)
  expect(document.querySelector('[data-take-over-notice]')?.getAttribute('data-take-over-notice')).not.toBe('viewer')
 })
 it('stays open when it already shows that version',async()=>{
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>().mockResolvedValue({...current,version:'3'})
  await mount('xlsx',document.createElement('div'),'chat-1');await settle(20000)
  expect(client.open).toHaveBeenCalledOnce()
 })
 it('never opens again over somebody editing here, nor twice for one version',async()=>{
  realtimeCapabilities=true
  calculation=vi.fn<NonNullable<NativeDocumentClient['calculation']>>().mockResolvedValue({...current,version:'4'})
  await mount('xlsx',document.createElement('div'),'chat-1','1');await settle(20000)
  expect(client.open).toHaveBeenCalledOnce()
  cleanup()
  // A read that keeps answering with the older version must not go round in circles.
  await mount('xlsx',document.createElement('div'),'chat-1');await settle(20000)
  expect(client.open).toHaveBeenCalledTimes(2)
 })
})

describe('what was on its way out of the Sheet while the computer slept',()=>{
 const entry=(version:string,current=false)=>({version,createdAt:'2026-12-26T10:00:00Z',author:{kind:'human' as const,displayName:'Me'},current})
 const versions={currentVersion:'3',versions:[entry('3',true),entry('2')],truncated:false} as NativeVersionList
 const held=<T,>()=>{let release!:(value:T)=>void;const promise=new Promise<T>(resolve=>{release=resolve});return {promise,release}}
 const document=()=>({version:'3',bytes:workbook,applicationId:'gridcraft',format:'xlsx',fileName:'Plan.xlsx',size:String(workbook.length),contentHash:'sha256:'+'0'.repeat(64),enginePin:'a'.repeat(64)})
 let file:ReturnType<typeof vi.fn<()=>string>>
 beforeEach(()=>{file=vi.fn(()=>'blob:x');vi.stubGlobal('URL',Object.assign(class extends URL{},{createObjectURL:file,revokeObjectURL:()=>{}}));vi.spyOn(HTMLAnchorElement.prototype,'click').mockImplementation(()=>{})})
 // The answers about the access hang from here on; nothing but the clock tells that time passed.
 const sleep=()=>{const read=held<ReturnType<typeof document>>();client.read.mockReturnValue(read.promise);client.reauthorize.mockReturnValue(new Promise(()=>{}));vi.setSystemTime(Date.now()+10*60_000);return read}
 it('holds the .xlsx until the access is confirmed again, and gives it out once',async()=>{
  await mount();const answer=held<{blob:Blob;filename:string;version:string}>();client.exportXlsx.mockReturnValueOnce(answer.promise)
  await openMore();fireEvent.click(screen.getByRole('menuitem',{name:/^Download as/}));await settle()
  const read=sleep();await act(async()=>answer.release({blob:new Blob(['PK']),filename:'Plan.xlsx',version:'3'}))
  act(()=>{window.dispatchEvent(new Event('focus'))});await settle(2_000)
  expect(file).not.toHaveBeenCalled()
  read.release(document());await settle(1_000)
  expect(file).toHaveBeenCalledTimes(1)
 })
 it('gives no .xlsx out when nobody answers about the access',async()=>{
  await mount();const answer=held<{blob:Blob;filename:string;version:string}>();client.exportXlsx.mockReturnValueOnce(answer.promise)
  await openMore();fireEvent.click(screen.getByRole('menuitem',{name:/^Download as/}));await settle()
  sleep();await act(async()=>answer.release({blob:new Blob(['PK']),filename:'Plan.xlsx',version:'3'}))
  await settle(45_000);expect(file).not.toHaveBeenCalled()
 })
 it('asks again before it gives out the original Sheet',async()=>{
  legacySource=true;await mount()
  const bytes=held<Uint8Array>(),yes=held<boolean>(),own=Object.assign(makeClient('xlsx'),{originalWorkbook:vi.fn(()=>bytes.promise)});own.reauthorize.mockReturnValue(yes.promise)
  mock.client.mockReturnValue(own);fireEvent.click(screen.getByRole('button',{name:'Download original Sheet'}));await settle()
  expect(own.originalWorkbook).toHaveBeenCalledOnce();sleep()
  await act(async()=>bytes.release(new Uint8Array([1])));expect(file).not.toHaveBeenCalled()
  await act(async()=>yes.release(true));expect(file).toHaveBeenCalledOnce()
 })
 it('hides the version history while it asks, and brings it back as it was',async()=>{
  await mount('xlsx',undefined,undefined,undefined,versions)
  const history=screen.getByRole('region',{name:'Version history'});fireEvent.click(screen.getByRole('button',{name:/^Version history/}))
  const old=held<unknown>();Object.assign(client,{version:vi.fn(()=>old.promise)})
  fireEvent.click(screen.getByRole('button',{name:/^Compare version 2/}));expect(client).toHaveProperty('version')
  const read=sleep();await act(async()=>old.release({...document(),version:'2'}))
  expect(history).not.toBeVisible();expect(history).toHaveAttribute('inert')
  read.release(document());await settle(1_000)
  expect(history).toBeVisible();expect(history).not.toHaveAttribute('inert')
  expect(screen.getByText(/^Comparison of version 2/)).toBeInTheDocument()
 })
 it('shows no proposal and no comparison of it before the access is confirmed again',async()=>{
  const compared=held<Uint8Array>(),proposal={id:'p1',state:'open',authorName:'Agent',baseVersion:'3',summary:'private summary'}
  await mount();Object.assign(client,{proposalBytes:vi.fn(()=>compared.promise)});client.proposals.mockResolvedValue([proposal]);await settle(31_000)
  fireEvent.click(screen.getByRole('button',{name:'Compare'}));await settle()
  const read=sleep();await act(async()=>{compared.release(new Uint8Array([0x50,0x4b,9]));await hashesDone()})
  expect(screen.queryByText(/private summary/)).toBeNull();expect(screen.queryByText(/^Server version 3/)).toBeNull()
  read.release(document());await settle(1_000)
  expect(screen.getByText(/private summary/)).toBeInTheDocument();expect(screen.getByText(/^Server version 3/)).toBeInTheDocument()
 })
})
