package server

import (
	"context"
	"fmt"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/editororigin"
)

// publishedWordPackage is an earlier Word package together with the release
// that carries it and the identity its documents store.
type publishedWordPackage struct {
	pin string
	// release is the tag whose assets hold the package.
	release string
	// What a document written with this package is bound to.
	engineRevision, engineSHA256, editorBundle string
}

// publishedWordPackages are the entries of previousWordPackagePins a release
// published, read from the packages' own manifests. A server that lost its
// package directory, as a recreated container does, fetches from here the ones
// its documents need. When a release's Word pin is replaced, add that release.
var publishedWordPackages = []publishedWordPackage{
	{
		pin:            "wordcraft=0.11.0+b0fb5cb571b6=50a30fdc4bb6ffc9c040cdeca2af4930a2cdbfecf0cbd18c5fdf7624bc7636e4",
		release:        "v0.1.0-rc.2",
		engineRevision: "b0fb5cb571b6a4a3abb60e2c48ca7f5b22cd8d72",
		engineSHA256:   "67246215790e6351240e573f016821fc621f6e3fb6785484f5a99a8e3b15170a",
		editorBundle:   "0ebd470c2c22ee48339b660bcfddc2b40838dffba49b54f980c197d0d654310d",
	},
	{
		pin:            "wordcraft=0.18.1+5796c665b9fe=a8d3fbb8646dcf4360cdbac46329f392cc1456fe917aea8cf5f188d33881b7ac",
		release:        "v0.1.0-rc.4",
		engineRevision: "5796c665b9fe9936c9decda2c7ff42930d24b6ad",
		engineSHA256:   "eb9858838924eefad6140622d2815828426e607f72f60dccde4dc865c5170ac1",
		editorBundle:   "38918dca28860cc9af74b481200a346650da2f85a0666200eb88ec3d03961f63",
	},
	{
		pin:            "wordcraft=0.20.2+683cf4f8c89b=b350b87b1606dddd6f4247fa8ca826fee15efee478052a32873b876ab2451eee",
		release:        "v0.1.0-rc.5",
		engineRevision: "683cf4f8c89b7cad951f6189aa57696f8acd20a4",
		engineSHA256:   "02f93d6df62eab92b7196e4d0a37a999b0e4eca31003ba229a427d7c8d66265e",
		editorBundle:   "76abb2978cb3c42494ba09773afbb486b9c4d3cedca6b29ba159c6a483b148ed",
	},
}

// earlierWordDownloads are the retained packages the server may download by
// itself. Only this release's own trust and its own download page allow it: any
// CREWSHIP_CRAFT_RETAINED_WORD_PIN, a mirror, a local catalog, the operator's own
// pins and an installation from files do not (the list is empty for the
// operator's own pins).
func earlierWordDownloads(n config.CraftNativeConfig, catalog craftassets.Catalog) map[craftassets.Pin]bool {
	if n.RetainedWordPin != "" || n.ComponentURL != "" || n.CatalogDir != "" || n.CatalogSHA256 != "" {
		return nil
	}
	pins, err := retainedWordPackagePins("", catalog)
	if err != nil {
		return nil
	}
	out := map[craftassets.Pin]bool{}
	for _, pin := range pins {
		if p, ok := publishedWord(pin); ok && catalog.SiblingURL(p.release, pin.Application) != "" {
			out[pin] = true
		}
	}
	return out
}

func publishedWord(pin craftassets.Pin) (publishedWordPackage, bool) {
	for _, p := range publishedWordPackages {
		if parsed, err := craftassets.ParsePins(p.pin); err == nil && parsed[pin.Application] == pin {
			return p, true
		}
	}
	return publishedWordPackage{}, false
}

func (p publishedWordPackage) identity() goapi.CraftWordIdentity {
	return goapi.CraftWordIdentity{EngineRevision: p.engineRevision, EngineSHA256: p.engineSHA256, EditorBundle: p.editorBundle}
}

// earlierWordInstaller is CraftNativeHTTPConfig.InstallEarlierWord.
func (a *craftApps) earlierWordInstaller(editor *editororigin.Handler) goapi.CraftEarlierWordInstall {
	return func(ctx context.Context, want goapi.CraftWordIdentity) (goapi.CraftNativeDocumentProfile, error) {
		for pin := range a.earlierWord {
			p, ok := publishedWord(pin)
			if !ok || want != p.identity() {
				continue
			}
			// A verified copy in the store is used before anything is fetched.
			inst, err := a.store.OpenVerified(pin)
			if err != nil {
				inst, err = a.store.DownloadPin(ctx, pin, a.catalog.SiblingURL(p.release, pin.Application), nil)
			}
			if err != nil {
				return goapi.CraftNativeDocumentProfile{}, fmt.Errorf("Word %s of %s: %w", pin.Version, p.release, err)
			}
			profile, _, err := a.activate(editor, inst)
			return profile, err
		}
		return goapi.CraftNativeDocumentProfile{}, goapi.ErrCraftWordNotPublished
	}
}
