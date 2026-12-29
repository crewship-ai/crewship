import {render,screen,fireEvent,act,waitFor} from "@testing-library/react"
import {describe,it,expect,vi,beforeEach} from "vitest"
import type {NativeVersionList} from "@/lib/mooring/native-versions"

const m=vi.hoisted(()=>({apiFetch:vi.fn(),client:{open:vi.fn(),reauthorize:vi.fn(),versions:vi.fn(),version:vi.fn(),leaseAction:vi.fn(),restore:vi.fn(),close:vi.fn()},privacy:vi.fn(),retire:undefined as undefined|(()=>Promise<void>),handlers:new Map<string,Array<(event:{type:string;payload:Record<string,unknown>})=>void>>()}))
vi.mock("@/lib/api-fetch",()=>({apiFetch:m.apiFetch}))
vi.mock("@/lib/mooring/native-document-client",async original=>({...await original<typeof import("@/lib/mooring/native-document-client")>(),createNativeDocumentClient:()=>m.client}))
vi.mock("@/lib/document-queue",()=>({registerDocumentDraftWriter:m.privacy}))
vi.mock("@/hooks/use-realtime",()=>({useRealtimeEventSafe:(type:string,cb:(event:{type:string;payload:Record<string,unknown>})=>void)=>{const React=require("react");React.useEffect(()=>{const list=m.handlers.get(type)??[];list.push(cb);m.handlers.set(type,list);return()=>{m.handlers.set(type,(m.handlers.get(type)??[]).filter(h=>h!==cb))}})}}))
import {NativeCraftReaderHistory} from "../native-craft-reader-history"
import {NativeMetadataTransportError} from "@/lib/mooring/native-document-client"
import {NativeSaveError} from "@/lib/mooring/single-editor-save"

const list:NativeVersionList={currentVersion:"2",truncated:false,versions:[
 {version:"2",createdAt:"2026-10-31T10:00:00Z",author:{actorId:"user:u",kind:"human",displayName:"Private Pavel"},current:true},
 {version:"1",createdAt:"2026-10-31T09:00:00Z",author:{actorId:"agent:a",kind:"agent",displayName:"Secret Agent"},current:false},
]}
const emit=(type:string,payload:Record<string,unknown>={})=>act(()=>{for(const h of m.handlers.get(type)??[])h({type,payload})})
beforeEach(()=>{
 vi.clearAllMocks();m.handlers.clear();m.retire=undefined
 m.apiFetch.mockImplementation(async()=>new Response(JSON.stringify([{key:"craft_version_history",enabled:true}])))
 m.client.open.mockResolvedValue({sessionId:"s",applicationId:"wordcraft"})
 m.client.versions.mockReset().mockResolvedValue(list);m.client.reauthorize.mockReset().mockResolvedValue(false)
 m.privacy.mockImplementation((_human:string,retire:()=>Promise<void>)=>{m.retire=retire;return vi.fn()})
})
async function shown(){
 render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page"/>)
 fireEvent.click(await screen.findByRole("button",{name:"Version history (2)"}))
 expect(screen.getByText(/Private Pavel/)).toBeInTheDocument()
 expect(screen.getByText(/Secret Agent/)).toBeInTheDocument()
}
function wiped(){
 expect(screen.queryByText(/Private Pavel/)).not.toBeInTheDocument()
 expect(screen.queryByText(/Secret Agent/)).not.toBeInTheDocument()
 expect(screen.queryByText(/Version 1/)).not.toBeInTheDocument()
 expect(screen.queryByRole("region",{name:"Version history"})).not.toBeInTheDocument()
}
describe("reader version history access retirement",()=>{
 it("wipes the list and names when the person's read access is retired",async()=>{
  await shown()
  expect(m.privacy).toHaveBeenCalledWith("reader",expect.any(Function))
  await act(async()=>{await m.retire!()})
  wiped()
  expect(m.client.close).toHaveBeenCalled()
 })
 it("wipes the list when an access recheck finds Read revoked",async()=>{
  await shown()
  m.client.versions.mockRejectedValue(new Error("native_versions_unavailable"))
  emit("page.access_recheck",{page_id:"page"})
  await waitFor(wiped)
 })
 it("ignores a recheck for another page and keeps polling the authorized read",async()=>{
  await shown()
  const calls=m.client.versions.mock.calls.length
  emit("page.access_recheck",{page_id:"other"})
  expect(m.client.versions).toHaveBeenCalledTimes(calls)
  emit("realtime.reconnected")
  await waitFor(()=>expect(m.client.versions).toHaveBeenCalledTimes(calls+1))
  expect(screen.getByText(/Private Pavel/)).toBeInTheDocument()
 })
 it("retires everything when a version read for comparison is refused",async()=>{
  await shown()
  m.client.version.mockRejectedValue(new Error("native_version_unavailable"))
  fireEvent.click(screen.getByRole("button",{name:"Compare version 1 with the current one"}))
  await waitFor(wiped)
  expect(m.client.close).toHaveBeenCalled()
 })
 it("compares a version under the same read-only admission",async()=>{
  const bytes=(text:string)=>new TextEncoder().encode(text)
  m.client.version.mockImplementation(async(version:string)=>({version,currentVersion:"2",current:version==="2",createdAt:"x",author:{actorId:"u",kind:"human",displayName:"P"},applicationId:"wordcraft",enginePin:"e".repeat(64),editorBundle:"c".repeat(64),editorURL:"/b/"+"c".repeat(64)+"/index.html",bytes:bytes(version==="1"?'{"t":"old"}':'{"t":"new"}')}))
  await shown()
  fireEvent.click(screen.getByRole("button",{name:"Compare version 1 with the current one"}))
  expect(await screen.findByLabelText("Content of version 1")).toHaveValue('{\n "t": "old"\n}')
  expect(m.client.open).toHaveBeenCalledTimes(1)
  expect(screen.queryByRole("button",{name:/Obnovit jako/})).not.toBeInTheDocument()
 })
 it("says history is turned off only when the server confirms it to this person, and asks for that once",async()=>{
  m.apiFetch.mockImplementation(async()=>new Response(JSON.stringify([{key:"craft_version_history",enabled:false}])))
  m.client.versions.mockResolvedValue("off")
  render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page" embedded/>)
  expect(await screen.findByText(/Version history is turned off in this workspace/)).toBeInTheDocument()
  emit("realtime.reconnected")
  await waitFor(()=>expect(m.apiFetch).toHaveBeenCalledTimes(2))
  expect(m.client.versions).toHaveBeenCalledTimes(1)
  // Turned on later: the list replaces the note.
  m.apiFetch.mockImplementation(async()=>new Response(JSON.stringify([{key:"craft_version_history",enabled:true}])))
  m.client.versions.mockResolvedValue(list)
  emit("realtime.reconnected")
  expect(await screen.findByText(/Private Pavel/)).toBeInTheDocument()
  expect(screen.queryByText(/turned off/)).toBeNull()
 })
 it.each([true,false])("places nothing for a person who may not read the history (flag %s), and the tab once it is allowed",async enabled=>{
  m.apiFetch.mockImplementation(async()=>new Response(JSON.stringify([{key:"craft_version_history",enabled}])))
  const place=vi.fn((node:React.ReactNode)=><div data-testid="tab">{node}</div>)
  m.client.versions.mockRejectedValueOnce(new Error("native_versions_unavailable"))
  const view=render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page" embedded place={place}/>)
  await waitFor(()=>expect(m.client.close).toHaveBeenCalled())
  expect(place).not.toHaveBeenCalled();expect(view.container).toBeEmptyDOMElement()
  view.unmount()
  m.client.versions.mockResolvedValue(enabled?list:"off")
  render(<NativeCraftReaderHistory humanId="admin" workspaceId="ws" pageId="page" embedded place={place}/>)
  expect(await screen.findByTestId("tab")).toHaveTextContent(enabled?"Private Pavel":"turned off")
 })
 it("tells a person who may not read the history nothing about it",async()=>{
  m.apiFetch.mockImplementation(async()=>new Response(JSON.stringify([])))
  m.client.versions.mockRejectedValue(new Error("native_versions_unavailable"))
  render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page" embedded/>)
  await waitFor(()=>expect(m.client.close).toHaveBeenCalled())
  expect(screen.queryByText(/turned off/)).toBeNull();wiped()
 })
})

describe("the admission behind the history",()=>{
 it("is renewed before every later question, as the server ends it with the access token",async()=>{
  await shown()
  expect(m.client.reauthorize).not.toHaveBeenCalled()
  emit("realtime.reconnected")
  await waitFor(()=>expect(m.client.versions).toHaveBeenCalledTimes(2))
  expect(m.client.reauthorize).toHaveBeenCalledTimes(1)
  expect(m.client.reauthorize.mock.invocationCallOrder[0]).toBeLessThan(m.client.versions.mock.invocationCallOrder[1])
 })
 it("wipes the history when its renewal is refused, and says that it is gone",async()=>{
  await shown()
  m.client.reauthorize.mockRejectedValue(new Error("native_session_unavailable"))
  emit("realtime.reconnected")
  await waitFor(wiped)
  expect(m.client.close).toHaveBeenCalled()
  expect(screen.getByRole("status")).toHaveTextContent("The version history is not available any more.")
 })
 it.each(["renewal","flags"])("says so while the server does not answer the %s, and shows the list again once it does",async what=>{
  render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page" embedded/>)
  await screen.findByText(/Private Pavel/)
  if(what==="renewal")m.client.reauthorize.mockRejectedValueOnce(new NativeMetadataTransportError("native_session_unavailable"))
  else m.apiFetch.mockResolvedValueOnce(new Response("",{status:503}))
  emit("realtime.reconnected")
  expect(await screen.findByText("The version history could not be loaded.")).toBeInTheDocument()
  expect(screen.queryByText(/Private Pavel/)).toBeNull();expect(m.client.close).not.toHaveBeenCalled()
  emit("realtime.reconnected")
  expect(await screen.findByText(/Private Pavel/)).toBeInTheDocument()
 })
 const hangs=(signal?:AbortSignal|null)=>new Promise<never>((_,no)=>signal?.addEventListener("abort",()=>no(signal.reason)))
 it.each(["flags","renewal","list"])("hides the list a minute after the last confirmed one when the %s never answers, and brings it back after a yes",async what=>{
  vi.useFakeTimers()
  try{
   const place=(node:React.ReactNode)=><div data-testid="tab">{node}</div>
   render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page" embedded place={place}/>)
   await act(async()=>{await vi.advanceTimersByTimeAsync(0)})
   expect(screen.getByText(/Private Pavel/)).toBeInTheDocument()
   if(what==="flags")m.apiFetch.mockImplementation((_:string,init:RequestInit)=>hangs(init.signal))
   else if(what==="renewal")m.client.reauthorize.mockImplementation(hangs)
   else m.client.versions.mockImplementation(hangs)
   await act(async()=>{await vi.advanceTimersByTimeAsync(58_000)})
   expect(screen.getByText(/Private Pavel/)).toBeInTheDocument()
   await act(async()=>{await vi.advanceTimersByTimeAsync(3_000)})
   wiped();expect(screen.queryByRole("button")).toBeNull()
   expect(screen.getByTestId("tab")).toHaveTextContent("hidden until the server confirms your access again")
   // However long it takes, nothing comes back by itself.
   await act(async()=>{await vi.advanceTimersByTimeAsync(300_000)})
   wiped();expect(m.client.close).not.toHaveBeenCalled()
   m.apiFetch.mockImplementation(async()=>new Response(JSON.stringify([{key:"craft_version_history",enabled:true}])))
   m.client.reauthorize.mockResolvedValue(false);m.client.versions.mockResolvedValue(list)
   await act(async()=>{await vi.advanceTimersByTimeAsync(30_000)})
   expect(screen.getByText(/Private Pavel/)).toBeInTheDocument()
  }finally{vi.useRealTimers()}
 })
 it("stays hidden when an answer from before sleep arrives, asks again, and hides again at the next silence",async()=>{
  vi.useFakeTimers()
  const step=(ms:number)=>act(async()=>{await vi.advanceTimersByTimeAsync(ms)})
  try{
   render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page" embedded/>)
   await step(0);expect(screen.getByText(/Private Pavel/)).toBeInTheDocument()
   let answer:(value:NativeVersionList)=>void=()=>{}
   m.client.versions.mockImplementation((signal:AbortSignal)=>new Promise((yes,no)=>{answer=yes;signal.addEventListener("abort",()=>no(signal.reason))}))
   await step(61_000);wiped()
   // Asleep for ten minutes; then the answer to the question from before arrives, and the server is silent.
   const old=answer,asked=m.client.versions.mock.calls.length
   vi.setSystemTime(Date.now()+600_000)
   await act(async()=>{old(list);await Promise.resolve()});wiped()
   await step(0);expect(m.client.versions).toHaveBeenCalledTimes(asked+1)
   await step(20_000);wiped()
   await act(async()=>{answer(list)});await step(0)
   expect(screen.getByText(/Private Pavel/)).toBeInTheDocument()
   await step(61_000);wiped()
  }finally{vi.useRealTimers()}
 })
 it("keeps the list on screen while the server goes on allowing it",async()=>{
  vi.useFakeTimers()
  try{
   render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page" embedded/>)
   for(let i=0;i<12;i++){await act(async()=>{await vi.advanceTimersByTimeAsync(15_000)});expect(screen.getByText(/Private Pavel/)).toBeInTheDocument()}
  }finally{vi.useRealTimers()}
 })
 it("leaves nothing after sign-out",async()=>{
  await shown()
  await act(async()=>{await m.retire!()})
  expect(screen.queryByRole("status")).toBeNull();wiped()
 })
})
describe("version history where no editor runs",()=>{
 const pin="e".repeat(64),held={mine:true,generation:"7"}
 const restore=async(app="wordcraft",onRestored=vi.fn())=>{
  m.client.open.mockResolvedValue({sessionId:"s",applicationId:app})
  render(<NativeCraftReaderHistory humanId="author" workspaceId="ws" pageId="page" embedded mayRestore onRestored={onRestored}/>)
  fireEvent.click(await screen.findByRole("button",{name:"Restore"}))
  fireEvent.click(screen.getByRole("button",{name:"Restore as a new version"}))
  return onRestored
 }
 beforeEach(()=>{
  m.client.version.mockResolvedValue({version:"1",enginePin:pin})
  m.client.leaseAction.mockResolvedValue(held)
  m.client.restore.mockResolvedValue({version:"3"})
 })
 it.each([["wordcraft",{}],["gridcraft",{purpose:"restore"}]])("restores a version of %s: takes the lease only for it and gives it back",async(app,body)=>{
  const onRestored=await restore(app)
  expect(await screen.findByText("Version 1 was restored as version 3.")).toBeInTheDocument()
  expect(m.client.leaseAction.mock.calls.map(c=>[c[0],c[1]])).toEqual([["acquire",body],["release",{generation:"7"}]])
  expect(m.client.restore.mock.calls[0][0]).toEqual({workspaceId:"ws",pageId:"page",applicationId:app,enginePin:pin,sessionId:"s",generation:"7",baseVersion:"2",targetVersion:"1"})
  expect(onRestored).toHaveBeenCalledWith("3")
  await waitFor(()=>expect(m.client.versions).toHaveBeenCalledTimes(2))
 })
 it("restores nothing while somebody else is editing",async()=>{
  m.client.leaseAction.mockRejectedValue(new NativeSaveError("conflict"))
  const onRestored=await restore()
  expect(await screen.findByRole("alert")).toHaveTextContent(/Someone is editing this document now.*Nothing was restored/)
  expect(m.client.restore).not.toHaveBeenCalled();expect(onRestored).not.toHaveBeenCalled()
 })
 it("says when the document changed meanwhile, and gives the lease back",async()=>{
  m.client.restore.mockRejectedValue(new NativeSaveError("conflict"))
  await restore()
  expect(await screen.findByRole("alert")).toHaveTextContent(/changed meanwhile, so nothing was restored/)
  expect(m.client.leaseAction).toHaveBeenLastCalledWith("release",{generation:"7"},expect.anything())
 })
 it("does not claim that nothing happened when the answer to a restore is lost",async()=>{
  m.client.restore.mockRejectedValue(new TypeError("network"))
  await restore()
  expect(await screen.findByRole("alert")).toHaveTextContent(/was not confirmed/)
 })
 it.each([["a confirmed restore",()=>{},"Version 1 was restored as version 3."],["an unconfirmed one",()=>m.client.restore.mockRejectedValue(new TypeError("network")),/was not confirmed/]])("keeps saying how %s ended when the list cannot be read after it",async(_,fails,says)=>{
  fails()
  m.client.versions.mockReset().mockResolvedValueOnce(list).mockRejectedValue(new Error("native_versions_unavailable"))
  await restore()
  await waitFor(()=>expect(m.client.close).toHaveBeenCalled())
  expect(await screen.findByText(says)).toBeInTheDocument()
  // The list itself is gone: no names, no times, nothing to open.
  expect(screen.queryByText(/Private Pavel|Secret Agent/)).toBeNull();expect(screen.queryByRole("list")).toBeNull()
  expect(screen.queryByRole("region",{name:"Version history"})).toBeNull()
 })
 it("takes no lease for a reader",async()=>{
  render(<NativeCraftReaderHistory humanId="reader" workspaceId="ws" pageId="page" embedded/>)
  expect(await screen.findByRole("button",{name:"Restore"})).toBeDisabled()
  expect(m.client.leaseAction).not.toHaveBeenCalled()
 })
 it("offers no preview, nor a workbook comparison that needs it, but compares a Word version",async()=>{
  const kept=Object.getOwnPropertyDescriptor(HTMLIFrameElement.prototype,"credentialless")!
  delete (HTMLIFrameElement.prototype as {credentialless?:unknown}).credentialless
  try{
   const view=render(<NativeCraftReaderHistory humanId="author" workspaceId="ws" pageId="page" embedded mayRestore/>)
   expect(await screen.findByRole("button",{name:/^Compare version 1/})).toBeEnabled()
   expect(screen.queryByRole("button",{name:/^Preview of/})).toBeNull()
   view.unmount()
   m.client.versions.mockResolvedValue({...list,versions:list.versions.map(v=>({...v,format:"xlsx"}))})
   render(<NativeCraftReaderHistory humanId="author" workspaceId="ws" pageId="page" embedded mayRestore/>)
   expect(await screen.findByRole("button",{name:"Restore"})).toBeEnabled()
   expect(screen.queryByRole("button",{name:/^Compare|^Preview of/})).toBeNull()
  }finally{Object.defineProperty(HTMLIFrameElement.prototype,"credentialless",kept)}
 })
})
