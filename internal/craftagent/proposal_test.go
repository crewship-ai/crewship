package craftagent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
)

type proposals struct {
	bases     []int64
	summaries []string
	bytes     [][]byte
	err       error
}

func (p *proposals) Propose(_ context.Context, _ craftagent.Binding, base int64, summary string, candidate []byte, rec craftagent.AuditRecord) (string, error) {
	if p.err != nil {
		return "", p.err
	}
	p.bases, p.summaries, p.bytes = append(p.bases, base), append(p.summaries, summary), append(p.bytes, candidate)
	return "proposal-" + rec.RequestID, nil
}

// What may not be saved directly becomes a proposal, and the document stays.
func TestAChangeBecomesAProposal(t *testing.T) {
	call := craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"!"}`), BaseVersion: 1, RequestID: "q"}
	for name, set := range map[string]func(*craftagent.Service, *craftagenttest.Store, *craftagenttest.Leases, *craftagent.Binding){
		"the binding only proposes": func(_ *craftagent.Service, _ *craftagenttest.Store, _ *craftagenttest.Leases, b *craftagent.Binding) {
			b.Propose = true
		},
		"a person is editing": func(_ *craftagent.Service, _ *craftagenttest.Store, l *craftagenttest.Leases, _ *craftagent.Binding) {
			l.HumanHolds = true
		},
		"shared while the call ran": func(_ *craftagent.Service, s *craftagenttest.Store, _ *craftagenttest.Leases, _ *craftagent.Binding) {
			s.FailSave = craftagent.Refuse(craftagent.ReasonProposal, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, st, le, _, _ := craftagenttest.Service("gridcraft", []byte("doc"))
			p := &proposals{}
			svc.Proposals = p
			b := binding(true)
			set(svc, st, le, &b)
			out := svc.Call(t.Context(), textAdapter{engine: engineAll(), savable: true}, b, call)
			if out.Status != craftagent.StatusProposed || out.ProposalID != "proposal-q" || out.Version != 1 || len(st.Versions) != 1 {
				t.Fatalf("%+v %+v, %d versions", out, out.Refusal, len(st.Versions))
			}
			if string(p.bytes[0]) != "doc!" || p.bases[0] != 1 || p.summaries[0] != "Set cell" {
				t.Fatal(string(p.bytes[0]), p.bases, p.summaries)
			}
			if again := svc.Call(t.Context(), textAdapter{engine: engineAll(), savable: true}, b, call); !again.Replayed || again.ProposalID != out.ProposalID || len(p.bytes) != 1 {
				t.Fatalf("the same request proposed twice: %+v", again)
			}
		})
	}
}

// A proposal passes the same checks as a save, and without a place for
// proposals nothing changes for a chat.
func TestAProposalIsCheckedLikeASave(t *testing.T) {
	call := craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"!"}`), BaseVersion: 1, RequestID: "q"}
	run := func(a craftagent.Adapter, call craftagent.Call, write bool, to craftagent.Proposals) craftagent.Outcome {
		svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("doc"))
		svc.Proposals = to
		b := binding(write)
		b.Propose = true
		return svc.Call(t.Context(), a, b, call)
	}
	ok := textAdapter{engine: engineAll(), savable: true}
	p := &proposals{}
	if out := run(textAdapter{engine: engineAll(), savable: true, lose: true}, call, true, p); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity {
		t.Fatalf("losses: %+v", out)
	}
	if out := run(textAdapter{engine: engineAll(), savable: true, verify: craftagent.Refuse(craftagent.ReasonInvalid, nil)}, call, true, p); out.Refusal == nil {
		t.Fatalf("unverified: %+v", out)
	}
	old := call
	old.BaseVersion = 7
	if out := run(ok, old, true, p); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonVersionMoved {
		t.Fatalf("old base: %+v", out)
	}
	if out := run(ok, call, false, p); out.Refusal == nil {
		t.Fatalf("without the right to change: %+v", out)
	}
	if len(p.bytes) != 0 {
		t.Fatal("a refused change was proposed")
	}
	if out := run(ok, call, true, &proposals{err: context.DeadlineExceeded}); out.Refusal == nil || out.Refusal.Retry != craftagent.RetrySameRequest || strings.Contains(out.Refusal.Message, "may have been saved") {
		t.Fatalf("a proposal that was not recorded: %+v", out.Refusal)
	}
}
