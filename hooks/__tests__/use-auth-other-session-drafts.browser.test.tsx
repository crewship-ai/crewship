// @vitest-environment node
// The real AuthProvider, document editor and browser storage. Only the HTTP answers are a fixture.
import {existsSync} from "node:fs"
import {buildSync} from "esbuild"
import {chromium,type Page} from "@playwright/test"
import {expect,it} from "vitest"
import {documentDraftBrowserFixture} from "@/lib/document-draft-browser-fixture.test-support"
import {installLocalDraftKeyFixture} from "@/lib/local-draft-seal.test-support"

type Fixture={human:string;tag:string;failWrites:boolean;holdSession:boolean;sessionStarted:boolean;failedWrites?:number;taken:string[];editor:{editable:boolean;doc:{isDestroyed?:boolean;toJSON?:unknown}}|null;auth:{session:{user:{id:string}}|null};edit():void;rows():Promise<string[]>;offered():boolean[];save():Promise<string>;text():string}
const inPage=<T,>(page:Page,run:(f:Fixture)=>T|Promise<T>)=>page.evaluate(`(${run.toString()})(window.draftFailureFixture)`) as Promise<T>
function change(source:string,from:string,to:string){
 if(source.split(from).length!==2)throw new Error(`the shared fixture changed: ${from}`)
 return source.replace(from,to)
}
let source=change(documentDraftBrowserFixture,"import {AUTH_EVENT} from '@/lib/api-fetch';","import {AUTH_EVENT,apiFetch} from '@/lib/api-fetch';")
source=change(source,"expires:'2099-01-01'}","expires:'2099-01-01',session_tag:f.tag}")
source=change(source,"human:'alice',","human:'alice',tag:'a',taken:[],")
source=change(source," if(path.includes('/draft-key?'))"," const tag=new Headers(init?.headers).get('X-Crewship-Session');\n if(tag&&tag!==f.tag&&!path.includes('/draft-key?')&&!path.includes('/api/auth/session'))return new Response('{\"code\":\"session_changed\"}',{status:409,headers:{'X-Crewship-Session':'changed'}});\n if(path.includes('/api/v1/save')){f.taken.push(f.human);return Response.json({});}\n if(path.includes('/draft-key?'))")
source+=`
f.save=()=>apiFetch('/api/v1/save',{method:'POST'}).then(answer=>String(answer.status),error=>error.name);
f.text=()=>documentSchema.textNode(f.editor.doc,'paragraph').toString();
f.offered=()=>f.editor.recoveredDrafts.map(draft=>atob(draft.snapshot.replace(/-/g,'+').replace(/_/g,'/')).includes('private draft '));
`
async function opened(run:(page:Page)=>Promise<void>){
 const {outputFiles}=buildSync({stdin:{contents:source,loader:"tsx",resolveDir:process.cwd()},bundle:true,write:false,platform:"browser",format:"iife",define:{"process.env.NODE_ENV":'"test"'}})
 const browser=await chromium.launch({headless:true})
 try{
  const page=await browser.newPage()
  page.setDefaultTimeout(6000)
  let keyFor="alice"
  await page.exposeFunction("keyOf",(human:string)=>{keyFor=human})
  await page.route("https://document-session.test/**",route=>route.fulfill({body:'<div id="root"></div>',contentType:"text/html"}))
  await installLocalDraftKeyFixture(page,{human:()=>keyFor})
  await page.goto("https://document-session.test/pages/example")
  await page.addScriptTag({content:outputFiles[0].text})
  await page.waitForFunction(()=>Boolean((window as unknown as {draftFailureFixture:Fixture}).draftFailureFixture.editor?.editable))
  await run(page)
 }finally{await browser.close()}
}
const become=(page:Page,human:string,tag:string)=>page.evaluate(async([human,tag])=>{
 await (window as unknown as {keyOf(human:string):Promise<void>}).keyOf(human)
 Object.assign((window as unknown as {draftFailureFixture:Fixture}).draftFailureFixture,{human,tag})
},[human,tag] as const)
const shown=(page:Page,human:string)=>page.waitForFunction(human=>(window as unknown as {draftFailureFixture:Fixture}).draftFailureFixture.auth.session?.user.id===human,human)
const browserIt=it.skipIf(!existsSync(chromium.executablePath()))

async function behindTheRetry(page:Page){
 await inPage(page,f=>{f.failWrites=true;f.edit()})
 await become(page,"bob","b")
 expect(await inPage(page,f=>f.save())).toBe("SessionChangedError")
 await page.getByRole("alertdialog").waitFor()
 expect(await inPage(page,f=>Boolean(f.editor!.doc.isDestroyed))).toBe(false)
 expect(await inPage(page,f=>f.auth.session?.user.id)).toBe("alice")
}
/** Offered to its author with the last changes in it, never applied on its own. */
async function offeredToAlice(page:Page){
 await become(page,"alice","a2")
 expect(await inPage(page,f=>f.save())).toBe("SessionChangedError")
 await shown(page,"alice")
 await expect.poll(()=>inPage(page,f=>f.offered()),{timeout:8000}).toEqual([true])
}

browserIt("keeps the last changes for their author when a save meets another person's session",()=>opened(async page=>{
 await inPage(page,f=>f.edit())
 await become(page,"bob","b")
 expect(await inPage(page,f=>f.save())).toBe("SessionChangedError")
 await shown(page,"bob")
 expect(await inPage(page,f=>f.taken)).toEqual([])
 expect(await inPage(page,f=>f.rows())).toEqual(["alice"])
 await page.waitForFunction(()=>Boolean((window as unknown as {draftFailureFixture:Fixture}).draftFailureFixture.editor?.editable))
 expect(await inPage(page,f=>f.text())).toBe("base")
 expect(await inPage(page,f=>f.offered())).toEqual([])

 await offeredToAlice(page)
}),30_000)

browserIt("keeps the editor behind a retry when the browser has no room for the last changes",()=>opened(async page=>{
 await behindTheRetry(page)
 // The refused save makes the page ask again at once by itself. Its question waits here, so that only the button can finish.
 await inPage(page,f=>{f.holdSession=true})
 expect(await inPage(page,f=>f.save())).toBe("SessionChangedError")
 expect(await inPage(page,f=>f.taken)).toEqual([])
 await page.waitForFunction(()=>(window as unknown as {draftFailureFixture:Fixture}).draftFailureFixture.sessionStarted)
 expect(await inPage(page,f=>f.rows())).toEqual([])

 await inPage(page,f=>{f.holdSession=false;f.failWrites=false})
 await page.getByRole("button",{name:"Retry keeping my changes"}).click()
 await shown(page,"bob")
 expect(await inPage(page,f=>f.rows())).toEqual(["alice"])
 await offeredToAlice(page)
}),30_000)

browserIt("keeps the last changes without a press when the browser has room again by the next refusal",()=>opened(async page=>{
 await behindTheRetry(page)
 expect(await inPage(page,f=>f.rows())).toEqual([])
 // The refusal makes the page try again at once, so the room has to be back before that try starts.
 expect(await inPage(page,f=>f.save().then(answer=>{f.failWrites=false;return answer}))).toBe("SessionChangedError")
 await shown(page,"bob")
 expect(await inPage(page,f=>f.taken)).toEqual([])
 expect(await inPage(page,f=>f.rows())).toEqual(["alice"])
 await page.getByRole("alertdialog").waitFor({state:"detached"})
 await offeredToAlice(page)
}),30_000)
