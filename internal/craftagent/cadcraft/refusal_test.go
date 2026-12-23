package cadcraft

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

type refusingEngine struct{ registryEngine }

func (refusingEngine) Run(_ context.Context, dir string, _ []string, _ io.Writer, stderr io.Writer) error {
	fmt.Fprintf(stderr, "diagnostic\nerror: cannot open %s or %s/document.dxf in %s (guest %s/document.dxf)\n",
		filepath.Join(dir, "document.dxf"), filepath.ToSlash(dir), dir, craftengine.GuestRoot)
	return errors.New("command refused")
}

func TestEngineRefusalRedactsRunDirectory(t *testing.T) {
	engine := refusingEngine{}
	_, _, err := New(engine).run(t.Context(), engine, nil, nil)
	var refusal *craftagent.Refusal
	if !errors.As(err, &refusal) || refusal.Reason != craftagent.ReasonInvalid {
		t.Fatalf("unexpected refusal: %v", err)
	}
	detail, ok := refusal.Detail.(map[string]string)
	if !ok || detail["engine"] != "cannot open document.dxf or document.dxf in [workdir] (guest document.dxf)" {
		t.Fatalf("unexpected engine message: %v", refusal.Detail)
	}
}

type endingEngine struct {
	registryEngine
	err error
}

func (e endingEngine) Run(context.Context, string, []string, io.Writer, io.Writer) error {
	return e.err
}

// How the run ended is for the host; the text an agent can get does not say it.
func TestEngineFailureKeepsItsCause(t *testing.T) {
	cause := fmt.Errorf("%w: /private/path", craftengine.ErrRefused)
	engine := endingEngine{err: cause}
	_, _, err := New(engine).run(t.Context(), engine, nil, nil)
	var refusal *craftagent.Refusal
	if !errors.As(err, &refusal) || refusal.Reason != craftagent.ReasonEngine || !errors.Is(err, craftengine.ErrRefused) || err.Error() != refusal.Error() {
		t.Fatalf("%v", err)
	}
}
