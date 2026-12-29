package craftagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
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

// Copier is an Adapter whose write may go to a new document when saving it
// over the original would lose something.
type Copier interface {
	// WriteCopy is Write that also returns the bytes of a result with losses.
	WriteCopy(ctx context.Context, doc Document, call Call, base []byte) (Candidate, error)
}

// Copies makes the new document of a write with Call.CopyAs, under the same
// rights as any document an agent creates. The same request makes one: the
// transaction that stores the copy finishes the claimed request with answer,
// completed with the copy, so a crash after it can't lead to a second one. An
// error means that no copy was made, or that the request is finished.
type Copies interface {
	CreateCopy(ctx context.Context, b Binding, name, callSHA256 string, content []byte, answer Outcome) (Copy, error)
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
//
// OwnDocument says that nobody needs to be asked: the binding's agent created
// the document empty in this chat, its person has not turned its edits off,
// and every version up to version is that agent's. Only the host's own records
// decide, nothing the agent says.
type Confirmations interface {
	OwnDocument(ctx context.Context, b Binding, version int64) (bool, error)
	Ask(ctx context.Context, b Binding, t Tool, call Call, callSHA256, summary string) (Confirmation, error)
	Consume(ctx context.Context, b Binding, t Tool, call Call, callSHA256 string) error
}

// FileQuestions decides about the files a change puts into the document
// (Candidate.Files), or into its copy when copyAs is not "". FileQuestion is
// what the person must confirm first, at most MaxSummaryBytes, or "" when there
// is nothing to ask. It refuses files that may not go there at all.
type FileQuestions interface {
	FileQuestion(ctx context.Context, b Binding, copyAs string) (string, error)
}

// Proposals keeps a finished change for a person to accept or reject; the
// document stays as it is. A later proposal of the same run replaces its
// earlier one, which it contains.
type Proposals interface {
	Propose(ctx context.Context, b Binding, base int64, summary string, candidate []byte, rec AuditRecord) (string, error)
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
	// Sharing asks about the files a change uses; nil: nobody is asked.
	Sharing FileQuestions
	// Copies is optional; without it copy_as is refused.
	Copies Copies
	// Proposals is optional. With it a change that may not be saved directly
	// (Binding.Propose, a Confirm tool, a document a person is editing) becomes
	// a proposal instead of a refusal or a question.
	Proposals Proposals
	Now       func() time.Time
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
		return SearchResult{}, Refuse(ReasonInvalid, map[string]string{"problem": "offset is 0 or more, and is not used together with tool"})
	}
	c, err := s.Catalog(ctx, a, b)
	if err != nil {
		// Listing tools changes nothing: never outcome_uncertain.
		return SearchResult{}, readRefusal(err)
	}
	if s.Confirmations != nil && slices.ContainsFunc(c.Tools, func(t Tool) bool { return t.Confirm }) {
		// The list says what a call will really ask; after an error, that it asks.
		if own, err := s.Confirmations.OwnDocument(ctx, b, c.Version); err == nil && own {
			c.Tools = slices.Clone(c.Tools)
			for i := range c.Tools {
				c.Tools[i].Confirm = false
			}
		}
	}
	res := SearchResult{App: c.App, PageID: b.Document.PageID, Format: c.Format, Version: c.Version, Handoff: c.Handoff, Write: b.Write}
	if q.Tool != "" {
		t, ok := c.Find(q.Tool)
		if !ok {
			if w, withheld := c.FindWithheld(q.Tool); withheld {
				return SearchResult{}, useInstead(Refuse(ReasonNotSavable, map[string]string{"tool": q.Tool, "withheld": w.Withheld}), w)
			}
			return SearchResult{}, c.unknownTool(q.Tool)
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
	r := AsRefusal(err)
	if r == nil {
		return Refuse(reason, nil)
	}
	if r.Reason != ReasonEngine {
		return r
	}
	// The cause of an engine error stays here. Only a message and a hint an adapter wrote for the agent go out.
	if r.Message == reasonText[ReasonEngine].message {
		return Refuse(reason, nil)
	}
	out := *r
	out.Detail = nil
	return &out
}

func callSHA(call Call) string {
	raw, _ := json.Marshal(struct {
		Tool   string          `json:"tool"`
		Params json.RawMessage `json:"params"`
		Base   int64           `json:"base"`
		CopyAs string          `json:"copy_as,omitempty"`
	}{call.Tool, call.Params, call.BaseVersion, call.CopyAs})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Service) refused(ctx context.Context, b Binding, t Tool, call Call, r *Refusal) Outcome {
	r = r.withSchema(t, call.Params)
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
		return s.refused(ctx, b, none, call, Refuse(ReasonInvalid, map[string]string{"problem": "params must be a JSON object"}))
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
			return s.refused(ctx, b, w, call, useInstead(Refuse(reason, map[string]string{"withheld": w.Withheld}), w))
		}
		return s.refused(ctx, b, none, call, c.unknownTool(call.Tool))
	}
	if t.Access == AccessRead {
		out := s.read(ctx, a, b, t, call)
		c.next(b, t.Name, &out)
		return out
	}
	return s.write(ctx, a, b, t, call)
}

// useInstead names the tool to call in place of one withheld for it, or says that
// this server lacks the tool: then nothing is wrong with the document or the call.
func useInstead(r *Refusal, w Tool) *Refusal {
	if name, ok := strings.CutPrefix(w.Withheld, WithheldUse); ok {
		r.Message = "This document has a better tool for that; nothing was changed."
		r.Hint = "Call " + name + " instead, with a new request_id. craft_tools with tool " + name + " gives its schema."
	}
	if w.Withheld == WithheldNotInEngine || w.Withheld == WithheldHostDisabled {
		r.Message = "This server does not offer that tool for this document; nothing was changed."
		r.Hint = "Do what the offered tools can do. Tell the person what is left, and that an administrator can check whether a newer version of this editor is needed or the feature is turned off. Do not rebuild the document to get around it."
	}
	return r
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
	// What is wrong with the call around the parameters is not in the schema.
	bare := t
	bare.InputSchema = nil
	switch {
	case !b.Write:
		return s.refused(ctx, b, t, call, Refuse(ReasonConsent, nil))
	case call.BaseVersion < 1 || !validRequestID(call.RequestID):
		return s.refused(ctx, b, bare, call, Refuse(ReasonInvalid, map[string]string{"need": "base_version and request_id"}))
	}
	copier, copies := copierOf(a)
	b.Document.Untouched = false
	copies = copies && s.Copies != nil
	if call.CopyAs != "" && !copies {
		return s.refused(ctx, b, bare, call, Refuse(ReasonInvalid, map[string]string{"error": "copy_as works only in a presentation"}))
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
		out.Refusal = out.Refusal.withSchema(t, call.Params)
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
	propose := s.Proposals != nil && (b.Propose || t.Confirm)
	if t.Confirm && !propose {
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
	b.Document.Untouched = b.Source == SourceCreated && head == 1
	if b.ConsentVersion > 0 && head > b.ConsentVersion {
		moved, err := s.Store.HumanChangedSince(ctx, b, b.ConsentVersion, head)
		if err != nil {
			return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
		}
		if moved {
			return s.refused(ctx, b, t, call, Refuse(ReasonConsentStale, nil))
		}
	}
	if call.CopyAs != "" {
		return s.copy(ctx, copier, b, t, call, base)
	}
	// The engine works before the lease is taken: a lease lasts 15 s and nobody
	// renews this one, while an engine may need longer for a large document. It
	// also keeps the person's editor locked for the save alone.
	cand, err := a.Write(ctx, b.Document, call, base)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	if len(cand.Losses) != 0 {
		return s.refused(ctx, b, t, call, lostFidelity(cand.Losses, copies))
	}
	if cand.Unchanged {
		return Outcome{Status: StatusUnchanged, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, Version: head, BaseVersion: head, RequestID: call.RequestID, Warnings: cand.Warnings}
	}
	if err := a.Verify(ctx, b.Document, t, call, base, cand.Bytes); err != nil {
		r := refusalOr(err, ReasonLostFidelity)
		if r.Reason == ReasonLostFidelity {
			r = lostFidelity(r.Detail, copies)
		}
		return s.refused(ctx, b, t, call, r)
	}
	if propose {
		return s.propose(ctx, a, b, t, call, cand)
	}
	if asked, o := s.askAboutFiles(ctx, b, t, call, cand); asked {
		return o
	}
	mode := a.Handoff(b.Document)
	lease, err := s.Leases.Acquire(ctx, b, mode)
	if err != nil {
		r := refusalOr(err, ReasonHolderHuman)
		if s.Proposals != nil && r.Reason == ReasonHolderHuman && ctx.Err() == nil {
			return s.propose(ctx, a, b, t, call, cand)
		}
		return s.refused(ctx, b, t, call, r)
	}
	defer s.Leases.Release(context.WithoutCancel(ctx), lease)
	// The person may have saved since, for one while their editor handed the
	// lease over (7a): a result made from an older version is never saved. The
	// answer is not kept for this request_id, so the agent may read again and
	// use it (review M1).
	if now, _, err := s.Store.Head(ctx, b); err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	} else if now != head {
		_ = s.Ledger.Abandon(context.WithoutCancel(ctx), b, call.RequestID)
		return s.refused(ctx, b, t, call, Refuse(ReasonVersionMoved, map[string]int64{"head": now}))
	}
	rec := AuditRecord{At: s.now(), Binding: b, Tool: t.Name, Class: t.Class, Access: t.Access, RequestID: call.RequestID, BaseVersion: head, Status: StatusSaved, Changes: cand.Changes, ParamsSHA256: callSHA(call), Handoff: mode}
	saved, err := s.Store.Save(ctx, b, lease, head, cand.Bytes, rec)
	if err != nil {
		r := refusalOr(err, ReasonUncertain)
		if s.Proposals != nil && r.Reason == ReasonProposal {
			// Shared since the binding was made.
			return s.propose(ctx, a, b, t, call, cand)
		}
		return s.refused(ctx, b, t, call, r)
	}
	out = Outcome{Status: StatusSaved, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, Version: saved.Version, BaseVersion: head, RequestID: call.RequestID, Changes: cand.Changes, Stored: cand.Stored, Warnings: cand.Warnings, Files: cand.Files, AuditID: saved.AuditID}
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

// propose records the finished change for a person to decide about.
func (s *Service) propose(ctx context.Context, a Adapter, b Binding, t Tool, call Call, cand Candidate) Outcome {
	rec := AuditRecord{At: s.now(), Binding: b, Tool: t.Name, Class: t.Class, Access: t.Access, RequestID: call.RequestID, BaseVersion: call.BaseVersion, Status: StatusProposed, Changes: cand.Changes, ParamsSHA256: callSHA(call)}
	summary := summarize(ctx, a, b, t, call)
	if summary == "" {
		// The person reads it above Accept: "Replace text".
		name := strings.ReplaceAll(t.Name, "_", " ")
		summary = strings.ToUpper(name[:1]) + name[1:]
	}
	id, err := s.Proposals.Propose(ctx, b, call.BaseVersion, summary, cand.Bytes, rec)
	if err != nil {
		r := refusalOr(err, ReasonBusy)
		if r.Reason == ReasonUncertain {
			// The document is unchanged either way, and the same request
			// records one proposal only.
			r = Refuse(ReasonBusy, nil)
		}
		return s.refused(ctx, b, t, call, r)
	}
	return Outcome{Status: StatusProposed, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, Version: call.BaseVersion, BaseVersion: call.BaseVersion, RequestID: call.RequestID, Changes: cand.Changes, Warnings: cand.Warnings, Files: cand.Files, ProposalID: id}
}

// summarize is the adapter's one-line description of a call, or "".
func summarize(ctx context.Context, a Adapter, b Binding, t Tool, call Call) string {
	summary := ""
	if sum, ok := a.(Summarizer); ok {
		summary, _ = sum.Summarize(ctx, b.Document, t, call)
	}
	if len(summary) > MaxSummaryBytes {
		summary = strings.ToValidUTF8(summary[:MaxSummaryBytes], "")
	}
	return summary
}

// lostFidelity refuses a save that would lose something and, where the result
// may go to a copy, says how.
func lostFidelity(losses any, copies bool) *Refusal {
	r := Refuse(ReasonLostFidelity, losses)
	if copies {
		r.Hint = "Tell the person which part. To keep the result anyway, send the call again with copy_as (a name) and a new request_id: it makes a new document from the last saved version, without what the person has not saved yet, and leaves this one as it is."
	}
	return r
}

// copy puts the result of a write into a new document. It takes no lease and
// saves nothing here, so it can't touch what the person has open.
func (s *Service) copy(ctx context.Context, a Copier, b Binding, t Tool, call Call, base []byte) Outcome {
	cand, err := a.WriteCopy(ctx, b.Document, call, base)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	if cand.Unchanged && len(cand.Losses) == 0 {
		return Outcome{Status: StatusUnchanged, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, Version: call.BaseVersion, BaseVersion: call.BaseVersion, RequestID: call.RequestID, Warnings: cand.Warnings}
	}
	if asked, o := s.askAboutFiles(ctx, b, t, call, cand); asked {
		return o
	}
	out := Outcome{Status: StatusCopied, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, BaseVersion: call.BaseVersion, RequestID: call.RequestID, Changes: cand.Changes, Warnings: cand.Warnings, Files: cand.Files, Losses: cand.Losses}
	made, err := s.Copies.CreateCopy(ctx, b, call.CopyAs, callSHA(call), cand.Bytes, out)
	if err != nil {
		if ctx.Err() != nil {
			err = nil // whatever a cancelled step said, nothing was decided
		}
		// Busy gives the claim back, so the same request may run again at once;
		// if the copy is stored after all, the request is finished and replays it.
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonBusy))
	}
	out.Copy = &made
	if s.Auditor != nil {
		// The copy exists; its creation has a record of its own.
		if _, err := s.Auditor.Record(context.WithoutCancel(ctx), AuditRecord{At: s.now(), Binding: b, Tool: t.Name, Class: t.Class, Access: t.Access, RequestID: call.RequestID, BaseVersion: call.BaseVersion, Status: StatusCopied, Changes: cand.Changes, CopyPageID: made.PageID, ParamsSHA256: callSHA(call)}); err != nil {
			slog.Error("craft agent copy: not in the journal of its original", "page_id", b.Document.PageID, "copy_page_id", made.PageID, "run_id", b.RunID, "error", err)
		}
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
		return s.refused(ctx, b, t, call, Refuse(ReasonInvalid, map[string]string{"need": "version, a version you saved, and request_id"}))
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
	// A save over any other version is refused later, so nobody's work can come
	// between this answer and the change.
	own, err := s.Confirmations.OwnDocument(ctx, b, call.BaseVersion)
	if err != nil {
		return true, s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	if own {
		return false, Outcome{}
	}
	if call.ConfirmationID != "" {
		return s.answered(ctx, b, t, call)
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
	summary := summarize(ctx, a, b, t, call)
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
	return true, s.ask(ctx, b, t, call, summary)
}

// answered consumes the person's yes for exactly this call, or refuses.
func (s *Service) answered(ctx context.Context, b Binding, t Tool, call Call) (bool, Outcome) {
	if err := s.Confirmations.Consume(ctx, b, t, call, callSHA(call)); err != nil {
		return true, s.refused(ctx, b, t, call, refusalOr(err, ReasonConfirmInvalid))
	}
	return false, Outcome{}
}

// askAboutFiles asks the person about the files a finished change would share
// with somebody new. Nothing is saved until they confirm; the host decides
// again in the transaction that saves.
func (s *Service) askAboutFiles(ctx context.Context, b Binding, t Tool, call Call, cand Candidate) (bool, Outcome) {
	if s.Sharing == nil || len(cand.Files) == 0 {
		return false, Outcome{}
	}
	question, err := s.Sharing.FileQuestion(ctx, b, call.CopyAs)
	switch {
	case err != nil:
		return true, s.refused(ctx, b, t, call, refusalOr(err, ReasonBusy))
	case question == "" && (call.ConfirmationID == "" || t.Confirm):
		return false, Outcome{}
	case s.Confirmations == nil:
		return true, s.refused(ctx, b, t, call, Refuse(ReasonProposal, nil))
	case call.ConfirmationID != "":
		return s.answered(ctx, b, t, call)
	}
	return true, s.ask(ctx, b, t, call, question)
}

func (s *Service) ask(ctx context.Context, b Binding, t Tool, call Call, summary string) Outcome {
	c, err := s.Confirmations.Ask(ctx, b, t, call, callSHA(call), summary)
	if err != nil {
		return s.refused(ctx, b, t, call, refusalOr(err, ReasonEngine))
	}
	return Outcome{Status: StatusNeedsConfirmation, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, BaseVersion: call.BaseVersion, RequestID: call.RequestID, Confirmation: &c}
}
