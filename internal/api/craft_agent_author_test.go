package api

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// craftAuthorApp notes whose call a write is.
type craftAuthorApp struct {
	craftagent.Adapter
	author *string
}

func (a craftAuthorApp) Write(ctx context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (craftagent.Candidate, error) {
	*a.author = craftagent.Author(ctx)
	return a.Adapter.Write(ctx, doc, call, current)
}

// A tracked change is signed with the agent's name as the workspace has it.
func TestAWriteKnowsTheNameOfItsAgent(t *testing.T) {
	r := newCraftPictureRig(t, "word")
	var author string
	reg := &craftagent.Registry{}
	if err := reg.Register(craftAuthorApp{craftCreateWord{}, &author}); err != nil {
		t.Fatal(err)
	}
	r.m.config.CraftAgents = reg
	mustExec(t, r.db, `UPDATE agents SET name='Jana Nová' WHERE id=?`, r.a.AgentID)
	page := r.create(t, "word", "Nabídka", "", "author-1").PageID
	r.tools(r.a.RunID, map[string]any{"op": "call", "doc": page, "tool": r.tool, "params": map[string]any{}, "base_version": 1, "request_id": "author-2"})
	if author != "Jana Nová" {
		t.Errorf("the write is by %q", author)
	}
}
