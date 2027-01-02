// Package wordcraft is the WordCraft adapter of the Craft agent tools
// (docs/specs/craft-native.md). Every operation is a sequence of WordCraft's own
// registry commands, run by the pinned engine on the document's native JSON
// (`wordcraft-cli run --file document.json --cmd … --save result.json`), the
// same engine and storage the editor and the server's save validation use.
// Crewship chooses which commands an agent may send, places them on a body
// paragraph the agent named, and checks the result independently; it never
// edits a document itself.
//
// WordCraft has no cell-style merge: the hand-off is lease_handoff. The agent
// writes only while it holds the document's edit lease; an open editor with
// unsaved work keeps it and the agent gets holder_human, a clean editor opens
// the new version (lib/mooring/craft-agent-tools.ts).
package wordcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// App is the craftapps id.
const App = "wordcraft"

// Adapter wraps the pinned WordCraft engine. Engine and Load come from the
// host: the engine the document's pin names, and the bytes of the document's
// saved head (native JSON). Neither takes anything from the agent.
type Adapter struct {
	Engine func(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error)
	Load   func(ctx context.Context, doc craftagent.Document) ([]byte, error)
	// Timeout is the base time one engine run gets; a larger document gets
	// more (mooring.ValidationTimeoutFrom). Zero means 30 s.
	Timeout time.Duration

	mu       sync.Mutex
	registry map[string]map[string]string // engine sha256 → command id → params text
}

var _ craftagent.Adapter = (*Adapter)(nil)

func (a *Adapter) App() string { return App }

// Handoff: WordCraft's editor cannot merge another writer's changes into
// unsaved work, so the agent writes only under the lease.
func (a *Adapter) Handoff(craftagent.Document) craftagent.HandoffMode {
	return craftagent.HandoffLease
}

// MaxDocumentBytes bounds the native document an engine run takes (the
// native store's own limit).
const MaxDocumentBytes = 32 << 20

func (a *Adapter) engine(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error) {
	if a == nil || a.Engine == nil {
		return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	e, err := a.Engine(ctx, doc)
	if err != nil || e == nil || e.Application() != App {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return e, nil
}

// engineOutput is a bounded writer: past its limit the run fails.
type engineOutput struct {
	bytes.Buffer
	limit int
}

var errOutputTooLarge = errors.New("wordcraft: engine output too large")

func (b *engineOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errOutputTooLarge
	}
	return b.Buffer.Write(p)
}

// execution is what one engine run left behind.
type execution struct {
	stdout, stderr, root string
	failed               bool   // the engine refused, with its reason on stderr
	file                 []byte // the output file, when the run made one
}

// inputFile is a further file of an engine run, next to the document.
type inputFile struct {
	name string
	data []byte
}

// exec executes one engine command line on the document in a fresh directory.
// args gets the document's path in the engine's view and the path of the file
// named output there.
func (a *Adapter) exec(ctx context.Context, e craftengine.Engine, document []byte, output string, args func(input, output string) []string, files ...inputFile) (*execution, error) {
	if len(document) == 0 || len(document) > MaxDocumentBytes || !json.Valid(document) {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	base := a.Timeout
	if base <= 0 {
		base = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, mooring.ValidationTimeoutFrom(base, len(document)))
	defer cancel()
	dir, err := os.MkdirTemp("", "craft-agent-word-")
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	defer os.RemoveAll(dir)
	if err = os.WriteFile(filepath.Join(dir, "document.json"), document, 0o600); err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	for _, f := range files {
		if err = os.WriteFile(filepath.Join(dir, f.name), f.data, 0o600); err != nil {
			return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
		}
	}
	root := e.Root(dir)
	out := &engineOutput{limit: 8 << 20}
	errOut := &engineOutput{limit: 64 << 10}
	err = e.Run(ctx, dir, args(root+"/document.json", root+"/"+output), out, errOut)
	if err != nil && ctx.Err() != nil {
		return nil, craftagent.Refuse(craftagent.ReasonBusy, nil)
	}
	x := &execution{stdout: out.String(), stderr: errOut.String(), root: root, failed: err != nil}
	if x.failed {
		return x, nil
	}
	path := filepath.Join(dir, output)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return x, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > MaxDocumentBytes {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if x.file, err = os.ReadFile(path); err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return x, nil
}

// run is exec for a read (its answer on stdout) or a write, whose result is the
// document the engine saved.
func (a *Adapter) run(ctx context.Context, e craftengine.Engine, document []byte, args func(input, output string) []string, write bool, files ...inputFile) (stdout []byte, saved []byte, err error) {
	x, err := a.exec(ctx, e, document, "result.json", args, files...)
	if err != nil {
		return nil, nil, err
	}
	if x.failed {
		return nil, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if !write {
		if x.stderr != "" {
			return nil, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
		}
		return []byte(x.stdout), nil, nil
	}
	// One success line and nothing else: any warning refuses the write.
	if !mooring.EngineWroteOnly(x.stdout, x.stderr, "wrote "+x.root+"/result.json\n") || !json.Valid(x.file) {
		return nil, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return nil, x.file, nil
}

// commands reads the pinned engine's own registry (`commands --json`) once
// per engine digest: command id → its parameter description.
func (a *Adapter) commands(ctx context.Context, e craftengine.Engine) (map[string]string, error) {
	a.mu.Lock()
	cached, ok := a.registry[e.SHA256()]
	a.mu.Unlock()
	if ok {
		return cached, nil
	}
	out, _, err := a.run(ctx, e, []byte(`{}`), func(string, string) []string { return []string{"commands", "--json"} }, false)
	if err != nil {
		return nil, err
	}
	var list []struct {
		ID      string `json:"id"`
		Params  string `json:"params"`
		Mutates bool   `json:"mutates"`
	}
	if json.Unmarshal(out, &list) != nil || len(list) == 0 {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	registry := make(map[string]string, len(list))
	for _, c := range list {
		registry[c.ID] = c.Params
	}
	a.mu.Lock()
	if a.registry == nil {
		a.registry = map[string]map[string]string{}
	}
	a.registry[e.SHA256()] = registry
	a.mu.Unlock()
	return registry, nil
}

// EngineTools offers a tool only when the pinned engine's own registry holds
// every command the tool runs. Its name is the tool's upstream command, as
// the policy declares it; the schema is what this adapter accepts.
func (a *Adapter) EngineTools(ctx context.Context, doc craftagent.Document) ([]craftagent.EngineTool, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	registry, err := a.commands(ctx, e)
	if err != nil {
		return nil, err
	}
	policy := craftagent.MustPolicy(App)
	var out []craftagent.EngineTool
	for _, pt := range policy.Tools {
		spec, ok := tools[pt.Name]
		if !ok {
			continue
		}
		present := true
		for _, id := range spec.commands() {
			if _, ok := registry[id]; !ok {
				present = false
			}
		}
		if present {
			out = append(out, craftagent.EngineTool{Name: pt.EngineName(), Description: spec.description, InputSchema: json.RawMessage(spec.schema)})
		}
	}
	return out, nil
}

// Savable: the native JSON a .docx is stored as keeps everything a write of
// these tools touches (craft-native/matice/wordcraft.md, E1–E3); the export
// back to .docx is the engine's own. Only a .docx is offered: a .doc is read
// only, and its download would change format.
func (a *Adapter) Savable(_ context.Context, doc craftagent.Document, tool craftagent.PolicyTool) (bool, string) {
	if _, ok := tools[tool.Name]; !ok {
		return false, "no adapter for " + tool.Name
	}
	if doc.Format != "docx" {
		return false, "only a .docx is written"
	}
	return true, ""
}

// Read runs a read tool on current, the saved head the Service read (or,
// when the caller passes none, the bytes Load returns).
func (a *Adapter) Read(ctx context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (json.RawMessage, error) {
	if call.Tool != "read_document" {
		return nil, craftagent.Refuse(craftagent.ReasonUnknownTool, nil)
	}
	p, err := parseRead(call.Params)
	if err != nil {
		return nil, err
	}
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	document := current
	if document == nil {
		if a.Load == nil {
			return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
		}
		if document, err = a.Load(ctx, doc); err != nil {
			return nil, craftagent.AsRefusal(err)
		}
	}
	out, _, err := a.run(ctx, e, document, func(input, _ string) []string { return []string{"inspect", input} }, false)
	if err != nil {
		return nil, err
	}
	dropped, err := mooring.WordImportDropped(document)
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	m, err := parseModel(document)
	if err != nil {
		return nil, err
	}
	runs := map[int][]map[string]any{}
	tables := map[int]*readTable{}
	for i := range m.body {
		if i < p.Start || i-p.Start >= p.Limit {
			continue // not in the answer
		}
		if m.body[i].Kind == "table" {
			tables[i] = m.body[i].readTable()
		}
		if m.body[i].Kind == "para" {
			if r := m.body[i].runFormats(); r != nil {
				runs[i] = r
			}
		}
	}
	return readResult(out, p, dropped, runs, tables, m.tracksChanges())
}

// tracksChangesRefusal is the answer when the engine recorded a change as a
// tracked one that cannot be told from a loss.
func tracksChangesRefusal() error {
	r := craftagent.Refuse(craftagent.ReasonNotSavable, map[string]string{"problem": "track_changes"})
	r.Message = "Track Changes is on in this document, and an agent can't make this change as a tracked one. Nothing was changed."
	r.Hint = "Tell the person what you wanted to change. They can turn off Track Changes on the Review tab, save, and ask you again; your changes are then not marked. Do not make a copy."
	r.Retry = craftagent.RetryAskPerson
	return r
}

// importDroppedDetail tells the agent why it may not write: which parts of the
// imported file lost which markup, and that the person decides.
func importDroppedDetail(dropped []mooring.WordDroppedMarkup) map[string]any {
	why, advice := "had markup the Word editor here can't keep", ""
	if mooring.AnyTableMarks(dropped) {
		advice = " Part of it is tracked changes that insert, delete or merge table rows or cells. Tell the person they can accept or reject those in Word and attach the file to a chat again."
	}
	if mooring.OnlyTableMarks(dropped) {
		advice = " It is tracked changes that insert, delete or merge table rows or cells. Tell the person they can accept or reject those in Word and attach the file to a chat again; you can edit the new document."
	}
	if mooring.UncheckedTableMarks(dropped) {
		if !slices.ContainsFunc(dropped, func(d mooring.WordDroppedMarkup) bool {
			return !slices.Equal(d.Namespaces, []string{mooring.UncheckedTableMark})
		}) {
			why = "could not be checked in full"
		}
		advice += " Nobody could check whether it had tracked changes that insert, delete or merge table rows or cells; the editor here can't keep those."
	}
	return map[string]any{
		"import_dropped": dropped,
		"why":            "The file this document was imported from " + why + ". The person was told; agent edits are refused on this document." + advice,
	}
}

// Write plans the tool's engine commands on base, runs them, and reports the
// change. It saves nothing.
func (a *Adapter) Write(ctx context.Context, doc craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	spec, ok := tools[call.Tool]
	if !ok || spec.plan == nil {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonUnknownTool, nil)
	}
	model, err := parseModel(base)
	if err != nil {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	// The file this document came from held markup it doesn't keep: the person
	// was told when it opened, and the agent doesn't write over that loss.
	if dropped, err := mooring.WordImportDropped(base); err != nil || len(dropped) > 0 {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonLostFidelity, importDroppedDetail(dropped))
	}
	plan, err := spec.plan(model, call.Params)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	if size := plan.size(); size > maxCommandBytes {
		r := craftagent.Refuse(craftagent.ReasonTooLarge, map[string]int{"bytes": size, "max_bytes": maxCommandBytes})
		r.Message = "This edit is too large for one call. Nothing was changed."
		r.Hint = "Split it into several calls, for example half of the rows, blocks or replacements in each, and read the document again between them."
		return craftagent.Candidate{}, r
	}
	pictures, files, err := plan.readPictures(ctx, len(base))
	if err != nil {
		return craftagent.Candidate{}, err
	}
	e, err := a.engine(ctx, doc)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	author, marked := authorOf(craftagent.Author(ctx)), tracked[call.Tool] && model.tracksChanges()
	_, result, err := a.run(ctx, e, base, func(input, output string) []string {
		args := []string{"run", "--file", input}
		if marked {
			args = append(args, "--author", author)
		}
		if len(plan.commands) > 0 {
			// AutoCorrect rewrites what is typed, and the end of the paragraph
			// before a new one, which is the person's text.
			args = append(args, "--cmd", autoCorrectOff)
		}
		for _, c := range plan.commands {
			if c.picture != 0 { // the engine's own path of the file
				params := map[string]any{"path": strings.TrimSuffix(input, "document.json") + pictureName(c.picture), "alt": c.alt}
				if c.width != 0 {
					params["width"] = c.width
				}
				c = cmd(c.name, params)
			}
			args = append(args, "--cmd", c.name+"="+string(c.params))
		}
		return append(args, "--save", output)
	}, true, files...)
	if err != nil {
		if unknown := model.unknownStyle(plan.styles); unknown != nil && craftagent.AsRefusal(err).Reason == craftagent.ReasonEngine {
			return craftagent.Candidate{}, unknown
		}
		return craftagent.Candidate{}, err
	}
	cand := craftagent.Candidate{Bytes: result, Changes: plan.changes, Warnings: plan.warnings, Stored: plan.stored}
	if len(pictures) != 0 {
		cand.Warnings = append(cand.Warnings, plan.narrowed(result)...)
	} else if commands, err := json.Marshal(plan.commands); err == nil {
		cand.Commands = commands
	}
	same, losses, err := compareKept(base, result)
	if err != nil {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	cand.Losses = losses
	cand.Unchanged = same
	if !same && marked {
		cand.Warnings = append(cand.Warnings, trackedNote(author))
	} else if !same && model.tracksChanges() && !recordedChange(base, result) {
		cand.Warnings = append(cand.Warnings, "Track Changes is on in this document, but this change is not marked as one. Tell the person.")
	}
	return cand, nil
}

// Verify is the host's own check of the engine's result for the tool, from
// the two native documents (verify.go). format_text, start_on_new_page and
// insert_blocks are also compared with what the call asks for.
//
// A refusal of a tracked change says so: nothing is lost there, and the person
// can turn Track Changes off. A result that lost something besides keeps its
// reason: turning it off would not bring that back.
func (a *Adapter) Verify(ctx context.Context, _ craftagent.Document, tool craftagent.Tool, call craftagent.Call, base, candidate []byte) error {
	err := verifyCall(ctx, tool, call, base, candidate)
	if err != nil && craftagent.AsRefusal(err).Reason == craftagent.ReasonLostFidelity && onlyRecorded(tool.Name, base, candidate) {
		return tracksChangesRefusal()
	}
	return err
}

func verifyCall(ctx context.Context, tool craftagent.Tool, call craftagent.Call, base, candidate []byte) error {
	if m, err := parseModel(base); err == nil && tracked[tool.Name] && m.tracksChanges() {
		return verifyTracked(tool.Name, call.Params, authorOf(craftagent.Author(ctx)), base, candidate)
	}
	if err := verify(tool.Name, base, candidate); err != nil {
		return err
	}
	switch tool.Name {
	case "format_text":
		return verifyFormat(call.Params, base, candidate)
	case "start_on_new_page":
		return verifyNewPage(call.Params, base, candidate)
	case "edit_table":
		return verifyTable(call.Params, base, candidate)
	case "delete_blocks":
		return verifyDelete(call.Params, base, candidate)
	case "insert_blocks":
		return verifyBlocks(ctx, call.Params, base, candidate)
	}
	return nil
}

// maxCommandBytes bounds the commands of one engine run. The bounds of each
// tool allow far more than an edit needs: 200 cells of 64 KiB are 12 MiB.
const maxCommandBytes = 1 << 20

// size is how much the engine is sent.
func (p plan) size() int {
	n := 0
	for _, c := range p.commands {
		n += len(c.name) + len(c.params) + len(c.alt) + len("--cmd=")
	}
	return n
}

// autoCorrectOff precedes the commands of every write.
const autoCorrectOff = `tools.autocorrect={"enabled":false}`

// command is one registry command and its params.
type command struct {
	name   string
	params json.RawMessage
	// insert.picture: which of the plan's pictures, from 1, its alternative
	// text and its width in points or 0.
	picture int
	alt     string
	width   float64
}

func (c command) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Command string          `json:"command"`
		Params  json.RawMessage `json:"params"`
	}{c.name, c.params})
}

func cmd(name string, params any) command {
	raw, _ := json.Marshal(params)
	return command{name: name, params: raw}
}

// textOK accepts one value of agent text: valid UTF-8 within the bound, no
// control characters but tab (a new line is a new paragraph: insert_paragraph).
func textOK(s string, allowEmpty bool) bool {
	if (!allowEmpty && s == "") || len(s) > maxText || !utfValid(s) {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool { return (r < 0x20 && r != '\t') || r == 0x7f || r == '\ufffc' })
}
