package server

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/craftassets/craftassetstest"
)

// unpublishedWordPackages are earlier pins no release carries: they came with
// nothing but main, so there is nowhere to fetch them from.
var unpublishedWordPackages = []string{
	"wordcraft=0.21.0+261c6192c03d=3b6fff65ff11aa9cbcad9faf03e31b19e0d83f1583874c91d06f3e69549bcf17",
}

// Every earlier Word a release published can be fetched again, with the
// identity its documents carry.
func TestEveryPublishedEarlierWordNamesItsRelease(t *testing.T) {
	left := map[string]bool{}
	for _, pin := range unpublishedWordPackages {
		left[pin] = true
	}
	for _, p := range publishedWordPackages {
		left[p.pin] = true
		if !strings.HasPrefix(p.release, "v") || len(p.engineRevision) != 40 || len(p.engineSHA256) != 64 || len(p.editorBundle) != 64 {
			t.Errorf("incomplete entry %+v", p)
		}
		if pins, err := craftassets.ParsePins(p.pin); err != nil || !strings.HasSuffix(pins["wordcraft"].Version, "+"+p.engineRevision[:12]) {
			t.Errorf("%s does not name engine %s: %v", p.pin, p.engineRevision, err)
		}
	}
	for _, pin := range previousWordPackagePins {
		if !left[pin] {
			t.Errorf("%s: add the release that published it to publishedWordPackages", pin)
		}
		delete(left, pin)
	}
	for pin := range left {
		t.Errorf("%s is not in previousWordPackagePins", pin)
	}
}

// Only the release's own list and download page may fetch an earlier Word.
func TestEarlierWordDownloadsFollowTheOperator(t *testing.T) {
	t.Setenv("CREWSHIP_CRAFT_COMPILE_CACHE", "0")
	pins, _ := craftassets.ParsePins("wordcraft=9.9.9+x=" + strings.Repeat("ab", 32))
	release := craftassets.Catalog{Pins: pins, BaseURL: "https://github.com/crewship-ai/crewship/releases/download/v9.9.9"}
	none := config.CraftNativeConfig{}
	if got := earlierWordDownloads(none, release); len(got) != len(publishedWordPackages) {
		t.Fatalf("release defaults = %v", got)
	}
	operator, files := release, release
	operator.Operator, files.BaseURL = true, ""
	// A mirror may be laid out exactly like the release page.
	mirror := release
	mirror.BaseURL = "https://mirror.example/x/y/releases/download/v9.9.9"
	other := release
	other.BaseURL = "https://mirror.example/craft"
	for name, got := range map[string]map[craftassets.Pin]bool{
		"off":            earlierWordDownloads(config.CraftNativeConfig{RetainedWordPin: "off"}, release),
		"explicit pin":   earlierWordDownloads(config.CraftNativeConfig{RetainedWordPin: previousWordPackagePins[1]}, release),
		"mirror":         earlierWordDownloads(config.CraftNativeConfig{ComponentURL: mirror.BaseURL}, mirror),
		"catalog":        earlierWordDownloads(config.CraftNativeConfig{CatalogDir: "/srv/catalog"}, release),
		"catalog digest": earlierWordDownloads(config.CraftNativeConfig{CatalogSHA256: strings.Repeat("ab", 32)}, release),
		"operator pins":  earlierWordDownloads(none, operator),
		"no release":     earlierWordDownloads(none, other),
		"files only":     earlierWordDownloads(none, files),
	} {
		if len(got) != 0 {
			t.Errorf("%s may download %v", name, got)
		}
	}
	if got := release.SiblingURL("v0.1.0-rc.5", "wordcraft"); got != "https://github.com/crewship-ai/crewship/releases/download/v0.1.0-rc.5/crewship-craft-wordcraft.craftpkg" {
		t.Fatalf("address = %q", got)
	}
}

// A server that lost its package directory gets the version a document needs
// from the release that published it. The local copy comes first, a package
// that does not match its pin is refused, and nothing else is fetched.
func TestEarlierWordInstallerFetchesOnlyTheNeededRelease(t *testing.T) {
	t.Setenv("CREWSHIP_CRAFT_COMPILE_CACHE", "0")
	current := craftassetstest.Build("wordcraft", "3.0.0", "Current")
	one, two := craftassetstest.Build("wordcraft", "1.0.0", "One"), craftassetstest.Build("wordcraft", "2.0.0", "Two")
	identity := func(p craftassetstest.Package) goapi.CraftWordIdentity {
		return goapi.CraftWordIdentity{EngineRevision: strings.Repeat("a", 40), EngineSHA256: p.EngineSHA256, EditorBundle: p.Editor}
	}
	published, previous := publishedWordPackages, previousWordPackagePins
	t.Cleanup(func() { publishedWordPackages, previousWordPackagePins = published, previous })
	publishedWordPackages, previousWordPackagePins = nil, nil
	for tag, p := range map[string]craftassetstest.Package{"v1": one, "v2": two} {
		pin, id := craftassets.String(map[string]craftassets.Pin{"wordcraft": p.Pin}), identity(p)
		previousWordPackagePins = append(previousWordPackagePins, pin)
		publishedWordPackages = append(publishedWordPackages, publishedWordPackage{pin: pin, release: tag,
			engineRevision: id.EngineRevision, engineSHA256: id.EngineSHA256, editorBundle: id.EditorBundle})
	}
	served := map[string][]byte{"v1": two.Archive, "v2": two.Archive} // v1 holds the wrong bytes at first
	var fetched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched = append(fetched, r.URL.Path)
		tag := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/releases/download/"), "/"+craftassets.AssetName("wordcraft"))
		_, _ = w.Write(served[tag])
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Server.Host = "127.0.0.1"
	logger := slog.New(slog.DiscardHandler)
	catalog := craftassets.Catalog{Pins: map[string]craftassets.Pin{"wordcraft": current.Pin}, BaseURL: srv.URL + "/releases/download/v3"}
	craft := &craftApps{catalog: catalog, store: craftassets.Store{Root: t.TempDir()}, earlierWord: earlierWordDownloads(config.CraftNativeConfig{}, catalog),
		components: map[string]craftapps.Component{}, pins: map[string]bool{}, logger: logger}
	editor := newEditorOrigin(cfg, craft, logger)
	out, err := nativeCraftHTTPConfig(cfg, craft, editor)
	if err != nil || out.InstallEarlierWord == nil {
		t.Fatalf("not wired: %v", err)
	}
	ctx := t.Context()
	if len(out.EarlierWordDownloads) != 2 || !out.EarlierWordDownloads[identity(one)] || !out.EarlierWordDownloads[identity(two)] {
		t.Fatalf("unexpected downloadable profiles: %v", out.EarlierWordDownloads)
	}
	if _, err := out.InstallEarlierWord(ctx, goapi.CraftWordIdentity{EngineRevision: strings.Repeat("b", 40)}); !errors.Is(err, goapi.ErrCraftWordNotPublished) || len(fetched) != 0 {
		t.Fatalf("unknown version: %v, fetched %v", err, fetched)
	}
	if _, err := out.InstallEarlierWord(ctx, identity(one)); !errors.Is(err, craftassets.ErrIntegrity) || editor.HasBundle(two.Editor) || editor.HasBundle(one.Editor) {
		t.Fatalf("a package that does not match its pin: %v", err)
	}
	served["v1"] = one.Archive
	for _, p := range []craftassetstest.Package{one, two} {
		profile, err := out.InstallEarlierWord(ctx, identity(p))
		if err != nil || profile.EditorBundle != p.Editor || profile.Engine.SHA256() != p.EngineSHA256 || !editor.HasBundle(p.Editor) || !craft.fenced(p.Editor) {
			t.Fatalf("%s: %+v %v", p.Pin.Version, profile, err)
		}
	}
	if len(fetched) != 3 {
		t.Fatalf("fetched %v", fetched)
	}
	// Both stay in the store through a start's sweep and are used from there.
	if err := craft.store.Sweep(); err != nil {
		t.Fatal(err)
	}
	if _, err := out.InstallEarlierWord(ctx, identity(one)); err != nil || len(fetched) != 3 {
		t.Fatalf("local copy not used: %v, fetched %v", err, fetched)
	}
	// A damaged local copy is replaced.
	engine := filepath.Join(craft.store.Root, "wordcraft", one.Pin.ManifestSHA256, "wordcraft", "engine.wasm.zst")
	if err := os.Chmod(engine, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := out.InstallEarlierWord(ctx, identity(one)); err != nil || len(fetched) != 4 {
		t.Fatalf("damaged copy: %v, fetched %v", err, fetched)
	}
}
