package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
)

func storedCodexRevision(t *testing.T, image, lockPath string, artifact *managedlaunch.Artifact) (*sql.DB, devcontainer.MiseConfig, devcontainer.ToolchainInventory) {
	t.Helper()
	db, close := newTestDB(t)
	t.Cleanup(close)
	db.SetMaxOpenConns(1)
	for _, query := range []string{
		`ALTER TABLE crews ADD COLUMN deleted_at TEXT`, `ALTER TABLE crews ADD COLUMN mise_config TEXT`,
		`ALTER TABLE crews ADD COLUMN cached_requirements TEXT`, `ALTER TABLE crews ADD COLUMN config_hash TEXT`,
		`ALTER TABLE crews ADD COLUMN runtime_image TEXT`, `ALTER TABLE crews ADD COLUMN devcontainer_config TEXT`,
		`CREATE TABLE agents (crew_id TEXT,cli_adapter TEXT,deleted_at TEXT)`,
		`INSERT INTO agents VALUES('crew-1','CODEX_CLI',NULL)`,
		`CREATE TABLE environment_revisions(id TEXT,workspace_id TEXT,crew_id TEXT,image_id TEXT,build_hash TEXT,definition_hash TEXT,toolchain_json TEXT,created_at TEXT)`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	const version = "0.177.4"
	native, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	mise := devcontainer.MiseConfig{Tools: map[string]string{"codex": version}, Lock: &devcontainer.MiseLockBundle{SchemaVersion: 1, Files: map[string]string{"mise.lock": string(native)}}}
	miseRaw, _ := json.Marshal(mise)
	inventory := devcontainer.ToolchainInventory{
		SchemaVersion: 1, Status: "recorded", ImageID: image,
		Tools:         []devcontainer.ToolchainTool{{Binary: "codex", Version: version, Status: "observed", Path: artifact.Path, ManagedPath: artifact.Path, ManagedVersion: version, LaunchArtifact: artifact}},
		Qualification: &devcontainer.ToolchainQualification{Status: "passed", ImageID: image, Tools: []devcontainer.ToolchainProbe{{Binary: "codex", Status: "passed"}}},
	}
	inventoryRaw, _ := json.Marshal(inventory)
	requirements, _ := json.Marshal(devcontainer.AggregatedRequirements{Toolchain: &inventory})
	if _, err := db.Exec(`UPDATE crews SET mise_config=?,cached_requirements=?,config_hash='build-1'`, string(miseRaw), string(requirements)); err != nil {
		t.Fatal(err)
	}
	definition := api.EnvironmentDefinitionHash(database.EffectiveCrewDevcontainerConfig("", false), string(miseRaw), "", []string{"CODEX_CLI"})
	if _, err := db.Exec(`INSERT INTO environment_revisions VALUES('r1','ws-1','crew-1',?,'build-1',?,?, 'now')`, image, definition, string(inventoryRaw)); err != nil {
		t.Fatal(err)
	}
	return db, mise, inventory
}

func TestManagedLaunchResolverBindsStoredRevisionAndCurrentLock(t *testing.T) {
	image := "sha256:" + strings.Repeat("a", 64)
	db, mise, inventory := storedCodexRevision(t, image, "../devcontainer/testdata/codex-v5.lock", &managedlaunch.Artifact{Path: "/opt/native/codex", SHA256: strings.Repeat("b", 64), Format: "static_elf"})
	inventoryRaw, _ := json.Marshal(inventory)
	miseRaw, _ := json.Marshal(mise)
	requirements, _ := json.Marshal(devcontainer.AggregatedRequirements{Toolchain: &inventory})
	resolve := managedLaunchResolver(db)
	d, err := resolve(context.Background(), "ws-1", "crew-1", "CODEX_CLI")
	if err != nil || d.Version != "0.177.4" || d.RevisionID != "r1" || d.ImageID != image {
		t.Fatalf("stored revision=%+v %v", d, err)
	}
	bundle, _ := json.Marshal(mise.Lock)
	if d.LockSHA256 != fmt.Sprintf("%x", sha256.Sum256(bundle)) {
		t.Fatal("descriptor lost native lock binding")
	}
	if _, err := managedLaunchResolverFor(db, true)(t.Context(), "ws-1", "crew-1", "CODEX_CLI"); err != nil {
		t.Fatal(err)
	}
	deny := func(workspace, adapter, want string) {
		t.Helper()
		got, err := resolve(t.Context(), workspace, "crew-1", adapter)
		if got != nil || err == nil || err.Error() != "managed launch: "+want {
			t.Fatalf("want safe denial %q, got %v %v", want, got, err)
		}
	}
	deny("other-workspace", "CODEX_CLI", "crew authority unavailable")
	deny("", "CODEX_CLI", "crew authority unavailable")
	deny("ws-1", "GEMINI_CLI", "unsupported adapter")
	for _, tc := range []struct{ config, cache, reason string }{
		{`{"tools":{"codex":"private value"}}`, string(requirements), "invalid mise configuration"},
		{`{"tools":{"codex":"0.177.4"}}`, string(requirements), "native mise lock required"},
		{strings.Replace(string(miseRaw), `"codex":"0.177.4"`, `"codex":"latest"`, 1), string(requirements), "exact Codex pin required"},
		{strings.Replace(string(miseRaw), "lockfile_version = 5", "lockfile_version = 99", 1), string(requirements), "expected one native mise lock schema header (v3, v4 or v5)"},
		{strings.Replace(string(miseRaw), "[[tools.codex]]", "[[tools.other]]", 1), string(requirements), "one canonical native tool version required"},
		{string(miseRaw), "private cached data", "cached toolchain inventory unavailable"},
		{string(miseRaw), strings.ReplaceAll(string(requirements), "0.177.4", "9.9.9"), "cached Codex version differs from the pin"},
		{string(miseRaw) + " ", string(requirements), "no image revision matches the current environment definition and build"},
	} {
		if _, err := db.Exec("UPDATE crews SET mise_config=?, cached_requirements=?", tc.config, tc.cache); err != nil {
			t.Fatal(err)
		}
		deny("ws-1", "CODEX_CLI", tc.reason)
	}
	if _, err := db.Exec("UPDATE crews SET mise_config=?, cached_requirements=?", string(miseRaw), string(requirements)); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ revision, reason string }{
		{"private revision data", "revision image qualification missing or failed"},
		{strings.ReplaceAll(string(inventoryRaw), "0.177.4", "0.177.5"), "revision Codex version differs from the pin"},
		{strings.Replace(string(inventoryRaw), "static_elf", "private format", 1), "invalid launch descriptor"},
	} {
		if _, err := db.Exec("UPDATE environment_revisions SET toolchain_json=?", tc.revision); err != nil {
			t.Fatal(err)
		}
		deny("ws-1", "CODEX_CLI", tc.reason)
	}

	for _, version := range []string{"", "0.159.0"} {
		inventory.Tools[0].ManagedVersion = version
		bad, _ := json.Marshal(inventory)
		if _, err := db.Exec(`UPDATE environment_revisions SET toolchain_json=?`, string(bad)); err != nil {
			t.Fatal(err)
		}
		deny("ws-1", "CODEX_CLI", "managed executable version differs from the native lock")
	}
	if _, err := db.Exec(`UPDATE environment_revisions SET toolchain_json=?`, string(inventoryRaw)); err != nil {
		t.Fatal(err)
	}
	// Same exact selector, different material: old build must not authorize it.
	mise.Lock.Files["mise.lock"] = "lockfile_version = 3\n[[tools.codex]]\nversion = \"0.159.0\"\n"
	changed, _ := json.Marshal(mise)
	if _, err := db.Exec(`UPDATE crews SET mise_config=?`, string(changed)); err != nil {
		t.Fatal(err)
	}
	deny("ws-1", "CODEX_CLI", "native lock version differs from the Codex pin")
	// Bind the revision to the new definition as well: a lock digest and exact
	// selector alone do not establish what version the native lock selected.
	for _, nativeLock := range []string{
		"lockfile_version = 3\n[[tools.codex]]\nversion = \"0.159.0\"\n",
		"opaque native lock",
		"lockfile_version = 3\n[[tools.node]]\nversion = \"22.0.0\"\n",
	} {
		mise.Lock.Files["mise.lock"] = nativeLock
		current, _ := json.Marshal(mise)
		definition := api.EnvironmentDefinitionHash(database.EffectiveCrewDevcontainerConfig("", false), string(current), "", []string{"CODEX_CLI"})
		if _, err := db.Exec(`UPDATE crews SET mise_config=?`, string(current)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE environment_revisions SET definition_hash=?`, definition); err != nil {
			t.Fatal(err)
		}
		if d, err := resolve(context.Background(), "ws-1", "crew-1", "CODEX_CLI"); err == nil {
			t.Fatalf("matching revision admitted pin/lock disagreement: descriptor=%+v lock=%q", d, nativeLock)
		}
	}

}
