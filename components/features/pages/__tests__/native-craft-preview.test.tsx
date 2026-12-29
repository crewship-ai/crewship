import {webcrypto} from 'node:crypto'
import {render,screen,waitFor,act,fireEvent} from '@testing-library/react'
import {afterEach,beforeEach,describe,expect,it,vi} from 'vitest'
import {NativeCraftPreview} from '../native-craft-preview'
const m=vi.hoisted(()=>({frames:true,confirmed:vi.fn(),read:vi.fn(),port:vi.fn(),privacy:vi.fn(),unregister:vi.fn(),handlers:new Map<string,Array<(event:{type:string;payload:Record<string,unknown>})=>void>>()}))
vi.mock('@/hooks/use-realtime',()=>({useRealtimeEventSafe:(type:string,cb:(event:{type:string;payload:Record<string,unknown>})=>void)=>{const React=require('react');React.useEffect(()=>{const list=m.handlers.get(type)??[];list.push(cb);m.handlers.set(type,list);return()=>{m.handlers.set(type,(m.handlers.get(type)??[]).filter(h=>h!==cb))}})}}))
const push=(type:string,payload:Record<string,unknown>)=>act(async()=>{for(const h of [...(m.handlers.get(type)??[])])h({type,payload})})
vi.mock('@/lib/mooring/native-preview-client',()=>({readNativePreview:m.read,NativePreviewError:class extends Error {status=403}}))
// The locked DOM harness disables iframe page loading. Use the same inert
// frame fixture as the native editor host tests; real isolation is browser-tested.
vi.mock('../workbook-editor-host',()=>({editorFrameSupported:()=>m.frames,createEditorFrame:(doc:Document,src:string,onLoad:()=>void)=>{
 const frame=doc.createElement('iframe');frame.setAttribute('sandbox','allow-scripts');frame.setAttribute('credentialless','');frame.setAttribute('referrerpolicy','no-referrer');frame.srcdoc='';frame.src=src;queueMicrotask(onLoad);return frame
}}))
vi.mock('@/lib/mooring/native-editor-port',()=>({createNativeEditorPort:m.port}))
vi.mock('@/lib/document-queue',()=>({registerDocumentDraftWriter:m.privacy}))
const exported=vi.hoisted(()=>vi.fn())
vi.mock('@/lib/mooring/native-export-download',()=>({downloadNativeExport:exported}))
vi.mock('../native-craft-editor-host',()=>({nativeCraftFrameURL:()=> 'about:blank'}))
vi.mock('@/lib/mooring/native-read-loss',()=>({confirmNativeRead:m.confirmed}))
const snapshot=()=>({version:'2',bytes:new Uint8Array([1,2]),applicationId:'wordcraft',enginePin:'a'.repeat(64),editorBundle:'b'.repeat(64),editorURL:'unused'})
let port:{bootstrap:ReturnType<typeof vi.fn>;setReadOnly:ReturnType<typeof vi.fn>;loaded:ReturnType<typeof vi.fn>;handleWindowMessage:ReturnType<typeof vi.fn>;close:ReturnType<typeof vi.fn>}
beforeEach(()=>{m.handlers.clear();vi.stubGlobal('crypto',webcrypto);m.read.mockReset().mockResolvedValue(snapshot());m.privacy.mockReset().mockReturnValue(m.unregister);m.port.mockReset();port={bootstrap:vi.fn().mockResolvedValue({}),setReadOnly:vi.fn().mockResolvedValue(true),loaded:vi.fn(),handleWindowMessage:vi.fn(),close:vi.fn()};m.port.mockImplementation(options=>{queueMicrotask(()=>options.onReady?.('qualified'));return port})})
afterEach(()=>{vi.useRealTimers();vi.unstubAllGlobals()})
it('says where the document opens in a browser without isolated frames',async()=>{
 m.frames=false
 try{
  render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
  expect(await screen.findByText(/open in Chrome or Edge on a computer/)).toBeInTheDocument()
  expect(screen.queryByText(/Access was not confirmed/)).toBeNull();expect(document.querySelector('iframe')).toBeNull()
 }finally{m.frames=true}
})
it('over plain http says that the document needs https',async()=>{
 vi.stubGlobal('crypto',{getRandomValues:webcrypto.getRandomValues.bind(webcrypto)})
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
 expect(await screen.findByText(/need a secure address \(https\)/)).toBeInTheDocument()
 expect(document.querySelector('iframe')).toBeNull()
})
it('bootstraps the shared pin readonly without custody or drafts',async()=>{
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>);
 await screen.findByText('Shared preview · version 2')
 expect(m.port.mock.calls[0][0].requireAccessProtocol).toBe(true)
 expect(port.bootstrap).toHaveBeenCalledWith(new Uint8Array([1,2]),expect.any(AbortSignal))
 expect(port.setReadOnly).toHaveBeenCalledWith(true,expect.any(AbortSignal))
 expect(screen.queryByRole('button')).toBeNull()
})
it('a delivered shared version confirms read of this Page, a refused one does not',async()=>{
 m.confirmed.mockClear()
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
 await screen.findByText('Shared preview · version 2')
 expect(m.confirmed).toHaveBeenCalledWith({human:'h',workspace:'w',page:'p'})
 m.confirmed.mockClear();m.read.mockRejectedValueOnce(Error('refused'))
 await push('page.access_recheck',{page_id:'p'})
 expect(m.confirmed).not.toHaveBeenCalled()
})
it('removes the frame and rejects delayed delivery after an identity change',async()=>{
 let resolve!:(value:unknown)=>void;m.read.mockReturnValueOnce(new Promise(done=>{resolve=done}))
 const mounted=render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>);
 await waitFor(()=>expect(m.read).toHaveBeenCalledOnce())
 m.read.mockRejectedValue(new Error('denied'));mounted.rerender(<NativeCraftPreview humanId="other" workspaceId="w" pageId="p"/>);
 await act(async()=>resolve(snapshot()))
 expect(document.querySelector('iframe')).toBeNull();expect(m.port).not.toHaveBeenCalled()
})
it('closes the frame on privacy retirement without retaining content',async()=>{
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>);await screen.findByText('Shared preview · version 2')
 await act(async()=>m.privacy.mock.calls[0][1]())
 expect(document.querySelector('iframe')).toBeNull();expect(port.close).toHaveBeenCalled()
 expect(screen.queryByText('Shared preview · version 2')).toBeNull()
})
it('removes the frame when periodic authority recheck refuses delivery',async()=>{
 vi.useFakeTimers()
 await act(async()=>{render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)})
 expect(screen.getByText('Shared preview · version 2')).toBeInTheDocument()
 m.read.mockRejectedValue(new Error('denied'))
 await act(async()=>vi.advanceTimersByTimeAsync(30000))
 expect(document.querySelector('iframe')).toBeNull();expect(port.close).toHaveBeenCalled()
})
it('does not retire a newer shared pin when an old frame finishes bootstrapping late',async()=>{
 let reject!:(error:Error)=>void
 const old={...port,bootstrap:vi.fn().mockReturnValue(new Promise((_done,fail)=>{reject=fail})),close:vi.fn()}
 m.port.mockImplementationOnce(options=>{queueMicrotask(()=>options.onReady?.('qualified'));return old})
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>);
 await waitFor(()=>expect(old.bootstrap).toHaveBeenCalledOnce())
 m.read.mockResolvedValue({...snapshot(),version:'3'})
 await act(async()=>window.dispatchEvent(new Event('focus')))
 await screen.findByText('Shared preview · version 3')
 expect(old.close).toHaveBeenCalled()
 await act(async()=>reject(new Error('old port closed')))
 expect(document.querySelector('iframe')).not.toBeNull()
 expect(screen.getByText('Shared preview · version 3')).toBeInTheDocument()
 expect(port.close).not.toHaveBeenCalled()
})
it('closes readable content when the authority check hangs past its deadline',async()=>{
 vi.useFakeTimers()
 await act(async()=>{render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)})
 expect(screen.getByText('Shared preview · version 2')).toBeInTheDocument()
 m.read.mockReturnValue(new Promise(()=>{}))
 await act(async()=>vi.advanceTimersByTimeAsync(30000))
 expect(document.querySelector('iframe')).not.toBeNull()
 await act(async()=>vi.advanceTimersByTimeAsync(10000))
 expect(document.querySelector('iframe')).toBeNull()
 expect(port.close).toHaveBeenCalled()
})

it('drops the content at once on an access recheck for this page, without waiting for the timer',async()=>{
 vi.useFakeTimers()
 await act(async()=>{render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)})
 expect(screen.getByText('Shared preview · version 2')).toBeInTheDocument()
 m.read.mockClear().mockRejectedValue(new Error('denied'))
 await push('page.access_recheck',{page_id:'p'})
 expect(m.read).toHaveBeenCalledOnce()
 expect(document.querySelector('iframe')).toBeNull();expect(port.close).toHaveBeenCalled()
 expect(screen.getByRole('alert')).toHaveTextContent('Shared preview is not available')
})
it('rereads on a generic recheck without a page id (membership or role change)',async()=>{
 await act(async()=>{render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)})
 await screen.findByText('Shared preview · version 2')
 m.read.mockClear().mockRejectedValue(new Error('denied'))
 await push('page.access_recheck',{})
 expect(m.read).toHaveBeenCalledOnce();expect(document.querySelector('iframe')).toBeNull()
})
it('ignores a recheck that names another page and keeps the content',async()=>{
 await act(async()=>{render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)})
 await screen.findByText('Shared preview · version 2')
 m.read.mockClear().mockRejectedValue(new Error('denied'))
 await push('page.access_recheck',{page_id:'other'})
 expect(m.read).not.toHaveBeenCalled();expect(document.querySelector('iframe')).not.toBeNull()
})
it('keeps the content when the recheck confirms access, and rereads once more if a read was in flight',async()=>{
 await act(async()=>{render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)})
 await screen.findByText('Shared preview · version 2')
 let resolve!:(value:unknown)=>void;m.read.mockClear().mockReturnValueOnce(new Promise(done=>{resolve=done}))
 await act(async()=>{window.dispatchEvent(new Event('focus'))})
 await push('page.access_recheck',{page_id:'p'})
 m.read.mockRejectedValue(new Error('denied'))
 await act(async()=>resolve(snapshot()))
 await waitFor(()=>expect(m.read).toHaveBeenCalledTimes(2))
 expect(document.querySelector('iframe')).toBeNull()
})
it('rereads after the realtime connection was re-established',async()=>{
 await act(async()=>{render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)})
 await screen.findByText('Shared preview · version 2')
 m.read.mockClear().mockRejectedValue(new Error('denied'))
 await push('realtime.reconnected',{})
 expect(m.read).toHaveBeenCalledOnce();expect(document.querySelector('iframe')).toBeNull()
})
it('tells a reader when results in the shared version may be wrong',async()=>{
 m.read.mockResolvedValue({...snapshot(),calculationWarning:'Some totals in this version may be missing or wrong.'})
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
 expect(await screen.findByText('Some totals in this version may be missing or wrong.')).toBeInTheDocument()
})
it('reads again at once when presence names a newer version',async()=>{
 const mounted=render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p" revision="/2"/>)
 await screen.findByText('Shared preview · version 2')
 expect(m.read).toHaveBeenCalledOnce()
 m.read.mockResolvedValue({...snapshot(),version:'3'})
 mounted.rerender(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p" revision="/3"/>)
 await screen.findByText('Shared preview · version 3')
})

it('says that nothing is shared yet instead of showing a failure, and checks again on request',async()=>{
 const {NativePreviewError}=await import('@/lib/mooring/native-preview-client')
 m.read.mockClear().mockRejectedValue(Object.assign(new (NativePreviewError as unknown as new()=>Error)(),{status:404}))
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
 expect(await screen.findByRole('heading',{name:'Nothing is shared here yet'})).toBeInTheDocument()
 expect(screen.queryByRole('alert')).toBeNull()
 fireEvent.click(screen.getByRole('button',{name:'Check again'}))
 await waitFor(()=>expect(m.read).toHaveBeenCalledTimes(2))
})

async function openTeamPreview(){
 m.read.mockResolvedValue({...snapshot(),latest:true,calculationWarning:'Check totals.'})
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
 await screen.findByText('Latest version · 2')
 return document.querySelector('iframe')!
}
async function startVersion(version:string,overrides:Record<string,unknown>={}){
 let finish!:(ok:boolean)=>void
 const pending={...port,close:vi.fn(),setReadOnly:vi.fn(()=>new Promise<boolean>(done=>{finish=done}))}
 m.port.mockImplementationOnce(options=>{queueMicrotask(()=>options.onReady());return pending})
 m.read.mockResolvedValue({...snapshot(),latest:true,version,...overrides})
 await push('realtime.reconnected',{})
 expect(pending.setReadOnly).toHaveBeenCalledOnce()
 return {finish,close:pending.close}
}
it('keeps the drawn team version and its warning until the replacement is ready',async()=>{
 const old=await openTeamPreview()
 const next=await startVersion('3')
 expect(old).toBeInTheDocument()
 expect(old.style.opacity).toBe('')
 expect(old).toHaveAttribute('inert')
 expect(screen.getByText('Showing version 2')).toBeInTheDocument()
 expect(screen.getByText('Check totals.')).toBeInTheDocument()
 expect(document.querySelector('iframe:last-child')!.getAttribute('style')).toContain('opacity: 0')
 await act(async()=>next.finish(true))
 await screen.findByText('Latest version · 3')
 expect(old).not.toBeInTheDocument()
 expect(screen.queryByText('Check totals.')).toBeNull()
 expect(document.querySelector('iframe')!.style.opacity).toBe('')
})
it('withdraws both frames when access is lost during replacement',async()=>{
 await openTeamPreview()
 const next=await startVersion('3')
 expect(document.querySelectorAll('iframe')).toHaveLength(2)
 m.read.mockRejectedValue(Error('denied'))
 await push('page.access_recheck',{page_id:'p'})
 expect(document.querySelector('iframe')).toBeNull()
 expect(next.close).toHaveBeenCalled()
 expect(port.close).toHaveBeenCalled()
 await act(async()=>next.finish(true))
 expect(screen.getByRole('alert')).toHaveTextContent('Access was not confirmed')
})
it('removes the previous view and reports a failed replacement',async()=>{
 await openTeamPreview()
 const next=await startVersion('3')
 await act(async()=>next.finish(false))
 expect(document.querySelector('iframe')).toBeNull()
 expect(screen.getByRole('alert')).toHaveTextContent('Access was not confirmed')
})
it('skips an unfinished intermediate version without losing the visible one',async()=>{
 const old=await openTeamPreview()
 const middle=await startVersion('3')
 const newest=await startVersion('4')
 expect(middle.close).toHaveBeenCalled()
 await act(async()=>middle.finish(true))
 expect(document.querySelectorAll('iframe')).toHaveLength(2)
 expect(old).toBeInTheDocument()
 expect(screen.getByText('Showing version 2')).toBeInTheDocument()
 await act(async()=>newest.finish(true))
 await screen.findByText('Latest version · 4')
 expect(document.querySelectorAll('iframe')).toHaveLength(1)
})
it.each([{latest:undefined},{bytes:new Uint8Array(8*1024*1024+1)}])('drops the team view before opening a published or oversized replacement %#',async overrides=>{
 const old=await openTeamPreview()
 await startVersion('3',overrides)
 expect(old).not.toBeInTheDocument()
 expect(document.querySelectorAll('iframe')).toHaveLength(1)
 expect(screen.getByText('Loading the shared preview…')).toHaveClass('sr-only')
})
it.each([{latest:undefined},{latest:true,bytes:new Uint8Array(8*1024*1024+1)}])('never retains a published or oversized previous view %#',async overrides=>{
 m.read.mockResolvedValue({...snapshot(),...overrides})
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
 await screen.findByText(/version (· )?2/i)
 const old=document.querySelector('iframe')!
 await startVersion('3')
 expect(old).not.toBeInTheDocument()
 expect(document.querySelectorAll('iframe')).toHaveLength(1)
})

describe('after the computer slept',()=>{
 const box=()=>document.querySelector('iframe')?.parentElement
 const held=()=>{let answer!:(value:unknown)=>void;m.read.mockImplementationOnce(()=>new Promise(resolve=>{answer=resolve}));return (value:unknown)=>act(async()=>answer(value))}
 const slept=()=>vi.setSystemTime(Date.now()+10*60_000),later=(ms:number)=>act(async()=>{await vi.advanceTimersByTimeAsync(ms)})
 beforeEach(async()=>{vi.useFakeTimers();exported.mockReset()})
 const shown=async()=>{await act(async()=>{render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)});await later(0)}
 it('covers the document and gives nothing out until the access is confirmed, then shows the same frame',async()=>{
  await shown();const before=document.querySelector('iframe'),options=m.port.mock.calls[0]![0],answer=held()
  slept();act(()=>options.onExport({name:'a',bytes:new Uint8Array([1])}))
  expect(exported).not.toHaveBeenCalled();expect(box()).not.toBeVisible();expect(box()).toHaveAttribute('inert')
  expect(screen.getByRole('status')).toHaveTextContent('Checking your access…')
  await answer(snapshot())
  expect(box()).toBeVisible();expect(box()).not.toHaveAttribute('inert');expect(document.querySelector('iframe')).toBe(before)
  act(()=>options.onExport({name:'a',bytes:new Uint8Array([1])}));expect(exported).toHaveBeenCalledOnce()
 })
 it('covers it within a second also when nobody comes back to the window, and ends without an answer',async()=>{
  await shown();m.read.mockImplementation(()=>new Promise(()=>{}))
  slept();await later(1_000);expect(box()).not.toBeVisible()
  await later(31_000);expect(document.querySelector('iframe')).toBeNull()
 })
 it('takes an answer that was on its way before the sleep for none, and asks again',async()=>{
  await shown();const old=held();act(()=>{window.dispatchEvent(new Event('focus'))});const fresh=held()
  slept();await old(snapshot());expect(box()).not.toBeVisible()
  await fresh(snapshot());expect(box()).toBeVisible()
 })
 it('does not give out a Sheet as JSON whose answer was held up, and does once it is asked for again',async()=>{
  m.read.mockResolvedValue({...snapshot(),applicationId:'gridcraft',format:'native'});await shown()
  const press=()=>fireEvent.click(screen.getByRole('button',{name:'Download Sheet version as JSON'}))
  const old=held();press();const fresh=held();slept()
  await old({...snapshot(),applicationId:'gridcraft',format:'native'});expect(exported).not.toHaveBeenCalled()
  expect(screen.queryByRole('button',{name:'Download Sheet version as JSON'})).toBeNull()
  await fresh({...snapshot(),applicationId:'gridcraft',format:'native'});expect(exported).not.toHaveBeenCalled()
  await act(async()=>press());expect(exported).toHaveBeenCalledOnce()
 })
})
it('keeps what the server only confirms, and removes it when the access is refused',async()=>{
 vi.useFakeTimers()
 const shown=snapshot();m.read.mockReset().mockResolvedValueOnce(shown).mockResolvedValue(null)
 render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
 await act(async()=>{await vi.advanceTimersByTimeAsync(100)})
 const frame=document.querySelector('iframe');expect(frame).not.toBeNull()
 // Five minutes of confirmations: past the 60 s limit, so each of them counts as proof.
 await act(async()=>{await vi.advanceTimersByTimeAsync(300_000)})
 expect(m.read.mock.calls.length).toBeGreaterThanOrEqual(10)
 for(const call of m.read.mock.calls.slice(1))expect(call[3]).toBe(shown)
 expect(m.port).toHaveBeenCalledOnce();expect(document.querySelector('iframe')).toBe(frame);expect(screen.getByText('Shared preview · version 2')).toBeInTheDocument()
 m.read.mockRejectedValue(Error('refused'));await act(async()=>{await vi.advanceTimersByTimeAsync(30_000)})
 expect(document.querySelector('iframe')).toBeNull();expect(screen.getByRole('alert')).toBeInTheDocument()
})
it('a document opened anew in the same preview uses neither the name nor the content of the one before',async()=>{
 // The real client: what each request names is what the server would see.
 const {readNativePreview}=await vi.importActual<typeof import('@/lib/mooring/native-preview-client')>('@/lib/mooring/native-preview-client')
 const asked:Array<string|null>=[];let person='first',hold:Promise<void>|undefined
 const send=vi.fn(async(_:unknown,init?:RequestInit)=>{
  const held=new Headers(init?.headers).get('If-None-Match'),tag=`"${person}"`,version=person==='first'?'2':'7';asked.push(held)
  if(hold)await hold
  return held===tag?new Response(null,{status:304}):new Response(JSON.stringify({version,bytes:btoa(person),applicationId:'wordcraft',enginePin:'a'.repeat(64),editorBundle:'b'.repeat(64),editorURL:`https://e.example/b/${'b'.repeat(64)}/index.html`}),{headers:{ETag:tag}})
 }) as unknown as typeof fetch
 m.read.mockReset().mockImplementation((scope,signal,_transport,shown)=>readNativePreview(scope,signal,send,shown))
 const mounted=render(<NativeCraftPreview humanId="h" workspaceId="w" pageId="p"/>)
 await screen.findByText('Shared preview · version 2')
 await push('page.access_recheck',{page_id:'p'});await waitFor(()=>expect(asked).toEqual([null,'"first"']))
 const before=document.querySelector('iframe');expect(before).not.toBeNull()
 let answer!:()=>void;hold=new Promise(done=>{answer=done});person='second'
 mounted.rerender(<NativeCraftPreview humanId="other" workspaceId="w" pageId="p"/>)
 // Gone at once, before the server answers for the new one.
 expect(document.querySelector('iframe')).toBeNull();expect(screen.queryByText(/version 2/)).toBeNull()
 await waitFor(()=>expect(asked).toHaveLength(3));expect(asked[2]).toBeNull()
 await act(async()=>answer());await screen.findByText('Shared preview · version 7')
 expect(new TextDecoder().decode(port.bootstrap.mock.calls.at(-1)![0])).toBe('second')
 hold=undefined;await push('page.access_recheck',{page_id:'p'});await waitFor(()=>expect(asked).toHaveLength(4));expect(asked[3]).toBe('"second"')
})
