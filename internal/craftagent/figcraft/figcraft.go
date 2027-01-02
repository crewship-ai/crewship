// Package figcraft is the FigCraft adapter of the Craft native agent tools.
//
// It runs the pinned FigCraft engine (figcraft-cli, compiled to WASI and run by
// internal/craftengine) on one document's bytes, in memory: a script opens the
// bytes (`file.open {name, data}`), runs the agent's command through the
// engine's own command registry, and returns the file (`file.saveAs {data:
// true}`). The whole script is one engine batch: one undo step, all or nothing
// (figcraft-cli `run`). Nothing reaches a path the agent names; the engine sees
// only a private temporary folder holding the script.
//
// The pinned engine cannot open a file by path under WASI (its file access is
// gated on wasm32 as "browser"), which is why the bytes travel inside the
// script. It also drops archive members and JSON keys it does not know on every
// save, silently; Write therefore saves the base once more without any change
// in the same run and refuses (lost_fidelity) when that untouched save already
// loses something.
package figcraft

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// App is the craftapps id of FigCraft.
const App = "figcraft"

// Format is the one document format the adapter edits.
const Format = "figcraft"

const (
	// maxDocumentBytes matches mooring.MaxNativeFileBytes.
	maxDocumentBytes = 32 << 20
	// maxOutputBytes bounds the engine's stdout: two base64 copies of the
	// largest document plus the result lines.
	maxOutputBytes = 3*maxDocumentBytes + (4 << 20)
	// maxBatchSteps bounds one command.batch.
	maxBatchSteps  = 100
	defaultTimeout = 60 * time.Second
	// openName is the file name the engine is given. It names a document that
	// is still called "Untitled" after its file, so the file has that name too
	// and the save keeps it.
	openName = "Untitled.figcraft"
)

// Adapter implements craftagent.Adapter for FigCraft. Engine returns the
// engine the document's pin names (craftagent.ContextEngine on the host).
type Adapter struct {
	Engine func(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error)
	// Timeout of one engine run; zero is 60 s.
	Timeout time.Duration

	mu       sync.Mutex
	tools    []craftagent.EngineTool
	toolsFor string
}

var _ craftagent.Adapter = (*Adapter)(nil)

// engine resolves the document's engine.
func (a *Adapter) engine(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error) {
	if a == nil || a.Engine == nil {
		return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	e, err := a.Engine(ctx, doc)
	if err != nil || e == nil {
		if r := craftagent.AsRefusal(err); r != nil {
			return nil, r
		}
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return e, nil
}

func (a *Adapter) App() string { return App }

// Handoff: the open FigCraft editor cannot merge a version saved elsewhere, so
// the agent writes only under the edit lease (the contract's default for
// FigCraft).
func (a *Adapter) Handoff(craftagent.Document) craftagent.HandoffMode {
	return craftagent.HandoffLease
}

// engineCommand is one entry of `figcraft-cli commands --json`.
type engineCommand struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Params   string `json:"params"`
	Undoable bool   `json:"undoable"`
}

// EngineTools lists the pinned engine's own command registry, cached per
// engine build.
func (a *Adapter) EngineTools(ctx context.Context, doc craftagent.Document) ([]craftagent.EngineTool, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tools != nil && a.toolsFor == e.SHA256() {
		return a.tools, nil
	}
	out, err := a.run(ctx, e, nil, "commands", "--json")
	if err != nil {
		return nil, err
	}
	var cmds []engineCommand
	if err := json.Unmarshal(out, &cmds); err != nil || len(cmds) == 0 {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine's command list is unreadable")
	}
	tools := make([]craftagent.EngineTool, 0, len(cmds))
	for _, c := range cmds {
		desc := describe(c.ID, strings.TrimSpace(c.Label), c.Params)
		schema := inputSchema(c)
		tools = append(tools, craftagent.EngineTool{Name: c.ID, Description: desc, InputSchema: schema})
	}
	a.tools, a.toolsFor = tools, e.SHA256()
	return tools, nil
}

// Preserve the engine's parameter help and narrow batch options to the
// atomic operations accepted by checkBatch.
func inputSchema(c engineCommand) json.RawMessage {
	schema := map[string]any{"type": "object", "description": c.Params}
	if c.ID == "command.batch" {
		schema["required"] = []string{"commands"}
		schema["additionalProperties"] = false
		schema["properties"] = map[string]any{
			"onError":        map[string]any{"enum": []string{"abort"}},
			"label":          map[string]string{"type": "string"},
			mainComponentKey: map[string]string{"type": "boolean"},
			"commands": map[string]any{"type": "array", "minItems": 1, "maxItems": maxBatchSteps,
				"items": map[string]any{"type": "object", "required": []string{"command"}, "additionalProperties": false,
					"properties": map[string]any{"command": map[string]string{"type": "string"}, "params": map[string]string{"type": "object"}, "as": map[string]string{"type": "string"}},
				},
			},
		}
	}
	raw, _ := json.Marshal(schema)
	return raw
}

// Savable: every declared write saves through the engine's own writer, and the
// untouched save checked in Write refuses a document that writer would cut.
func (a *Adapter) Savable(_ context.Context, doc craftagent.Document, _ craftagent.PolicyTool) (bool, string) {
	if doc.Format != Format {
		return false, craftagent.WithheldFormat
	}
	return true, ""
}

// step is one command of an engine script.
type step struct {
	Command string          `json:"command"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// line is one result line of `figcraft-cli run`.
type line struct {
	Step    int             `json:"step"`
	Command string          `json:"command"`
	OK      bool            `json:"ok"`
	Result  json.RawMessage `json:"result"`
	Error   string          `json:"error"`
}

// Read runs a read command on the document's head.
func (a *Adapter) Read(ctx context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (json.RawMessage, error) {
	if err := checkParams(call.Tool, call.Params, false); err != nil {
		return nil, err
	}
	lines, err := a.script(ctx, doc, current, []step{{Command: call.Tool, Params: call.Params}}, false)
	if err != nil {
		return nil, err
	}
	result := lines[len(lines)-1].Result
	if call.Tool == "node.find" {
		result = a.annotateFind(ctx, doc, result, current)
	}
	return result, nil
}

// Write runs one write command (or a checked batch) on base and returns the
// engine's file. The same run saves base once untouched first; whatever that
// save loses is reported as Losses.
func (a *Adapter) Write(ctx context.Context, doc craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	if err := checkParams(call.Tool, call.Params, true); err != nil {
		return craftagent.Candidate{}, err
	}
	if err := a.guardMain(ctx, doc, call.Tool, call.Params, base); err != nil {
		return craftagent.Candidate{}, err
	}
	steps := []step{{Command: "file.saveAs", Params: json.RawMessage(`{"data":true}`)}, {Command: call.Tool, Params: withoutMainKey(call.Params)}}
	lines, err := a.script(ctx, doc, base, steps, true)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	// lines: open, untouched save, the command, final save.
	untouched, err := savedBytes(lines[1])
	if err != nil {
		return craftagent.Candidate{}, err
	}
	out, err := savedBytes(lines[len(lines)-1])
	if err != nil {
		return craftagent.Candidate{}, err
	}
	losses, err := Losses(base, untouched)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	c := craftagent.Candidate{Bytes: out, Losses: losses, Changes: changes(call.Tool, call.Params, lines[2].Result)}
	same, err := sameDocument(untouched, out)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	c.Unchanged = same
	return c, nil
}

// Verify is the host's own check, without the engine: the candidate is a
// FigCraft file, keeps every part of base other than the document and its
// thumbnail byte for byte, and keeps every layer unless the tool may delete.
func (a *Adapter) Verify(_ context.Context, _ craftagent.Document, tool craftagent.Tool, _ craftagent.Call, base, candidate []byte) error {
	return verify(tool, base, candidate)
}

// script runs open + steps (+ final save) on base and returns the lines; a
// failed step refuses with its message.
func (a *Adapter) script(ctx context.Context, doc craftagent.Document, base []byte, steps []step, save bool) ([]line, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	if len(base) == 0 || len(base) > maxDocumentBytes {
		return nil, craftagent.Refuse(craftagent.ReasonTooLarge, nil)
	}
	open, _ := json.Marshal(map[string]string{"name": openName, "data": base64.StdEncoding.EncodeToString(base)})
	all := append([]step{{Command: "file.open", Params: open}}, steps...)
	if save {
		all = append(all, step{Command: "file.saveAs", Params: json.RawMessage(`{"data":true}`)})
	}
	raw, merr := json.Marshal(all)
	if merr != nil {
		return nil, merr
	}
	out, err := a.run(ctx, e, raw, "run")
	if out == nil && err != nil {
		return nil, err
	}
	lines, perr := parseLines(out)
	if perr != nil {
		if err != nil {
			return nil, err
		}
		return nil, perr
	}
	for _, l := range lines {
		if !l.OK {
			if l.Step == 0 {
				return nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine could not open the document")
			}
			return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"command": l.Command, "error": clip(l.Error, 400)})
		}
	}
	if len(lines) != len(all) {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine answered %d of %d steps", len(lines), len(all))
	}
	return lines, nil
}

// run executes the engine in a private folder. With script, it is written
// there as s.json and passed as the last argument.
func (a *Adapter) run(ctx context.Context, e craftengine.Engine, script []byte, args ...string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "figcraft-agent-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if script != nil {
		if err := os.WriteFile(dir+"/s.json", script, 0o600); err != nil {
			return nil, err
		}
		args = append(args, path.Join(e.Root(dir), "s.json"))
	}
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout := &capped{max: maxOutputBytes}
	var stderr capped
	stderr.max = 64 << 10
	err = e.Run(ctx, dir, args, stdout, &stderr)
	if stdout.over {
		return nil, craftagent.Refuse(craftagent.ReasonTooLarge, nil)
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return nil, craftagent.Refusef(craftagent.ReasonBusy, "the engine did not finish in time")
		}
		// A failed step exits non-zero but still prints its line.
		return stdout.Bytes(), craftagent.Refusef(craftagent.ReasonEngine, "the engine failed")
	}
	return stdout.Bytes(), nil
}

// capped is a buffer that stops accepting past max (the run then fails).
type capped struct {
	bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if c.Len()+len(p) > c.max {
		c.over = true
		return 0, io.ErrShortWrite
	}
	return c.Buffer.Write(p)
}

func parseLines(out []byte) ([]line, error) {
	var lines []line
	for _, raw := range bytes.Split(out, []byte("\n")) {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		var l line
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, craftagent.Refusef(craftagent.ReasonEngine, "unreadable engine output")
		}
		lines = append(lines, l)
	}
	if len(lines) == 0 {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "no engine output")
	}
	return lines, nil
}

func savedBytes(l line) ([]byte, error) {
	var r struct {
		Data string `json:"data"`
	}
	if l.Command != "file.saveAs" || json.Unmarshal(l.Result, &r) != nil || r.Data == "" {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine returned no file")
	}
	b, err := base64.StdEncoding.DecodeString(r.Data)
	if err != nil || len(b) > maxDocumentBytes {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine returned no usable file")
	}
	return b, nil
}

// targets are the write tools that act on the selection when no ids are
// given: the adapter requires them explicitly (a headless run has no
// person's selection).
var targets = map[string]string{
	"text.set":               "id",
	"node.set":               "ids",
	"layout.add":             "ids",
	"component.create":       "ids",
	"component.addProperty":  "id",
	"instance.setProperties": "ids",
	"edit.delete":            "ids",
	"node.get":               "id",
	"component.properties":   "id",
}

// checkParams validates the agent's params for tool: a JSON object, the
// explicit target the tool needs, no file path or address anywhere, and for a
// batch only declared write tools as steps.
func checkParams(tool string, raw json.RawMessage, write bool) error {
	var p map[string]any
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(raw, &p); err != nil || p == nil {
		return invalid("params must be a JSON object")
	}
	if k := forbiddenKey(p); k != "" {
		return invalid("%q is not accepted: documents are read and written only by Crewship", k)
	}
	if tool == "command.batch" {
		return checkBatch(p)
	}
	return checkTarget(tool, p)
}

func checkTarget(tool string, p map[string]any) error {
	switch targets[tool] {
	case "id":
		if _, ok := p["id"]; !ok {
			return invalid("%s needs `id`: one layer id (a number, from node.find), not `ids`", tool)
		}
	case "ids":
		ids, ok := p["ids"].([]any)
		if !ok || len(ids) == 0 {
			return invalid("%s needs `ids`: a non-empty list of layer ids (numbers, from node.find)", tool)
		}
	}
	return nil
}

func checkBatch(p map[string]any) error {
	for k := range p {
		if k != "commands" && k != "label" && k != "onError" && k != mainComponentKey {
			return invalid("command.batch takes commands, label, onError and mainComponent")
		}
	}
	if v, ok := p["onError"]; ok && v != "abort" {
		return invalid("command.batch runs all or nothing (onError: abort)")
	}
	steps, ok := p["commands"].([]any)
	if !ok || len(steps) == 0 || len(steps) > maxBatchSteps {
		return invalid("command.batch needs 1 to %d commands", maxBatchSteps)
	}
	allowed := craftagent.MustPolicy(App).Allowed(craftagent.AccessWrite)
	for i, s := range steps {
		m, ok := s.(map[string]any)
		if !ok {
			return invalid("step %d is not an object", i)
		}
		for k := range m {
			if k != "command" && k != "params" && k != "as" {
				return invalid("step %d: unknown key %q", i, k)
			}
		}
		cmd, _ := m["command"].(string)
		if cmd == "command.batch" || !slices.Contains(allowed, cmd) {
			return invalid("step %d: %q is not an agent write tool", i, cmd)
		}
		params, _ := m["params"].(map[string]any)
		if m["params"] != nil && params == nil {
			return invalid("step %d: params must be an object", i)
		}
		if err := checkTarget(cmd, params); err != nil {
			return err
		}
	}
	return nil
}

// forbiddenKey finds a key that would name a file, folder or address.
func forbiddenKey(v any) string {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			switch strings.ToLower(k) {
			case "path", "paths", "url", "uri", "dir", "folder", "server", "data", "file":
				return k
			}
			if f := forbiddenKey(x); f != "" {
				return f
			}
		}
	case []any:
		for _, x := range t {
			if f := forbiddenKey(x); f != "" {
				return f
			}
		}
	}
	return ""
}

// changes is the change list of a write, from the agent's params and the
// engine's result, without document content.
func changes(tool string, raw json.RawMessage, result json.RawMessage) []craftagent.Change {
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	if tool == "command.batch" {
		steps, _ := p["commands"].([]any)
		var out []craftagent.Change
		for _, s := range steps {
			m, _ := s.(map[string]any)
			cmd, _ := m["command"].(string)
			sp, _ := json.Marshal(m["params"])
			out = append(out, changes(cmd, sp, nil)...)
		}
		return out
	}
	c := craftagent.Change{Kind: tool}
	switch {
	case p["ids"] != nil:
		ids, _ := p["ids"].([]any)
		c.Target, c.Count = idList(ids), len(ids)
	case p["id"] != nil:
		c.Target, c.Count = idList([]any{p["id"]}), 1
	default:
		var r struct {
			ID json.Number `json:"id"`
		}
		if json.Unmarshal(result, &r) == nil && r.ID != "" {
			c.Target = "node:" + r.ID.String()
		}
		c.Count = 1
	}
	return []craftagent.Change{c}
}

func idList(ids []any) string {
	parts := make([]string, 0, len(ids))
	for i, id := range ids {
		if i == 20 {
			parts = append(parts, "…")
			break
		}
		switch v := id.(type) {
		case float64:
			parts = append(parts, "node:"+strconv.FormatInt(int64(v), 10))
		case string:
			parts = append(parts, "node:"+clip(v, 32))
		default:
			parts = append(parts, "node:ref")
		}
	}
	return strings.Join(parts, ",")
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// errorf is a host-side check failure (lost_fidelity in the Service).
// invalid refuses the agent's params and says why (detail.error), so the
// agent can fix the call.
func invalid(format string, args ...any) error {
	return craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"error": fmt.Sprintf(format, args...)})
}

func errorf(format string, args ...any) error { return fmt.Errorf("figcraft: "+format, args...) }
