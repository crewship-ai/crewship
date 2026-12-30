// Package emptycrew lets a stand-in for a container runtime answer a restore the
// way a crew without files does. What the scripts do is tested in a shell.
package emptycrew

import (
	"bytes"
	"context"
	"io"
	"regexp"
)

// Crew is embedded in the stand-in.
type Crew struct{}

// ExecWithInput says that every path asked about is missing, and that nothing
// was taken while files were put in place.
func (Crew) ExecWithInput(_ context.Context, _, _ string, _ []string, content io.Reader) (int, []byte, error) {
	names, err := io.ReadAll(content)
	if err != nil {
		return 0, nil, err
	}
	if n := bytes.Count(names, []byte{0}); n > 0 {
		return 0, bytes.Repeat([]byte("-"), n), nil
	}
	return 0, []byte{0}, nil
}

// Dest is where files written to dst end up: a restore prepares them in a
// folder inside.
func Dest(dst string) string { return stage.ReplaceAllString(dst, "") }

var stage = regexp.MustCompile(`/\.crewship-restore-[0-9a-f]{32}/files$`)
