package artifacts

import (
	"slices"
	"testing"
)

func TestPageReferencesStayInsideTheProject(t *testing.T) {
	styles, images := pageReferences("pages/index.html", []byte(`<LINK REL="alternate StyleSheet" HREF="../css/a.css?v=2"><link rel=icon href=icon.css>
<link rel=stylesheet href="//cdn.example.com/x.css"><img src="photo%20one.png"><img src=photo%20one.png><img src="../../out.png">
<img src="data:image/png;base64,AA"><img src="https://example.com/a.png"><img src="/root.png"><img src="a%2Fb.png"><img src=""><img src="#top">
<!-- <img src="comment.png"> --><script>"<img src='script.png'>"</script>`))
	if want := []string{"css/a.css"}; !slices.Equal(styles, want) {
		t.Errorf("styles %q, want %q", styles, want)
	}
	if want := []string{"pages/photo one.png"}; !slices.Equal(images, want) {
		t.Errorf("images %q, want %q", images, want)
	}
}

func TestOpeningPathIsTheViewersFirstScreen(t *testing.T) {
	files := map[string]storedFile{"b.html": {}, "a.htm": {}, "app.js": {}}
	for entry, want := range map[string]string{"b.html": "b.html", "app.js": "a.htm", "gone.html": "a.htm"} {
		if got := openingPath(storedManifest{EntryPoint: entry, Files: files}); got != want {
			t.Errorf("entry %s opens %q, want %q", entry, got, want)
		}
	}
	if got := openingPath(storedManifest{EntryPoint: "app.js", Files: map[string]storedFile{"app.js": {}}}); got != "" {
		t.Errorf("a project without a page opens %q", got)
	}
}
