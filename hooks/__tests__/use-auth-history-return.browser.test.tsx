// @vitest-environment node
// Real AuthProvider, storage, stylesheet rule and history. Only the HTTP server is a fixture.
import {existsSync,readFileSync} from "node:fs"
import {buildSync} from "esbuild"
import {chromium,type Page} from "@playwright/test"
import {expect,it} from "vitest"
import {installLocalDraftKeyFixture} from "@/lib/local-draft-seal.test-support"
const fixture=`
import React from 'react';
import {createRoot} from 'react-dom/client';
import {createPortal} from 'react-dom';
import {AuthProvider,sessionRetryPolicy,useAuth} from '@/hooks/use-auth';
import {apiFetch} from '@/lib/api-fetch';
import {registerDocumentDraftWriter} from '@/lib/document-queue';
Object.assign(sessionRetryPolicy,{baseMs:1,capMs:2});
window.document0=Math.random();
const live=Element.prototype.checkVisibility;
window.seen=[];
const look=()=>{for(const id of ['page','portal']){const element=document.getElementById(id);if(element&&live.call(element,{visibilityProperty:true}))window.seen.push(element.textContent);}requestAnimationFrame(look);};
window.suspended=0;
function App(){const {session}=useAuth();const human=session?.user.id??'nobody';
React.useEffect(()=>session?registerDocumentDraftWriter(human,async()=>{},{suspend:async()=>{window.suspended++;if(window.failDrafts)throw new Error('full');await window.holdDrafts;}}):undefined,[human]);
return <><p id="page" style={{transition:'all 5s'}}>list of {human}</p>{createPortal(<p id="portal" style={{visibility:'visible'}}>dialog of {human}</p>,document.body)}</>;}
window.addEventListener('pageshow',()=>{window.seen=[];});
window.write=()=>{window.seen=[];return apiFetch('/api/v1/note',{method:'POST'}).then(answer=>String(answer.status),error=>error.name);};
look();
createRoot(document.getElementById('root')).render(<AuthProvider><App/></AuthProvider>);
`
const rule=readFileSync("app/globals.css","utf8").match(/html\[data-return-check\][^}]+\}/g)!.join("\n")
type Server={human:string|null;down:boolean;asked:number;session?:string;written?:string[];renew?:()=>void}
type Fixture={write:()=>Promise<string>;seen:string[];document0:number}
const read=(page:Page)=>page.evaluate(()=>({seen:[...new Set((window as unknown as Fixture).seen)],id:(window as unknown as Fixture).document0,url:location.pathname}))
async function opened(run:(page:Page,server:Server,first:number)=>Promise<void>){
 const {outputFiles}=buildSync({stdin:{contents:fixture,loader:"tsx",resolveDir:process.cwd()},bundle:true,write:false,platform:"browser",format:"iife",define:{"process.env.NODE_ENV":'"test"'}})
 const browser=await chromium.launch({headless:true,channel:"chromium",ignoreDefaultArgs:["--disable-back-forward-cache"]})
 try{
  const page=await browser.newPage(),server:Server={human:"alice",down:false,asked:0}
  await page.route("https://history.test/**",async route=>{
   const {pathname}=new URL(route.request().url())
   if(pathname==="/login")return route.fulfill({body:"<p>sign in</p>",contentType:"text/html"})
   if(pathname==="/app.js")return route.fulfill({body:outputFiles[0].text,contentType:"text/javascript"})
   if(!pathname.startsWith("/api/"))return route.fulfill({body:`<style>${rule}</style><div id="root"></div><script src="/app.js"></script>`,contentType:"text/html"})
   if(pathname==="/api/auth/session")server.asked++
   if(server.down)return route.abort()
   if(pathname==="/api/auth/session")return route.fulfill({json:server.human?{user:{id:server.human,name:server.human,email:`${server.human}@example.test`},expires:"2099-01-01",...(server.session?{session_tag:server.session}:{})}:{}})
   if(pathname==="/api/v1/note"){
    const tag=route.request().headers()["x-crewship-session"]
    if(tag&&tag!==server.session)return route.fulfill({status:409,headers:{"X-Crewship-Session":"changed"},json:{code:"session_changed"}})
    server.written?.push(`${server.human}`)
    return route.fulfill({json:{}})
   }
   if(pathname==="/api/auth/token/refresh"&&server.renew){server.renew();return route.fulfill(server.human?{json:{ok:true}}:{status:401,json:{error:"session_expired"}})}
   return route.fulfill({status:401,json:{error:"session_expired"}})
  })
  await installLocalDraftKeyFixture(page,{human:()=>server.human??"alice"})
  await page.goto("https://history.test/chat")
  await page.getByText("list of alice").waitFor()
  const first=(await read(page)).id
  await page.goto("https://history.test/login")
  await run(page,server,first)
 }finally{await browser.close()}
}
const leave=(page:Page)=>page.evaluate(()=>{setTimeout(()=>history.back(),0)})
const back=(page:Page)=>leave(page).then(()=>page.waitForFunction(()=>(window as unknown as Fixture).document0!==undefined))
const browserIt=it.skipIf(!existsSync(chromium.executablePath()))

browserIt("shows a page from the browser's history only as the person who is signed in now",()=>opened(async(page,server)=>{
 server.human="bob"
 await back(page)
 await page.getByText("list of bob").waitFor()
 await page.waitForTimeout(100)
 expect((await read(page)).seen.sort()).toEqual(["dialog of bob","list of bob"])
}),30_000)

browserIt("brings the same person's page back as it was",()=>opened(async(page,_server,first)=>{
 await back(page)
 await page.getByText("list of alice").waitFor()
 // The very document from before, not a new load of it.
 expect((await read(page)).id).toBe(first)
 expect(await page.evaluate(()=>document.documentElement.hasAttribute("data-return-check"))).toBe(false)
}),30_000)

browserIt("shows nothing and signs nobody out while the server cannot be asked",()=>opened(async(page,server)=>{
 server.down=true
 await back(page)
 await page.getByText("Crewship cannot be reached").waitFor()
 expect(await read(page)).toMatchObject({seen:[],url:"/chat"})
 server.down=false
 await page.getByRole("button",{name:"Try again"}).click()
 await page.getByText("list of alice").waitFor()
}),30_000)

browserIt("goes to sign in when the session is over",()=>opened(async(page,server)=>{
 server.human=null
 await leave(page)
 await page.waitForURL(/\/login\?reason=expired/,{waitUntil:"commit"})
}),30_000)

const write=(page:Page)=>page.evaluate(()=>(window as unknown as Fixture).write())

browserIt("writes nothing under a person who signed in in another tab, and then shows that person",()=>opened(async(page,server)=>{
 Object.assign(server,{session:"a",written:[]})
 await page.goto("https://history.test/chat")
 await page.getByText("list of alice").waitFor()
 expect(await write(page)).toBe("200")
 Object.assign(server,{human:"bob",session:"b"})
 expect(await write(page)).toBe("SessionChangedError")
 await page.getByText("list of bob").waitFor()
 expect(server.written).toEqual(["alice"])
 expect(await write(page)).toBe("200")
 expect(server.written).toEqual(["alice","bob"])
}),30_000)

browserIt("goes on when the same person signed in again, and asks once about each refusal",()=>opened(async(page,server)=>{
 Object.assign(server,{session:"a",written:[]})
 await page.goto("https://history.test/chat")
 await page.getByText("list of alice").waitFor()
 server.session="a2"
 const before=server.asked
 expect(await write(page)).toBe("SessionChangedError")
 await page.waitForFunction(()=>!document.documentElement.hasAttribute("data-return-check"))
 await expect.poll(()=>write(page)).toBe("200")
 expect(server.written).toEqual(["alice"])
 expect(server.asked-before).toBeLessThanOrEqual(2)
}),30_000)

// The access cookie still names Alice's session, so asking alone would answer Alice again and again.
const mixed=(page:Page,server:Server)=>page.route("https://history.test/api/v1/note",route=>server.session==="a"?route.fulfill({status:409,headers:{"X-Crewship-Session":"changed"},json:{code:"session_changed"}}):route.fallback())

browserIt("shows the one live session when the two cookies are of different sessions, and repeats no write",()=>opened(async(page,server)=>{
 Object.assign(server,{session:"a",written:[]})
 await page.goto("https://history.test/chat")
 await page.getByText("list of alice").waitFor()
 await mixed(page,server)
 server.renew=()=>Object.assign(server,{human:"bob",session:"b"})
 expect(await write(page)).toBe("SessionChangedError")
 await page.getByText("list of bob").waitFor()
 expect(server.written).toEqual([])
 expect(await write(page)).toBe("200")
 expect(server.written).toEqual(["bob"])
}),30_000)

browserIt("asks to sign in when both sessions in the cookies were live, and repeats no write",()=>opened(async(page,server)=>{
 Object.assign(server,{session:"a",written:[]})
 await page.goto("https://history.test/chat")
 await page.getByText("list of alice").waitFor()
 await mixed(page,server)
 server.renew=()=>Object.assign(server,{human:null,session:undefined})
 void write(page).catch(()=>{})
 await page.waitForURL("**/login?**")
 expect(server.written).toEqual([])
}),30_000)

// Two refusals within a moment. The first answer still names Alice; the second refusal comes after Bob signed in.
browserIt.each(["after the first answer","while the first question is under way"])("hides the page again for a second refusal %s, and then shows who is signed in",when=>opened(async(page,server)=>{
 Object.assign(server,{session:"a",written:[]})
 await page.goto("https://history.test/chat")
 await page.getByText("list of alice").waitFor()
 let refuse=true,hold:Promise<void>|undefined,asked=()=>{}
 await page.route("https://history.test/api/v1/note",route=>refuse?route.fulfill({status:409,headers:{"X-Crewship-Session":"changed"},json:{code:"session_changed"}}):route.fallback())
 await page.route("https://history.test/api/auth/session",async route=>{
  if(!hold)return route.fallback()
  const answer={user:{id:"alice",name:"alice",email:"alice@example.test"},expires:"2099-01-01",session_tag:"a"}
  asked();await hold;hold=undefined
  return route.fulfill({json:answer})
 })
 const hidden=()=>page.evaluate(()=>document.documentElement.hasAttribute("data-return-check"))
 const during=when.startsWith("while")
 let release=()=>{}
 const underWay=new Promise<void>(resolve=>{asked=resolve})
 if(during)hold=new Promise(resolve=>{release=resolve})
 expect(await write(page)).toBe("SessionChangedError")
 if(during)await underWay
 else await expect.poll(hidden).toBe(false)
 Object.assign(server,{human:"bob",session:"b"})
 expect(await write(page)).toBe("SessionChangedError")
 refuse=false
 expect(await hidden()).toBe(true)
 await page.evaluate(()=>{(window as unknown as Fixture).seen=[]})
 release()
 await page.getByText("list of bob").waitFor()
 await expect.poll(hidden).toBe(false)
 expect((await read(page)).seen.filter(text=>text.includes("alice"))).toEqual([])
 expect(server.written).toEqual([])
}),30_000)

// Bob's answer is older than the refusal that came once Carol had signed in.
browserIt.each(["is under way","waits for the drafts"])("shows nobody from an answer that %s when another refusal comes",when=>opened(async(page,server)=>{
 Object.assign(server,{session:"a",written:[]})
 await page.goto("https://history.test/chat")
 await page.getByText("list of alice").waitFor()
 const answer=when.startsWith("is")
 let release=()=>{},asked=()=>{},holding=answer
 const underWay=new Promise<void>(resolve=>{asked=resolve}),hold=new Promise<void>(resolve=>{release=resolve})
 await page.route("https://history.test/api/auth/session",async route=>{
  if(!holding)return route.fallback()
  holding=false
  asked();await hold
  return route.fulfill({json:{user:{id:"bob",name:"bob",email:"bob@example.test"},expires:"2099-01-01",session_tag:"b"}})
 })
 if(!answer)await page.evaluate(()=>{const w=window as unknown as {holdDrafts?:Promise<void>;releaseDrafts:()=>void};w.holdDrafts=new Promise(resolve=>{w.releaseDrafts=resolve})})
 Object.assign(server,{human:"bob",session:"b"})
 expect(await write(page)).toBe("SessionChangedError")
 if(answer)await underWay
 else await page.waitForFunction(()=>(window as unknown as {suspended:number}).suspended>0)
 Object.assign(server,{human:"carol",session:"c"})
 expect(await write(page)).toBe("SessionChangedError")
 await page.evaluate(()=>{(window as unknown as Fixture).seen=[]})
 if(answer)release()
 else await page.evaluate(()=>(window as unknown as {releaseDrafts:()=>void}).releaseDrafts())
 await page.getByText("list of carol").waitFor()
 await expect.poll(()=>page.evaluate(()=>document.documentElement.hasAttribute("data-return-check"))).toBe(false)
 await page.waitForTimeout(100)
 expect((await read(page)).seen.sort()).toEqual(["dialog of carol","list of carol"])
 expect(server.written).toEqual([])
}),30_000)

browserIt("asks again for a refusal that comes behind the question about the drafts",()=>opened(async(page,server)=>{
 Object.assign(server,{session:"a",written:[]})
 await page.goto("https://history.test/chat")
 await page.getByText("list of alice").waitFor()
 await page.evaluate(()=>{(window as unknown as {failDrafts:boolean}).failDrafts=true})
 Object.assign(server,{human:"bob",session:"b"})
 expect(await write(page)).toBe("SessionChangedError")
 await page.getByText("Keep this tab open",{exact:true}).waitFor()
 await page.evaluate(()=>{(window as unknown as {failDrafts:boolean}).failDrafts=false;(window as unknown as Fixture).seen=[]})
 Object.assign(server,{human:"carol",session:"c"})
 expect(await write(page)).toBe("SessionChangedError")
 // Nobody pressed anything.
 await page.getByText("list of carol").waitFor()
 await expect.poll(()=>page.evaluate(()=>document.documentElement.hasAttribute("data-return-check"))).toBe(false)
 await page.waitForTimeout(100)
 expect((await read(page)).seen.sort()).toEqual(["dialog of carol","list of carol"])
 expect(server.written).toEqual([])
}),30_000)

browserIt("spaces out its questions to a server that keeps refusing",()=>opened(async(page,server)=>{
 Object.assign(server,{session:"a",written:[]})
 await page.clock.install()
 await page.goto("https://history.test/chat")
 await page.getByText("list of alice").waitFor()
 // The page's own time stands still and moves only here, so a slow computer changes nothing.
 await page.clock.pauseAt(await page.evaluate(()=>Date.now()+1000))
 await page.route("https://history.test/api/v1/note",route=>route.fulfill({status:409,headers:{"X-Crewship-Session":"changed"},json:{code:"session_changed"}}))
 const before=server.asked
 const refusedTenTimes=async()=>{for(let i=0;i<10;i++)expect(await write(page)).toBe("SessionChangedError")}
 const asked=async(times:number)=>{
  await expect.poll(()=>server.asked-before,{timeout:8000}).toBe(times)
  // Shown again: the answer has arrived, and the next refusal begins a new wait.
  await expect.poll(()=>page.evaluate(()=>document.documentElement.hasAttribute("data-return-check")),{timeout:8000}).toBe(false)
 }
 await refusedTenTimes()
 await page.clock.runFor(1)
 await asked(1)
 // Then 1 s and 2 s after the question before, not once for each refusal.
 for(const [times,wait] of [[2,1000],[3,2000]]){
  await refusedTenTimes()
  await page.clock.runFor(wait-300)
  await refusedTenTimes()
  expect(server.asked-before).toBe(times-1)
  await page.clock.runFor(400)
  await asked(times)
 }
}),30_000)
