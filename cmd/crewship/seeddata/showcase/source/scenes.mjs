import fs from "node:fs"; import path from "node:path"; import {createRequire} from "node:module"
const [root,here]=process.argv.slice(2);const {chromium}=createRequire(root+"/package.json")("@playwright/test")
fs.writeFileSync(here+"/scenes.tmp.html",fs.readFileSync(here+"/scenes.html","utf8").replaceAll("FONTS","file://"+root+"/public/fonts"))
const b=await chromium.launch(),p=await b.newPage({viewport:{width:1200,height:5400}});await p.goto("file://"+here+"/scenes.tmp.html");await p.evaluate(()=>document.fonts.ready);await p.waitForTimeout(300)
const names=["ask","remember","repeat","own","check","share"];for(let i=0;i<6;i++)await p.locator("#s"+i).screenshot({path:`${here}/art/${names[i]}.png`});await p.screenshot({path:here+"/art/all.png",fullPage:true});await b.close()
