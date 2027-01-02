package backup

import (
	"slices"
	"testing"
)

// After a load, an engine may name a short image by a qualified spelling.
// Docker Hub normalisation puts library/ only before a single-component
// repository; crewship-env/<crew> becomes docker.io/crewship-env/<crew>,
// never docker.io/library/crewship-env/<crew>.
func TestQualifiedImageNames(t *testing.T) {
	cases := map[string][]string{
		"crewship-env/ops:e1-20261210": {"localhost/crewship-env/ops:e1-20261210", "docker.io/crewship-env/ops:e1-20261210"},
		"busybox:1.36":                 {"localhost/busybox:1.36", "docker.io/library/busybox:1.36"},
		"busybox":                      {"localhost/busybox", "docker.io/library/busybox"},
		"registry.example.com/a/b:1":   nil,
		"localhost/crewship-env/ops:1": nil,
		"localhost:5000/ops:1":         nil,
	}
	for ref, want := range cases {
		if got := qualifiedImageNames(ref); !slices.Equal(got, want) {
			t.Errorf("qualifiedImageNames(%q) = %v, want %v", ref, got, want)
		}
	}
	// Every alternate for an environment tag is one the archive name check
	// accepts as that tag.
	ref := "crewship-env/ops:e1-20261210"
	if !environmentImageRefPattern.MatchString(ref) {
		t.Fatalf("fixture %q is not an environment tag", ref)
	}
	for _, alt := range qualifiedImageNames(ref) {
		if !sameImageName(alt, ref) {
			t.Errorf("alternate %q is not accepted as %q", alt, ref)
		}
	}
}
