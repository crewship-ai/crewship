// @vitest-environment node
// A Word document's metadata stream also says when the agent saved a version (craft_agent_commit) and while it works
// (craft_agent_presence). The client passes them on, checked; they never stand in for a lease, and a malformed one or
// one for another document or a Sheet ends the stream as before.
import {describe,expect,it,vi} from "vitest"
import {createNativeDocumentClient} from "./native-document-client"

const commit='{"id":"op1","application":"wordcraft","page_id":"page","run_id":"r","chat_id":"c","engine_pin":"e","tool":"append_text","base_version":"2","version":"3","undoable":true}'
const presence='{"application":"wordcraft","page_id":"page","operations":[{"op_id":"o","run_id":"r","agent":{"id":"a","name":"Riley"},"phase":"started","kind":"write","ranges":[],"ttl_ms":5000}]}'
const lease='{"mine":false,"can_write":false}'

async function stream(application:string,blocks:[string,string][]){
 const send=vi.fn(async(input:RequestInfo|URL)=>{
  const path=String(input)
  if(path.includes('/sessions?'))return new Response(JSON.stringify({session_token:"b".repeat(64),session_id:"s",application_id:application,page_id:"page"}))
  if(path.includes('/events?'))return new Response(blocks.map(([event,data])=>`event: ${event}\ndata: ${data}\n\n`).join(''),{headers:{'Content-Type':'text/event-stream'}})
  throw Error('unexpected native route '+path)
 })
 const client=createNativeDocumentClient({workspaceId:"ws",pageId:"page",fetch:send,bearer:()=>true})
 const messages:unknown[]=[]
 await client.open(new AbortController().signal)
 const result=client.events(new AbortController().signal,(event,value)=>messages.push([event,value])).then(()=>'ended',(error:Error)=>error.message)
 const ended=await Promise.race([result,new Promise(done=>setTimeout(()=>done('pending'),300))])
 client.close()
 return {messages,ended}
}

describe('Word agent events on the metadata stream',()=>{
 it('passes the agent version and its work in progress on beside the lease',async()=>{
  const {messages,ended}=await stream('wordcraft',[['lease',lease],['craft_agent_presence',presence],['craft_agent_commit',commit]])
  expect(messages.map(m=>(m as [string])[0])).toEqual(['lease','craft_agent_presence','craft_agent_commit'])
  expect((messages[2] as [string,Record<string,unknown>])[1]).toMatchObject({version:'3',base_version:'2',page_id:'page'})
  expect(ended).not.toBe('invalid_native_stream')
 })
 it('refuses them for a Sheet',async()=>{
  const {ended}=await stream('gridcraft',[['lease',lease],['craft_agent_commit',commit]])
  expect(ended).toBe('invalid_native_stream')
 })
 it.each([
  ['another document',commit.replace('"page_id":"page"','"page_id":"other"')],
  ['a version not after its base',commit.replace('"version":"3"','"version":"2"')],
  ['no version',commit.replace('"version":"3",','')],
  ['another application',commit.replace('"application":"wordcraft"','"application":"gridcraft"')],
 ])('refuses a commit for %s',async(_,data)=>{
  const {messages,ended}=await stream('wordcraft',[['lease',lease],['craft_agent_commit',data]])
  expect(ended).toBe('invalid_native_stream')
  expect(messages).toHaveLength(1)
 })
 it('refuses presence without its operations',async()=>{
  const {ended}=await stream('wordcraft',[['craft_agent_presence','{"application":"wordcraft","page_id":"page"}']])
  expect(ended).toBe('invalid_native_stream')
 })
})
