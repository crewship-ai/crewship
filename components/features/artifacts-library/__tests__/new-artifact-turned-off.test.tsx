import {cleanup,fireEvent,render,renderHook,screen,waitFor} from '@testing-library/react'
import {QueryClient,QueryClientProvider} from '@tanstack/react-query'
import {afterEach,expect,it,vi} from 'vitest'
import {useDocumentsAvailability} from '@/hooks/use-documents-availability'
import {NewArtifactButton,newArtifactReasons,NOT_READY,NOT_YET,TURNED_OFF,type NewArtifactPrefs} from '../new-artifact-button'

const m=vi.hoisted(()=>({fetch:vi.fn()}))
vi.mock('@/lib/api-fetch',()=>({apiFetch:m.fetch}))

// #5381: a Word or Sheet the instance administrator turned off (or is
// draining) says so in the New artifact menu, not "not available yet".
afterEach(cleanup)
const prefs:NewArtifactPrefs={pins:['docs','word'],recent:[],toggle:()=>'unavailable',move:()=>{},reset:()=>{},record:()=>{},guide:false,setGuide:()=>{}}

it.each([
 ['draining',{wordcraft:'draining',gridcraft:'open'},{word:TURNED_OFF}],
 ['closed',{wordcraft:'open',gridcraft:'closed'},{sheet:TURNED_OFF}],
 ['open',{wordcraft:'open',gridcraft:'open'},{}],
 ['unknown',{},{}],
 ['presentation',{pdfcraft:'closed',deckcraft:'closed'},{pdf:TURNED_OFF,presentation:NOT_YET}],
 ['closed file',{pdfcraft:'closed',cadcraft:'draining',figcraft:'open'},{pdf:TURNED_OFF,cad:TURNED_OFF}],
])('maps a %s application to its reason',(_,modes,want)=>{
 expect(newArtifactReasons(modes)).toEqual(want)
})

it('says an application that is on but cannot make a file is not ready',()=>{
 const open={wordcraft:'open',gridcraft:'open',pdfcraft:'open',cadcraft:'open',figcraft:'open'}
 expect(newArtifactReasons(open,{wordcraft:true,gridcraft:false,pdfcraft:false,cadcraft:true,figcraft:false})).toEqual({sheet:NOT_READY,pdf:NOT_READY,fig:NOT_READY})
 // A mode the server did not report proves nothing.
 expect(newArtifactReasons({},{pdfcraft:false})).toEqual({})
})

it.each([
 ['closed','Turned off on this server; ask an administrator to turn it on'],
 ['open','Not ready on this server; ask an administrator to check it'],
])('gives PDF, CAD and FigCraft a reason and the next step when %s',(mode,want)=>{
 render(<NewArtifactButton entries={[{kind:'docs',flow:'docs'}]} prefs={{...prefs,pins:['pdf','cad','fig']}} onNew={vi.fn()} open onOpenChange={()=>{}}
  reasons={newArtifactReasons({pdfcraft:mode,cadcraft:mode,figcraft:mode},{pdfcraft:false,cadcraft:false,figcraft:false})}/>)
 for(const name of ['New PDF','New CAD','New FigCraft'])expect(screen.getByRole('button',{name}).getAttribute('title')).toBe(want)
})

it('says an administrator turned Word off, on the row and when it is chosen',()=>{
 render(<NewArtifactButton entries={[{kind:'docs',flow:'docs'}]} prefs={prefs} onNew={vi.fn()} open onOpenChange={()=>{}}
  reasons={newArtifactReasons({wordcraft:'draining'})}/>)
 const word=screen.getByRole('button',{name:'New Word'})
 expect(word.getAttribute('title')).toBe('Turned off on this server; ask an administrator to turn it on')
 fireEvent.click(word)
 expect(screen.getByRole('status').textContent).toBe('Word: turned off on this server; ask an administrator to turn it on')
})

it('names the next step for a Craft kind without a known reason',()=>{
 render(<NewArtifactButton entries={[{kind:'docs',flow:'docs'}]} prefs={prefs} onNew={vi.fn()} open onOpenChange={()=>{}}/>)
 expect(screen.getByRole('button',{name:'New Word'}).getAttribute('title')).toBe('Not available in this workspace yet; ask an administrator')
})

it('reads each application mode from the documents status, and nothing it does not know',async()=>{
 m.fetch.mockResolvedValue(new Response(JSON.stringify({enabled:true,applications:{wordcraft:'draining',gridcraft:'sideways',pdfcraft:'closed',agents:'open'}})))
 const client=new QueryClient()
 const {result}=renderHook(()=>useDocumentsAvailability('ws1'),{wrapper:({children})=><QueryClientProvider client={client}>{children}</QueryClientProvider>})
 await waitFor(()=>expect(result.current.applications).toEqual({wordcraft:'draining',pdfcraft:'closed'}))
})

it('shows Presentation as off with its reason while the server has no DeckCraft, and starts nothing',async()=>{
 m.fetch.mockResolvedValue(new Response(JSON.stringify({enabled:true,applications:{deckcraft:'open'},craft_files:{deckcraft:false,pdfcraft:true}})))
 const client=new QueryClient()
 const {result}=renderHook(()=>useDocumentsAvailability('ws1'),{wrapper:({children})=><QueryClientProvider client={client}>{children}</QueryClientProvider>})
 await waitFor(()=>expect(result.current.applications).toEqual({deckcraft:'open'}))
 expect(result.current.craftFiles).toEqual({pdfcraft:true})
 const onNew=vi.fn()
 render(<NewArtifactButton entries={[{kind:'word',flow:'word'}]} prefs={{...prefs,pins:['presentation']}} onNew={onNew} open onOpenChange={()=>{}}
  reasons={newArtifactReasons(result.current.applications,{deckcraft:result.current.craftFiles.deckcraft===true})}/>)
 const row=screen.getByRole('button',{name:'New Presentation'})
 expect(row.getAttribute('title')).toBe(NOT_READY)
 fireEvent.click(row)
 expect(screen.getByRole('status').textContent).toBe('Presentation: not ready on this server; ask an administrator to check it')
 expect(onNew).not.toHaveBeenCalled()
})
