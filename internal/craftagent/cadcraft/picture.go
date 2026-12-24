package cadcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

// Picture is the model as a PNG, fitted to the drawing. It is for telling
// drawings apart on a card, so unlike Plot it is not checked for what the
// engine leaves out.
func Picture(ctx context.Context, e craftengine.Engine, dxf []byte) ([]byte, error) {
	stdout, _, err := New(e).run(ctx, e, dxf, []string{"run", "{doc}", "--cmd", `document.bytes {"format":"png"}`})
	if err != nil {
		return nil, plotFailure(ctx, err)
	}
	var out struct {
		Data []byte `json:"data"`
	}
	lines := bytes.Split(bytes.TrimSpace(stdout), []byte("\n"))
	if json.Unmarshal(lines[len(lines)-1], &out) != nil || len(out.Data) == 0 {
		return nil, fmt.Errorf("%w: the engine returned no picture", ErrPlotSource)
	}
	return out.Data, nil
}
