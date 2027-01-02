import {WASI} from "node:wasi";import fs from "node:fs"
const [app,dir,...args]=process.argv.slice(2);const w=new WASI({version:"preview1",args:[app,...args],env:{},preopens:{"/w":dir},returnOnExit:true})
const {instance}=await WebAssembly.instantiate(fs.readFileSync(new URL(app+".wasm",import.meta.url)),w.getImportObject());process.exitCode=w.start(instance)
