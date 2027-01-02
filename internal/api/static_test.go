package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// fakeFS builds a minimal Next.js static export layout for the handler
// to walk. Files contain their own path so assertions can verify which
// file actually got served.
func fakeFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html": {Data: []byte("ROOT")},
		"login.html": {Data: []byte("LOGIN")},
		"crews.html": {Data: []byte("CREWS")},
		// Nested-exact-path fixture. Deliberately NOT a real route name: it was
		// `crews/agents.html`, a route the selection-driven redesign deleted, and
		// a fixture that names a dead page reads as evidence the page is alive
		// (a link to it was repaired on this branch for exactly that reason).
		"nested/leaf.html": {Data: []byte("NESTED_LEAF")},
		"chat/_.html":      {Data: []byte("CHAT_PLACEHOLDER")},
		"skills/_.html":    {Data: []byte("SKILLS_PLACEHOLDER")},
		"issues/_.html":    {Data: []byte("ISSUES_PLACEHOLDER")},
		// Older / directory-style placeholder for parity coverage:
		"old/_/index.html": {Data: []byte("OLD_DIR_PLACEHOLDER")},
		"icon.svg":         {Data: []byte("SVG")},
	}
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, string(body)
}

func TestStaticFileHandler_RootServesIndex(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	code, body := get(t, h, "/")
	if code != http.StatusOK || body != "ROOT" {
		t.Fatalf("/ → code=%d body=%q; want 200 ROOT", code, body)
	}
}

func TestStaticFileHandler_HtmlExtensionResolution(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	// /login → login.html
	code, body := get(t, h, "/login")
	if code != http.StatusOK || body != "LOGIN" {
		t.Fatalf("/login → code=%d body=%q; want 200 LOGIN", code, body)
	}
}

func TestStaticFileHandler_NestedExactPath(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	// /nested/leaf → nested/leaf.html
	code, body := get(t, h, "/nested/leaf")
	if code != http.StatusOK || body != "NESTED_LEAF" {
		t.Fatalf("/nested/leaf → code=%d body=%q; want 200 NESTED_LEAF", code, body)
	}
}

// The fixture names in fakeFS are read as a list of routes this app has. They
// are not one — they are shapes the handler must resolve — and the difference
// stopped being academic when `crews/agents.html` outlived the route it was
// named after: the page was deleted in the selection-driven redesign, and the
// fixture went on quietly asserting it existed until a link pointing at it had
// to be repaired.
//
// So the nested-exact-path fixture is named for its SHAPE. This pins that
// choice against a future edit that reaches for a familiar-looking route name
// because it is easier to read.
func TestStaticFixturesDoNotNameDeletedRoutes(t *testing.T) {
	deleted := []string{
		// /crews/agents — no page.tsx, no crews/agents.html in the export.
		// app/(legacy)/agents/page.tsx redirects to /crews instead.
		"crews/agents.html",
	}
	fs := fakeFS()
	for _, name := range deleted {
		if _, ok := fs[name]; ok {
			t.Errorf("fakeFS names %q, a route this app deleted — "+
				"name the fixture for the SHAPE it exercises, not for a page", name)
		}
	}
}

func TestStaticFileHandler_DynamicRoute_FlatPlaceholder(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	// /chat/filip → no chat/filip.html, no chat/filip/index.html →
	// dynamic-route lookup → chat/_.html
	code, body := get(t, h, "/chat/filip")
	if code != http.StatusOK || body != "CHAT_PLACEHOLDER" {
		t.Fatalf("/chat/filip → code=%d body=%q; want 200 CHAT_PLACEHOLDER", code, body)
	}
}

func TestStaticFileHandler_DynamicRoute_NestedPlaceholder(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	// /issues/CRE-78 → dynamic placeholder for top-level Issues route
	// (the IA refactor split off Plan/Run/Build/System pages from the
	// old /orchestration container).
	code, body := get(t, h, "/issues/CRE-78")
	if code != http.StatusOK || body != "ISSUES_PLACEHOLDER" {
		t.Fatalf("/issues/CRE-78 → code=%d body=%q; want 200 ISSUES_PLACEHOLDER", code, body)
	}
}

func TestStaticFileHandler_DynamicRoute_DirectoryStylePlaceholder(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	// /old/anything → falls through to old/_/index.html
	code, body := get(t, h, "/old/anything")
	if code != http.StatusOK || body != "OLD_DIR_PLACEHOLDER" {
		t.Fatalf("/old/anything → code=%d body=%q; want 200 OLD_DIR_PLACEHOLDER", code, body)
	}
}

func TestStaticFileHandler_DynamicRoute_SkillsPlaceholder(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	// /skills/some-uuid → skills/_.html
	code, body := get(t, h, "/skills/some-uuid-123")
	if code != http.StatusOK || body != "SKILLS_PLACEHOLDER" {
		t.Fatalf("/skills/some-uuid-123 → code=%d body=%q; want 200 SKILLS_PLACEHOLDER", code, body)
	}
}

func TestStaticFileHandler_UnknownDynamicRoute_FallsBackToRoot(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	// /unknown/path with no matching placeholder anywhere → SPA fallback
	// serves root index.html so the client router can render an empty
	// state, NOT a 404.
	code, body := get(t, h, "/totally/random/url")
	if code != http.StatusOK || body != "ROOT" {
		t.Fatalf("/totally/random/url → code=%d body=%q; want 200 ROOT", code, body)
	}
}

func TestStaticFileHandler_ExactFileWithExtension(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	// /icon.svg → exact match, served verbatim (no .html resolution)
	code, body := get(t, h, "/icon.svg")
	if code != http.StatusOK || body != "SVG" {
		t.Fatalf("/icon.svg → code=%d body=%q; want 200 SVG", code, body)
	}
}

// nextStaticFS adds the _next/static/ tree shape to fakeFS so the M10
// dir-autoindex regression has something to walk. The chunk filename
// uses Next.js's canonical hashed shape so the assertion mirrors a real
// production build.
func nextStaticFS() fstest.MapFS {
	fs := fakeFS()
	fs["_next/static/chunks/main-abc123.js"] = &fstest.MapFile{Data: []byte("CHUNK_JS")}
	fs["_next/static/css/styles-def456.css"] = &fstest.MapFile{Data: []byte("CHUNK_CSS")}
	return fs
}

// TestStaticFileHandler_NextDirListingBlocked pins audit M10: requests
// to a /_next/* directory must NOT return http.FileServer's default
// HTML autoindex (which enumerates build IDs + chunk filenames).
// Trailing-slash form is the canonical signal; the no-slash variant
// is caught by the pre-Stat IsDir check before FileServer's redirect
// runs.
func TestStaticFileHandler_NextDirListingBlocked(t *testing.T) {
	h := StaticFileHandler(nextStaticFS())

	for _, path := range []string{
		"/_next/static/",
		"/_next/static/chunks/",
		"/_next/static/chunks",
		"/_next/",
	} {
		code, _ := get(t, h, path)
		if code != http.StatusNotFound {
			t.Errorf("%s → code=%d, want 404 (no autoindex)", path, code)
		}
	}

	// Verifies the regression boundary: a real chunk file in the
	// same tree still serves -- this is the legitimate cache-hit
	// path that the autoindex defence must not break.
	code, body := get(t, h, "/_next/static/chunks/main-abc123.js")
	if code != http.StatusOK || body != "CHUNK_JS" {
		t.Errorf("real chunk file: code=%d body=%q; want 200 CHUNK_JS", code, body)
	}
}

// Regression: the bug that prompted the dynamic-route lookup was that
// /chat/filip was falling through to root index.html and rendering the
// dashboard instead of the chat page. Pin that explicitly so a future
// change to the priority order doesn't reintroduce it.
func TestStaticFileHandler_ChatSlugDoesNotFallBackToDashboard(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	code, body := get(t, h, "/chat/filip")
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if body == "ROOT" {
		t.Fatal("/chat/filip should NOT serve root index.html — that's the bug we just fixed (dashboard rendered instead of chat)")
	}
}

// Audit 2026-05-23 (ffuf finding): every dotfile / VCS / backup path was
// resolving to HTTP 200 SPA fallback, drowning real endpoints in noise
// and giving the illusion that paths like /.htpasswd "exist". 404 those.
func TestStaticFileHandler_SensitivePathsReturn404(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	cases := []string{
		"/.htpasswd",
		"/.htaccess",
		"/.git/config",
		"/.git",
		"/.gitignore",
		"/.env",
		"/.env.local",
		"/.ssh/id_rsa",
		"/.bash_history",
		"/.aws/credentials",
		"/.DS_Store",
		"/.svn/entries",
		"/path/.git/HEAD",
		"/index.html.bak",
		"/config.old",
		"/foo~",
		"/config.tmp",
		"/data.backup",
		"/notes.sav",
		// Regression: .well-known exempts only its own segment, so a
		// nested sensitive segment still 404s (CodeRabbit PR #551).
		"/.well-known/.git/config",
		"/.well-known/.env",
	}
	for _, p := range cases {
		t.Run(p, func(t *testing.T) {
			code, _ := get(t, h, p)
			if code != http.StatusNotFound {
				t.Errorf("expected 404, got %d", code)
			}
		})
	}
}

// .well-known/* (RFC 8615) is the documented exception — must still
// reach the SPA fallback so e.g. acme-challenge / security.txt can be
// served from the static export.
func TestStaticFileHandler_WellKnownNotBlocked(t *testing.T) {
	h := StaticFileHandler(fakeFS())
	code, _ := get(t, h, "/.well-known/security.txt")
	if code == http.StatusNotFound {
		// .well-known/security.txt is not present in fakeFS, so SPA
		// fallback serves index.html (200, body=ROOT). The point is
		// we must NOT have been short-circuited to 404 by the
		// dotfile guard.
		t.Fatal(".well-known/* must not be blocked by sensitive-path guard")
	}
}

// The router of an open page asks for a dynamic page's data at <address>.txt.
// Answered with HTML it reloads the whole document, which ended the download of
// the editor the page had just started for the document being opened.
func TestStaticFileHandler_DynamicRouteDataForTheRouter(t *testing.T) {
	t.Parallel()
	h := StaticFileHandler(fstest.MapFS{
		"index.html":       {Data: []byte("ROOT")},
		"artifacts/_.html": {Data: []byte("ARTIFACT_PAGE")},
		"artifacts/_.txt":  {Data: []byte("ARTIFACT_DATA")},
		"artifacts.txt":    {Data: []byte("LIBRARY_DATA")},
		"chat/_.html":      {Data: []byte("CHAT_PAGE")},
	})
	for _, tc := range []struct {
		name, target, rsc, want, contentType, cache string
	}{
		{"by header", "/artifacts/a1.txt", "1", "ARTIFACT_DATA", "text/plain", "no-cache, must-revalidate"},
		{"by query", "/artifacts/a1.txt?_rsc=x", "", "ARTIFACT_DATA", "text/plain", "no-cache, must-revalidate"},
		{"a document whose address ends in .txt", "/artifacts/notes.txt", "", "ARTIFACT_PAGE", "text/html", "no-cache, must-revalidate"},
		{"an exported page", "/artifacts.txt", "1", "LIBRARY_DATA", "text/plain", "public, max-age=300"},
		{"no data in the export", "/chat/a1.txt", "1", "CHAT_PAGE", "text/html", "no-cache, must-revalidate"},
		{"two levels down", "/artifacts/a/b.txt", "1", "ROOT", "text/html", "no-cache, must-revalidate"},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.target, nil)
		if tc.rsc != "" {
			r.Header.Set("RSC", tc.rsc)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || w.Body.String() != tc.want || !strings.HasPrefix(w.Header().Get("Content-Type"), tc.contentType) || w.Header().Get("Cache-Control") != tc.cache {
			t.Errorf("%s: %d %q %q %q", tc.name, w.Code, w.Body.String(), w.Header().Get("Content-Type"), w.Header().Get("Cache-Control"))
		}
	}
}

// A page below a dynamic segment is exported as <parent>/_/<page>.html.
func TestStaticFileHandler_DynamicSegmentInsideThePath(t *testing.T) {
	h := StaticFileHandler(fstest.MapFS{
		"index.html":                           {Data: []byte("ROOT_INDEX")},
		"missions/_/timeline.html":             {Data: []byte("TIMELINE_PAGE")},
		"missions/_/timeline.txt":              {Data: []byte("TIMELINE_DATA")},
		"missions/_/timeline/__next._tree.txt": {Data: []byte("TIMELINE_TREE")},
		"missions/_/.hidden.html":              {Data: []byte("HIDDEN")},
		"missions/_/old.bak":                   {Data: []byte("BACKUP")},
		"chat/_.html":                          {Data: []byte("CHAT_PAGE")},
		"chat/_.txt":                           {Data: []byte("CHAT_DATA")},
		"orchestration/missions/_.html":        {Data: []byte("OLD_MISSION_PAGE")},
		"_/b.html":                             {Data: []byte("NO_PARENT")},
	})
	const noCache, html, text = "no-cache, must-revalidate", "text/html", "text/plain"
	for _, tc := range []struct {
		name, path, rsc string
		code            int
		body, mime      string
	}{
		{"page", "/missions/m1/timeline", "", 200, "TIMELINE_PAGE", html},
		{"page with a slash", "/missions/m1/timeline/", "", 200, "TIMELINE_PAGE", html},
		{"router data", "/missions/m1/timeline.txt", "1", 200, "TIMELINE_DATA", text},
		{"data opened as a document", "/missions/m1/timeline.txt", "", 200, "ROOT_INDEX", html},
		{"old address", "/orchestration/missions/m1", "", 200, "OLD_MISSION_PAGE", html},
		{"deeper chat", "/chat/a/b", "", 200, "ROOT_INDEX", html},
		{"deeper chat data", "/chat/a/b.txt", "1", 200, "ROOT_INDEX", html},
		{"deeper mission", "/missions/m1/timeline/x", "", 200, "ROOT_INDEX", html},
		{"two segments", "/missions/m1/m2/timeline", "", 200, "ROOT_INDEX", html},
		{"other page", "/missions/m1/other", "", 200, "ROOT_INDEX", html},
		{"empty segment", "/missions//timeline", "", 200, "ROOT_INDEX", html},
		{"first segment", "/a/b", "", 200, "ROOT_INDEX", html},
		{"hidden segment", "/missions/.git/timeline", "", 404, "", ""},
		{"parent directory", "/missions/../timeline", "", 404, "", ""},
		{"hidden page", "/missions/m1/.hidden", "", 404, "", ""},
		{"backup", "/missions/m1/old.bak", "", 404, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://host/", nil)
			r.URL.Path = tc.path
			if tc.rsc != "" {
				r.Header.Set("RSC", tc.rsc)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("status = %d, want %d", w.Code, tc.code)
			}
			if tc.code != 200 {
				return
			}
			if got := w.Body.String(); got != tc.body {
				t.Errorf("body = %q, want %q", got, tc.body)
			}
			if got := w.Header().Get("Content-Type"); !strings.HasPrefix(got, tc.mime) {
				t.Errorf("content type = %q, want %q", got, tc.mime)
			}
			if got := w.Header().Get("Cache-Control"); got != noCache {
				t.Errorf("cache control = %q, want %q", got, noCache)
			}
		})
	}
}
