// Package pdfcraft is the PdfCraft adapter of the Craft agent tools
// (docs/specs/craft-native.md). It runs the pinned PdfCraft engine's own
// automation tools (pdfcraft-cli run --script, the same tool table as its MCP
// server) on one private copy of the document and never reimplements PDF.
//
// One call is one engine run over a working directory that holds only
// document.pdf and the step script:
//
//	js_enabled {enabled:false}      document scripts never run (the session setting)
//	doc_open   {path: document.pdf}
//	sign_list                       (writes) signature verdicts before the change
//	<tool>     {…params, doc:1}
//	doc_save   {doc:1}               (writes) saving in place
//	sign_list                       (writes) signature verdicts after the change
//
// Saves that only add must preserve the original bytes as a prefix. A change
// that removes or replaces something is written as a new file without it, so
// the version holds nothing it no longer shows; such changes need explicit
// confirmation, except a form value. Full rewrites also pass VerifyRewrite and
// signature checks. Only the person can sign a document.
package pdfcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// App is the craftapps id this adapter serves.
const App = craftapps.PDF

// MaxDocumentBytes bounds the document one run takes (mooring.MaxNativeFileBytes).
const MaxDocumentBytes = 32 << 20

const (
	documentName = "document.pdf"
	scriptName   = "steps.json"
	maxReport    = 8 << 20
	maxStderr    = 64 << 10
)

// EngineFor returns the pinned PdfCraft engine for a document (the WASI module
// of the installed package; a native CLI only as a development override).
type EngineFor func(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error)

// Loader returns the bytes of the document's version doc.Head through the
// host's own authorised store, when the host passed none to Read.
type Loader func(ctx context.Context, doc craftagent.Document) ([]byte, error)

// Adapter implements craftagent.Adapter for PdfCraft.
type Adapter struct {
	Engine EngineFor
	Load   Loader
	// Timeout bounds one engine run (default 60 s).
	Timeout time.Duration

	mu    sync.Mutex
	tools map[string][]engineTool // by engine SHA-256
}

// New returns the adapter over engine and loader.
func New(engine EngineFor, load Loader) *Adapter { return &Adapter{Engine: engine, Load: load} }

var _ craftagent.Adapter = (*Adapter)(nil)

func (a *Adapter) App() string { return App }

// Handoff: PdfCraft's editor cannot merge another writer's version into its
// own unsaved work, so the agent writes under the edit lease and the editor
// reloads the new version (policy/pdfcraft.json).
func (a *Adapter) Handoff(craftagent.Document) craftagent.HandoffMode {
	return craftagent.MustPolicy(App).Handoff
}

// engineTool is one entry of `pdfcraft-cli tools`.
type engineTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	ReadOnly    bool            `json:"read_only"`
}

func (a *Adapter) engine(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error) {
	if a == nil || a.Engine == nil {
		return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	e, err := a.Engine(ctx, doc)
	if err != nil || e == nil || e.Application() != App {
		return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	return e, nil
}

// EngineTools lists the tools the pinned engine reports (`pdfcraft-cli
// tools`), once per engine. A tool whose read-only flag in the engine
// disagrees with the policy's access is left out, so the catalog withholds it
// as not_in_engine rather than trusting either side alone.
func (a *Adapter) EngineTools(ctx context.Context, doc craftagent.Document) ([]craftagent.EngineTool, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	listed, err := a.engineList(ctx, e)
	if err != nil {
		return nil, err
	}
	p := craftagent.MustPolicy(App)
	out := make([]craftagent.EngineTool, 0, len(p.Tools))
	for _, t := range listed {
		pt, declared := p.Tool(t.Name)
		if !declared || t.ReadOnly != (pt.Access == craftagent.AccessRead) {
			continue
		}
		out = append(out, craftagent.EngineTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	return out, nil
}

func (a *Adapter) engineList(ctx context.Context, e craftengine.Engine) ([]engineTool, error) {
	a.mu.Lock()
	cached, ok := a.tools[e.SHA256()]
	a.mu.Unlock()
	if ok {
		return cached, nil
	}
	dir, err := os.MkdirTemp("", "pdfcraft-agent-")
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	defer os.RemoveAll(dir)
	stdout, stderr := &bounded{limit: maxReport}, &bounded{limit: maxStderr}
	ctx, cancel := context.WithTimeout(ctx, a.timeout())
	defer cancel()
	if err := e.Run(ctx, dir, []string{"tools"}, stdout, stderr); err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	var listed []engineTool
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil || len(listed) == 0 {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	for i := range listed {
		listed[i].InputSchema = boundInput(listed[i].InputSchema)
	}
	a.mu.Lock()
	if a.tools == nil {
		a.tools = map[string][]engineTool{}
	}
	a.tools[e.SHA256()] = listed
	a.mu.Unlock()
	return listed, nil
}

// The host supplies the engine's numeric document id. The agent only
// sends the outer Crewship page id, even when the upstream schema requires doc.
func boundInput(raw json.RawMessage) json.RawMessage {
	var schema map[string]json.RawMessage
	var props map[string]json.RawMessage
	var required []string
	if json.Unmarshal(raw, &schema) != nil || json.Unmarshal(schema["properties"], &props) != nil || props["doc"] == nil {
		return raw
	}
	delete(props, "doc")
	schema["properties"], _ = json.Marshal(props)
	if json.Unmarshal(schema["required"], &required) == nil {
		keep := required[:0]
		for _, field := range required {
			if field != "doc" {
				keep = append(keep, field)
			}
		}
		if len(keep) == 0 {
			delete(schema, "required")
		} else {
			schema["required"], _ = json.Marshal(keep)
		}
	}
	result, _ := json.Marshal(schema)
	return result
}

// Savable: every write the policy leaves open is one PdfCraft saves as an
// incremental update of a PDF. Write still refuses a run whose save was not
// incremental, and Verify checks the bytes on its own.
func (a *Adapter) Savable(_ context.Context, doc craftagent.Document, t craftagent.PolicyTool) (bool, string) {
	if doc.Format != "pdf" {
		return false, craftagent.WithheldFormat
	}
	if t.Blocked != "" {
		return false, craftagent.WithheldBlocked
	}
	return true, ""
}

func (a *Adapter) timeout() time.Duration {
	if a.Timeout > 0 {
		return a.Timeout
	}
	return 60 * time.Second
}

// Read runs one read tool on the head version.
func (a *Adapter) Read(ctx context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (json.RawMessage, error) {
	pt, ok := craftagent.MustPolicy(App).Tool(call.Tool)
	if !ok || pt.Access != craftagent.AccessRead || pt.Blocked != "" {
		return nil, craftagent.Refuse(craftagent.ReasonUnknownTool, nil)
	}
	params, err := toolParams(call.Tool, call.Params)
	if err != nil {
		return nil, err
	}
	// The host passes the head's bytes (contract 1.1); Load is the fallback.
	raw := current
	if len(raw) == 0 {
		if a.Load == nil {
			return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
		}
		if raw, err = a.Load(ctx, doc); err != nil {
			return nil, err
		}
	}
	steps := []step{{Tool: "js_enabled", Args: map[string]any{"enabled": false}}, {Tool: "doc_open", Args: nil}, {Tool: call.Tool, Args: params}}
	res, err := a.run(ctx, doc, raw, steps)
	if err != nil {
		return nil, err
	}
	return res.result(2), nil
}

// Write runs one write tool on base and saves it in place. It saves nothing in
// Crewship: the candidate is the engine's new file.
func (a *Adapter) Write(ctx context.Context, doc craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	pt, ok := craftagent.MustPolicy(App).Tool(call.Tool)
	if !ok || pt.Access != craftagent.AccessWrite || pt.Blocked != "" {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonUnknownTool, nil)
	}
	params, err := toolParams(call.Tool, call.Params)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	if call.Tool == "form_fill" {
		if err := checkFormValues(params); err != nil {
			return craftagent.Candidate{}, err
		}
	}
	steps := []step{
		{Tool: "js_enabled", Args: map[string]any{"enabled": false}},
		{Tool: "doc_open", Args: nil},
		{Tool: "sign_list", Args: map[string]any{"doc": 1}},
		{Tool: call.Tool, Args: params},
		{Tool: "doc_save", Args: map[string]any{"doc": 1}},
		{Tool: "sign_list", Args: map[string]any{"doc": 1}},
	}
	res, err := a.run(ctx, doc, base, steps)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	cand := craftagent.Candidate{Bytes: res.document, Warnings: warnings(res.result(3))}
	if call.Tool == "text_replace" {
		if lacksGlyphs(res.result(3)) {
			return craftagent.Candidate{}, a.missingGlyphs(ctx, doc, params, base)
		}
		cand.Warnings = append(cand.Warnings, leftAlone(res.result(3))...)
	}
	if bytes.Equal(res.document, base) {
		cand.Unchanged = true
		return cand, nil
	}
	var saved struct {
		Incremental bool `json:"incremental"`
	}
	if json.Unmarshal(res.result(4), &saved) != nil || !saved.Incremental && !mayRewrite(call.Tool, pt.Confirm, base) {
		cand.Losses = append(cand.Losses, craftagent.Loss{Part: "document", Reason: "full_rewrite"})
	}
	cand.Losses = append(cand.Losses, signatureLosses(res.result(2), res.result(5))...)
	cand.Changes = changes(call.Tool, params)
	cand.Warnings = append(cand.Warnings, stillHolding(res.result(3))...)
	if call.Tool == "form_fill" && len(cand.Losses) == 0 {
		if cand.Stored, err = a.checkForm(ctx, doc, params, res.document); err != nil {
			return craftagent.Candidate{}, err
		}
	}
	return cand, nil
}

// Verify is the host's own check, independent of what the engine said: the
// base is a byte prefix of the candidate and the rest is one incremental
// update section that adds no new kind of action or embedded file. A change
// that replaces content may instead be a whole new PDF (VerifyRewrite).
func (a *Adapter) Verify(_ context.Context, _ craftagent.Document, t craftagent.Tool, _ craftagent.Call, base, candidate []byte) error {
	if t.Access != craftagent.AccessWrite {
		return craftagent.Refuse(craftagent.ReasonLostFidelity, nil)
	}
	verify := VerifyIncremental
	if !bytes.HasPrefix(candidate, base) && mayRewrite(t.Name, t.Confirm, base) {
		verify = VerifyRewrite
	}
	if loss := verify(base, candidate); loss != nil {
		return &craftagent.Refusal{Reason: craftagent.ReasonLostFidelity, Message: craftagent.Refuse(craftagent.ReasonLostFidelity, nil).Message,
			Hint: craftagent.Refuse(craftagent.ReasonLostFidelity, nil).Hint, Retry: craftagent.RetryNever, Detail: []craftagent.Loss{*loss}}
	}
	return nil
}

// mayRewrite reports whether a change may be saved as a new file: one the
// person confirmed (replaced text, a deleted page, redaction), and a form
// value, which replaces the earlier one, in a file nobody signed. Every other
// write must append an incremental update.
func mayRewrite(tool string, confirmed bool, base []byte) bool {
	return confirmed || tool == "form_fill" && !bytes.Contains(base, []byte("/ByteRange"))
}

type step struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args"`
}

// runResult is one parsed engine run.
type runResult struct {
	steps    []reportStep
	document []byte
}

type reportStep struct {
	Step   int               `json:"step"`
	Tool   string            `json:"tool"`
	Status string            `json:"status"`
	Error  string            `json:"error"`
	Result []json.RawMessage `json:"result"`
}

// result is the first result value of step i (0-based), paths removed.
func (r runResult) result(i int) json.RawMessage {
	if i >= len(r.steps) || len(r.steps[i].Result) == 0 {
		return json.RawMessage(`null`)
	}
	return r.steps[i].Result[0]
}

// run executes steps on a private copy of raw. A failed tool step is the
// agent's to fix (invalid_params, with the engine's message); a run that
// produced no report is an engine error.
func (a *Adapter) run(ctx context.Context, doc craftagent.Document, raw []byte, steps []step) (runResult, error) {
	if len(raw) == 0 || len(raw) > MaxDocumentBytes || !bytes.HasPrefix(raw, []byte("%PDF-")) {
		return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	e, err := a.engine(ctx, doc)
	if err != nil {
		return runResult{}, err
	}
	dir, err := os.MkdirTemp("", "pdfcraft-agent-")
	if err != nil {
		return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	defer os.RemoveAll(dir)
	root := e.Root(dir)
	for i := range steps {
		if steps[i].Tool == "doc_open" {
			steps[i].Args = map[string]any{"path": root + "/" + documentName}
		}
	}
	script, err := json.Marshal(steps)
	if err != nil {
		return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if os.WriteFile(filepath.Join(dir, documentName), raw, 0o600) != nil || os.WriteFile(filepath.Join(dir, scriptName), script, 0o600) != nil {
		return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	stdout, stderr := &bounded{limit: maxReport}, &bounded{limit: maxStderr}
	ctx, cancel := context.WithTimeout(ctx, a.timeout())
	defer cancel()
	runErr := e.Run(ctx, dir, []string{"run", "--script", root + "/" + scriptName, "--root", root, "--report"}, stdout, stderr)
	var report struct {
		OK    bool         `json:"ok"`
		Steps []reportStep `json:"steps"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || len(report.Steps) != len(steps) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return runResult{}, craftagent.Refuse(craftagent.ReasonBusy, nil)
		}
		return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	for i, s := range report.Steps {
		if s.Tool != steps[i].Tool {
			return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
		}
		if s.Status != "ok" {
			if s.Status == "error" && i >= 2 && steps[i].Tool != "doc_save" && steps[i].Tool != "sign_list" {
				return runResult{}, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"engine": engineMessage(s.Error, root)})
			}
			return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
		}
		for j := range s.Result {
			s.Result[j] = withoutPaths(s.Result[j])
		}
	}
	if runErr != nil || !report.OK {
		return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	out := runResult{steps: report.Steps}
	info, err := os.Lstat(filepath.Join(dir, documentName))
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxDocumentBytes {
		return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if out.document, err = os.ReadFile(filepath.Join(dir, documentName)); err != nil {
		return runResult{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return out, nil
}

// engineMessage is the engine's error for the agent: without the working
// directory and bounded.
func engineMessage(msg, root string) string {
	msg = strings.ReplaceAll(msg, root+"/", "")
	msg = strings.ReplaceAll(msg, root, "")
	if len(msg) > 512 {
		msg = msg[:512]
	}
	return msg
}

// withoutPaths drops every "path" member: it names the private working copy.
func withoutPaths(raw json.RawMessage) json.RawMessage {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	v = dropPaths(v)
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}

func dropPaths(v any) any {
	switch t := v.(type) {
	case map[string]any:
		delete(t, "path")
		for k, x := range t {
			t[k] = dropPaths(x)
		}
	case []any:
		for i, x := range t {
			t[i] = dropPaths(x)
		}
	}
	return v
}

type bounded struct {
	bytes.Buffer
	limit int
}

func (b *bounded) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, errors.New("output limit")
	}
	return b.Buffer.Write(p)
}
