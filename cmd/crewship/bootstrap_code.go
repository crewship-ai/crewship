package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/crewship-ai/crewship/internal/database"
)

const setupTokenUsage = "Read the first-admin code from a private file (default for loopback servers: bootstrap-token in the installation data directory)"

var setupCodePattern = regexp.MustCompile("^[a-f0-9]{64}$")

func parseBootstrapCode(raw []byte) (string, error) {
	code := strings.TrimSpace(string(raw))
	if !setupCodePattern.MatchString(code) {
		return "", errors.New("expected a 64-character setup code from the server's bootstrap-token file")
	}
	return code, nil
}

// An explicit file is required for unattended setup of a remote server.
// A missing local file is normal when seeding an initialized installation.
func bootstrapCodeForServer(server, path string) (string, error) {
	automatic := path == ""
	if automatic {
		switch serverHost(server) {
		case "localhost", "127.0.0.1", "::1":
		default:
			return "", nil
		}
		if dir := strings.TrimSpace(os.Getenv("CREWSHIP_DATA_DIR")); dir != "" && !filepath.IsAbs(dir) {
			return "", errors.New("automatic setup requires an absolute CREWSHIP_DATA_DIR")
		}
		root, err := database.ResolveDataDirRoot("")
		if err != nil {
			return "", err
		}
		path = filepath.Join(root, "bootstrap-token")
	}
	info, err := os.Lstat(path)
	if automatic && errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("locate setup code: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("setup code requires a private regular file (mode 0600)")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open setup code: %w", err)
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || current.Mode().Perm()&0o077 != 0 {
		return "", errors.New("setup code file changed while opening it")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 67))
	if err != nil || len(raw) > 66 {
		return "", errors.New("cannot read a single setup code from the file")
	}
	return parseBootstrapCode(raw)
}

// setupCodeRefused explains a server that did not accept the first-admin code.
// It names where the code is, never the code.
func setupCodeRefused(sent bool) string {
	what := "the one-time setup code is missing"
	if sent {
		what = "the one-time setup code is not the server's current one"
	}
	return what + `. The server keeps it in the file bootstrap-token in its data directory, readable only by its own account. ` +
		`For a DEB or RPM install, run this command on the server with sudo and add --setup-token-file /var/lib/crewship/bootstrap-token`
}
