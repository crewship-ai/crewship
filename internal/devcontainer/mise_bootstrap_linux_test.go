package devcontainer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/setupfail"
)

func TestPinnedMiseBootstrapAuthenticatesBeforeExecution(t *testing.T) {
	for _, tc := range []struct {
		name, failure                           string
		badDigest, failedDownload, wrongVersion bool
	}{
		{name: "verified download"},
		{name: "checksum mismatch", badDigest: true, failure: setupfail.KindText(setupfail.Checksum)},
		{name: "partial download", failedDownload: true, failure: setupfail.KindText(setupfail.Network)},
		{name: "wrong installed version", wrongVersion: true, failure: setupfail.KindText(setupfail.Version)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "mise")
			invoked := filepath.Join(dir, "installer-ran")
			startup := filepath.Join(dir, "bash-env")
			untrusted := filepath.Join(dir, "untrusted")
			if err := os.Mkdir(untrusted, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write("bash-env", "echo 'unexpected Bash startup hook' >&2\nexit 33\n")
			write("untrusted/curl", "#!/bin/sh\necho 'unexpected PATH helper' >&2\nexit 34\n")
			version := miseBootstrapVersion
			if tc.wrongVersion {
				version = "2026.1.1"
			}
			fixture := fmt.Sprintf(`#!/bin/sh
set -eu
[ "$MISE_VERSION" = %s ]
[ "$MISE_INSTALL_FROM_GITHUB" = 1 ]
[ "$MISE_INSTALL_SKIP_IF_EXISTS" = 0 ]
[ -z "${MISE_TARBALL_URL:-}" ]
[ -z "${MISE_INSTALL_OS:-}" ]
[ "$https_proxy" = https://proxy.fixture.invalid ]
[ "$SSL_CERT_FILE" = /network/fixture.pem ]
[ "$HOME" = "$TMPDIR" ]
touch %s
printf "proxy was %%s\n" "$https_proxy" >&2
cat > "$MISE_INSTALL_PATH" <<'BINARY'
#!/bin/sh
echo "%s linux-x64 fixture"
BINARY
`, miseBootstrapVersion, shellQuote(invoked), version)
			write("fixture.sh", fixture)
			write("curl", `#!/bin/sh
set -eu
[ "$1" = --disable ]
dest=
while [ "$#" -gt 1 ]; do
  if [ "$1" = "-o" ]; then
    dest=$2
    shift
  fi
  shift
done
cp "$(dirname "$0")/fixture.sh" "$dest"
printf "proxy was %s\n" "$https_proxy" >&2
[ "$1" = https://release.fixture.invalid/install.sh ]
`)
			// A stale binary in the final location cannot satisfy the pinned bootstrap.
			write("mise", "#!/bin/sh\necho stale\n")

			hash := fmt.Sprintf("%x", sha256.Sum256([]byte(fixture)))
			if tc.badDigest {
				hash = strings.Repeat("0", 64)
			}
			url := "https://release.fixture.invalid/install.sh"
			if tc.failedDownload {
				url = "https://release.fixture.invalid/failed"
			}
			calls := 0
			run := func(ctx context.Context, _ string, argv []string, _ string, _ []string) (string, int, error) {
				calls++
				if calls == 1 {
					argv[5] = dir + ":" + miseBootstrapHelpers
					argv[6] = url
					argv[7] = hash
					argv[9] = target
				} else {
					argv[5] = target
				}
				cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
				cmd.Env = append(os.Environ(), "PATH="+untrusted+":"+miseBootstrapHelpers, "BASH_ENV="+startup,
					"MISE_VERSION=arbitrary", "MISE_TARBALL_URL=https://override.fixture.invalid",
					"MISE_INSTALL_SKIP_IF_EXISTS=true", "MISE_INSTALL_OS=other", "https_proxy=https://proxy.fixture.invalid",
					"SSL_CERT_FILE=/network/fixture.pem")
				out, err := cmd.CombinedOutput()
				if strings.Contains(string(out), "proxy.fixture.invalid") || strings.Contains(string(out), "/network/fixture.pem") {
					t.Fatal("mise installation exposed private network configuration")
				}
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					return string(out), exit.ExitCode(), nil
				}
				return string(out), 0, err
			}
			err := InstallMise(t.Context(), "", run)
			if tc.failure == "" {
				if err != nil || calls != 2 {
					t.Fatalf("verified install: calls=%d err=%v", calls, err)
				}
			} else if !errors.Is(err, ErrMiseInstallFailed) || !strings.Contains(err.Error(), tc.failure) {
				t.Fatalf("expected %q: %v", tc.failure, err)
			}
			_, markerErr := os.Stat(invoked)
			if tc.badDigest || tc.failedDownload {
				if !os.IsNotExist(markerErr) || calls != 1 {
					t.Fatalf("unverified installer executed: calls=%d marker error=%v", calls, markerErr)
				}
				if got, err := os.ReadFile(target); err != nil || !strings.Contains(string(got), "stale") {
					t.Fatalf("unverified download overwrote existing binary: %v", err)
				}
			} else if markerErr != nil {
				t.Fatalf("verified installer did not run: %v", markerErr)
			}
		})
	}
}
