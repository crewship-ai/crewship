package devcontainer

import (
	"os"
	"strings"
	"testing"
)

func TestManagedLockedVersionRequiresCanonicalNativeEvidence(t *testing.T) {
	for _, raw := range []string{
		"opaque fixture lock", "lockfile_version = 3\n", "lockfile_version = 2\n[[tools.codex]]\nversion = \"0.160.0\"",
		"lockfile_version = 3\n[[tools.codex]]\nversion = \"0.160.0\"\nversion = \"0.159.0\"",
		"lockfile_version = 3\n[[tools.codex]]\nversion = \"0.160.0\"\n[[tools.codex]]\nversion = \"0.160.0\"",
		"lockfile_version = 3\ncomment = '''\n[[tools.codex]]\nversion = \"0.160.0\"\n'''",
	} {
		if _, err := LockedToolVersion(&MiseLockBundle{SchemaVersion: 1, Files: map[string]string{"mise.lock": raw}}, "codex"); err == nil {
			t.Fatalf("ambiguous lock accepted: %s", raw)
		}
	}
	raw := "# native mise output\nlockfile_version = 3\n[[tools.codex]]\nversion = \"0.160.0\" # selected version\nbackend = \"aqua:openai/codex\"\n[tools.codex.\"platforms.linux-x64\"]\nchecksum = \"sha256:fixture\"\n[[tools.node]]\nversion = \"22.0.0\"\n"
	version, err := LockedToolVersion(&MiseLockBundle{SchemaVersion: 1, Files: map[string]string{"mise.lock": raw}}, "codex")
	if err != nil || version != "0.160.0" {
		t.Fatalf("native version=%s %v", version, err)
	}
}

// Native mise2026.11.9 creates v4 locks; v4 adds npm provenance without
// changing the canonical tool/version tables needed by managed launch.
func TestManagedLockedVersionAcceptsNativeSchemasAndRejectsUnknownSchemas(t *testing.T) {
	for _, schema := range []string{"3", "4", "5"} {
		raw := "lockfile_version = " + schema + "\n[[tools.codex]]\nversion = \"0.169.0\"\nbackend = \"aqua:openai/codex\"\nspecifiers = [\"0.169.0\"]\n[tools.codex.\"platforms.linux-x64\"]\nchecksum = \"sha256:synthetic-fixture\"\nurl = \"https://example.invalid/codex.tar.gz\"\n"
		got, err := LockedToolVersion(&MiseLockBundle{SchemaVersion: 1, Files: map[string]string{"mise.lock": raw}}, "codex")
		if err != nil || got != "0.169.0" {
			t.Fatalf("native schema%s: version=%q err=%v", schema, got, err)
		}
	}
	for _, header := range []string{"lockfile_version = 6", "lockfile_version = 50", "lockfile_version = 5.0", "lockfile_version = 5\nlockfile_version = 5", "lockfile_version = 40", "lockfile_version = 0", "lockfile_version = 4\nlockfile_version = 3"} {
		raw := header + "\n[[tools.codex]]\nversion = \"0.169.0\"\n"
		if _, err := LockedToolVersion(&MiseLockBundle{SchemaVersion: 1, Files: map[string]string{"mise.lock": raw}}, "codex"); err == nil {
			t.Fatalf("unsupported/ambiguous schema accepted: %s", header)
		}
	}
}

// Captured from mise 2026.12.3 lock --global --platform linux-x64 --json.
// Keep the native file intact through the same apply path as crew provision.
func TestManagedLockedVersionNativeV5RoundTrip(t *testing.T) {
	raw, err := os.ReadFile("testdata/codex-v5.lock")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/mise.lock", raw, 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := ReadMiseLockBundle(dir)
	if err != nil {
		t.Fatal(err)
	}
	const config = `{"tools":{"codex":"0.177.4"}}`
	plan := &MiseResolution{
		Lock: lock, LockChanged: true, LockSHA256: miseLockDigest(lock),
		SelectorsSHA256: miseSelectorsDigest(map[string]string{"codex": "0.177.4"}),
		Platform:        "linux-x64", MiseVersion: "2026.12.3", ImageID: "sha256:" + strings.Repeat("a", 64),
	}
	applied, err := ApplyMiseResolutionInput(config, plan)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseMiseConfig(string(applied))
	if err != nil {
		t.Fatal(err)
	}
	got, err := LockedToolVersion(cfg.Lock, "codex")
	if err != nil || got != "0.177.4" || cfg.Lock.Files["mise.lock"] != string(raw) || miseLockDigest(cfg.Lock) != plan.LockSHA256 {
		t.Fatalf("native lock changed or rejected: version=%q err=%v", got, err)
	}
}

func TestManagedLockedVersionRejectsInvalidV5Evidence(t *testing.T) {
	const table = "[[tools.codex]]\n"
	const valid = "version = \"0.177.4\"\n"
	for _, body := range []string{
		table + "version = \"latest\"", table + "version = \"0.177.4-..\"", table + "version = \"0.177.04\"",
		table + valid + "version = \"0.177.5\"", table + valid + table + valid,
		table + valid + "\"version\" = \"0.177.5\"", table + valid + "[[tools.\"codex\"]]\n" + valid,
		table + valid + "lockfile_version = 4", table + valid + "\"lockfile_version\" = 6",
	} {
		lock := &MiseLockBundle{SchemaVersion: 1, Files: map[string]string{"mise.lock": "lockfile_version = 5\n" + body}}
		if got, err := LockedToolVersion(lock, "codex"); err == nil || got != "" {
			t.Fatalf("invalid evidence accepted: %q", body)
		}
	}
}
