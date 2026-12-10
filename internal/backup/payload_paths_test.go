package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// extractedSection returns the entries of one extracted section, name to link
// target ("" for a file or directory).
func extractedSection(t *testing.T, open func(context.Context, string) (io.ReadCloser, bool, error), slug string) map[string]string {
	t.Helper()
	rc, ok, err := open(context.Background(), slug)
	if err != nil || !ok {
		t.Fatalf("open section %s: ok=%v err=%v", slug, ok, err)
	}
	defer func() { _ = rc.Close() }()
	out := map[string]string{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out[strings.TrimPrefix(hdr.Name, "./")] = hdr.Linkname
	}
}

func TestSafeEntryName(t *testing.T) {
	for name, want := range map[string]bool{
		"workspace/c/app/[...slug]/page.tsx": true,
		"workspace/c/notes..md":              true,
		"workspace/c/v1..v2.patch":           true,
		"memory/c/report...final.pdf":        true,
		"workspace/c/..hidden":               true,
		"workspace/c/dir/":                   true,
		"blobs/sha256/abc":                   true,
		"workspace/../etc/shadow":            false,
		"workspace/c/a/../../../x":           false,
		"..":                                 false,
		"../x":                               false,
		"workspace/c/..":                     false,
		"workspace/c/../":                    false,
		"/etc/shadow":                        false,
		"/":                                  false,
	} {
		if got := safeEntryName(name); got != want {
			t.Errorf("safeEntryName(%q) = %v, want %v", name, got, want)
		}
	}
}

// A bundle holding ordinary file names with dots inside a segment (Next.js
// catch-all routes, "notes..md") restores. Before, any ".." substring
// refused the whole payload, database included.
func TestExtractPayload_AllowsDotsInsideSegment(t *testing.T) {
	data := buildPayloadTarZst(t, []payloadEntry{
		{name: "workspace/web/app/blog/[...slug]/page.tsx", body: []byte("export default 1")},
		{name: "workspace/web/notes..md", body: []byte("n")},
		{name: "crew/web/agents/a/.memory/v1..v2.patch", body: []byte("p")},
		{name: "memory/web/report...final.pdf", body: []byte("r")},
	})
	p, err := ExtractPayload(context.Background(), bytes.NewReader(data))
	if err != nil {
		t.Fatalf("names with dots inside a segment must restore: %v", err)
	}
	defer func() { _ = p.Close() }()
	ws := extractedSection(t, p.OpenWorkspace, "web")
	for _, n := range []string{"app/blog/[...slug]/page.tsx", "notes..md"} {
		if _, ok := ws[n]; !ok {
			t.Errorf("workspace section lacks %q: %v", n, ws)
		}
	}
	if _, ok := extractedSection(t, p.OpenCrew, "web")["agents/a/.memory/v1..v2.patch"]; !ok {
		t.Error("crew section lacks v1..v2.patch")
	}
	if _, ok := extractedSection(t, p.OpenMemory, "web")["report...final.pdf"]; !ok {
		t.Error("output section lacks report...final.pdf")
	}
	if len(p.Incomplete) != 0 {
		t.Errorf("Incomplete = %+v, want none", p.Incomplete)
	}

	// A real ".." segment and an absolute name are still refused.
	for _, bad := range []string{"workspace/web/a/../../../etc/shadow", "/etc/shadow", "memory/web/.."} {
		_, err := ExtractPayload(context.Background(), bytes.NewReader(buildPayloadTarZst(t, []payloadEntry{{name: bad, body: []byte("x")}})))
		if !errors.Is(err, ErrInvalidManifest) || !strings.Contains(err.Error(), "contains parent reference") {
			t.Errorf("%q: err = %v, want an invalid-bundle refusal", bad, err)
		}
	}
}

// npm's node_modules/.bin links and similar relative links that stay inside
// the agent's /output or /crew tree restore as written.
func TestExtractPayload_AcceptsInSectionRelativeLinkInOutputAndCrew(t *testing.T) {
	data := buildPayloadTarZst(t, []payloadEntry{
		{name: "memory/web/runs/r1/app/node_modules/vite/bin/vite.js", body: []byte("js")},
		{name: "memory/web/runs/r1/app/node_modules/.bin/vite", typeflag: tar.TypeSymlink, linkname: "../vite/bin/vite.js"},
		{name: "memory/web/runs/r1/latest", typeflag: tar.TypeSymlink, linkname: "../../runs/r1/app"},
		{name: "crew/web/runs/morgan/r1/.local/bin/tool", typeflag: tar.TypeSymlink, linkname: "../share/tool/bin/tool"},
		{name: "crew/web/runs/morgan/r1/shared", typeflag: tar.TypeSymlink, linkname: "../../../shared"},
		{name: "system/web/var-lib/pg/current", typeflag: tar.TypeSymlink, linkname: "../pg-16"},
	})
	p, err := ExtractPayload(context.Background(), bytes.NewReader(data))
	if err != nil {
		t.Fatalf("in-section relative links must restore: %v", err)
	}
	defer func() { _ = p.Close() }()
	out := extractedSection(t, p.OpenMemory, "web")
	if got := out["runs/r1/app/node_modules/.bin/vite"]; got != "../vite/bin/vite.js" {
		t.Errorf("output .bin/vite -> %q", got)
	}
	if got := out["runs/r1/latest"]; got != "../../runs/r1/app" {
		t.Errorf("output latest -> %q", got)
	}
	crew := extractedSection(t, p.OpenCrew, "web")
	if got := crew["runs/morgan/r1/.local/bin/tool"]; got != "../share/tool/bin/tool" {
		t.Errorf("crew tool -> %q", got)
	}
	if got := crew["runs/morgan/r1/shared"]; got != "../../../shared" {
		t.Errorf("crew shared -> %q", got)
	}
	if len(p.Incomplete) != 0 {
		t.Errorf("Incomplete = %+v, want none", p.Incomplete)
	}

	// Links that climb out of their section are still refused.
	for _, e := range []payloadEntry{
		{name: "memory/web/l", typeflag: tar.TypeSymlink, linkname: "../other"},
		{name: "memory/web/runs/r1/l", typeflag: tar.TypeSymlink, linkname: "../../../x"},
		{name: "crew/web/runs/morgan/r1/l", typeflag: tar.TypeSymlink, linkname: "../../../../web2/agents"},
		{name: "system/web/var-lib/pg/l", typeflag: tar.TypeSymlink, linkname: "../../x"},
		{name: "memory/web/", typeflag: tar.TypeSymlink, linkname: "sub"},
	} {
		_, err := ExtractPayload(context.Background(), bytes.NewReader(buildPayloadTarZst(t, []payloadEntry{e})))
		if !errors.Is(err, ErrInvalidManifest) {
			t.Errorf("%s -> %s: err = %v, want an invalid-bundle refusal", e.name, e.linkname, err)
		}
	}
}

// An entry written through a link kept earlier would land where the link
// points, which the per-link check never saw. A real archive never holds
// one, so the bundle is refused.
func TestExtractPayload_RefusesEntryBelowKeptLink(t *testing.T) {
	data := buildPayloadTarZst(t, []payloadEntry{
		{name: "crew/web/a/b/up", typeflag: tar.TypeSymlink, linkname: ".."},
		{name: "crew/web/a/b/up/l", typeflag: tar.TypeSymlink, linkname: "../../etc"},
	})
	_, err := ExtractPayload(context.Background(), bytes.NewReader(data))
	if !errors.Is(err, ErrInvalidManifest) || !strings.Contains(err.Error(), "below the symbolic link") {
		t.Fatalf("err = %v, want a refusal of the entry below the link", err)
	}
	data = buildPayloadTarZst(t, []payloadEntry{
		{name: "memory/web/d", typeflag: tar.TypeSymlink, linkname: "e"},
		{name: "memory/web/d/f.txt", body: []byte("x")},
	})
	if _, err := ExtractPayload(context.Background(), bytes.NewReader(data)); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("file below a kept link: err = %v, want a refusal", err)
	}
}

// An absolute link an agent's tools leave in /output or /crew (pipx, native
// CLI installers) is left out and reported; the rest of the bundle restores.
// Before, one such link refused the whole bundle, database included.
func TestExtractPayload_AbsoluteLinkInOutputRecordedIncomplete(t *testing.T) {
	data := buildPayloadTarZst(t, []payloadEntry{
		{name: "memory/web/report.md", body: []byte("# report")},
		{name: "memory/web/runs/r1/.local/bin/tool", typeflag: tar.TypeSymlink, linkname: "/home/agent/.local/pipx/venvs/tool/bin/tool"},
		{name: "crew/web/agents/a/.memory/NOTES.md", body: []byte("n")},
		{name: "crew/web/runs/a/r1/.local/bin/claude", typeflag: tar.TypeSymlink, linkname: "/home/agent/.local/share/claude/versions/2"},
		{name: "crew/web/runs/a/r1/.local/bin/uv", typeflag: tar.TypeSymlink, linkname: "/opt/uv/bin/uv"},
	})
	p, err := ExtractPayload(context.Background(), bytes.NewReader(data))
	if err != nil {
		t.Fatalf("an absolute link in agent output must not refuse the bundle: %v", err)
	}
	defer func() { _ = p.Close() }()

	out := extractedSection(t, p.OpenMemory, "web")
	if _, ok := out["report.md"]; !ok {
		t.Error("output file did not land")
	}
	if _, ok := out["runs/r1/.local/bin/tool"]; ok {
		t.Error("absolute output link landed")
	}
	crew := extractedSection(t, p.OpenCrew, "web")
	if _, ok := crew["agents/a/.memory/NOTES.md"]; !ok {
		t.Error("crew memory did not land")
	}
	for _, n := range []string{"runs/a/r1/.local/bin/claude", "runs/a/r1/.local/bin/uv"} {
		if _, ok := crew[n]; ok {
			t.Errorf("absolute crew link %s landed", n)
		}
	}

	if len(p.Incomplete) != 2 {
		t.Fatalf("Incomplete = %+v, want one item per section", p.Incomplete)
	}
	c, m := p.Incomplete[0], p.Incomplete[1]
	if c.Kind != IncompleteLinkSkipped || c.Count != 2 || !strings.Contains(c.Detail, "Crew web") || !strings.Contains(c.Detail, "/crew") {
		t.Errorf("crew item = %+v", c)
	}
	if m.Kind != IncompleteLinkSkipped || m.Count != 1 || !strings.Contains(m.Detail, "/output") || !strings.Contains(m.Detail, "runs/r1/.local/bin/tool") {
		t.Errorf("output item = %+v", m)
	}

	// A hard link with an absolute target is still refused there.
	_, err = ExtractPayload(context.Background(), bytes.NewReader(buildPayloadTarZst(t, []payloadEntry{
		{name: "memory/web/h", typeflag: tar.TypeLink, linkname: "/etc/passwd"},
	})))
	if !errors.Is(err, ErrInvalidManifest) {
		t.Errorf("absolute hard link: err = %v, want a refusal", err)
	}
}

// A link whose target walks through another kept link reads as staying
// inside its section but resolves above it. Each link alone passes the
// lexical check, in either order, so the payload must be refused as a whole.
func TestExtractPayload_RefusesLinkChainEscape(t *testing.T) {
	for _, entries := range [][]payloadEntry{
		{
			{name: "system/web/var-lib/a/up", typeflag: tar.TypeSymlink, linkname: ".."},
			{name: "system/web/var-lib/e", typeflag: tar.TypeSymlink, linkname: "a/up/../x"},
		},
		{
			{name: "memory/web/e", typeflag: tar.TypeSymlink, linkname: "d1/d2/d3/up/../../../etc/shadow"},
			{name: "memory/web/d1/d2/d3/up", typeflag: tar.TypeSymlink, linkname: "../../.."},
		},
		{
			// An unclean entry name must still count as the link it is.
			{name: "crew/web/a//up", typeflag: tar.TypeSymlink, linkname: ".."},
			{name: "crew/web/a/up/l", typeflag: tar.TypeSymlink, linkname: "../../x"},
		},
		{
			{name: "crew/web/a/./up", typeflag: tar.TypeSymlink, linkname: ".."},
			{name: "crew/web/e", typeflag: tar.TypeSymlink, linkname: "a/up/../x"},
		},
		{
			// Through the run home's absolute .memory link and back up.
			{name: "crew/web/runs/morgan/r1/.memory", typeflag: tar.TypeSymlink, linkname: "/crew/agents/morgan/.memory"},
			{name: "crew/web/runs/morgan/r1/x", typeflag: tar.TypeSymlink, linkname: ".memory/../../../../etc"},
		},
	} {
		_, err := ExtractPayload(context.Background(), bytes.NewReader(buildPayloadTarZst(t, entries)))
		if !errors.Is(err, ErrInvalidManifest) {
			t.Errorf("%+v: err = %v, want an invalid-bundle refusal", entries, err)
		}
	}

	// Chains that stay inside, a loop that never resolves, and a link
	// through the run home's .memory link all restore.
	data := buildPayloadTarZst(t, []payloadEntry{
		{name: "memory/web/pkg/a/up", typeflag: tar.TypeSymlink, linkname: ".."},
		{name: "memory/web/pkg/e", typeflag: tar.TypeSymlink, linkname: "a/up/a/up/x"},
		{name: "memory/web/loop1", typeflag: tar.TypeSymlink, linkname: "loop2"},
		{name: "memory/web/loop2", typeflag: tar.TypeSymlink, linkname: "loop1"},
		{name: "crew/web/agents/morgan/.memory/MEMORY.md", body: []byte("m")},
		{name: "crew/web/runs/morgan/r1/.memory", typeflag: tar.TypeSymlink, linkname: "/crew/agents/morgan/.memory"},
		{name: "crew/web/runs/morgan/r1/notes", typeflag: tar.TypeSymlink, linkname: ".memory/../../morgan"},
	})
	p, err := ExtractPayload(context.Background(), bytes.NewReader(data))
	if err != nil {
		t.Fatalf("in-section link chains must restore: %v", err)
	}
	_ = p.Close()
}
