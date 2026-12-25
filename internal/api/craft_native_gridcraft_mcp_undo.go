package api

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

type craftHostedUndo struct {
	candidate         []byte
	commands          []json.RawMessage
	restored, skipped int
}

// prepareHostedWorkbookUndo can apply one rectangular typed inverse in the
// worker that reads the current head. The caller only tries this when the agent
// version is still the head. Unsupported inverses use the legacy Undo path.
func prepareHostedWorkbookUndo(ctx context.Context, manager *craftsession.Manager, key craftsession.HostedWorkbookKey, profile CraftNativeDocumentProfile, base []byte, ops, inverse json.RawMessage) (*craftHostedUndo, error) {
	reads, ok := craftUndoReads(ops)
	if !ok || len(reads) != 1 {
		return nil, nil
	}
	session, closeSession, err := manager.OpenHostedWrite(ctx, key, func() ([]byte, error) { return base, nil })
	if errors.Is(err, craftsession.ErrBusy) {
		return nil, err
	}
	if err != nil {
		return nil, ctx.Err()
	}
	defer closeSession()

	current, ok := craftUndoReadValues(ctx, gridCraftMCPUndoReader{session}.inspect, profile, base, ops, false)
	if !ok {
		return nil, ctx.Err()
	}
	commands, restored, skipped, ok := craftUndoCommands(ops, inverse, current, current, craftUndoTouched{})
	if !ok || len(commands) != 1 {
		return nil, nil
	}
	var command craftUndoOp
	if json.Unmarshal(commands[0], &command) != nil || command.Command != "range.setValues" {
		return nil, nil
	}
	address, err := nativeAgentSheetAddress("", command.Params, "range")
	if err != nil {
		return nil, nil
	}
	args, _ := json.Marshal(map[string]any{"range": address, "values": command.Params["values"]})
	raw, _ := json.Marshal(gridCraftMCPToolCall{Name: "write_range", Arguments: args})
	call, reason := parseGridCraftMCPTool(raw, true)
	if reason != "" {
		return nil, nil
	}
	plan, err := gridCraftMCPPlan(ctx, session, call)
	if err != nil {
		return nil, ctx.Err()
	}
	candidate, err := gridCraftMCPApplyPlan(ctx, session, closeSession, base, call, plan, nil, nil)
	if err != nil {
		return nil, ctx.Err()
	}
	sent, _ := json.Marshal(commands)
	expected, ok := craftAppliedFormulaInputs(sent)
	if !ok || craftVerifyFormulaInputs(candidate, expected) != nil {
		return nil, nil
	}
	return &craftHostedUndo{candidate: candidate, commands: commands, restored: restored, skipped: skipped}, nil
}
