import { RefreshCw } from "lucide-react"

export function SavedBehindRun({ onSendAgain }: { onSendAgain?: () => void }) {
  return (
    <div className="text-body text-muted-foreground">
      <p>Message saved. It didn’t run because an earlier run was unresolved.</p>
      {onSendAgain && <button type="button" className="py-2 coarse:min-h-[44px] font-medium text-foreground underline underline-offset-4" onClick={onSendAgain}>Send again</button>}
    </div>
  )
}

export function RunCheck({ checking, failed, onCheck }: {
  checking: boolean
  failed: boolean
  onCheck: () => void
}) {
  return (
    <div className="flex flex-wrap items-center gap-x-3 text-body">
      <button type="button" disabled={checking} onClick={onCheck}
        className="inline-flex py-2 coarse:min-h-[44px] items-center gap-2 rounded-lg border bg-background px-3 font-medium text-foreground hover:bg-muted disabled:opacity-60">
        <RefreshCw aria-hidden="true" className="size-4" />
        {checking ? "Checking…" : "Check status"}
      </button>
      <span role="status" className="text-muted-foreground">
        {failed && !checking ? "Couldn’t check the run. Nothing was resent." : "Checking won’t resend your message."}
      </span>
    </div>
  )
}
