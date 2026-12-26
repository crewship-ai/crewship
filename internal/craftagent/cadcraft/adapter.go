// Package cadcraft is the CadCraft adapter of the Craft agent tools
// (docs/specs/craft-native.md): the agent's native CAD tools are commands of
// CADCraft's own command registry, run by the pinned engine (cadcraft-cli,
// WASI) on the document's DXF bytes.
//
// The engine gets the document's bytes through its own OPEN {data, name} and
// gives the saved DXF back through its own document.bytes, both the commands
// its browser editor uses; it runs on an empty private directory, with no
// path of the person's, no script, no LISP, no command line and no file of
// another document. Everything a call
// may do is declared in policy/cadcraft.json; the command ids there are the
// engine's own, and the catalog is cut to the commands the pinned engine
// itself lists (`cadcraft-cli commands`).
package cadcraft

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// Limits of one engine run's output and of a document.
const (
	maxStdout   = 48 << 20
	maxStderr   = 64 << 10
	maxDocument = 32 << 20
	// maxChanges bounds the change list of one write.
	maxChanges = 50
)

// Adapter runs CADCraft's pinned engine for the Craft agent tools.
type Adapter struct {
	// Engine returns the engine the document's pin names; the host binds it
	// to every call (craftagent.ContextEngine).
	Engine func(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error)

	mu       sync.Mutex
	commands map[string][]craftagent.EngineTool // by engine SHA-256
}

// New returns the adapter over one engine.
func New(engine craftengine.Engine) *Adapter {
	return &Adapter{Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) { return engine, nil }}
}

var _ craftagent.Adapter = (*Adapter)(nil)

func (a *Adapter) App() string { return craftapps.CAD }

// Handoff: CADCraft's editor cannot merge another writer's changes (a second
// open adds a drawing), so the agent writes under the edit lease and an open
// editor reloads the new version.
func (a *Adapter) Handoff(craftagent.Document) craftagent.HandoffMode {
	return craftagent.HandoffLease
}

// engine is the CADCraft engine bound to this call.
func (a *Adapter) engine(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error) {
	if a == nil || a.Engine == nil {
		return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	e, err := a.Engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	if e == nil || e.Application() != craftapps.CAD {
		return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	return e, nil
}

// engineCommand is one entry of `cadcraft-cli commands`.
type engineCommand struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Params      string `json:"params"`
	Interactive bool   `json:"interactive"`
}

// EngineTools lists the commands of the pinned engine's own registry. The
// engine describes parameters as text, not as JSON Schema; that text is the
// tool's description.
func (a *Adapter) EngineTools(ctx context.Context, doc craftagent.Document) ([]craftagent.EngineTool, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	cached, ok := a.commands[e.SHA256()]
	a.mu.Unlock()
	if ok {
		return cached, nil
	}
	out, _, err := a.run(ctx, e, nil, []string{"commands", "--compact"})
	if err != nil {
		return nil, err
	}
	var list []engineCommand
	if json.Unmarshal(bytes.TrimSpace(out), &list) != nil || len(list) == 0 {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	tools := make([]craftagent.EngineTool, 0, len(list)+1)
	for _, c := range list {
		if c.ID == "" {
			continue
		}
		tools = append(tools, craftagent.EngineTool{Name: c.ID, Description: describe(c.ID, c.Label, c.Params), InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	if hasAll(list, "texts", "entities") {
		tools = append(tools, craftagent.EngineTool{Name: nearTextTool, Description: describe(nearTextTool, "Objects Near Text", nearTextParams), InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	if hasAll(list, append([]string{"layer.new", "layer.current"}, drawn...)...) {
		tools = append(tools, craftagent.EngineTool{Name: drawTool, Description: drawDescription(list), InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	a.mu.Lock()
	if a.commands == nil {
		a.commands = map[string][]craftagent.EngineTool{}
	}
	a.commands[e.SHA256()] = tools
	a.mu.Unlock()
	return tools, nil
}

// Savable: CADCraft writes DXF keeping entity handles, other applications'
// data and unknown entities (matrix, experiments on apartment.dxf); Verify
// checks each save. DWG and other formats are not offered.
func (a *Adapter) Savable(ctx context.Context, doc craftagent.Document, _ craftagent.PolicyTool) (bool, string) {
	if _, err := a.engine(ctx, doc); err != nil {
		return false, craftagent.WithheldHostDisabled
	}
	if doc.Format != "dxf" {
		return false, craftagent.WithheldFormat
	}
	return true, ""
}

// Read runs a read command on current, the latest version's bytes.
func (a *Adapter) Read(ctx context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (json.RawMessage, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	pt, ok := craftagent.MustPolicy(craftapps.CAD).Tool(call.Tool)
	if !ok || pt.Access != craftagent.AccessRead {
		return nil, craftagent.Refuse(craftagent.ReasonUnknownTool, nil)
	}
	params, err := checkParams(call.Tool, call.Params)
	if err != nil {
		return nil, err
	}
	if call.Tool == "units" && string(params) != "{}" {
		return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"hint": "units only reads; use set_units to change them"})
	}
	if call.Tool == "drawing.inspect" {
		// A path the engine saw is never shown: the hosted document has none.
		params = withDefault(params, "entities", false)
	}
	if len(current) == 0 {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if call.Tool == nearTextTool {
		return a.nearText(ctx, e, current, params)
	}
	stdout, _, err := a.run(ctx, e, current, []string{"run", "{doc}", "--cmd", pt.EngineName() + " " + string(params)})
	if err != nil {
		return nil, err
	}
	line := result(e, stdout, 0)
	if !json.Valid(line) {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return scrub(line), nil
}

// Write runs a write command on base and returns CADCraft's saved DXF with
// the entities it changed, added or removed. It saves nothing.
//
// The engine runs twice: once saving base unchanged, once with the command.
// The first is what any CADCraft save of base writes (a file from another
// program is normalised once: renumbered table handles, regenerated
// dimension and table graphics); the change list compares the two, so it
// names what the command did, not the normalisation.
func (a *Adapter) Write(ctx context.Context, doc craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	pt, ok := craftagent.MustPolicy(craftapps.CAD).Tool(call.Tool)
	if !ok || pt.Access != craftagent.AccessWrite {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonUnknownTool, nil)
	}
	if doc.Format != "dxf" {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonNotSavable, nil)
	}
	params, err := checkParams(call.Tool, call.Params)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	if err := checkKnown(pt.EngineName(), params); err != nil {
		return craftagent.Candidate{}, err
	}
	steps := []string{"--cmd", pt.EngineName() + " " + string(params)}
	if pt.Name == drawTool {
		steps, err = drawSteps(params, base)
	}
	if err != nil {
		return craftagent.Candidate{}, err
	}
	inspect := []string{"--cmd", `drawing.inspect {"entities":false}`}
	normalOut, normalErr, err := a.runSave(ctx, e, base, inspect)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	var cand craftagent.Candidate
	cand.Losses = append(readLosses(result(e, normalOut.stdout, 0)), normalOut.lost...)
	if len(cand.Losses) != 0 {
		return cand, nil
	}
	resultOut, resultErr, err := a.runSave(ctx, e, base, append(inspect, steps...))
	if err != nil {
		return craftagent.Candidate{}, err
	}
	cand.Bytes = resultOut.saved
	cand.Losses = resultOut.lost
	if len(cand.Losses) != 0 {
		return cand, nil
	}
	cand.Warnings = append(append(engineNotes(normalErr), engineNotes(resultErr)...), resultOut.notes...)
	n, errN := parseDXF(normalOut.saved)
	r, errR := parseDXF(resultOut.saved)
	if errN != nil || errR != nil {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	f := entityDiff(n, r)
	tables, header := recordDiff(n, r)
	cand.Warnings = append(cand.Warnings, notDone(call.Tool, params, result(e, resultOut.stdout, 1), f)...)
	cand.Warnings = append(cand.Warnings, a.notDescribed(ctx, doc, pt.EngineName(), params)...)
	if f.empty() && len(tables) == 0 && len(header) == 0 {
		cand.Unchanged = true
		return cand, nil
	}
	if b, err := parseDXF(base); err == nil {
		if g := entityDiff(b, n); !g.empty() {
			cand.Warnings = append(cand.Warnings, fmt.Sprintf("this is the first CADCraft save of a drawing another program wrote: %d entities are written in CADCraft's form (same handles and geometry)", len(g.Changed)))
		}
		// Entity handles stay; a CADCraft save renumbers every other record.
		if moved := renumberedForeign(b, r); len(moved) > 0 {
			if len(moved) > 5 {
				moved = append(moved[:5], fmt.Sprintf("and %d more", len(moved)-5))
			}
			cand.Warnings = append(cand.Warnings, "handles another application keeps were renumbered (they still point to the same records in this file, but a system outside the file that stored the old numbers will not find them): "+strings.Join(moved, "; "))
		}
	}
	// The same check the host runs in Verify, here with the call's own
	// parameters: a removing tool may remove only the entities it names.
	if err := verify(call.Tool, params, base, resultOut.saved); err != nil {
		return craftagent.Candidate{}, err
	}
	// A stretch that leaves hatches behind would save a wrong drawing: refused, not warned about.
	if left := stretchedHatchesLeft(call.Tool, params, r, f.Changed); len(left) > 0 {
		return craftagent.Candidate{}, hatchRefusal(left)
	}
	cand.Changes = changes(f, tables, header)
	cand.Bytes = fitView(normalOut.saved, resultOut.saved)
	return cand, nil
}

// Verify is the host's own check of candidate against base (verify.go).
func (a *Adapter) Verify(_ context.Context, _ craftagent.Document, tool craftagent.Tool, call craftagent.Call, base, candidate []byte) error {
	name := tool.Name
	if pt, ok := craftagent.MustPolicy(craftapps.CAD).Tool(name); ok {
		name = pt.Name
	}
	return verify(name, call.Params, base, candidate)
}

// Verify gets no call parameters (KONTRAKT 3), so for erase and block it
// cannot tell which entities the call named; Write checked that with them.
// Here a removing tool may remove entities, nothing else.

// changes is the change list of a write: one entry per entity, bounded.
func changes(f diff, tables, header []string) []craftagent.Change {
	var out []craftagent.Change
	add := func(kind string, hs []string) {
		for _, h := range hs {
			if len(out) == maxChanges {
				return
			}
			out = append(out, craftagent.Change{Kind: kind, Target: h})
		}
	}
	add("entity", f.Changed)
	add("entity_added", f.Added)
	add("entity_removed", f.Removed)
	add("table_record", tables)
	add("header", header)
	if total := len(f.Changed) + len(f.Added) + len(f.Removed) + len(tables) + len(header); total > maxChanges {
		out = append(out, craftagent.Change{Kind: "entities", Count: total})
	}
	return out
}

// readLosses are the parts CADCraft reports it could not read: a save of the
// drawing would leave them out.
func readLosses(inspect []byte) []craftagent.Loss {
	var info struct {
		ReadNotes []string `json:"readNotes"`
		Skipped   struct {
			Count    int            `json:"count"`
			Sections map[string]int `json:"sections"`
		} `json:"skipped"`
	}
	if json.Unmarshal(inspect, &info) != nil {
		return []craftagent.Loss{{Part: "drawing", Reason: "the engine did not report what it read"}}
	}
	var out []craftagent.Loss
	for _, n := range info.ReadNotes {
		out = append(out, craftagent.Loss{Part: "drawing", Reason: trim(n, 200)})
	}
	if info.Skipped.Count > 0 {
		out = append(out, craftagent.Loss{Part: "drawing", Reason: fmt.Sprintf("%d records were skipped when reading", info.Skipped.Count)})
	}
	return out
}

// engineNotes are the engine's messages other than the save line.
func engineNotes(stderr []byte) []string {
	var out []string
	for _, l := range strings.Split(string(stderr), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "wrote ") {
			continue
		}
		if len(out) == 5 {
			break
		}
		out = append(out, trim(l, 200))
	}
	return out
}

// forbiddenKeys are parameters that name files, scripts or inline data.
// CADCraft's offered commands do not need them; the engine sees no file but
// the document anyway, and this keeps it so.
var forbiddenKeys = map[string]bool{"path": true, "file": true, "patternfile": true, "patterntext": true, "data": true, "script": true, "lisp": true, "template": true}

// checkParams parses a call's parameters: a JSON object without file, script
// or data parameters. Empty means {}.
func checkParams(tool string, raw json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return json.RawMessage(`{}`), nil
	}
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil {
		return nil, craftagent.Refuse(craftagent.ReasonInvalid, nil)
	}
	if key, bad := forbidden(v, 0); bad {
		return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"param": key, "hint": "files, scripts and inline data are not available to agents"})
	}
	if tool == "insert" {
		name, _ := v["name"].(string)
		lower := strings.ToLower(name)
		if name == "" || strings.ContainsAny(name, `/\:`) || strings.HasSuffix(lower, ".dxf") || strings.HasSuffix(lower, ".dwg") {
			return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"param": "name", "hint": "insert takes a block of this drawing by name"})
		}
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonInvalid, nil)
	}
	return out, nil
}

func forbidden(v any, depth int) (string, bool) {
	if depth > 16 {
		return "depth", true
	}
	switch x := v.(type) {
	case map[string]any:
		for k, y := range x {
			if forbiddenKeys[strings.ToLower(k)] {
				return k, true
			}
			if key, bad := forbidden(y, depth+1); bad {
				return key, true
			}
		}
	case []any:
		for _, y := range x {
			if key, bad := forbidden(y, depth+1); bad {
				return key, true
			}
		}
	}
	return "", false
}

func withDefault(params json.RawMessage, key string, value any) json.RawMessage {
	var v map[string]any
	if json.Unmarshal(params, &v) != nil {
		return params
	}
	if _, ok := v[key]; !ok {
		v[key] = value
	}
	out, err := json.Marshal(v)
	if err != nil {
		return params
	}
	return out
}

// scrub removes the engine's view of file names from a result: the hosted
// document is always /work/document.dxf, which means nothing to the agent.
func scrub(line []byte) json.RawMessage {
	var v map[string]any
	if json.Unmarshal(line, &v) != nil {
		return json.RawMessage(line)
	}
	changed := false
	for _, k := range []string{"path", "title"} {
		if _, ok := v[k]; ok {
			delete(v, k)
			changed = true
		}
	}
	if !changed {
		return json.RawMessage(line)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(line)
	}
	return out
}

// result is the JSON line the i-th of the caller's --cmd steps printed. The
// WASI engine's first line is the OPEN that loaded the document. Every step
// the adapter runs prints a result.
// hosted is every engine but a native development CLI: the in-process wasm,
// the server's worker process (wasm-process) and their fallback. They all run
// the WASI module, which opens no path.
func hosted(e craftengine.Engine) bool { return e.Runtime() != craftengine.RuntimeNative }

func result(e craftengine.Engine, stdout []byte, i int) []byte {
	if hosted(e) {
		i++
	}
	lines := bytes.Split(bytes.TrimSpace(stdout), []byte("\n"))
	if i >= len(lines) {
		return nil
	}
	return bytes.TrimSpace(lines[i])
}

func trim(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// saveRun is what one saving run of the engine produced.
type saveRun struct {
	stdout, saved []byte
	// lost and notes are what the engine says the DXF does not keep or
	// draws short of (document.bytes notSaved, warnings).
	lost  []craftagent.Loss
	notes []string
}

// runSave runs steps on base and takes the drawing's DXF from the engine's
// own bytes-out command, document.bytes: the WASI engine cannot write a file
// (the CLI's --save needs a process id, which WASI has not).
func (a *Adapter) runSave(ctx context.Context, e craftengine.Engine, base []byte, steps []string) (saveRun, []byte, error) {
	args := append([]string{"run", "{doc}"}, steps...)
	args = append(args, "--cmd", `document.bytes {"format":"dxf"}`)
	stdout, stderr, err := a.run(ctx, e, base, args)
	if err != nil {
		return saveRun{}, nil, err
	}
	lines := bytes.Split(bytes.TrimSpace(stdout), []byte("\n"))
	var out struct {
		Data     string         `json:"data"`
		Bytes    int            `json:"bytes"`
		NotSaved map[string]any `json:"notSaved"`
		Warnings []string       `json:"warnings"`
	}
	if json.Unmarshal(bytes.TrimSpace(lines[len(lines)-1]), &out) != nil || out.Data == "" {
		return saveRun{}, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	saved, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil || len(saved) != out.Bytes || len(saved) > maxDocument {
		return saveRun{}, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	r := saveRun{stdout: bytes.Join(lines[:len(lines)-1], []byte("\n")), saved: saved}
	for part, why := range out.NotSaved {
		r.lost = append(r.lost, craftagent.Loss{Part: trim(part, 100), Reason: trim(fmt.Sprint(why), 200)})
	}
	for _, w := range out.Warnings {
		r.notes = append(r.notes, trim(w, 200))
	}
	return r, stderr, nil
}

// limited is a writer that fails the run past its limit.
type limited struct {
	bytes.Buffer
	limit int
}

var errOutputLimit = errors.New("engine output over its limit")

func (l *limited) Write(p []byte) (int, error) {
	if l.Len()+len(p) > l.limit {
		return 0, errOutputLimit
	}
	return l.Buffer.Write(p)
}

// run runs the engine on a fresh private working directory; {doc} in args
// stands for the document (OPEN {data} on WASI, the file for a native
// development engine).
func (a *Adapter) run(ctx context.Context, e craftengine.Engine, base []byte, args []string) ([]byte, []byte, error) {
	if len(base) > maxDocument {
		return nil, nil, craftagent.Refuse(craftagent.ReasonTooLarge, nil)
	}
	dir, err := os.MkdirTemp("", "craft-cadcraft-")
	if err != nil {
		return nil, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	defer os.RemoveAll(dir)
	root := e.Root(dir)
	if base != nil {
		if err := os.WriteFile(filepath.Join(dir, "document.dxf"), base, 0o600); err != nil {
			return nil, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
		}
	}
	resolved := make([]string, 0, len(args))
	for _, s := range args {
		switch s {
		case "{doc}":
			// The WASI engine opens no path (upstream OPEN refuses paths on
			// every wasm32 target, cmd/file.rs run_open): it gets the bytes
			// through OPEN {data, name}, the same command its browser editor
			// uses. A native development engine opens the file.
			if hosted(e) {
				open, err := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(base), "name": "document.dxf"})
				if err != nil {
					return nil, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
				}
				resolved = append(resolved, "--cmd", "open "+string(open))
				continue
			}
			resolved = append(resolved, root+"/document.dxf")
		default:
			resolved = append(resolved, s)
		}
	}
	stdout := &limited{limit: maxStdout}
	stderr := &limited{limit: maxStderr}
	if err := e.Run(ctx, dir, resolved, stdout, stderr); err != nil {
		if ctx.Err() != nil {
			return nil, nil, craftagent.Refuse(craftagent.ReasonBusy, nil)
		}
		// The engine refuses a command it cannot run with "error: <why>"
		// (unknown command, bad parameters, nothing to act on): the agent can
		// correct the call. Anything else is the engine's failure.
		if msg, ok := engineRefusal(stderr.Bytes(), dir); ok {
			return nil, nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"engine": msg})
		}
		return nil, nil, &engineError{craftagent.Refuse(craftagent.ReasonEngine, nil), err}
	}
	return stdout.Bytes(), stderr.Bytes(), nil
}

// engineError is a refusal that keeps how the run ended for errors.Is. The
// cause is not in its text, which can reach an agent.
type engineError struct {
	*craftagent.Refusal
	cause error
}

func (e *engineError) Unwrap() []error { return []error{e.Refusal, e.cause} }

// engineRefusal is the engine's own "error: …" line, without the paths of
// its private working directory.
func engineRefusal(stderr []byte, dir string) (string, bool) {
	for _, l := range strings.Split(string(stderr), "\n") {
		l = strings.TrimSpace(l)
		if msg, ok := strings.CutPrefix(l, "error: "); ok && utf8.ValidString(msg) {
			// Use the directory passed to Run, including its random suffix.
			// Native engines can report either native or slash-separated paths.
			redact := strings.NewReplacer(
				dir+string(filepath.Separator), "",
				dir+"/", "",
				filepath.ToSlash(dir)+"/", "",
				dir, "[workdir]",
				filepath.ToSlash(dir), "[workdir]",
				craftengine.GuestRoot+"/", "",
			)
			return trim(redact.Replace(msg), 300), true
		}
	}
	return "", false
}
