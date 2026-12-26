import { AgentActivityLine } from "@/components/features/pages/agent-activity-line"
import { Button } from "@/components/ui/button"

/** Offered under an App that has something typed in it, instead of changing it under the person's hands. */
export function NewVersion({ onShow, note }: { onShow: () => void; note?: string }) {
  return <div data-new-version="" className="flex h-7 shrink-0 items-center gap-2 border-t bg-background px-3 coarse:h-[45px]">
    <AgentActivityLine text={note ? `New version ready. ${note}` : "New version ready"} />
    <Button type="button" size="xs" variant="secondary" className="h-5 shrink-0 coarse:h-[44px]" onClick={onShow}>Show</Button>
  </div>
}
