package convert_test

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/testutil/emptycrew"
)

// Record the actual streams handed to container extraction, after preflight.
type crewLanding struct {
	emptycrew.Crew
	backup.DockerOps
	files map[string]string
}

func (*crewLanding) ContainerExists(context.Context, string) (bool, error) { return true, nil }
func (*crewLanding) ExecAs(context.Context, string, string, []string) (int, []byte, error) {
	return 0, nil, nil
}
func (c *crewLanding) CopyToPath(_ context.Context, _ string, spec backup.ExtractSpec, r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		c.files[emptycrew.Dest(spec.Dest)+"/"+h.Name] = string(b)
	}
}

// Add inert markers to a historical bundle without passing through today's
// collector. A write-side exclusion alone cannot satisfy this regression.
func TestLegacyCrewLoginsStayOutOfRestore(t *testing.T) {
	id := loadIdentity(t)
	t.Setenv("ENCRYPTION_KEY", loadVaultKey(t))
	m, entries := openPayload(t, fixturePath(3), id)
	for _, home := range []string{"agents/ada/", "runs/ada/run1/"} {
		for _, file := range []string{".codex/auth.json", ".gemini/oauth_creds.json", ".local/share/opencode/auth.json", ".codex/config.toml"} {
			entries = append(entries, fileEntry("crew/"+fxCrewSlug+"/"+home+file, "fixture"))
		}
	}
	var bundle bytes.Buffer
	if err := backup.WriteBundle(&bundle, m, bytes.NewReader(tarOf(t, entries)), backup.WriteBundleOptions{Recipients: []age.Recipient{id.Recipient()}}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "legacy.tar.zst")
	if err := os.WriteFile(p, bundle.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	db := openMigratedDB(t)
	if _, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES(?,?,?)`, fxWorkspace, fxWorkspaceSlug, fxWorkspaceSlug); err != nil {
		t.Fatal(err)
	}
	land := &crewLanding{files: map[string]string{}}
	opts := restoreOpts(p, id, t.TempDir())
	opts.DockerOps = land
	opts.ContainerFor = func(id, slug string) string { return id }
	// The crew comes back with the rows, its files once it is here.
	if _, err := restoreConfirmed(t.Context(), db, opts); err != nil {
		t.Fatal(err)
	}
	opts.FilesOnly, opts.ResumeWorkspaceID = true, fxWorkspace
	if _, err := restoreConfirmed(t.Context(), db, opts); err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{"/crew/agents/ada/", "/crew/runs/ada/run1/"} {
		for _, file := range []string{".codex/auth.json", ".gemini/oauth_creds.json", ".local/share/opencode/auth.json"} {
			if _, ok := land.files[home+file]; ok {
				t.Errorf("landed %s%s", home, file)
			}
		}
		if got := land.files[home+".codex/config.toml"]; got != "fixture" {
			t.Errorf("lost %s config: %q", home, got)
		}
	}
	// Memory is prepared in a folder of its own, so only the end of the path is
	// the crew's.
	var memory []string
	for name, content := range land.files {
		if strings.HasSuffix(name, "/shared/.memory/CREW.md") {
			memory = append(memory, content)
		}
	}
	if !slices.Equal(memory, []string{fxCrewMemory}) {
		t.Errorf("crew memory = %q", memory)
	}
}
