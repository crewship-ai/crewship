// @vitest-environment node
// Real AuthProvider, IndexedDB and cookies in two tabs of one Chromium. The HTTP server is a
// fixture that counts sign-ins as internal/api/browser_sign_in.go does.
import {mkdirSync,mkdtempSync,rmSync,writeFileSync} from "node:fs"
import {createServer,type ServerResponse} from "node:http"
import {tmpdir} from "node:os"
import {join} from "node:path"
import type {AddressInfo} from "node:net"
import {buildSync} from "esbuild"
import {chromium,type BrowserContext,type Page} from "@playwright/test"
import {afterAll,beforeAll,expect,it} from "vitest"

const fixture=`
import React from 'react';
import {createRoot} from 'react-dom/client';
import {AuthProvider,useAuth} from '@/hooks/use-auth';
import * as slot from '@/lib/browser-sign-in';
window.slot=slot;
function App(){const auth=useAuth();window.enter=who=>auth.signIn(who,'password');return <p>{auth.status}</p>;}
createRoot(document.getElementById('root')).render(<AuthProvider><App/></AuthProvider>);
`
type Result={ok:boolean;error?:string;changed?:boolean}
type Attempt={address:string;slot:string;n:number;revision:string;attempt:string}
type Win={enter:(who:string)=>Promise<Result>;slot:{beginSignIn:()=>Promise<Attempt>;settleSignIn:(a:Attempt,n:number)=>Promise<boolean>}}
const enter=(page:Page,who:string)=>page.evaluate(name=>(window as unknown as Win).enter(name),who)
const begin=(page:Page)=>page.evaluate(()=>(window as unknown as Win).slot.beginSignIn())
// What the browser keeps. The secret of the attempt is new each time and is not kept.
const kept=async(page:Page)=>{const {address,slot,n,revision}=await begin(page);return {address,slot,n,revision}}
const settle=(page:Page,attempt:Attempt,n:number)=>page.evaluate(([a,to])=>(window as unknown as Win).slot.settleSignIn(a as Attempt,to as number),[attempt,n] as const)

let script="",browser:Awaited<ReturnType<typeof chromium.launch>>
beforeAll(async()=>{
 script=buildSync({stdin:{contents:fixture,loader:"tsx",resolveDir:process.cwd()},bundle:true,write:false,platform:"browser",format:"iife",jsx:"automatic",define:{"process.env.NODE_ENV":'"production"',"process.env":"{}"},alias:{"@":process.cwd()}}).outputFiles[0].text
 browser=await chromium.launch({headless:true,channel:"chromium"})
},60_000)
afterAll(()=>browser?.close())

interface Server{rows:Map<string,{n:number;sid:string;attempt:string}>;live:Map<string,string>;sent:string[];held:{who:string;release:()=>void}[]|null;withdrawn:string[];withdrawals:string[];down:null|"503"|"lost"|"a page"|"no ok"|"ok is text"|"202"|"redirect";who:()=>Promise<string>}
async function opened(run:(tabs:[Page,Page],server:Server,context:BrowserContext)=>Promise<void>,blocked=false){
 let made=0
 const server:Server={rows:new Map(),live:new Map(),sent:[],held:null,withdrawn:[],withdrawals:[],down:null,who:async()=>""}
 const http=createServer((request,response)=>{
  let body="";request.on("data",part=>{body+=part});request.on("end",()=>{
   const path=new URL(request.url!,"http://x").pathname,sid=/sid=(\w+)/.exec(request.headers.cookie??"")?.[1]??""
   const answer=(status:number,value:unknown,cookie?:string,to:ServerResponse=response)=>{to.writeHead(status,{"Content-Type":"application/json",...cookie?{"Set-Cookie":cookie}:{}});to.end(JSON.stringify(value))}
   if(path==="/app.js"){response.writeHead(200,{"Content-Type":"text/javascript"});return response.end(script)}
   if(!path.startsWith("/api/")){response.writeHead(200,{"Content-Type":"text/html"});return response.end('<div id="root"></div><script src="/app.js"></script>')}
   if(path==="/api/elsewhere")return answer(200,{ok:true})
   if(path==="/api/auth/csrf")return answer(200,{csrfToken:"t"})
   if(path==="/api/auth/session"){const human=server.live.get(sid);return answer(200,human?{user:{id:human,name:human,email:`${human}@example.test`},expires:"2099-01-01",session_tag:sid}:{})}
   if(path==="/api/auth/signin/withdraw"){
    const {slot,n,attempt}=JSON.parse(body),row=server.rows.get(slot)
    server.withdrawals.push(body)
    if(server.down==="lost")return void response.destroy()
    if(server.down==="a page"){response.writeHead(200,{"Content-Type":"text/html"});return void response.end("<p>Welcome to the network</p>")}
    if(server.down==="no ok")return answer(200,{})
    if(server.down==="ok is text")return answer(200,{ok:"true"})
    if(server.down==="202")return answer(202,{ok:true})
    if(server.down==="redirect"){response.writeHead(302,{Location:"/api/elsewhere"});return void response.end()}
    if(server.down)return answer(503,{error:"later"})
    if(row&&row.n===n&&row.attempt===attempt){server.withdrawn.push(server.live.get(row.sid)??"");server.live.delete(row.sid)}
    return answer(200,{ok:true})
   }
   if(path==="/api/auth/callback/credentials"){
    const {email,sign_in}=JSON.parse(body),row=server.rows.get(sign_in.slot)
    server.sent.push(email)
    let reply:()=>void
    const n=row?.n;if(n!==undefined&&n!==sign_in.n){reply=()=>answer(409,{error:"changed",code:"sign_in_superseded",n})}
    else{
     const next=`s${++made}`
     if(row)server.live.delete(row.sid)
     if(sid)server.live.delete(sid)
     server.live.set(next,email);server.rows.set(sign_in.slot,{n:sign_in.n+1,sid:next,attempt:sign_in.attempt})
     reply=()=>answer(200,{ok:true},`sid=${next}; Path=/`)
    }
    if(server.held)server.held.push({who:email,release:reply});else reply()
    return
   }
   return answer(401,{error:"session_expired"})
  })
 })
 await new Promise<void>(done=>http.listen(0,"127.0.0.1",done))
 const url=`http://127.0.0.1:${(http.address() as AddressInfo).port}/login`,profile=blocked?mkdtempSync(join(tmpdir(),"crewship-blocked-")):""
 if(blocked){mkdirSync(join(profile,"Default"));writeFileSync(join(profile,"Default","Preferences"),JSON.stringify({profile:{default_content_setting_values:{cookies:2}}}))}
 const context=blocked?await chromium.launchPersistentContext(profile,{headless:true,channel:"chromium"}):await browser.newContext()
 server.who=async()=>server.live.get((await context.cookies(url)).find(c=>c.name==="sid")?.value??"")??""
 try{
  const tabs:[Page,Page]=[await context.newPage(),await context.newPage()]
  for(const tab of tabs){await tab.goto(url);if(!blocked)await tab.getByText("unauthenticated").waitFor()}
  await run(tabs,server,context)
 }finally{await context.close();if(profile)rmSync(profile,{recursive:true,force:true});http.closeAllConnections();await new Promise(done=>http.close(done))}
}

it.each([["first",0],["last",1]] as const)("lets one of two sign-ins in when its answer arrives %s",async(_,place)=>{
 await opened(async([one,two],server)=>{
  server.held=[]
  const alice=enter(one,"alice"),bob=enter(two,"bob")
  await expect.poll(()=>server.held!.length).toBe(2)
  const [winner,loser]=server.held,results:Record<string,Promise<Result>>={alice,bob}
  for(const answer of place===0?[winner,loser]:[loser,winner]){answer.release();await results[answer.who]}
  server.held=null
  expect(await results[winner.who]).toEqual({ok:true})
  expect(await results[loser.who]).toMatchObject({ok:false,changed:true})
  expect(server.sent).toHaveLength(2)
  expect(await server.who()).toBe(winner.who)
  // Signing in again is the person's own step; it works at once and ends the other session.
  const loserTab=loser.who==="alice"?one:two
  expect(await enter(loserTab,loser.who)).toEqual({ok:true})
  expect(await server.who()).toBe(loser.who)
  expect([...server.live.values()]).toEqual([loser.who])
 })
},60_000)

it("goes on after the server's database went back, or lost the row",async()=>{
 await opened(async([page],server)=>{
  for(let i=0;i<3;i++)expect(await enter(page,"alice")).toEqual({ok:true})
  const [slot,row]=[...server.rows][0]
  server.rows.set(slot,{n:1,sid:row.sid,attempt:""})
  expect(await enter(page,"alice")).toMatchObject({ok:false,changed:true})
  expect((await begin(page)).n).toBe(1)
  expect(await enter(page,"alice")).toEqual({ok:true})
  server.rows.clear()
  expect(await enter(page,"alice")).toEqual({ok:true})
  expect((await begin(page)).n).toBe(3)
 })
},60_000)

it("lets a late answer change nothing, also when the number came back",async()=>{
 await opened(async([one,two])=>{
  const started=await begin(one)
  expect(await settle(two,started,7)).toBe(true)
  expect(await settle(two,await begin(two),started.n)).toBe(true)
  const now=await kept(one)
  expect(now.n).toBe(started.n)
  expect(await settle(one,started,9)).toBe(true)
  expect(await kept(two)).toEqual(now)
 })
},60_000)

it("ends only its own sign-in when the browser's data went away before the answer",async()=>{
 await opened(async([one,two],server)=>{
  server.held=[]
  const alice=enter(one,"alice")
  await expect.poll(()=>server.held!.length).toBe(1)
  const [first]=server.held
  await two.evaluate(()=>new Promise((done,fail)=>{const r=indexedDB.deleteDatabase("crewship-sign-in");r.onsuccess=done;r.onerror=r.onblocked=fail}))
  server.held=null
  // With a new slot somebody else signs in meanwhile; alice's answer then brings her cookies last.
  expect(await enter(two,"bob")).toEqual({ok:true})
  first.release()
  expect(await alice).toMatchObject({ok:false,error:expect.stringContaining("Sign in again")})
  expect(server.withdrawn).toEqual(["alice"])
  expect([...server.live.values()]).toEqual(["bob"])
  expect(await server.who()).toBe("")
 })
},60_000)

it.each([[false,"nobody"],[true,"bob"]] as const)("covers the page until the server confirms that a sign-in ended (somebody else signed in: %s)",async(other,name)=>{
 await opened(async([one,two],server)=>{
  server.held=[]
  const alice=enter(one,"alice")
  await expect.poll(()=>server.held!.length).toBe(1)
  const [first]=server.held
  await two.evaluate(()=>new Promise((done,fail)=>{const r=indexedDB.deleteDatabase("crewship-sign-in");r.onsuccess=done;r.onerror=r.onblocked=fail}))
  server.held=null;server.down="503";first.release()
  const again=one.getByRole("button",{name:"End that sign-in"})
  await again.waitFor()
  expect(await one.getByText("unauthenticated").isVisible()).toBe(false)
  expect(await server.who()).toBe("alice")
  server.down="lost";await again.click()
  await expect.poll(()=>server.withdrawals.length).toBeGreaterThan(1)
  await again.waitFor()
  expect([...server.live.values()]).toEqual(["alice"])
  if(other)expect(await enter(two,"bob")).toEqual({ok:true})
  server.down=null;await again.click()
  expect(await alice).toMatchObject({ok:false,error:expect.stringContaining("Sign in again")})
  await one.getByText(other?/^authenticated$/:"unauthenticated").waitFor()
  expect(await again.count()).toBe(0)
  expect(new Set(server.withdrawals).size).toBe(1)
  expect([...server.live.values()]).toEqual(other?[name]:[])
  expect(await server.who()).toBe(other?name:"")
 })
},60_000)

it("takes no other answer for the server's word that the sign-in ended",async()=>{
 await opened(async([one,two],server)=>{
  server.held=[]
  const alice=enter(one,"alice")
  await expect.poll(()=>server.held!.length).toBe(1)
  const [first]=server.held
  await two.evaluate(()=>new Promise((done,fail)=>{const r=indexedDB.deleteDatabase("crewship-sign-in");r.onsuccess=done;r.onerror=r.onblocked=fail}))
  server.held=null;server.down="a page";first.release()
  const again=one.getByRole("button",{name:"End that sign-in"})
  await again.waitFor()
  for(const down of ["no ok","ok is text","202","redirect"] as const){
   const asked=server.withdrawals.length
   server.down=down;await again.click()
   await expect.poll(()=>server.withdrawals.length).toBeGreaterThan(asked)
   await again.waitFor()
   expect([down,await one.getByText("unauthenticated").isVisible(),...server.live.values()]).toEqual([down,false,"alice"])
  }
  server.down=null;await again.click()
  expect(await alice).toMatchObject({ok:false})
  await one.getByText("unauthenticated").waitFor()
  expect(server.live.size).toBe(0)
 })
},60_000)

it("says why it cannot sign in where the browser is set to keep no data",async()=>{
 await opened(async([page],server)=>{
  await page.getByRole("alertdialog",{name:"Allow site data to sign in"}).waitFor()
  expect(await page.getByRole("alertdialog").innerText()).toContain("does not let Crewship keep data for this site")
  expect(await enter(page,"alice")).toMatchObject({ok:false,error:expect.stringContaining("does not let Crewship keep data")})
  expect(server.sent).toEqual([])
 },true)
},60_000)

it("says that storage did not answer and signs in on the next try",async()=>{
 await opened(async([page],server)=>{
  await page.evaluate(()=>{const real=indexedDB.open;IDBFactory.prototype.open=function(name:string,version?:number){return name==="crewship-sign-in"?{} as IDBOpenDBRequest:real.call(this,name,version)};(window as unknown as {heal:()=>void}).heal=()=>{IDBFactory.prototype.open=real}})
  expect(await enter(page,"alice")).toMatchObject({ok:false,error:expect.stringContaining("Try again")})
  expect(server.sent).toEqual([])
  await page.evaluate(()=>(window as unknown as {heal:()=>void}).heal())
  expect(await enter(page,"alice")).toEqual({ok:true})
 })
},60_000)
