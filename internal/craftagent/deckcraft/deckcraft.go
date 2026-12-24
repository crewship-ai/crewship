package deckcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	_ "image/jpeg" // DecodeConfig
	_ "image/png"  // DecodeConfig
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// Format is the one document format the adapter edits.
const Format = "pptx"

const (
	maxDocumentBytes = 32 << 20 // mooring.MaxNativeFileBytes
	maxOutputBytes   = 8 << 20
	defaultTimeout   = 60 * time.Second
	maxPictureBytes  = 10 << 20
	maxPicturesBytes = 24 << 20 // of one call
	maxPicturesSize  = 64 << 20 // pixels of one call; the engine holds each picture unpacked
)

// Adapter implements craftagent.Adapter for DeckCraft: `deckcraft-cli run` on a copy of the document in a
// private temporary folder, the only one the engine sees. Engine returns the engine the document's pin names
// (craftagent.ContextEngine on the host).
type Adapter struct {
	Engine func(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error)
	// Timeout of one engine run; zero is 60 s.
	Timeout time.Duration

	mu       sync.Mutex
	tools    []craftagent.EngineTool
	toolsFor string
}

var _ craftagent.Adapter = (*Adapter)(nil)

func (a *Adapter) App() string { return App }

// Handoff: the open editor cannot merge a version saved elsewhere, so the agent writes only under the edit lease.
func (a *Adapter) Handoff(craftagent.Document) craftagent.HandoffMode {
	return craftagent.HandoffLease
}

func (a *Adapter) engine(ctx context.Context, doc craftagent.Document) (craftengine.Engine, error) {
	if a == nil || a.Engine == nil {
		return nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	e, err := a.Engine(ctx, doc)
	if r := craftagent.AsRefusal(err); r != nil {
		return nil, r
	}
	if e == nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return e, nil
}

// EngineTools are the tools whose command the pinned engine has (`deckcraft-cli commands`, one
// "id — label: params" a line), described as Crewship takes them. Cached per engine build.
func (a *Adapter) EngineTools(ctx context.Context, doc craftagent.Document) ([]craftagent.EngineTool, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	known, of := a.tools, a.toolsFor
	a.mu.Unlock()
	if known != nil && of == e.SHA256() {
		return known, nil
	}
	// Two calls may ask a new engine at once: waiting for the other could outlast this one's request.
	dir, err := os.MkdirTemp("", "deckcraft-agent-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out, _, err := a.run(ctx, e, dir, "commands")
	if err != nil {
		return nil, err
	}
	has := map[string]bool{}
	for l := range strings.Lines(string(out)) {
		id, _, _ := strings.Cut(strings.TrimSpace(l), " ")
		has[id] = true
	}
	var tools []craftagent.EngineTool
	for _, t := range craftagent.MustPolicy(App).Tools {
		// Object ids mean nothing without going to their slide first.
		if t.Name == batch || t.Name == insertSlides && !slices.ContainsFunc(insertNeeds, func(id string) bool { return !has[id] }) || has[t.Name] && !slices.ContainsFunc(also[t.Name], func(id string) bool { return !has[id] }) {
			tools = append(tools, craftagent.EngineTool{Name: t.Name, Description: guide[t.Name], InputSchema: schema(t.Name)})
		}
	}
	if len(tools) < 2 {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine's command list is unreadable")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tools, a.toolsFor = tools, e.SHA256()
	return tools, nil
}

// also are the other commands a tool needs.
var also = map[string][]string{"text.set": {"slide.go", "shape.inspect"}, "insert.picture": {"slide.go", "shape.altText"}, setTheme: {"slide.go", "design.colors"}}

// Savable: every declared write goes through the engine's own writer, and Write refuses a presentation that
// writer would cut.
func (a *Adapter) Savable(_ context.Context, doc craftagent.Document, _ craftagent.PolicyTool) (bool, string) {
	if doc.Format != Format {
		return false, craftagent.WithheldFormat
	}
	return true, ""
}

// Read runs a read command on the document's head.
func (a *Adapter) Read(ctx context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (json.RawMessage, error) {
	ctx = forWorkspace(ctx, doc)
	s, err := decode(call.Tool, call.Params)
	if err != nil {
		return nil, err
	}
	params := map[string]any{}
	if s.Slide != nil {
		if *s.Slide < 1 {
			return nil, invalid("slides count from 1")
		}
		params["index"] = *s.Slide - 1
	}
	if call.Tool == "document.inspect" {
		return a.outline(ctx, doc, current, params)
	}
	results, _, err := a.script(ctx, doc, current, []command{{id: call.Tool, params: params}}, nil, false)
	if err != nil {
		return nil, err
	}
	return readable(results[0], nil)
}

// outline is document.inspect with what a save would not keep, so the agent can tell the person before it
// changes anything.
func (a *Adapter) outline(ctx context.Context, doc craftagent.Document, current []byte, params map[string]any) (json.RawMessage, error) {
	commands := []command{{id: "document.inspect", params: params}}
	results, saved, err := a.script(ctx, doc, current, commands, nil, true)
	var losses []craftagent.Loss
	known := err == nil
	if known {
		losses, err = Losses(ctx, current, saved)
		if r := craftagent.AsRefusal(err); r != nil && r.Reason == craftagent.ReasonBusy {
			return nil, r // not finished says nothing about the presentation
		}
		known = err == nil
	} else if craftagent.AsRefusal(err).Reason != craftagent.ReasonEngine {
		return nil, err
	} else if results, _, err = a.script(ctx, doc, current, commands, nil, false); err != nil {
		return nil, err
	}
	if !known {
		return readable(results[0], map[string]any{"not_kept_unknown": "Crewship could not check what a save would lose, so changes will probably be refused. Tell the person."})
	}
	if len(losses) == 0 {
		return readable(results[0], nil)
	}
	return readable(results[0], map[string]any{"not_kept": losses})
}

// readable is an engine's answer for the agent: slides are numbered from 1 as in every tool here, and what
// is about the engine's session and not the presentation is left out. more is added to it.
func readable(raw json.RawMessage, more map[string]any) (json.RawMessage, error) {
	var v map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&v) != nil || v == nil {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "unreadable engine output")
	}
	maps.DeleteFunc(v, func(k string, _ any) bool {
		switch k {
		case "path", "dirty", "selection", "undo", "redo", "notesBody":
			return true
		}
		return false
	})
	number := func(m map[string]any) {
		if n, ok := m["index"].(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				delete(m, "index")
				m["slide"] = i + 1
			}
		}
	}
	number(v)
	maps.Copy(v, more)
	if slides, ok := v["slides"].([]any); ok {
		for _, s := range slides {
			if m, ok := s.(map[string]any); ok {
				number(m)
				delete(m, "id") // slides are named by their number; ids are for objects
			}
		}
	}
	return json.Marshal(v)
}

// Write runs one write command or a batch on base and returns the engine's file. The engine first saves base
// untouched: what that save loses, any save would.
func (a *Adapter) Write(ctx context.Context, doc craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	return a.write(ctx, doc, call, base, false)
}

// WriteCopy is Write for a new document: it returns the file whatever it lost, and says what.
func (a *Adapter) WriteCopy(ctx context.Context, doc craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	return a.write(ctx, doc, call, base, true)
}

func (a *Adapter) write(ctx context.Context, doc craftagent.Document, call craftagent.Call, base []byte, lossy bool) (craftagent.Candidate, error) {
	// Both engine runs and the checks share this: the agent's own request ends after 180 s.
	ctx, cancel := context.WithTimeout(forWorkspace(ctx, doc), 2*a.timeout())
	defer cancel()
	steps, err := stepsOf(call.Tool, call.Params)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	was, err := inspect(ctx, base)
	if err != nil {
		return craftagent.Candidate{}, refusal(err)
	}
	if was.signed {
		// Any save ends a signature, and nobody signed a changed copy.
		r := craftagent.Refuse(craftagent.ReasonNotSavable, "digitally signed")
		r.Message = "This presentation is digitally signed. Any change would end the signature, so agents do not change it or copy it. Nothing was changed."
		r.Hint = "Tell the person. They can remove the signature in PowerPoint first."
		return craftagent.Candidate{}, r
	}
	p, err := planOf(steps, was, doc.Untouched)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	pictures, err := readPictures(ctx, p.sources())
	if err != nil {
		return craftagent.Candidate{}, err
	}
	_, same, err := a.script(ctx, doc, base, nil, nil, true)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	untouched, err := inspect(ctx, same)
	if err != nil {
		return craftagent.Candidate{}, unusable(err)
	}
	if len(untouched.slides) != len(was.slides) {
		// Slide numbers would mean other slides to the engine: not even a copy can be right.
		r := craftagent.Refuse(craftagent.ReasonNotSavable, was.lost(untouched))
		r.Message = "The presentation application cannot read every slide of this presentation, so an agent cannot change it or make a changed copy. Nothing was changed."
		r.Hint = "Tell the person. Opening it in PowerPoint and saving it again may repair it."
		return craftagent.Candidate{}, r
	}
	if losses := was.lost(untouched); len(losses) != 0 && !lossy {
		return craftagent.Candidate{Losses: losses}, nil
	}
	if len(p.inserted) != 0 {
		if pictures, err = a.arrange(ctx, doc, base, p, was, pictures); err != nil {
			return craftagent.Candidate{}, err
		}
	}
	results, out, err := a.script(ctx, doc, base, p.commands, pictures, true)
	if err != nil {
		return craftagent.Candidate{}, err
	}
	is, err := inspect(ctx, out)
	if err != nil {
		return craftagent.Candidate{}, unusable(err)
	}
	for i, r := range results {
		if e := p.commands[i].empty; e != nil {
			*e = blank(r, steps[p.commands[i].step])
		}
	}
	if err := p.landed(is); err != nil {
		return craftagent.Candidate{}, err
	}
	unchanged, err := samePackage(ctx, same, out)
	if err != nil {
		return craftagent.Candidate{}, unusable(err)
	}
	c := craftagent.Candidate{Bytes: out, Changes: p.changes, Warnings: slices.Concat(p.warnings, p.deadLinks(was), p.sideEffects(was, is)), Losses: p.check(was, is), Unchanged: unchanged, Stored: p.stored(is)}
	for i, r := range results {
		if s := steps[p.commands[i].step]; p.commands[i].asks && mixed(r, s) {
			c.Warnings = append(c.Warnings, "Object "+strconv.FormatInt(*s.ID, 10)+" had text in more than one format; the new text has the format of its beginning. Tell the person.")
		}
	}
	return c, nil
}

// Verify is the host's own check, without the engine.
func (a *Adapter) Verify(ctx context.Context, doc craftagent.Document, _ craftagent.Tool, call craftagent.Call, base, candidate []byte) error {
	ctx = forWorkspace(ctx, doc)
	steps, err := stepsOf(call.Tool, call.Params)
	if err != nil {
		return err
	}
	was, err := inspect(ctx, base)
	if err != nil {
		return refusal(err)
	}
	is, err := inspect(ctx, candidate)
	if err != nil {
		return unusable(err)
	}
	p, err := planOf(steps, was, doc.Untouched)
	if err != nil {
		return err
	}
	if err := p.landed(is); err != nil {
		return err
	}
	if losses := p.check(was, is); len(losses) != 0 {
		return craftagent.Refuse(craftagent.ReasonLostFidelity, losses)
	}
	return nil
}

// readPictures reads the pictures the commands put in, by the command's place.
func readPictures(ctx context.Context, commands []command) (map[int][]byte, error) {
	pictures, left, size := map[int][]byte{}, int64(maxPicturesBytes), int64(maxPicturesSize)
	for i, c := range commands {
		if c.source == "" {
			continue
		}
		b, err := craftagent.ReadFile(ctx, c.source, min(maxPictureBytes, left))
		if err != nil {
			return nil, err
		}
		name := clip(filepath.Base(c.source), 80)
		header, format, err := image.DecodeConfig(bytes.NewReader(b))
		// Others can hold a picture larger than their header says.
		if err != nil || !slices.Contains([]string{"png", "jpeg"}, format) || header.Width < 1 || header.Height < 1 {
			return nil, invalid("insert.picture: %s is not a PNG or JPEG picture. Convert it to PNG or JPEG first", name)
		}
		if int64(header.Width) > size/int64(header.Height) {
			return nil, invalid("insert.picture: %s is %d × %d pixels; the pictures of one call may have %d million together. Make it smaller first", name, header.Width, header.Height, maxPicturesSize/1_000_000)
		}
		size -= int64(header.Width) * int64(header.Height)
		pictures[i], left = b, left-int64(len(b))
	}
	return pictures, nil
}

// script runs the commands on base and returns their results, and with save the file they made. pictures are
// the files of commands, by their place; the engine sees them under names of ours.
func (a *Adapter) script(ctx context.Context, doc craftagent.Document, base []byte, commands []command, pictures map[int][]byte, save bool) ([]json.RawMessage, []byte, error) {
	e, err := a.engine(ctx, doc)
	if err != nil {
		return nil, nil, err
	}
	if len(base) == 0 {
		return nil, nil, refusal(errUnreadable)
	}
	if len(base) > maxDocumentBytes {
		return nil, nil, refusal(errTooMuch)
	}
	dir, err := os.MkdirTemp("", "deckcraft-agent-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	const in, list, out = "in.pptx", "commands.txt", "out.pptx"
	if err = os.WriteFile(filepath.Join(dir, in), base, 0o600); err != nil {
		return nil, nil, err
	}
	root := e.Root(dir)
	args := []string{"run", "--in", root + "/" + in}
	if len(commands) != 0 {
		var lines bytes.Buffer
		for i, c := range commands {
			if b, ok := pictures[i]; ok {
				name := "picture-" + strconv.Itoa(i+1)
				if err = os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
					return nil, nil, err
				}
				withPath := map[string]any{"path": root + "/" + name}
				maps.Copy(withPath, c.params)
				c.params = withPath
			}
			raw, err := json.Marshal(c.params) // one line: a line break in a text is escaped
			if err != nil {
				return nil, nil, err
			}
			lines.WriteString(c.id + "=" + string(raw) + "\n")
		}
		if err = os.WriteFile(filepath.Join(dir, list), lines.Bytes(), 0o600); err != nil {
			return nil, nil, err
		}
		args = append(args, "--cmd-file", root+"/"+list, "--print")
	}
	if save {
		args = append(args, "--save", root+"/"+out)
	}
	stdout, stderr, err := a.run(ctx, e, dir, args...)
	if err != nil {
		if m := failedLine.FindStringSubmatch(stderr); m != nil {
			if n, _ := strconv.Atoi(m[1]); n >= 1 && n <= len(commands) {
				c := commands[n-1]
				detail := map[string]any{"step": c.step + 1, "command": c.id}
				if c.slide != 0 {
					detail = map[string]any{"new_slide": c.slide, "command": c.id}
				}
				detail["error"] = clip(strings.TrimSpace(strings.NewReplacer(dir+"/", "", dir, "", root+"/", "", root, "").Replace(m[2])), 400)
				return nil, nil, craftagent.Refuse(craftagent.ReasonInvalid, detail)
			}
		}
		return nil, nil, err
	}
	results := make([]json.RawMessage, 0, len(commands))
	for l := range strings.Lines(string(stdout)) {
		id, result, ok := strings.Cut(strings.TrimSpace(l), " → ")
		if !ok || len(results) == len(commands) || id != commands[len(results)].id || !json.Valid([]byte(result)) {
			return nil, nil, craftagent.Refusef(craftagent.ReasonEngine, "unreadable engine output")
		}
		results = append(results, json.RawMessage(result))
	}
	if len(results) != len(commands) {
		return nil, nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine answered %d of %d commands", len(results), len(commands))
	}
	if !save {
		return results, nil, nil
	}
	saved, err := readSaved(dir, out)
	return results, saved, err
}

// failedLine is the engine's word on the command that failed, without the folder in front of it.
var failedLine = regexp.MustCompile(`commands\.txt:(\d+): ([^\n]*)`)

// readSaved reads the file the engine wrote: a plain file inside dir, of a size a document may have.
func readSaved(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine returned no file")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "the engine returned no file")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxDocumentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxDocumentBytes {
		return nil, refusal(errTooMuch)
	}
	return b, nil
}

func (a *Adapter) timeout() time.Duration {
	if a.Timeout > 0 {
		return a.Timeout
	}
	return defaultTimeout
}

func (a *Adapter) run(ctx context.Context, e craftengine.Engine, dir string, args ...string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout())
	defer cancel()
	stdout, stderr := &capped{max: maxOutputBytes}, &capped{max: 64 << 10}
	err := e.Run(ctx, dir, args, stdout, stderr)
	switch {
	case stdout.over:
		return nil, "", craftagent.Refuse(craftagent.ReasonTooLarge, nil)
	case err != nil && (errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil):
		return nil, "", craftagent.Refusef(craftagent.ReasonBusy, "the engine did not finish in time")
	case err != nil:
		return nil, stderr.String(), craftagent.Refusef(craftagent.ReasonEngine, "the engine failed")
	}
	return stdout.Bytes(), stderr.String(), nil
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

// textRun is a run of a text, as shape.inspect gives it. Kind is there only for what is not plain text.
type textRun struct {
	Text  string          `json:"text"`
	Props any             `json:"props"`
	Kind  json.RawMessage `json:"kind"`
}

// runsOf are the runs of the text a step replaces; false when the answer cannot be read. inspected is the
// engine's answer to shape.inspect.
func runsOf(inspected json.RawMessage, s step) ([]textRun, bool) {
	type body struct {
		Paragraphs []struct {
			Runs []textRun `json:"runs"`
		} `json:"paragraphs"`
	}
	var v struct {
		Shape *struct {
			Text body            `json:"text"`
			Kind json.RawMessage `json:"kind"`
		} `json:"shape"`
	}
	if json.Unmarshal(inspected, &v) != nil || v.Shape == nil {
		return nil, false
	}
	text := v.Shape.Text
	if s.Row != nil {
		rows := tableRows(v.Shape.Kind)
		if *s.Row > len(rows) || *s.Column > len(rows[*s.Row-1].Cells) || json.Unmarshal(rows[*s.Row-1].Cells[*s.Column-1].Text, &text) != nil {
			return nil, false
		}
	}
	var runs []textRun
	for _, p := range text.Paragraphs {
		runs = append(runs, p.Runs...)
	}
	return runs, true
}

// blank reports whether the text a step replaces says nothing.
func blank(inspected json.RawMessage, s step) bool {
	runs, ok := runsOf(inspected, s)
	return ok && !slices.ContainsFunc(runs, func(r textRun) bool { return r.Kind == nil && strings.TrimSpace(r.Text) != "" })
}

// mixed reports whether the text a step replaces has more than one format: the engine gives the new text the
// format of the first run.
func mixed(inspected json.RawMessage, s step) bool {
	runs, _ := runsOf(inspected, s)
	first := ""
	for _, r := range runs {
		props, _ := json.Marshal(r.Props)
		if first == "" {
			first = string(props)
		} else if first != string(props) {
			return true
		}
	}
	return false
}

type tableRow struct {
	Cells []struct {
		Text json.RawMessage `json:"text"`
	} `json:"cells"`
}

// tableRows finds the rows of a table, directly in its kind or one level down.
func tableRows(kind json.RawMessage) []tableRow {
	var own struct {
		Rows []tableRow `json:"rows"`
	}
	if json.Unmarshal(kind, &own) == nil && len(own.Rows) != 0 {
		return own.Rows
	}
	var under map[string]json.RawMessage
	if json.Unmarshal(kind, &under) == nil {
		for _, v := range under {
			if json.Unmarshal(v, &own) == nil && len(own.Rows) != 0 {
				return own.Rows
			}
		}
	}
	return nil
}
