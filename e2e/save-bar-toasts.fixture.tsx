import { useState } from "react"
import { createRoot } from "react-dom/client"
import { PageSaveBar, PageSaveProvider, usePageSave } from "@/components/ui/page-save-bar"
import { Toaster } from "@/components/ui/sonner"
import { toast } from "@/lib/toast"

function Card() {
  const [saved, setSaved] = useState(0)
  usePageSave({ label: "Instructions", count: 1, save: () => setSaved((n) => n + 1), discard: () => {} })
  return <output data-testid="saved">{saved}</output>
}

/** A page's pane with a dock under it, as on the agent page. */
function Page() {
  const [dirty, setDirty] = useState(true)
  const [dock, setDock] = useState(37)
  Object.assign(window, { toast, setDirty, setDock })
  return <PageSaveProvider>
    <div className="fixed inset-0 flex flex-col p-2">
      <div className="relative min-h-0 flex-1 border">{dirty && <Card />}<PageSaveBar /></div>
      <div className="max-md:hidden" style={{ height: dock }} />
    </div>
    <Toaster />
  </PageSaveProvider>
}

createRoot(document.getElementById("root")!).render(<Page />)
