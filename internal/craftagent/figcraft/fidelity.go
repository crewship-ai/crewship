package figcraft

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

const (
	documentMember  = "document.json"
	thumbnailMember = "thumbnail.png"
	// maxMemberBytes bounds one decompressed member the host reads.
	maxMemberBytes = 256 << 20
	maxLosses      = 20
)

// archive is a .figcraft file's members.
type archive map[string][]byte

func readArchive(b []byte) (archive, error) {
	if !bytes.HasPrefix(b, []byte("PK\x03\x04")) {
		return nil, errorf("not a FigCraft file")
	}
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, errorf("unreadable FigCraft file")
	}
	out := archive{}
	var total int64
	for _, f := range z.File {
		if _, dup := out[f.Name]; dup {
			return nil, errorf("duplicate member %q", f.Name)
		}
		r, err := f.Open()
		if err != nil {
			return nil, errorf("unreadable member %q", f.Name)
		}
		data, err := io.ReadAll(io.LimitReader(r, maxMemberBytes+1))
		_ = r.Close()
		if err != nil || len(data) > maxMemberBytes {
			return nil, errorf("member %q too large", f.Name)
		}
		if total += int64(len(data)); total > 4*maxMemberBytes {
			return nil, errorf("file too large")
		}
		out[f.Name] = data
	}
	if _, ok := out[documentMember]; !ok {
		return nil, errorf("no %s", documentMember)
	}
	return out, nil
}

func (a archive) document() (map[string]any, error) {
	var d map[string]any
	dec := json.NewDecoder(bytes.NewReader(a[documentMember]))
	dec.UseNumber()
	if err := dec.Decode(&d); err != nil || d["format"] != "figcraft" {
		return nil, errorf("%s is not a FigCraft document", documentMember)
	}
	return d, nil
}

// Losses compares base with the engine's untouched save of it (no command
// run): every member but the thumbnail must still be there, members other
// than the document byte for byte, and every non-empty value of the document
// must still be held, at its place or (for an object or a list the writer
// moves, such as a shared vector network) anywhere in the saved document.
// What is not held is a loss.
func Losses(base, untouched []byte) ([]craftagent.Loss, error) {
	b, err := readArchive(base)
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, err.Error())
	}
	u, err := readArchive(untouched)
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, err.Error())
	}
	var losses []craftagent.Loss
	for _, name := range sortedKeys(b) {
		switch got, ok := u[name]; {
		case name == thumbnailMember:
			// The writer draws it from the document, and none for an empty page.
		case !ok:
			losses = append(losses, craftagent.Loss{Part: name, Reason: "the pinned FigCraft does not write this part"})
		case name != documentMember && !bytes.Equal(got, b[name]):
			losses = append(losses, craftagent.Loss{Part: name, Reason: "the pinned FigCraft rewrites this part"})
		}
	}
	bd, err := b.document()
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, err.Error())
	}
	ud, err := u.document()
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, err.Error())
	}
	// The writer stores a layer that matches another (an instance of a component, say) as a
	// mirror holding only its differences; a file written in full is not losing what its mirror
	// inherits. Both sides are compared expanded.
	bd, ud = expandMirrors(bd), expandMirrors(ud)
	if empty(bd["name"]) {
		delete(bd, "name") // the engine gives a document without a name one
	}
	held := map[[32]byte]bool{}
	collect(ud, held)
	var paths []string
	lost(bd, ud, documentMember, held, &paths)
	for _, p := range paths {
		if len(losses) >= maxLosses {
			losses = append(losses, craftagent.Loss{Part: "…", Reason: "more values the pinned FigCraft does not keep"})
			break
		}
		losses = append(losses, craftagent.Loss{Part: p, Reason: "the pinned FigCraft does not keep this value"})
	}
	return losses, nil
}

// expandMirrors returns doc with each mirror layer (`"mirror": true`, `source`) written in full:
// its source's keys (expanded first), its `kind` object's keys, then its own keys. A mirror chain
// that loops or passes 64 steps is left as it is.
func expandMirrors(d map[string]any) map[string]any {
	nodes, ok := d["nodes"].(map[string]any)
	if !ok {
		return d
	}
	done := map[string]map[string]any{}
	var expand func(id string, depth int) (map[string]any, bool)
	expand = func(id string, depth int) (map[string]any, bool) {
		if e, ok := done[id]; ok {
			return e, true
		}
		n, ok := nodes[id].(map[string]any)
		if !ok || depth > 64 {
			return nil, false
		}
		if m, _ := n["mirror"].(bool); !m {
			return n, true
		}
		src, ok := expand(fmt.Sprint(n["source"]), depth+1)
		if !ok {
			return n, true
		}
		out := make(map[string]any, len(src)+len(n))
		for k, v := range src {
			out[k] = v
		}
		if kind, ok := n["kind"].(map[string]any); ok {
			for k, v := range kind {
				out[k] = v
			}
		}
		for k, v := range n {
			switch k {
			case "mirror", "kind":
			default:
				out[k] = v
			}
		}
		done[id] = out
		return out, true
	}
	expanded := make(map[string]any, len(nodes))
	for id, n := range nodes {
		if e, ok := expand(id, 0); ok {
			expanded[id] = e
		} else {
			expanded[id] = n
		}
	}
	out := make(map[string]any, len(d))
	for k, v := range d {
		out[k] = v
	}
	out["nodes"] = expanded
	return out
}

// lost appends the paths of base values the untouched save does not hold.
func lost(base, saved any, at string, held map[[32]byte]bool, out *[]string) {
	switch b := base.(type) {
	case map[string]any:
		s, ok := saved.(map[string]any)
		if !ok {
			if !held[hash(base)] {
				*out = append(*out, at)
			}
			return
		}
		for _, k := range sortedKeys(b) {
			v := b[k]
			if sv, ok := s[k]; ok {
				lost(v, sv, at+"/"+k, held, out)
				continue
			}
			if empty(v) {
				continue // a default the writer leaves out
			}
			if composite(v) && held[hash(v)] {
				continue // moved, not lost (e.g. a vector network into the shared table)
			}
			*out = append(*out, at+"/"+k)
		}
	case []any:
		s, ok := saved.([]any)
		if ok && len(s) == len(b) {
			for i := range b {
				lost(b[i], s[i], at+"/"+strconv.Itoa(i), held, out)
			}
			return
		}
		if !empty(base) && !held[hash(base)] {
			*out = append(*out, at)
		}
	default:
		if !sameScalar(base, saved) {
			*out = append(*out, at)
		}
	}
}

func sameScalar(a, b any) bool {
	an, aok := a.(json.Number)
	bn, bok := b.(json.Number)
	if aok && bok {
		af, e1 := an.Float64()
		bf, e2 := bn.Float64()
		return e1 == nil && e2 == nil && float32(af) == float32(bf)
	}
	return a == b
}

func empty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	case string:
		return t == ""
	case bool:
		return !t
	case json.Number:
		f, err := t.Float64()
		return err == nil && f == 0
	}
	return false
}

func composite(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return true
	}
	return false
}

func collect(v any, into map[[32]byte]bool) {
	switch t := v.(type) {
	case map[string]any:
		into[hash(v)] = true
		for _, x := range t {
			collect(x, into)
		}
	case []any:
		into[hash(v)] = true
		for _, x := range t {
			collect(x, into)
		}
	}
}

// hash of a value's canonical JSON (encoding/json sorts object keys).
func hash(v any) [32]byte {
	b, _ := json.Marshal(v)
	return sha256.Sum256(b)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sameDocument reports whether two saves hold the same document.json.
func sameDocument(a, b []byte) (bool, error) {
	x, err := readArchive(a)
	if err != nil {
		return false, craftagent.Refuse(craftagent.ReasonEngine, err.Error())
	}
	y, err := readArchive(b)
	if err != nil {
		return false, craftagent.Refuse(craftagent.ReasonEngine, err.Error())
	}
	return bytes.Equal(x[documentMember], y[documentMember]), nil
}

// deletes are the write tools that may remove layers.
var deletes = map[string]bool{"edit.delete": true, "command.batch": true}

// verify is the host's check of candidate against base for tool.
func verify(tool craftagent.Tool, base, candidate []byte) error {
	if len(candidate) > maxDocumentBytes {
		return errorf("the file is larger than 32 MiB")
	}
	b, err := readArchive(base)
	if err != nil {
		return err
	}
	c, err := readArchive(candidate)
	if err != nil {
		return err
	}
	for _, name := range sortedKeys(b) {
		if name == thumbnailMember {
			continue // drawn from the document; an empty page has none
		}
		got, ok := c[name]
		if !ok {
			return errorf("part %s is missing", name)
		}
		if name != documentMember && !bytes.Equal(got, b[name]) {
			return errorf("part %s changed", name)
		}
	}
	bd, err := b.document()
	if err != nil {
		return err
	}
	cd, err := c.document()
	if err != nil {
		return err
	}
	bn, _ := bd["nodes"].(map[string]any)
	cn, _ := cd["nodes"].(map[string]any)
	if len(bn) == 0 || len(cn) == 0 {
		return errorf("no layers")
	}
	for id := range bn {
		if _, ok := cn[id]; !ok && !deletes[tool.Name] {
			return errorf("layer %s is missing after %s", id, tool.Name)
		}
	}
	if tool.Class == craftagent.ClassContent || tool.Class == craftagent.ClassFormat {
		for id := range cn {
			if _, ok := bn[id]; !ok {
				return errorf("%s added layer %s", tool.Name, id)
			}
		}
	}
	return nil
}
