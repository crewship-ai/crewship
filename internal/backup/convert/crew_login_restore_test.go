package convert_test

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
)

// Record the actual streams handed to container extraction, after preflight.
type crewLanding struct {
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
		c.files[spec.Dest+"/"+h.Name] = string(b)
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
	for _, filesOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("files-only=%t", filesOnly), func(t *testing.T) {
			db := openMigratedDB(t)
			land := &crewLanding{files: map[string]string{}}
			opts := restoreOpts(p, id, t.TempDir())
			opts.DockerOps = land
			opts.ContainerFor = func(id, slug string) string { return id }
			if filesOnly {
				opts.AsWorkspace = "restored-crew"
				fork, err := backup.RestoreBackup(t.Context(), db, opts)
				if err != nil {
					t.Fatal(err)
				}
				opts.AsWorkspace = ""
				opts.FilesOnly = true
				opts.ResumeWorkspaceID = fork.RestoredWorkspaceID
			}
			if _, err := backup.RestoreBackup(t.Context(), db, opts); err != nil {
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
			if got := land.files["/crew/shared/.memory/CREW.md"]; got != fxCrewMemory {
				t.Errorf("crew memory = %q", got)
			}
		})
	}
}
