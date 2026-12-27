// The strips above the document that offer a kept copy or an agent's proposal, or say who asks to edit, laid out by a
// real browser with the app's stylesheet. Beside the chat they are about 370 px wide, on a phone 390 px.
import {existsSync,readFileSync} from "node:fs"
import {webcrypto} from "node:crypto"
import {chromium} from "@playwright/test"
import postcss from "postcss"
import tailwindcss from "@tailwindcss/postcss"
import {cleanup,render,screen} from "@testing-library/react"
import {afterEach,beforeEach,expect,it,vi} from "vitest"
import {NativeCraftEditorHost} from "../native-craft-editor-host"
import {HandoverBar,WordImportDroppedNotice} from "../native-craft-word-notices"
import {SheetConflictNotice} from "../sheet-conflict-compare"

const m=vi.hoisted(()=>({client:vi.fn(),peek:vi.fn()}))
vi.mock("@/lib/api-fetch",()=>({apiFetch:vi.fn(async()=>new Response(null,{status:404})),AUTH_EVENT:"unit-offer-width"}))
vi.mock("../native-craft-agent-start",()=>({NativeCraftAgentStart:()=>null}))
vi.mock("@/lib/mooring/native-document-client",async original=>({...await original<typeof import("@/lib/mooring/native-document-client")>(),createNativeDocumentClient:m.client}))
vi.mock("@/lib/mooring/native-draft",async original=>({...await original<typeof import("@/lib/mooring/native-draft")>(),peekNativeRecovery:m.peek}))
vi.mock("@/lib/mooring/native-editor-port",()=>({createNativeEditorPort:(o:{onReady?(build:string):void})=>{
 queueMicrotask(()=>o.onReady?.("qualified"))
 const file={bytes:new TextEncoder().encode('{"body":[1]}'),editorRevision:"initial",documentId:"doc"}
 return {loaded:vi.fn(),handleWindowMessage:vi.fn(),bootstrap:async()=>file,snapshot:async()=>file,validate:async()=>undefined,ack:async()=>true,saveFailed:vi.fn(),setReadOnly:async(v:boolean)=>v,execute:vi.fn(),close:vi.fn()}
}}))
vi.mock("../workbook-editor-host",()=>({editorFrameSupported:()=>true,createEditorFrame:(doc:Document,_src:string,onLoad:()=>void)=>{const f=doc.createElement("iframe");f.srcdoc="";queueMicrotask(onLoad);return f}}))

const draft={applicationId:"wordcraft",enginePin:"a".repeat(64),sessionId:"old",generation:"1",baseVersion:"1",editorRevision:"old",bytes:new Uint8Array([99])}
beforeEach(()=>{
 vi.stubGlobal("crypto",webcrypto)
 m.peek.mockResolvedValue([
  {draft,actions:["compare","copy"],savedAt:Date.now()-60_000},
  {draft:{...draft,sessionId:"older",lossy:[{code:"pivot_formats",count:583},{code:"charts",count:2}]},actions:["download"]},
 ])
 m.client.mockReturnValue({
  open:vi.fn().mockResolvedValue({sessionId:"s",applicationId:"wordcraft"}),
  read:vi.fn().mockResolvedValue({version:"1",bytes:new TextEncoder().encode('{"body":[]}'),applicationId:"wordcraft",enginePin:"a".repeat(64),editorBundle:"b".repeat(64),editorURL:`https://native.example/b/${"b".repeat(64)}/index.html`,quota:{usedBytes:"12",limitBytes:"99999",warning:false,retention:"keep-all"}}),
  lease:vi.fn().mockResolvedValue({can_edit:true,can_share:true,holder:null,mine:false,generation:null,can_write:false,acquired_at:null,expires_at:null,handoff_requested_by:[]}),
  proposals:vi.fn().mockResolvedValue([{id:"ncp_"+"a".repeat(24),authorName:"Alex",baseVersion:"1",summary:"Shorter introduction",createdAt:"2026-12-27T00:00:00Z",state:"open"}]),
  events:()=>new Promise<void>(()=>{}),leaseAction:vi.fn(),reauthorize:vi.fn().mockResolvedValue(true),save:vi.fn(),reconcile:vi.fn(),close:vi.fn(),
 })
})
afterEach(()=>{cleanup();vi.unstubAllGlobals()})

it.skipIf(!existsSync(chromium.executablePath()))("keeps the text of each offer readable in a narrow panel, with its buttons below",async()=>{
 render(<><NativeCraftEditorHost workspaceId="w" pageId="p" humanId="human" enabled/><SheetConflictNotice agentName="Alex" cells="Data!B2" onCompare={()=>{}} onDownload={()=>{}}/>
  <div data-testid="notices">
   <HandoverBar name="Dana Example" kind="human" pending={false} onHandOver={()=>{}} onKeepEditing={()=>{}}/>
   <HandoverBar name="Riley" pending={false} onHandOver={()=>{}} onKeepEditing={()=>{}}/>
   <WordImportDroppedNotice dropped={[{part:"word/document.xml",namespaces:["urn:example"]}]}/>
  </div></>)
 const copy=await screen.findByRole("button",{name:"Restore my changes"})
 await screen.findByRole("group",{name:"Proposal by Alex"})
 // The conflict of a Sheet stands in the same strip.
 const strip=copy.closest("[data-craft-banner]")!
 strip.append(screen.getByTestId("sheet-agent-conflict").cloneNode(true))
 // These are strips of their own, each measured whole.
 const notices=screen.getByTestId("notices")
 for(const notice of notices.children)notice.removeAttribute("data-craft-banner")
 notices.setAttribute("data-craft-banner","")
 const {css}=await postcss([tailwindcss()]).process(readFileSync("app/globals.css","utf8"),{from:"app/globals.css"})
 const browser=await chromium.launch()
 try{
  for(const touch of [false,true])for(const width of [320,370,390,700]){
   const page=await browser.newPage({viewport:{width,height:900},hasTouch:touch,isMobile:touch})
   await page.setContent(`<!doctype html><html lang="en"><head><meta name="viewport" content="width=device-width"><style>${css}</style></head><body>${strip.outerHTML}${notices.outerHTML}</body></html>`)
   const rows=await page.locator("[data-craft-banner] > *").evaluateAll(all=>all.map(row=>{
    const text=[...row.querySelectorAll("span")].find(e=>e.textContent!.trim())!,icon=row.querySelector("svg"),box=(e:Element)=>e.getBoundingClientRect()
    const buttons=[...row.querySelectorAll("button")].map(box),inner=box(row).width-parseFloat(getComputedStyle(row).paddingLeft)*2
    return {says:text.textContent!.slice(0,24),height:box(row).height,text:box(text).width,inner,icon:icon?box(icon).bottom-box(text).top:0,
     buttons:buttons.map(b=>b.height),lines:new Set(buttons.map(b=>Math.round(b.top))).size,together:buttons.reduce((sum,b)=>sum+b.width+8,-8)<=inner,sideways:row.scrollWidth>row.clientWidth}
   }))
   expect(rows).toHaveLength(7)
   for(const row of rows){
    const where=`${row.says}, ${width} px${touch?", touch":""}`
    // 16rem with the icon and its gap; all of the panel where that is less.
    expect(row.text,where).toBeGreaterThanOrEqual(Math.min(row.inner,256)-24)
    expect(row.sideways,where).toBe(false)
    expect(row.icon,`${where}: the icon stands at the first line`).toBeLessThanOrEqual(22)
    if(row.together&&row.buttons.length)expect(row.lines,`${where}: buttons in one line`).toBe(1)
    if(touch)for(const height of row.buttons)expect(height,where).toBeGreaterThanOrEqual(44)
    else if(width===370||width===390)expect(row.height,where).toBeLessThanOrEqual(200)
   }
   await page.close()
  }
 }finally{await browser.close()}
},60_000)
