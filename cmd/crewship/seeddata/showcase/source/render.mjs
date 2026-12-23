import http from "node:http";import fs from "node:fs";import path from "node:path";import {createRequire} from "node:module"
const [root,here]=process.argv.slice(2);const {chromium}=createRequire(root+"/package.json")("@playwright/test")
// The server answers only with the files listed here, never with a path made from the request.
const files=new Map([["/",here+"/render.html"]]);const add=(dir,url)=>{for(const e of fs.readdirSync(dir,{recursive:true,withFileTypes:true}))if(e.isFile()){const f=path.join(e.parentPath,e.name);files.set(url+path.relative(dir,f).split(path.sep).join("/"),f)}}
add(root+"/node_modules/three/build","/three/build/");add(root+"/node_modules/three/examples/jsm","/three/examples/jsm/");add(here+"/office","/")
const srv=http.createServer((q,r)=>{const f=files.get(q.url.split("?")[0]);if(!f){r.writeHead(404);return r.end()}r.setHeader("Content-Type",f.endsWith(".js")?"text/javascript":f.endsWith("html")?"text/html":"model/gltf-binary");r.end(fs.readFileSync(f))}).listen(0,"127.0.0.1",async()=>{
const b=await chromium.launch({args:["--use-gl=angle","--use-angle=swiftshader","--enable-unsafe-swiftshader"]});const day={bg:"#cfe2f5"},V={
cover:{...day,glb:"/office-3.glb",w:1000,h:480,at:[-9.5,10.5,12.5],to:[.2,-1.5,1.4],fov:36},
model:{bg:"#E9EBEE",glb:"/office-3.glb",w:800,h:500,at:[11,12,14],to:[0,-.3,.2],fov:33},
desks:{...day,glb:"/office-3.glb",w:800,h:600,at:[.55,2.9,1.2],to:[-4.6,.35,-1.5],fov:58},
server:{...day,glb:"/office-3.glb",w:800,h:600,at:[1.6,4.6,1.6],to:[3.0,.5,-2.6],fov:44},
meeting:{...day,glb:"/office-3.glb",w:800,h:600,at:[6.2,3.9,.2],to:[3.4,.4,1.9],fov:52},
walls:{...day,glb:"/office-1.glb",w:800,h:600,at:[-10,11,13.5],to:[0,-.4,.2],fov:40},
floors:{...day,glb:"/office-2.glb",w:800,h:600,at:[-10,11,13.5],to:[0,-.4,.2],fov:40}}
for(const [n,o] of Object.entries(V)){const p=await b.newPage({viewport:{width:o.w,height:o.h},deviceScaleFactor:2});p.on("console",m=>m.type()=="error"&&console.log(m.text().slice(0,200)));await p.goto(`http://localhost:${srv.address().port}/`);await p.waitForFunction("window.ready");await p.evaluate(o=>window.shot(o),o);await p.locator("canvas").screenshot({path:`${here}/views/${n}.png`});await p.close()}
await b.close();srv.close()})
