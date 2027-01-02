package componentcatalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftassets"
)

// The operator approves the exact catalog bytes through server configuration,
// just as for CREWSHIP_CRAFT_COMPONENT_PINS. Nothing in this document chooses
// a URL, a path, an executable, or additional agent permissions.
type CraftBundle struct {
	SchemaVersion int          `json:"schema_version"`
	Protocol      int          `json:"protocol"`
	EngineABI     int          `json:"engine_abi"`
	Components    []CraftBuild `json:"components"`
}

type CraftBuild struct {
	Application    string `json:"application"`
	Version        string `json:"version"`
	ManifestSHA256 string `json:"manifest_sha256"`
	EngineSHA256   string `json:"engine_sha256"`
	EditorSHA256   string `json:"editor_sha256"`
	PatchSHA256    string `json:"patch_sha256"`
	SourceCommit   string `json:"source_commit"`
	CLI            string `json:"cli_package"`
}

var sourceRevision = regexp.MustCompile(`^[a-f0-9]{40}$`)

func (b CraftBuild) Pin() craftassets.Pin {
	return craftassets.Pin{Application: b.Application, Version: b.Version, ManifestSHA256: b.ManifestSHA256}
}

func (b CraftBuild) Matches(i *craftassets.Installed) bool {
	if i == nil || i.Pin != b.Pin() {
		return false
	}
	c := i.Component
	return c.Application == b.Application && c.Version == b.Version && c.Engine.SHA256 == b.EngineSHA256 && c.Editor.Digest == b.EditorSHA256 && c.Source.Commit == b.SourceCommit && c.Source.PatchSHA256 == b.PatchSHA256
}

func parseCraftBundle(raw []byte, expected string) (*CraftBundle, error) {
	hash := sha256.Sum256(raw)
	if len(raw) > MaxDocumentBytes || hex.EncodeToString(hash[:]) != expected {
		return nil, errors.New("Craft catalog does not match the operator's SHA-256")
	}
	var b CraftBundle
	if err := checkJSONShape(raw, reflect.TypeOf(b)); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	if b.SchemaVersion != 1 || b.Protocol != 1 || b.EngineABI != 1 || len(b.Components) == 0 {
		return nil, errors.New("unsupported or empty Craft catalog")
	}
	seen := map[string]bool{}
	for _, c := range b.Components {
		if seen[c.Application] || c.CLI != c.Application+"-cli" || !sourceRevision.MatchString(c.SourceCommit) || !sha256Pattern.MatchString(c.EngineSHA256) || !sha256Pattern.MatchString(c.EditorSHA256) || (c.PatchSHA256 != "" && !sha256Pattern.MatchString(c.PatchSHA256)) {
			return nil, fmt.Errorf("invalid or duplicate Craft build %q", c.Application)
		}
		pins, err := craftassets.ParsePins(c.Application + "=" + c.Version + "=" + c.ManifestSHA256)
		if err != nil || len(pins) != 1 || pins[c.Application] != c.Pin() {
			return nil, errors.New("invalid Craft package pin")
		}
		seen[c.Application] = true
	}
	return &b, nil
}

// StageCraftBundle returns only after every selected package has been verified.
// New files are content-addressed. On failure none become active, and the
// caller continues using the original catalog. Never discover pins in the store.
func StageCraftBundle(store craftassets.Store, dir, expected, applications string) (*CraftBundle, error) {
	if !filepath.IsAbs(dir) || store.Root == "" || !sha256Pattern.MatchString(expected) {
		return nil, errors.New("set an absolute Craft catalog directory and a trusted SHA-256")
	}
	f, err := os.Open(filepath.Join(dir, "qualification.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxDocumentBytes+1))
	if err != nil {
		return nil, err
	}
	b, err := parseCraftBundle(raw, expected)
	if err != nil {
		return nil, err
	}
	if applications != "" {
		available := make(map[string]CraftBuild, len(b.Components))
		for _, c := range b.Components {
			available[c.Application] = c
		}
		b.Components = nil
		for _, id := range strings.Split(applications, ",") {
			id = strings.TrimSpace(id)
			c, ok := available[id]
			if !ok {
				return nil, fmt.Errorf("missing or duplicate selection %q in Craft catalog", id)
			}
			b.Components = append(b.Components, c)
			delete(available, id)
		}
	}
	for _, c := range b.Components {
		inst, err := store.OpenVerified(c.Pin())
		if errors.Is(err, craftassets.ErrNotInstalled) {
			archive, e := os.Open(filepath.Join(dir, craftassets.AssetName(c.Application)))
			if e != nil {
				return nil, e
			}
			info, statErr := archive.Stat()
			if statErr != nil || !info.Mode().IsRegular() || info.Size() > craftassets.MaxPackageBytes {
				archive.Close()
				return nil, fmt.Errorf("invalid local package for %s", c.Application)
			}
			inst, err = store.Install(c.Pin(), archive)
			archive.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.Application, err)
		}
		if !c.Matches(inst) {
			return nil, fmt.Errorf("%s build differs from the approved catalog", c.Application)
		}
	}
	return b, nil
}
