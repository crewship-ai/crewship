package editororigin

import (
	"strings"
	"testing"
)

func TestSameHostIndexAsksTheHostPageForTheEditorCode(t *testing.T) {
	page := func(head string) map[string]string {
		return map[string]string{"index.html": `<!doctype html><html><head>` + head + `</head></html>`, "app.js": "1"}
	}
	dir := t.TempDir()
	withWasm := page(`<script type="module">` + bootstrap + `</script>`)
	withWasm["app_bg.wasm"] = "\x00asm"
	one, none := writeBundle(t, dir, withWasm), writeBundle(t, dir, page(""))
	h, err := New(Options{SameHost: true, StudioOrigin: studio, BundleDir: dir, Bundles: []string{one, none}})
	if err != nil {
		t.Fatal(err)
	}
	w := serve(h, "GET", "studio.example.test", "/_editor/b/"+one+"/index.html", frameNav...)
	body, csp := w.Body.String(), w.Header().Get("Content-Security-Policy")
	if w.Code != 200 || !strings.HasPrefix(body, "<!doctype html><html><head><script>"+string(codeCacheScript)+"</script><script type=\"module\">") {
		t.Fatalf("status %d, the script is not first: %.120s", w.Code, body)
	}
	for _, script := range []string{string(codeCacheScript), bootstrap} {
		if !strings.Contains(csp, scriptHash(script)) {
			t.Errorf("policy does not allow %.40q", script)
		}
	}
	if got, want := h.CodeURL(one), "/_editor/b/"+one+"/app_bg.wasm"; got != want {
		t.Errorf("code %q, want %q", got, want)
	}
	if w := serve(h, "GET", "studio.example.test", "/_editor/b/"+none+"/index.html", frameNav...); strings.Contains(w.Body.String(), "crewship:editor-code") || h.CodeURL(none) != "" {
		t.Error("a bundle without WebAssembly was changed")
	}

	dedicated, err := New(Options{Origin: "https://editor.example.test", StudioOrigin: studio, BundleDir: dir, Bundles: []string{one}})
	if err != nil {
		t.Fatal(err)
	}
	if got := dedicated.CodeURL(one); got != "" {
		t.Errorf("a dedicated origin named %q", got)
	}
	if body := dedicated.bundles[one].files["index.html"].body; strings.Contains(string(body), "crewship:editor-code") {
		t.Error("a dedicated origin's index was changed")
	}
}
