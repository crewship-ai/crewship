package orchestrator

import "context"

// EmitJournal records e in the Crew Journal. Callers outside the
// orchestrator (the chat bridge) use it for failures that happen before a
// run exists, so the journal a message points to is not empty. Best-effort,
// like the orchestrator's own emits.
func (o *Orchestrator) EmitJournal(ctx context.Context, e JournalEntry) {
	if o == nil {
		return
	}
	_, _ = o.getJournal().Emit(ctx, e)
}
