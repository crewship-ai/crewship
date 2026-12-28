package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// fakeReleases answers like GitHub: the releases list is newest first, a draft
// is invisible, and a tag may have no release at all.
type fakeReleases struct {
	order    []string // releases, newest first
	tags     []string // tags without a published release
	padding  int
	fail     string // path that answers 503
	requests []string
	bytes    int
}

func (f *fakeReleases) serve(w http.ResponseWriter, r *http.Request) {
	const repo = "/repos/crewship-ai/crewship"
	f.requests = append(f.requests, r.URL.Path)
	release := func(tag string) map[string]any {
		return map[string]any{"tag_name": tag, "html_url": "https://example.test/" + tag, "body": "notes of " + tag, "assets": strings.Repeat("x", f.padding)}
	}
	reply := func(v any) {
		data, _ := json.Marshal(v)
		f.bytes += len(data)
		_, _ = w.Write(data)
	}
	if f.fail != "" && strings.HasPrefix(r.URL.Path, repo+f.fail) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch path := strings.TrimPrefix(r.URL.Path, repo); {
	case path == "/git/matching-refs/tags/v":
		refs := []map[string]string{}
		for _, tag := range append(append([]string{}, f.order...), f.tags...) {
			if strings.HasPrefix(tag, "v") {
				refs = append(refs, map[string]string{"ref": "refs/tags/" + tag})
			}
		}
		reply(refs)
	case path == "/releases/latest":
		for _, tag := range f.order {
			if strings.HasPrefix(tag, "v") && !strings.Contains(tag, "-") {
				reply(release(tag))
				return
			}
		}
		http.NotFound(w, r)
	case path == "/releases":
		page := []map[string]any{}
		for _, tag := range f.order[:min(5, len(f.order))] {
			page = append(page, release(tag))
		}
		reply(page)
	default:
		for _, tag := range f.order {
			if path == "/releases/tags/"+tag {
				reply(release(tag))
				return
			}
		}
		http.NotFound(w, r)
	}
}

func nightlies(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("nightly-20261224-r%d", 254201-i)
	}
	return out
}

func TestPrereleaseBuildFindsTheHighestPublishedVersion(t *testing.T) {
	for _, tc := range []struct {
		name, current, want string
		newer               bool
		api                 fakeReleases
	}{
		{"behind 60 nightlies", "v0.1.0-rc.5", "v0.1.0-rc.6", true,
			fakeReleases{order: append(nightlies(60), "v0.1.0-rc.6", "v0.1.0-rc.5")}},
		{"an older version published last", "v0.1.0-rc.5", "v0.1.0-rc.6", true,
			fakeReleases{order: []string{"v0.1.0-rc.4", "v0.1.0-rc.6", "v0.1.0-rc.5"}}},
		{"numbers, not text", "v0.1.0-rc.9", "v0.1.0-rc.10", true,
			fakeReleases{order: []string{"v0.1.0-rc.9", "v0.1.0-rc.10"}}},
		{"stable beats its release candidates", "v0.1.0-rc.6", "v0.1.0", true,
			fakeReleases{order: []string{"v0.1.0-rc.7", "v0.1.0", "v0.1.0-rc.6"}}},
		{"nothing newer", "0.1.0-rc.6", "v0.1.0-rc.6", false,
			fakeReleases{order: append(nightlies(60), "v0.1.0-rc.6", "v0.1.0-rc.5")}},
		{"a draft is not offered", "v0.1.0-rc.5", "v0.1.0-rc.6", true,
			fakeReleases{order: []string{"v0.1.0-rc.6", "v0.1.0-rc.5"}, tags: []string{"v0.1.0-rc.7"}}},
		{"other tags", "v0.1.0-rc.5", "v0.1.0-rc.6", true,
			fakeReleases{order: []string{"v0.1.0-rc.6"}, tags: []string{"v2", "v1.9", "vendor-9", "v9.0.0+build"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempHome(t)
			t.Setenv("CREWSHIP_SKIP_UPDATE_CHECK", "")
			localReleaseAPI(t, tc.api.serve)
			got, err := CheckExplicit(t.Context(), tc.current)
			if err != nil || got.Latest != tc.want || got.Newer != tc.newer || got.URL != "https://example.test/"+tc.want || got.Notes != "notes of "+tc.want {
				t.Fatalf("explicit check: %+v %v", got, err)
			}
			got, err = Check(t.Context(), tc.current)
			if err != nil || got.Latest != tc.want || got.Newer != tc.newer {
				t.Fatalf("passive check: %+v %v", got, err)
			}
		})
	}
}

func TestPrereleaseCheckStaysSmall(t *testing.T) {
	withTempHome(t)
	// The size of a real release with its 131 files.
	api := fakeReleases{order: append(nightlies(60), "v0.1.0-rc.6", "v0.1.0-rc.5"), padding: 230 << 10}
	localReleaseAPI(t, api.serve)
	if got, err := CheckExplicit(t.Context(), "v0.1.0-rc.5"); err != nil || got.Latest != "v0.1.0-rc.6" {
		t.Fatalf("check: %+v %v", got, err)
	}
	if len(api.requests) != 2 || api.bytes > 300<<10 {
		t.Fatalf("%d requests and %d bytes: %v", len(api.requests), api.bytes, api.requests)
	}
}

func TestPrereleaseCheckWithoutAPublishedRelease(t *testing.T) {
	unfinished := make([]string, 20)
	for i := range unfinished {
		unfinished[i] = fmt.Sprintf("v0.2.0-rc.%d", i)
	}
	for name, api := range map[string]*fakeReleases{
		"empty":          {},
		"only nightlies": {order: nightlies(3)},
		"only drafts":    {order: nightlies(3), tags: unfinished},
	} {
		t.Run(name, func(t *testing.T) {
			withTempHome(t)
			localReleaseAPI(t, api.serve)
			got, err := CheckExplicit(t.Context(), "v0.1.0-rc.5")
			if err == nil || got != nil || !strings.Contains(err.Error(), "no published Crewship release was found") {
				t.Fatalf("check: %+v %v", got, err)
			}
			if len(api.requests) > 1+maxReleaseLookups {
				t.Fatalf("too many requests: %d", len(api.requests))
			}
		})
	}
}

// An outage must not look like "there is no release", nor lead to an older one.
func TestPrereleaseCheckReportsFailures(t *testing.T) {
	for _, path := range []string{"/git/", "/releases/tags/v0.1.0-rc.6"} {
		t.Run(path, func(t *testing.T) {
			withTempHome(t)
			api := fakeReleases{order: []string{"v0.1.0-rc.6", "v0.1.0-rc.5"}, fail: path}
			localReleaseAPI(t, api.serve)
			if got, err := CheckExplicit(t.Context(), "v0.1.0-rc.5"); err == nil || got != nil || !strings.Contains(err.Error(), "github API status 503") {
				t.Fatalf("check: %+v %v", got, err)
			}
		})
	}
	t.Run("too large", func(t *testing.T) {
		withTempHome(t)
		api := fakeReleases{order: []string{"v0.1.0-rc.6"}, padding: 64 << 10}
		localReleaseAPI(t, api.serve)
		defer setMaxReleaseResponseBytes(32 << 10)()
		if got, err := CheckExplicit(t.Context(), "v0.1.0-rc.5"); got != nil || !errors.Is(err, errResponseTooLarge) {
			t.Fatalf("check: %+v %v", got, err)
		}
	})
}

func TestStableBuildIsNeverOfferedAPrerelease(t *testing.T) {
	withTempHome(t)
	t.Setenv("CREWSHIP_SKIP_UPDATE_CHECK", "")
	api := fakeReleases{order: []string{"v0.2.0-rc.1", "v0.1.0"}}
	localReleaseAPI(t, api.serve)
	if got, err := Check(t.Context(), "v0.1.0-rc.6"); err != nil || got.Latest != "v0.2.0-rc.1" || !got.Newer {
		t.Fatalf("pre-release build: %+v %v", got, err)
	}
	// The same installation is now stable and finds the other answer cached.
	if got, err := Check(t.Context(), "v0.1.0"); err != nil || got.Latest != "v0.1.0" || got.Newer {
		t.Fatalf("stable build: %+v %v", got, err)
	}
	// GitHub calls a release candidate the latest release by mistake.
	localReleaseAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v0.2.0-rc.1"}`))
	})
	if got, err := CheckExplicit(t.Context(), "v0.1.0"); err != nil || got.Newer {
		t.Fatalf("mislabelled release: %+v %v", got, err)
	}
}
