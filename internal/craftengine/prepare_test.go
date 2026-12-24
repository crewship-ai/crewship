package craftengine

import (
	"context"
	"io"
	"testing"
)

type countingEngine struct {
	runtime  string
	prepared int
}

func (c *countingEngine) Application() string { return "wordcraft" }
func (c *countingEngine) Runtime() string     { return c.runtime }
func (c *countingEngine) SHA256() string      { return "" }
func (c *countingEngine) Root(dir string) string {
	return dir
}
func (c *countingEngine) Run(context.Context, string, []string, io.Writer, io.Writer) error {
	return nil
}
func (c *countingEngine) Prepare(context.Context) error {
	c.prepared++
	return nil
}

// Prepare warms the engine Run would use: the worker while it is available,
// the in-process engine once the worker is out.
func TestFallbackPreparesTheEngineRunUses(t *testing.T) {
	primary, secondary := &countingEngine{runtime: "worker"}, &countingEngine{runtime: RuntimeWASM}
	f, err := NewFallback(primary, secondary, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Prepare(context.Background())
	if primary.prepared != 1 || secondary.prepared != 0 {
		t.Fatalf("worker available: primary %d, secondary %d", primary.prepared, secondary.prepared)
	}
	d, err := NewDegraded(secondary, "no worker", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Prepare(context.Background())
	if secondary.prepared != 1 {
		t.Fatalf("degraded: secondary %d", secondary.prepared)
	}
}
