package craftagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Limits every application shares. An adapter may refuse smaller.
const (
	MaxParamsBytes    = 256 << 10
	MaxResultBytes    = 1 << 20
	MaxRequestIDBytes = 128
)

// Saved is what the Store reports for a new version.
type Saved struct {
	Version     int64
	ContentHash string
	AuditID     string
}

// LeaseToken is the agent's edit lease on the document, opaque to the core.
type LeaseToken struct {
	Generation int64
	Holder     string
	Handle     any
}

// Store is the host's versioned document store (mooring.NativeStore for
// every Craft application). Every method enforces the binding's authority
// itself; the core never reads bytes the binding may not read.
type Store interface {
	// Head is the latest version and its bytes.
	Head(ctx context.Context, b Binding) (int64, []byte, error)
	// ReadVersion is the bytes of one saved version.
	ReadVersion(ctx context.Context, b Binding, version int64) ([]byte, error)
	// Save writes candidate as the version after base (compare and swap
	// under the lease) and records rec in the same transaction. A moved
	// head is a *Refusal version_moved.
	Save(ctx context.Context, b Binding, lease LeaseToken, base int64, candidate []byte, rec AuditRecord) (Saved, error)
	// HumanChangedSince reports whether anyone but this agent saved a
	// version after from up to and including to (consent_stale, undo).
	HumanChangedSince(ctx context.Context, b Binding, from, to int64) (bool, error)
}

// Leases takes and gives back the agent's edit lease. Acquire refuses with
// holder_human when the person holds it and the application cannot merge.
type Leases interface {
	Acquire(ctx context.Context, b Binding, mode HandoffMode) (LeaseToken, error)
	Release(ctx context.Context, lease LeaseToken)
}

// Ledger makes writes idempotent and remembers agent versions for undo.
type Ledger interface {
	// Claim reserves requestID for this run and document with the hash of
	// its call. A prior finished outcome is returned to be replayed; a
	// pending one is in_flight; another hash is request_conflict.
	Claim(ctx context.Context, b Binding, requestID, callSHA256 string) (*Outcome, error)
	// Finish stores the final outcome of a claimed request. It never
	// replaces an outcome the saving transaction already finished, except to
	// complete that same saved answer.
	Finish(ctx context.Context, b Binding, requestID string, out Outcome) error
	// Abandon gives a claimed request that is not finished back: the same
	// request_id may run again at once (a refusal that says "same request",
	// a confirmation still to come).
	Abandon(ctx context.Context, b Binding, requestID string) error
	// AgentVersion returns the base of a version this agent saved on this
	// document (for undo), or false.
	AgentVersion(ctx context.Context, b Binding, version int64) (base int64, ok bool, err error)
}

// Auditor records reads (and refusals) that the Store's save does not.
type Auditor interface {
	Record(ctx context.Context, rec AuditRecord) (string, error)
}

// Confirmations keeps the person's answers to writes that change original
// content (Tool.Confirm). Ask stores a pending question for exactly this
// call; Consume accepts a confirmed one once, for exactly this call, and
// refuses with confirmation_pending, confirmation_declined or
// confirmation_invalid otherwise.
type Confirmations interface {
	Ask(ctx context.Context, b Binding, t Tool, call Call, callSHA256, summary string) (Confirmation, error)
	Consume(ctx context.Context, b Binding, t Tool, call Call, callSHA256 string) error
}

// Summarizer is an optional Adapter extension: the one-line, human-readable
// summary the person confirms ("Delete pages 3–5 of Contract.pdf").
// Without it the host's generic summary names the tool and the document.
type Summarizer interface {
	Summarize(ctx context.Context, doc Document, t Tool, call Call) (string, error)
}

// MaxSummaryBytes bounds a confirmation summary.
const MaxSummaryBytes = 500

// Notifier delivers the hand-off event to the document's open editors.
type Notifier interface {
	Publish(ctx context.Context, b Binding, ev HandoffEvent)
}

// Service is the shared machinery. Every dependency is required except the
// Auditor and the Notifier (a nil one records or notifies nothing: test hook).
type Service struct {
	Flags    Flags
	Store    Store
	Leases   Leases
	Ledger   Ledger
	Auditor  Auditor
	Notifier Notifier
	// Confirmations is required for tools with Confirm; without it they are
	// refused (proposal_required).
	Confirmations Confirmations
	Now           func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// gate checks what every call needs: the flag and a bound document of the
// adapter's application.
func (s *Service) gate(ctx context.Context, a Adapter, b Binding) *Refusal {
	if a == nil || b.Document.PageID == "" || b.Document.App != a.App() {
		return Refuse(ReasonNotBound, nil)
	}
	if _, ok := PolicyFor(a.App()); !ok || s.Flags == nil || !s.Flags.Enabled(ctx, b.WorkspaceID, a.App()) {
		return Refuse(ReasonFeatureOff, nil)
	}
	return nil
}

// Catalog builds the document's catalog for this binding.
func (s *Service) Catalog(ctx context.Context, a Adapter, b Binding) (Catalog, error) {
	if r := s.gate(ctx, a, b); r != nil {
		return Catalog{}, r
	}
	p, _ := PolicyFor(a.App())
	engine, err := a.EngineTools(ctx, b.Document)
	if err != nil {
		return Catalog{}, refusalOr(err, ReasonEngine)
	}
	return BuildCatalog(p, b.Document, a.Handoff(b.Document), engine, func(t PolicyTool) (bool, string) {
		return a.Savable(ctx, b.Document, t)
	}, b.Write), nil
}

// Query is a craft_tools request.
type Query struct {
	Text   string
	Limit  int
	Offset int
	// Tool asks for one tool by exact name, with its full schema.
	Tool string
	// Withheld adds the withheld counts.
	Withheld bool
}

// Tools answers craft_tools: a compact, bounded list.
func (s *Service) Tools(ctx context.Context, a Adapter, b Binding, q Query) (SearchResult, error) {
	if q.Offset < 0 || (q.Tool != "" && q.Offset != 0) {
		return SearchResult{}, Refuse(ReasonInvalid, nil)
	}
	c, err := s.Catalog(ctx, a, b)
	if err != nil {
		// Listing tools changes nothing: never outcome_uncertain.
		return SearchResult{}, readRefusal(err)
	}
	res := SearchResult{App: c.App, PageID: b.Document.PageID, Format: c.Format, Version: c.Version, Handoff: c.Handoff, Write: b.Write}
	if q.Tool != "" {
		t, ok := c.Find(q.Tool)
		if !ok {
			if w, withheld := c.FindWithheld(q.Tool); withheld {
				return SearchResult{}, Refuse(ReasonNotSavable, map[string]string{"tool": q.Tool, "withheld": w.Withheld})
			}
			return SearchResult{}, Refuse(ReasonUnknownTool, nil)
		}
		res.Total = 1
		res.Tools = []Compact{compactTool(t)}
		res.Schemas = map[string]any{t.Name: map[string]any{"description": t.Description, "input_schema": t.InputSchema}}
		return res, nil
	}
	res.Tools = rankedTools(c, q.Text)
	if len(res.Tools) == 0 && strings.TrimSpace(q.Text) != "" && len(c.Tools) != 0 {
		// A search in another language (or with no hit) still shows what the
		// document offers rather than an empty list.
		res.Tools = rankedTools(c, "")
		res.Note = NoHitsNote
	} else if b.Write && len(res.Tools) != 0 && !slices.ContainsFunc(res.Tools, func(t Compact) bool { return t.Access != AccessRead }) {
		// A change asked for in words that only reads match (CadCraft QA D15:
		// "move the door" found reads only): offer the writes any word names.
		if extra := WritesMatchingAny(c, q.Text, len(c.Tools), res.Tools); len(extra) != 0 {
			res.Tools = append(res.Tools, extra...)
			res.Note = WritesAddedNote
		}
	}
	res.Total = len(res.Tools)
	start := min(q.Offset, res.Total)
	end := min(start+pageLimit(q.Limit), res.Total)
	res.Tools = res.Tools[start:end]
	if end < res.Total {
		res.NextOffset = end
	}
	if q.Withheld && len(c.Withheld) != 0 {
		res.Withheld = map[string]int{}
		for _, t := range c.Withheld {
			res.Withheld[t.Withheld]++
		}
	}
	return res, nil
}

func refusalOr(err error, reason string) *Refusal {
	if r := AsRefusal(err); r != nil && r.Reason != ReasonEngine {
		return r
	}
	return Refuse(reason, nil)
}

func callSHA(call Call) string {
	raw, _ := json.Marshal(struct {
		Tool   string          `json:"tool"`
		Params json.RawMessage `json:"params"`
		Base   int64           `json:"base"`
	}{call.Tool, call.Params, call.BaseVersion})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Service) refused(ctx context.Context, b Binding, t Tool, call Call, r *Refusal) Outcome {
	out := Outcome{Status: StatusRefused, App: b.Document.App, PageID: b.Document.PageID, Tool: call.Tool, BaseVersion: call.BaseVersion, RequestID: call.RequestID, Refusal: r}
	if s.Auditor != nil && t.Name != "" {
		_, _ = s.Auditor.Record(ctx, AuditRecord{At: s.now(), Binding: b, Tool: t.Name, Class: t.Class, Access: t.Access, RequestID: call.RequestID, BaseVersion: call.BaseVersion, Status: StatusRefused, Reason: r.Reason, ParamsSHA256: callSHA(call)})
	}
	return out
}

// Call answers craft_call. It never returns an error: every failure is an
// Outcome with a Refusal, so the agent always gets the same shape.
func (s *Service) Call(ctx context.Context, a Adapter, b Binding, call Call) Outcome {
	out := s.call(ctx, a, b, call)
	if len(b.Warnings) > 0 && out.Refusal == nil {
		out.Warnings = append(append([]string(nil), b.Warnings...), out.Warnings...)
	}
	return out
}

func (s *Service) call(ctx context.Context, a Adapter, b Binding, call Call) Outcome {
	none := Tool{}
	if len(call.Params) == 0 {
		call.Params = json.RawMessage(`{}`)
	}
	if len(call.Params) > MaxParamsBytes {
		return s.refused(ctx, b, none, call, Refuse(ReasonTooLarge, nil))
	}
	if !json.Valid(call.Params) || call.Params[0] != '{' {
		return s.refused(ctx, b, none, call, Refuse(ReasonInvalid, nil))
	}
	c, err := s.Catalog(ctx, a, b)
	if err != nil {
		return s.refused(ctx, b, none, call, AsRefusal(err))
	}
	t, ok := c.Find(call.Tool)
	if !ok {
		if w, withheld := c.FindWithheld(call.Tool); withheld {
			reason := ReasonNotSavable
			if w.Withheld == WithheldNoWrite {
				reason = ReasonConsent
			}
			return s.refused(ctx, b, w, call, Refuse(reason, map[string]string{"withheld": w.Withheld}))
		}
		return s.refused(ctx, b, none, call, Refuse(ReasonUnknownTool, nil))
	}
	if t.Access == AccessRead {
		return s.read(ctx, a, b, t, call)
	}
	return s.write(ctx, a, b, t, call)
}

func (s *Service) read(ctx context.Context, a Adapter, b Binding, t Tool, call Call) Outcome {
	var current []byte
	if _, self := a.(Committer); !self {
		if s.Store == nil {
			return s.refused(ctx, b, t, call, Refuse(ReasonFeatureOff, nil))
		}
		head, raw, err := s.Store.Head(ctx, b)
		if err != nil {
			return s.refused(ctx, b, t, call, readRefusal(err))
		}
		b.Document.Head, current = head, raw
	}
	result, err := a.Read(ctx, b.Document, call, current)
	if err != nil {
		return s.refused(ctx, b, t, call, readRefusal(err))
	}
	if len(result) > MaxResultBytes {
		return s.refused(ctx, b, t, call, Refuse(ReasonTooLarge, nil))
	}
	out := Outcome{Status: StatusRead, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, Result: result, Version: b.Document.Head}
	if s.Auditor != nil {
		id, err := s.Auditor.Record(ctx, AuditRecord{At: s.now(), Binding: b, Tool: t.Name, Class: t.Class, Access: t.Access, Version: b.Document.Head, Status: StatusRead, ParamsSHA256: callSHA(call)})
		if err != nil {
			// A read that cannot be audited is not released.
			return s.refused(ctx, b, t, call, Refuse(ReasonEngine, nil))
		}
		out.AuditID = id
	}
	return out
}

// readRefusal is the refusal of a read: a read changes nothing, so its
// outcome is never uncertain; an uncertain store or engine answer is an
// engine error.
func readRefusal(err error) *Refusal {
	r := refusalOr(err, ReasonEngine)
	if r.Reason == ReasonUncertain {
		return Refuse(ReasonEngine, r.Detail)
	}
	return r
}

func validRequestID(id string) bool {
	if id == "" || len(id) > MaxRequestIDBytes {
		return false
	}
	for _, r := range id {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

// ValidRequestID reports whether id can name one change or one new document.
func ValidRequestID(id string) bool { return validRequestID(id) }

func (s *Service) write(ctx context.Context, a Adapter, b Binding, t Tool, call Call) (out Outcome) {
	switch {
	case !b.Write:
		return s.refused(ctx, b, t, call, Refuse(ReasonConsent, nil))
	case call.BaseVersion < 1 || !validRequestID(call.RequestID):
		return s.refused(ctx, b, t, call, Refuse(ReasonInvalid, map[string]string{"need": "base_version and request_id"}))
	}
	if committer, ok := a.(Committer); ok {
		if t.Confirm {
			if done, o := s.confirm(ctx, a, b, t, call); done {
				return o
			}
		}
		out, err := committer.Commit(ctx, b, t, call)
		if err != nil {
			return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
		}
		return out
	}
	if s.Store == nil || s.Leases == nil || s.Ledger == nil {
		return s.refused(ctx, b, t, call, Refuse(ReasonFeatureOff, nil))
	}
	// The request is claimed before anything else, the confirmation too: a
	// repeat of a request that already saved replays that answer instead of
	// asking the person again (review H1).
	prior, err := s.Ledger.Claim(ctx, b, call.RequestID, callSHA(call))
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonUncertain))
	}
	if prior != nil {
		replay := *prior
		replay.Replayed = true
		return replay
	}
	if t.Confirm {
		if done, o := s.confirm(ctx, a, b, t, call); done {
			// Nothing ran: a question or a refusal of the confirmation is
			// never this request's final answer.
			_ = s.Ledger.Abandon(context.WithoutCancel(ctx), b, call.RequestID)
			return o
		}
	}
	defer s.settle(ctx, b, call.RequestID, &out)
	head, base, err := s.Store.Head(ctx, b)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	if head != call.BaseVersion {
		return s.refused(ctx, b, t, call, Refuse(ReasonVersionMoved, map[string]int64{"head": head}))
	}
	if b.ConsentVersion > 0 && head > b.ConsentVersion {
		moved, err := s.Store.HumanChangedSince(ctx, b, b.ConsentVersion, head)
		if err != nil {
			return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
		}
		if moved {
			return s.refused(ctx, b, t, call, Refuse(ReasonConsentStale, nil))
		}
	}
	mode := a.Handoff(b.Document)
	lease, err := s.Leases.Acquire(ctx, b, mode)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonHolderHuman))
	}
	defer s.Leases.Release(context.WithoutCancel(ctx), lease)
	// The person's editor may have saved while handing the lease over (7a):
	// never write on bytes read before the lease. The answer is not kept for
	// this request_id, so the agent may read again and use it (review M1).
	if now, _, err := s.Store.Head(ctx, b); err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	} else if now != head {
		_ = s.Ledger.Abandon(context.WithoutCancel(ctx), b, call.RequestID)
		return s.refused(ctx, b, t, call, Refuse(ReasonVersionMoved, map[string]int64{"head": now}))
	}
	cand, err := a.Write(ctx, b.Document, call, base)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	if len(cand.Losses) != 0 {
		return s.refused(ctx, b, t, call, Refuse(ReasonLostFidelity, cand.Losses))
	}
	if cand.Unchanged {
		return Outcome{Status: StatusUnchanged, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, Version: head, BaseVersion: head, RequestID: call.RequestID, Warnings: cand.Warnings}
	}
	if err := a.Verify(ctx, b.Document, t, call, base, cand.Bytes); err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonLostFidelity))
	}
	rec := AuditRecord{At: s.now(), Binding: b, Tool: t.Name, Class: t.Class, Access: t.Access, RequestID: call.RequestID, BaseVersion: head, Status: StatusSaved, Changes: cand.Changes, ParamsSHA256: callSHA(call), Handoff: mode}
	saved, err := s.Store.Save(ctx, b, lease, head, cand.Bytes, rec)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonUncertain))
	}
	out = Outcome{Status: StatusSaved, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, Version: saved.Version, BaseVersion: head, RequestID: call.RequestID, Changes: cand.Changes, Warnings: cand.Warnings, AuditID: saved.AuditID}
	ev := HandoffEvent{Type: HandoffEventType, App: b.Document.App, PageID: b.Document.PageID, Version: strconv.FormatInt(saved.Version, 10), BaseVersion: strconv.FormatInt(head, 10), ContentHash: saved.ContentHash, Mode: mode, Tool: t.Name, RequestID: call.RequestID, Changes: cand.Changes, AgentID: b.AgentID, RunID: b.RunID}
	if mode == HandoffReplay {
		ev.Commands = cand.Commands
	}
	out.Editor = &ev
	if s.Notifier != nil {
		s.Notifier.Publish(context.WithoutCancel(ctx), b, ev)
	}
	return out
}

// settle ends a claimed request. A final answer is kept for replay. An
// uncertain outcome stays claimed (the saving transaction finishes it if the
// version committed). A question to the person, or a refusal that says to
// send the same request again (engine_busy, in_flight), gives the claim back
// so that repeat really runs (review M2).
func (s *Service) settle(ctx context.Context, b Binding, requestID string, out *Outcome) {
	ctx = context.WithoutCancel(ctx)
	switch {
	case out.Status == StatusNeedsConfirmation:
		_ = s.Ledger.Abandon(ctx, b, requestID)
	case out.Refusal == nil:
		_ = s.Ledger.Finish(ctx, b, requestID, *out)
	case out.Refusal.Reason == ReasonUncertain:
	case out.Refusal.Retry == RetrySameRequest, out.Refusal.Reason == ReasonConfirmPending, out.Refusal.Reason == ReasonConfirmInvalid:
		_ = s.Ledger.Abandon(ctx, b, requestID)
	default:
		_ = s.Ledger.Finish(ctx, b, requestID, *out)
	}
}

// Undo saves a new version with the bytes of the version before the agent's
// version. It refuses compare_required when anyone else saved after it: the
// person then decides in Compare. History is never rewritten.
func (s *Service) Undo(ctx context.Context, a Adapter, b Binding, version int64, requestID string) (out Outcome) {
	t := Tool{Name: "undo", Access: AccessWrite, Class: ClassContent}
	call := Call{Tool: "undo", BaseVersion: version, RequestID: requestID}
	if r := s.gate(ctx, a, b); r != nil {
		return s.refused(ctx, b, t, call, r)
	}
	if !b.Write {
		return s.refused(ctx, b, t, call, Refuse(ReasonConsent, nil))
	}
	if !validRequestID(requestID) || version < 2 || s.Store == nil || s.Leases == nil || s.Ledger == nil {
		return s.refused(ctx, b, t, call, Refuse(ReasonInvalid, nil))
	}
	before, ok, err := s.Ledger.AgentVersion(ctx, b, version)
	if err != nil || !ok {
		return s.refused(ctx, b, t, call, Refuse(ReasonNotUndoable, nil))
	}
	prior, err := s.Ledger.Claim(ctx, b, requestID, callSHA(call))
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonUncertain))
	}
	if prior != nil {
		replay := *prior
		replay.Replayed = true
		return replay
	}
	defer s.settle(ctx, b, requestID, &out)
	head, _, err := s.Store.Head(ctx, b)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	if head != version {
		if moved, err := s.Store.HumanChangedSince(ctx, b, version, head); err != nil || moved {
			return s.refused(ctx, b, t, call, Refuse(ReasonCompare, map[string]int64{"head": head}))
		}
		// Only this agent saved since: undo still targets one version only.
		return s.refused(ctx, b, t, call, Refuse(ReasonVersionMoved, map[string]int64{"head": head}))
	}
	restored, err := s.Store.ReadVersion(ctx, b, before)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	mode := a.Handoff(b.Document)
	lease, err := s.Leases.Acquire(ctx, b, mode)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonHolderHuman))
	}
	defer s.Leases.Release(context.WithoutCancel(ctx), lease)
	undo := &UndoInfo{UndoesVersion: version, RestoresVersion: before}
	changes := []Change{{Kind: "undo", Target: "v" + strconv.FormatInt(version, 10)}}
	rec := AuditRecord{At: s.now(), Binding: b, Tool: t.Name, Class: t.Class, Access: t.Access, RequestID: requestID, BaseVersion: head, Status: StatusSaved, Changes: changes, Undo: undo, Handoff: mode}
	saved, err := s.Store.Save(ctx, b, lease, head, restored, rec)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonUncertain))
	}
	// An undo is never replayed: the editor adopts or reloads the bytes.
	if mode == HandoffReplay {
		mode = HandoffReload
	}
	ev := HandoffEvent{Type: HandoffEventType, App: b.Document.App, PageID: b.Document.PageID, Version: strconv.FormatInt(saved.Version, 10), BaseVersion: strconv.FormatInt(head, 10), ContentHash: saved.ContentHash, Mode: mode, Tool: t.Name, RequestID: requestID, Changes: changes, AgentID: b.AgentID, RunID: b.RunID, Undo: undo}
	if s.Notifier != nil {
		s.Notifier.Publish(context.WithoutCancel(ctx), b, ev)
	}
	return Outcome{Status: StatusSaved, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, Version: saved.Version, BaseVersion: head, RequestID: requestID, Changes: changes, AuditID: saved.AuditID, Undo: undo, Editor: &ev}
}

// confirm runs the person's confirmation of a Tool.Confirm write. Without a
// confirmation_id it asks (needs_confirmation, nothing runs); with one it
// consumes the person's yes for exactly this call, or refuses.
func (s *Service) confirm(ctx context.Context, a Adapter, b Binding, t Tool, call Call) (bool, Outcome) {
	if s.Confirmations == nil {
		return true, s.refused(ctx, b, t, call, Refuse(ReasonProposal, nil))
	}
	sha := callSHA(call)
	if call.ConfirmationID != "" {
		if err := s.Confirmations.Consume(ctx, b, t, call, sha); err != nil {
			return true, s.refused(ctx, b, t, call, refusalOr(err, ReasonConfirmInvalid))
		}
		return false, Outcome{}
	}
	if s.Store != nil {
		head, _, err := s.Store.Head(ctx, b)
		if err != nil {
			return true, s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
		}
		if head != call.BaseVersion {
			return true, s.refused(ctx, b, t, call, Refuse(ReasonVersionMoved, map[string]int64{"head": head}))
		}
	}
	summary := ""
	if sum, ok := a.(Summarizer); ok {
		summary, _ = sum.Summarize(ctx, b.Document, t, call)
	}
	if summary == "" {
		name := b.Document.Name
		if name == "" {
			name = "this document"
		}
		summary = "Run " + t.Name + " on " + name + " (changes its original content)"
	}
	if len(summary) > MaxSummaryBytes {
		summary = strings.ToValidUTF8(summary[:MaxSummaryBytes], "")
	}
	c, err := s.Confirmations.Ask(ctx, b, t, call, sha, summary)
	if err != nil {
		return true, s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	return true, Outcome{Status: StatusNeedsConfirmation, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, BaseVersion: call.BaseVersion, RequestID: call.RequestID, Confirmation: &c}
}
