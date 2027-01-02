package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/componentcatalog"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/editororigin"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// craftApps is the server's view of the Word and Sheet applications (#5315):
// for each one either an operator's development profile (CraftNative with
// Enabled and an explicit native engine) or the package this release trusts,
// downloaded into the store when the administrator turns the application on
// and run in-process as WASM. Whether people may use them is decided per
// request by the instance administrator's setting (craftapps.Policy).
type craftApps struct {
	// operator profiles apply only while CraftNative.Enabled.
	operator   map[string]config.CraftNativeDocumentProfile
	catalog    craftassets.Catalog
	offline    map[string]componentcatalog.CraftBuild
	store      craftassets.Store
	components map[string]craftapps.Component
	// installed are the packages found in the store at startup.
	installed                map[string]*craftassets.Installed
	retainedWord             []*craftassets.Installed
	requireWordCompatibility bool
	// earlierWord are the retained pins this server may download when a
	// document needs one; empty when it must not (see earlierWordDownloads).
	earlierWord map[craftassets.Pin]bool
	locked      map[string]bool
	logger      *slog.Logger

	mu sync.RWMutex
	// pins are the editor bundles of every running application; the native
	// credential gate fences them. Installing an application adds one.
	pins map[string]bool
}

func resolveCraftApps(cfg *config.Config, logger *slog.Logger) *craftApps {
	a := &craftApps{components: map[string]craftapps.Component{}, installed: map[string]*craftassets.Installed{},
		locked: map[string]bool{}, pins: map[string]bool{}, logger: logger}
	n := cfg.CraftNative
	if n.Enabled && len(n.Profiles) > 0 {
		a.operator = n.Profiles
	}
	// Server configuration fixes a setting only when the operator said so
	// explicitly; otherwise the administrator decides in Admin.
	if n.EnabledFromEnv || len(a.operator) > 0 {
		for _, app := range craftapps.Applications {
			a.locked[app] = n.Enabled
		}
	}
	if n.AgentsEnabledFromEnv {
		a.locked[craftapps.Agents] = n.AgentsEnabled
	}
	catalog, err := componentcatalog.Effective().CraftCatalog(n.ComponentPins, n.ComponentURL)
	if err != nil {
		logger.Error("Craft component catalog refused", "error", err)
	}
	a.catalog = catalog
	if catalog.Operator {
		logger.Warn("Craft packages are trusted by server configuration, not by this release",
			"pins", craftassets.String(catalog.Pins))
	}
	a.store = craftassets.Store{Root: n.ComponentsDir}
	offline := n.CatalogDir != "" || n.CatalogSHA256 != ""
	if a.store.Root == "" && (len(catalog.Pins) > 0 || n.RetainedWordPin != "" || offline) {
		if root, err := database.ResolveDataDirRoot(""); err == nil {
			a.store.Root = filepath.Join(root, "craft-components")
		} else {
			logger.Error("no directory for Craft components", "error", err)
		}
	}
	// Engine workers load the compiled engine module from the server's private compilation
	// cache instead of compiling it on every start (5 to 7.6 s). CREWSHIP_CRAFT_COMPILE_CACHE=0
	// turns it off; without it workers compile as before.
	if os.Getenv("CREWSHIP_CRAFT_COMPILE_CACHE") != "0" {
		if root, err := database.ResolveDataDirRoot(""); err == nil {
			if err := craftengine.EnableCompileCache(filepath.Join(root, "craft-compile-cache")); err != nil {
				logger.Warn("Craft engine compilation cache is off", "error", err)
			}
		}
	}
	if err := a.store.Sweep(); err != nil {
		logger.Warn("could not remove an interrupted Craft component installation", "error", err)
	}
	retainedPins, retainErr := retainedWordPackagePins(n.RetainedWordPin, catalog)
	if offline && err == nil && retainErr == nil {
		if bundle, stageErr := componentcatalog.StageCraftBundle(a.store, n.CatalogDir, n.CatalogSHA256, n.CatalogApps); stageErr != nil {
			logger.Error("Craft catalog update refused, keeping configured packages", "error", stageErr)
		} else {
			a.offline = make(map[string]componentcatalog.CraftBuild)
			for _, b := range bundle.Components {
				if _, overridden := a.operator[b.Application]; overridden {
					continue
				}
				if prior, ok := catalog.Pins[b.Application]; ok && b.Application == "wordcraft" && prior != b.Pin() && n.RetainedWordPin != "off" {
					retainedPins = append(retainedPins, prior)
				}
				a.offline[b.Application] = b
				catalog.Pins[b.Application] = b.Pin()
				logger.Warn("Using operator-approved local Craft package", "application", b.Application, "version", b.Version, "manifest", b.ManifestSHA256)
			}
		}
	}
	a.requireWordCompatibility = len(retainedPins) > 0 || retainErr != nil
	if retainErr != nil {
		logger.Error("retained WordCraft catalog refused", "error", retainErr)
	}
	a.earlierWord = earlierWordDownloads(n, catalog)
	seenRetained := map[craftassets.Pin]bool{}
	for _, retainedPin := range retainedPins {
		if retainedPin == catalog.Pins["wordcraft"] || seenRetained[retainedPin] {
			continue
		}
		seenRetained[retainedPin] = true
		// The archive stages the one package an operator named; release defaults are verified in the store.
		archive := ""
		if pins, _ := craftassets.ParsePins(n.RetainedWordPin); pins["wordcraft"] == retainedPin {
			archive = n.RetainedWordArchive
		}
		inst, err := openRetainedWordPackage(a.store, retainedPin, archive)
		if err != nil {
			logger.Warn("retained WordCraft package is unavailable", "version", retainedPin.Version, "error", err)
			continue
		}
		a.retainedWord = append(a.retainedWord, inst)
	}
	for _, app := range craftapps.Applications {
		if p, ok := a.operator[app]; ok {
			a.components[app] = craftapps.Component{Available: true, Development: true, Runtime: craftengine.RuntimeNative,
				EngineRevision: p.EngineRevision, EngineSHA256: p.CLISHA256, EditorBundle: p.EditorBundle}
			a.pins[p.EditorBundle] = true
			continue
		}
		pin, ok := catalog.Pins[app]
		if !ok {
			a.components[app] = craftapps.Component{Reason: craftapps.ReasonComponentMissing}
			continue
		}
		inst, err := a.store.Open(pin)
		switch {
		case errors.Is(err, craftassets.ErrNotInstalled):
			a.components[app] = craftapps.Component{Reason: craftapps.ReasonNotInstalled, Version: pin.Version, Development: catalog.Operator}
		case err != nil:
			logger.Error("installed Craft component refused", "application", app, "error", err)
			a.components[app] = craftapps.Component{Reason: craftapps.ReasonComponentIntegrity, Version: pin.Version, Development: catalog.Operator}
		default:
			a.installed[app] = inst
			a.components[app] = a.componentOf(inst)
		}
	}
	return a
}

// The published WordCraft packages documents were written with, independently
// of the new default. A Word document stays pinned to the engine that wrote it,
// so every earlier release package keeps serving its documents. A change of the
// Word pin in tools/craft-components/catalog.txt adds the replaced one here.
var previousWordPackagePins = []string{
	"wordcraft=0.11.0+b0fb5cb571b6=50a30fdc4bb6ffc9c040cdeca2af4930a2cdbfecf0cbd18c5fdf7624bc7636e4",
	"wordcraft=0.18.1+5796c665b9fe=a8d3fbb8646dcf4360cdbac46329f392cc1456fe917aea8cf5f188d33881b7ac",
	"wordcraft=0.20.2+683cf4f8c89b=b350b87b1606dddd6f4247fa8ca826fee15efee478052a32873b876ab2451eee",
	"wordcraft=0.21.0+261c6192c03d=3b6fff65ff11aa9cbcad9faf03e31b19e0d83f1583874c91d06f3e69549bcf17",
}

// retainedWordPackagePins are the earlier WordCraft packages this server keeps
// serving: the release defaults, or the one an operator names, never the current one.
func retainedWordPackagePins(setting string, catalog craftassets.Catalog) ([]craftassets.Pin, error) {
	if setting == "off" {
		return nil, nil
	}
	current := catalog.Pins["wordcraft"]
	settings := []string{setting}
	if setting == "" {
		if catalog.Operator || current.ManifestSHA256 == "" {
			return nil, nil
		}
		settings = previousWordPackagePins
	}
	var out []craftassets.Pin
	for _, s := range settings {
		pins, err := craftassets.ParsePins(s)
		pin, ok := pins["wordcraft"]
		if err != nil || len(pins) != 1 || !ok {
			return nil, errors.New("retained WordCraft package needs exactly one WordCraft manifest pin")
		}
		if pin != current {
			out = append(out, pin)
		}
	}
	return out, nil
}

func openRetainedWordPackage(store craftassets.Store, pin craftassets.Pin, archive string) (*craftassets.Installed, error) {
	if archive == "" {
		return store.OpenVerified(pin)
	}
	if !filepath.IsAbs(archive) || filepath.Clean(archive) != archive {
		return nil, errors.New("retained WordCraft archive must be an absolute path")
	}
	info, err := os.Stat(archive)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("retained WordCraft archive must be a regular file")
	}
	file, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return store.Install(pin, file)
}

// componentOf describes an installed package; it is a development override
// when the operator, not this release, named its pin.
func (a *craftApps) componentOf(inst *craftassets.Installed) craftapps.Component {
	c := inst.Component
	source := "release"
	if a.catalog.Operator {
		source = "operator"
	}
	build, local := a.offline[c.Application]
	local = local && build.Matches(inst)
	if local {
		source = "offline"
	}
	return craftapps.Component{Available: true, Development: a.catalog.Operator || local, PackageSource: source, ManifestSHA256: inst.Pin.ManifestSHA256, CLI: c.Application + "-cli", Runtime: craftengine.RuntimeWASM, Version: c.Version,
		EngineRevision: c.EngineRevision, EngineSHA256: c.Engine.SHA256, EditorBundle: c.Editor.Digest}
}

// craftAppsOr returns craft, or the operator-only view of cfg when craft is
// nil (callers and tests that predate the downloadable components).
func craftAppsOr(cfg *config.Config, craft *craftApps) *craftApps {
	if craft != nil {
		return craft
	}
	c := *cfg
	c.CraftNative.ComponentPins, c.CraftNative.ComponentURL = "", ""
	c.CraftNative.RetainedWordPin, c.CraftNative.RetainedWordArchive = "off", ""
	a := resolveCraftApps(&c, slog.New(slog.DiscardHandler))
	a.catalog.Pins = nil
	for app, comp := range a.components {
		if !comp.Development {
			a.components[app] = craftapps.Component{Reason: craftapps.ReasonComponentMissing}
		}
	}
	a.installed = map[string]*craftassets.Installed{}
	return a
}

// enabled reports whether Word or Sheet runs or can be installed.
func (a *craftApps) enabled() bool {
	return a != nil && (len(a.operator) > 0 || len(a.catalog.Pins) > 0 || len(a.retainedWord) > 0)
}

// installable reports whether packages can be installed while running.
func (a *craftApps) installable() bool {
	return a != nil && len(a.catalog.Pins) > 0 && a.store.Root != ""
}

// fenced reports whether digest is the editor bundle of a running application.
func (a *craftApps) fenced(digest string) bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.pins[digest]
}

func (a *craftApps) policy() *craftapps.Policy {
	if a == nil {
		return &craftapps.Policy{}
	}
	// Every application this build trusts a package of is on until an
	// administrator chooses otherwise; startup then installs it (autoInstall).
	// Agents in them are on by default too wherever an application can run
	// (owner decision, 16 Dec 2026); CREWSHIP_CRAFT_NATIVE_AGENTS_ENABLED still
	// locks them, and a stored administrator choice still wins.
	on := map[string]bool{}
	for app := range a.catalog.Pins {
		on[app] = true
	}
	if len(on) > 0 || len(a.operator) > 0 {
		on[craftapps.Agents] = true
	}
	return &craftapps.Policy{Locked: a.locked, DefaultOn: on}
}

// autoInstall reports whether the server may download a missing package on
// its own: it can install, and the catalog names where packages are published.
// A catalog without a download address (an operator's file-only pins) leaves
// installation to the administrator.
func (a *craftApps) autoInstall() bool {
	return a.installable() && a.catalog.BaseURL != ""
}

// activate makes an installed package runnable: the editor origin verifies
// and serves its editor, the credential gate fences it, and the engine is
// compiled when it is first used.
func (a *craftApps) activate(editor *editororigin.Handler, inst *craftassets.Installed) (goapi.CraftNativeDocumentProfile, craftapps.Component, error) {
	c := inst.Component
	// Limits: Sheet needs more linear memory than Word for a large workbook (the guest memory
	// cap; the process RSS is higher, see the artifacts configuration). The run limit is the
	// ceiling of every caller's own deadline (a validation may take up to 5 minutes).
	limits := craftengine.Limits{MemoryMiB: 1024, Timeout: mooring.MaxValidationTime}
	if app, ok := craftapps.Lookup(c.Application); ok && app.MemoryMiB > 0 {
		limits.MemoryMiB = app.MemoryMiB
	}
	wasm, err := craftengine.NewLazyWASM(c.Application, c.Engine.SHA256, inst.EngineLoader(), limits)
	if err != nil {
		return goapi.CraftNativeDocumentProfile{}, craftapps.Component{}, err
	}
	engine := craftServerEngine(c.Application, c.Engine.SHA256, wasm, inst.EngineLoader(), limits)
	if editor == nil {
		return goapi.CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("the editor origin is disabled")
	}
	// The credential gate fences the pin before the editor can be served.
	a.mu.Lock()
	a.pins[c.Editor.Digest] = true
	a.mu.Unlock()
	if !editor.HasBundle(c.Editor.Digest) {
		if err = editor.AddPackages(inst.EditorPackages()); err != nil {
			return goapi.CraftNativeDocumentProfile{}, craftapps.Component{}, fmt.Errorf("editor refused: %w", err)
		}
	}
	comp := a.componentOf(inst)
	comp.Runtime = engine.Runtime()
	workbook := c.DocumentFormat == craftassets.DocumentFormatWorkbook
	var build string
	if workbook && c.Source.PatchSHA256 != "" {
		build = c.Version + " patch " + c.Source.PatchSHA256
	}
	structural := a.structuralGridCraft(inst)
	return goapi.CraftNativeDocumentProfile{Application: c.Application, EngineRevision: c.EngineRevision, EngineBuild: build, Engine: engine,
		CLISHA256: c.Engine.SHA256, EditorBundle: c.Editor.Digest, EditorURL: editor.IndexURL(c.Editor.Digest), EditorCode: editor.CodeURL(c.Editor.Digest), EngineModule: &goapi.EngineModuleSource{Load: inst.EngineLoader()}, CompatEditors: craftCompatEditors[c.Application], Bundled: true,
		Workbook: workbook, File: c.DocumentFormat == craftassets.DocumentFormatFile, GridCraftStructural: structural, ChatSheetPreviewOnly: workbook && !structural && !craftRealtimeChatSheetPin(c)}, comp, nil
}

const hostedGridCraftEngineSHA256 = "f97310d4b8f45e65a62bdf4d15bec9f720cd2561cb67683fe8eaf1f2697ba7d4"

const hostedGridCraftClearEngineSHA256 = "c83efc475f252ad63b83ad3765fc3da40df31792d6682167aebf819e280c8451"
const hostedGridCraftPreserveLayoutEngineSHA256 = "ccca994f0afb0d791b71791cbb987fbd7cead16f239f395247a4197f5c7b40ee"

// GridCraft 0.20.0 (fc9fd456b700) with the same WASI and private-host patch,
// carried over from 0.19.1.
const hostedGridCraft020EngineSHA256 = "6f5ef422f156de49982900a75bd6a5e5072e85ddbf0796eb7cccd0685a8c7a85"

// GridCraft 0.20.0 with the patch that lets an unchanged formula's stored
// result change kind when the engine calculates every function it calls.
const hostedGridCraft020FormulaCacheEngineSHA256 = "fa81b49466430e8e9ebd0b2764ca3370c186b0345a0eec8fe7b39189c18377d4"

// GridCraft 0.20.0 with the patch that keeps the editor on the document
// Crewship opened.
const hostedGridCraft020OneDocumentEngineSHA256 = "ab85ccf02560cae606c5183ae1a6538138a729e4227f3e0608185fcad39c677d"

// GridCraft 0.20.0 with the patch that keeps every key typed in the Sheet. Its
// editor and engine are the ones in catalog.txt.
const hostedGridCraft020EveryStrokeEngineSHA256 = "4ba84c67948d91a374adba7e6865ee8964ad0782172ba55d8e632af81bcbca7c"

// A new engine and editor must be approved together. A generic pin or a
// matching version string alone never enables the structural write path.
func (a *craftApps) structuralGridCraft(inst *craftassets.Installed) bool {
	if inst == nil || inst.Component.Application != craftapps.Sheet || inst.Component.DocumentFormat != craftassets.DocumentFormatWorkbook {
		return false
	}
	source := inst.Component.Source
	if source.Commit != "fc9fd456b70041e7beced6d295085b83349c3ea3" ||
		(source.PatchSHA256 != "ab7f8e84f9c7a654b70f1166fa6baf2e1925d894dbe33ae98b955cf9eaa523ac" &&
			source.PatchSHA256 != "e83a62279ab44e621b57a3a9c4f37c7a372c93ea343cb75c7031e259bc1f5b74" &&
			source.PatchSHA256 != "17787abf2c06759b6b71f31dfec6e462e0369511f756ba4905a28971f0633a8d" &&
			source.PatchSHA256 != "606f785efb21fc49ea0d8f3f4f0091697ab69af9a5d537e5738485d1ed80525b") {
		return false
	}
	if build, ok := a.offline[craftapps.Sheet]; ok {
		return build.Matches(inst)
	}
	// Store.Open verifies the entire manifest (including both digests)
	// against this release pin. An arbitrary component override cannot opt in.
	pin, ok := a.catalog.Pins[craftapps.Sheet]
	return ok && !a.catalog.Operator && pin == inst.Pin
}

// Only the editor and engine built with head-ranges-v1 may enable
// its write path. Another workbook package can still serve a preview.
func craftRealtimeChatSheetPin(c craftassets.Component) bool {
	if c.Application != craftapps.Sheet || c.DocumentFormat != craftassets.DocumentFormatWorkbook {
		return false
	}
	switch c.Engine.SHA256 {
	case "ed771109af7ca790dbbeaa68d3e229e8c4555be0e812273f9729f58c3b4b7961":
		return c.Editor.Digest == "9e7330f0e10aacc365eb89826981faa1fb224a2e0b01b20561354df4df989c1c"
	case hostedGridCraftEngineSHA256:
		return c.Editor.Digest == "e11f45e9f2ff64f656f74448fc3a5a6971c289a38d0d5dc6487b86fca8a2f42d"
	case hostedGridCraftClearEngineSHA256:
		return c.Editor.Digest == "1776c7506c2f9b155296637d839dd3f198bc8b4a35267f7466ff5c0d0cb84e16"
	case hostedGridCraftPreserveLayoutEngineSHA256:
		return c.Editor.Digest == "aa85051db36c4d775f599b90d3555ff1e476f5b66c09666019accdb751fe96ea"
	case hostedGridCraft020EngineSHA256:
		return c.Editor.Digest == "d08b9a501895811c0d8e77a29d0989e5aa1ae0b00792d87a05bfb50d1481048d"
	case hostedGridCraft020FormulaCacheEngineSHA256:
		return c.Editor.Digest == "beaaf1db06691eb4d01c136bd2f7c20866694874f630576af42b29ddbd719b78"
	case hostedGridCraft020OneDocumentEngineSHA256:
		return c.Editor.Digest == "00588471e2ee1f1b18e85bf5e37f25c5db7cdfb9351ed393c69c04b7a373d9eb"
	case hostedGridCraft020EveryStrokeEngineSHA256:
		return c.Editor.Digest == "5b3d10bf860b88bd955783d62ae76ced707ab42522fce4756c2a5deecbf61d99"
	default:
		return false
	}
}

// installer is CraftNativeHTTPConfig.Install: archive nil downloads the
// package this release trusts, otherwise archive must be that package.
func (a *craftApps) installer(editor *editororigin.Handler) goapi.CraftComponentInstall {
	return func(ctx context.Context, app string, archive io.Reader) (goapi.CraftNativeDocumentProfile, craftapps.Component, error) {
		pin, ok := a.catalog.Pins[app]
		if !ok {
			return goapi.CraftNativeDocumentProfile{}, craftapps.Component{}, craftassets.ErrNotPublished
		}
		var inst *craftassets.Installed
		var err error
		if archive == nil {
			inst, err = a.store.Download(ctx, a.catalog, app, nil)
		} else {
			inst, err = a.store.Install(pin, archive)
		}
		if err != nil {
			return goapi.CraftNativeDocumentProfile{}, craftapps.Component{}, err
		}
		return a.activate(editor, inst)
	}
}

// craftCompatEditors names, per application, earlier editor bundles whose
// documents a newer editor of the same engine opens unchanged (the editor
// gained a host message; the engine module and the document format did not
// change). The store still requires the engine revision and module digest of a
// document to match, so an entry cannot widen access to a different engine.
var craftCompatEditors = map[string]string{
	// gridcraft 0.12.1 (engine e68d192), editor of the v0.1.0-rc.2 package
	"gridcraft": "07c5dae419ffff802dd951eeeaa4640a5ee5c76c4afa089c5b61e65c93b6d7ad",
}

// craftServerEngine is the engine the server runs an installed package's
// commands on: a worker process over the in-process wasm, or wasm alone
// (degraded) where no worker can start. Agent tools and the package tests use
// the same choice.
func craftServerEngine(application, sha256Hex string, wasm craftengine.Engine, load func() ([]byte, error), limits craftengine.Limits) craftengine.Engine {
	// The engine runs in a worker process that can be killed (the in-process runtime has to
	// poll its context, which made a real 235 000 cell workbook open in 122 s instead of 26 s).
	// Where no worker can start, the in-process engine serves and says so: a WARN here for each failed start and in
	// the application's diagnostics (runtime, degraded, reason). CREWSHIP_CRAFT_ENGINE_INPROCESS=1
	// chooses it on purpose and is not reported as degraded.
	// cause is what the system said (never the arguments, which can hold a document).
	warn := func(reason string, cause error) {
		slog.Warn("Craft engine runs in-process: slower, and a stuck run cannot be killed", "application", application, "reason", reason, "cause", cause)
	}
	if os.Getenv("CREWSHIP_CRAFT_ENGINE_INPROCESS") == "1" {
		return wasm
	}
	reason := ""
	start := func(ctx context.Context) (craftengine.Engine, error) {
		exe, err := os.Executable()
		if err != nil {
			reason = "the server binary path is unknown"
			return nil, err
		}
		if err := craftengine.ProbeProcess(ctx, exe, []string{craftsession.WorkerFlag}); err != nil {
			reason = "this binary does not run as an engine worker"
			return nil, err
		}
		proc, err := craftengine.NewProcess(application, sha256Hex, exe, []string{craftsession.WorkerFlag}, load, limits)
		if err != nil {
			reason = "the worker engine could not be prepared"
			return nil, err
		}
		return proc, nil
	}
	var fb *craftengine.Fallback
	proc, err := start(context.Background())
	if err == nil {
		fb, err = craftengine.NewFallback(proc, wasm, warn)
	} else {
		fb, err = craftengine.NewDegraded(wasm, reason, start, warn)
	}
	if err != nil {
		return wasm
	}
	return fb
}
