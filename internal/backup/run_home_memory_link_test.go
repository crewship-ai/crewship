package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// crewTreeWithRunHome is the /crew tree of a crew whose agent morgan has had
// one run since per-run homes: the agent's shared memory, and the run's HOME
// with .memory linked to it, as internal/orchestrator/run_paths.go writes it
// (`ln -sfn /crew/agents/morgan/.memory /crew/runs/morgan/<run>/.memory`).
// Docker's archive API wraps the tree in a "crew/" directory.
func crewTreeWithRunHome(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Unix(1765238400, 0)
	for _, h := range []*tar.Header{
		{Name: "crew/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now},
		{Name: "crew/agents/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now},
		{Name: "crew/agents/morgan/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now},
		{Name: "crew/agents/morgan/.memory/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now},
		{Name: "crew/runs/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now},
		{Name: "crew/runs/morgan/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now},
		{Name: "crew/runs/morgan/msg_1796479399292130505_9a8c84f023c1ef46/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now},
		{Name: "crew/runs/morgan/msg_1796479399292130505_9a8c84f023c1ef46/.memory", Typeflag: tar.TypeSymlink, Linkname: "/crew/agents/morgan/.memory", Mode: 0o777, ModTime: now},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("header %s: %v", h.Name, err)
		}
	}
	notes := []byte("# morgan\nremember the supplier\n")
	if err := tw.WriteHeader(&tar.Header{Name: "crew/agents/morgan/.memory/MEMORY.md", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(notes)), ModTime: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(notes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A backup of a crew that has had a run since per-run homes restores, with
// the run's .memory link intact. Before, the restore refused the whole bundle
// because the link's target is absolute.
func TestRestore_CrewWithARunHomeRestores(t *testing.T) {
	ctx := context.Background()
	f := newFakeDockerOps()
	f.rawPaths = map[string][]byte{ContainerCrewPath: crewTreeWithRunHome(t)}

	var payload bytes.Buffer
	w, err := NewTarZstWriter(&payload)
	if err != nil {
		t.Fatal(err)
	}
	crew := CrewTarget{ID: "crew-ops", Slug: "ops", ContainerID: "crewship-team-ops"}
	if _, err := CollectCrew(ctx, f, w, crew, ScopeLevelStandard); err != nil {
		t.Fatalf("CollectCrew: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	p, err := ExtractPayload(ctx, bytes.NewReader(payload.Bytes()))
	if err != nil {
		t.Fatalf("a crew with a run home must restore: %v", err)
	}
	defer p.Close()
	rc, ok, err := p.OpenCrew(ctx, "ops")
	if err != nil || !ok {
		t.Fatalf("OpenCrew: ok=%v err=%v", ok, err)
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	var link *tar.Header
	memory := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if strings.HasSuffix(name, "runs/morgan/msg_1796479399292130505_9a8c84f023c1ef46/.memory") {
			link = hdr
		}
		if strings.HasSuffix(name, "agents/morgan/.memory/MEMORY.md") {
			memory = true
		}
	}
	if link == nil || link.Typeflag != tar.TypeSymlink || link.Linkname != "/crew/agents/morgan/.memory" {
		t.Fatalf("the run's .memory link must land as written: %+v", link)
	}
	if !memory {
		t.Fatal("the agent's memory must land with it")
	}
}

// Only the run home's own link to its own agent's memory passes. Everything
// else absolute or escaping in the crew section is still refused.
func TestExtractPayload_RunHomeMemoryLinkIsTheOnlyException(t *testing.T) {
	const run = "crew/ops/runs/morgan/msg_1/.memory"
	cases := []struct {
		name     string
		entry    string
		typeflag byte
		target   string
	}{
		{"another agent's memory", run, tar.TypeSymlink, "/crew/agents/alex/.memory"},
		{"hard link to the right target", run, tar.TypeLink, "/crew/agents/morgan/.memory"},
		{"outside the crew", run, tar.TypeSymlink, "/etc/passwd"},
		{"the agent's directory, not its memory", run, tar.TypeSymlink, "/crew/agents/morgan"},
		{"below the memory", run, tar.TypeSymlink, "/crew/agents/morgan/.memory/MEMORY.md"},
		{"crew shared memory", run, tar.TypeSymlink, "/crew/shared/.memory"},
		{"spelled to clean into place", run, tar.TypeSymlink, "/crew/agents/morgan/./.memory"},
		{"climbing back into place", run, tar.TypeSymlink, "/crew/agents/alex/../morgan/.memory"},
		{"double slash", run, tar.TypeSymlink, "//crew/agents/morgan/.memory"},
		{"relative escape", run, tar.TypeSymlink, "../../../agents/morgan/.memory"},
		{"not in a run home", "crew/ops/agents/morgan/.memory", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
		{"run root, no run", "crew/ops/runs/morgan/.memory", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
		{"deeper than a run home", "crew/ops/runs/morgan/msg_1/sub/.memory", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
		{"inside the run's .memory", "crew/ops/runs/morgan/msg_1/.memory/x", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
		{"other name in the run home", "crew/ops/runs/morgan/msg_1/memory", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
		{"other section", "memory/ops/runs/morgan/msg_1/.memory", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
		{"same depth outside runs", "crew/ops/agents/morgan/x/.memory", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
		{"dot as the agent", "crew/ops/runs/./r/.memory", tar.TypeSymlink, "/crew/agents/./.memory"},
		{"dot as the run", "crew/ops/runs/morgan/./.memory", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
		{"system section", "system/ops/runs/morgan/msg_1/.memory", tar.TypeSymlink, "/crew/agents/morgan/.memory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := buildPayloadTarZst(t, []payloadEntry{{name: tc.entry, typeflag: tc.typeflag, linkname: tc.target}})
			p, err := ExtractPayload(context.Background(), bytes.NewReader(data))
			if err == nil {
				_ = p.Close()
				t.Fatalf("%s -> %s (type %c) was accepted", tc.entry, tc.target, tc.typeflag)
			}
			if !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("want an invalid-bundle refusal, got %v", err)
			}
		})
	}

	// The exact shape passes, for any agent and run.
	for _, ok := range []payloadEntry{
		{name: run, typeflag: tar.TypeSymlink, linkname: "/crew/agents/morgan/.memory"},
		{name: "crew/engineering/runs/alex/msg_9_abc/.memory", typeflag: tar.TypeSymlink, linkname: "/crew/agents/alex/.memory"},
	} {
		p, err := ExtractPayload(context.Background(), bytes.NewReader(buildPayloadTarZst(t, []payloadEntry{ok})))
		if err != nil {
			t.Fatalf("%s -> %s refused: %v", ok.name, ok.linkname, err)
		}
		_ = p.Close()
	}
}

// A run's HOME is the agent's own state. Its .memory link, like its CLI
// files, goes to the half the agent writes; the memory half (written by the
// sidecar, whose directories restore preflight insists sit inside a .memory
// tree) carries only real memory. Before, the link went to the memory half
// and preflight refused its run directory as "invalid memory directory".
func TestCrewSectionPutsRunHomesWithTheAgent(t *testing.T) {
	const run = "runs/riley/msg_1796599910489138177_e1a1a2574474e0a2"
	entries := []tar.Header{
		{Name: "agents/riley/.memory/", Typeflag: tar.TypeDir, Mode: 0o2775},
		{Name: "agents/riley/.memory/AGENT.md", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "runs/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "runs/riley/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: run + "/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: run + "/.memory", Typeflag: tar.TypeSymlink, Linkname: "/crew/agents/riley/.memory", Mode: 0o777},
		{Name: run + "/.claude.json", Typeflag: tar.TypeReg, Mode: 0o600},
	}
	bodies := map[string]string{
		"agents/riley/.memory/AGENT.md": "knowledge\n",
		run + "/.claude.json":           "{}",
	}

	mem, _ := readTar(t, memoryFilesTar(tarWith(t, entries, bodies)))
	if len(mem) != 1 || mem[0] != "agents/riley/.memory/AGENT.md" {
		t.Fatalf("memory half = %v, want only the agent's memory file", mem)
	}
	dirs, _, err := sectionWriteDirs(memoryFilesTar(tarWith(t, entries, bodies)))
	if err != nil {
		t.Fatal(err)
	}
	for d := range dirs {
		if !strings.Contains("/"+d+"/", "/.memory/") {
			t.Fatalf("memory half writes into %q, which restore preflight refuses", d)
		}
	}

	state := tar.NewReader(agentStateTar(tarWith(t, entries, bodies)))
	var link *tar.Header
	home := false
	for {
		h, err := state.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch h.Name {
		case run + "/.memory":
			link = h
		case run + "/.claude.json":
			home = true
		}
	}
	if link == nil || link.Typeflag != tar.TypeSymlink || link.Linkname != "/crew/agents/riley/.memory" {
		t.Fatalf("agent-state half must carry the run's .memory link as written: %+v", link)
	}
	if !home {
		t.Fatal("agent-state half must carry the run home's files")
	}

	// Only a run home at the top of the crew tree is the agent's; a folder
	// named runs elsewhere does not take a memory tree out of the memory half.
	for _, in := range []string{"agents/runs/.memory/x", "agents/riley/runs/.memory/AGENT.md", "shared/runs/.memory/CREW.md"} {
		if !isMemoryEntry(in) {
			t.Errorf("isMemoryEntry(%q) = false; it is a memory tree", in)
		}
	}
	for _, in := range []string{run + "/.memory", "./" + run + "/.memory", run + "/.claude.json", "runs/riley/"} {
		if isMemoryEntry(in) {
			t.Errorf("isMemoryEntry(%q) = true; a run home is the agent's state", in)
		}
	}
}
