package wordcraft

import (
	"context"
	"io"
	"os/exec"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

// Shared by registry compatibility tests and the native CLI harness.
type execEngine struct{ path, sha string }

func (e execEngine) Application() string    { return App }
func (e execEngine) Runtime() string        { return craftengine.RuntimeNative }
func (e execEngine) SHA256() string         { return e.sha }
func (e execEngine) Root(dir string) string { return dir }
func (e execEngine) Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	c := exec.CommandContext(ctx, e.path, args...)
	c.Dir, c.Stdout, c.Stderr = dir, stdout, stderr
	c.Env = []string{"WORDCRAFT_NO_PREFS=1", "HOME=" + dir}
	return c.Run()
}
