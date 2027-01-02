package conversation

import (
	"math/rand"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Each delta used to copy the whole reply so far. At 64 MB of short lines that
// kept the chat busy for hours.
func TestPartAccumulatorCostGrowsWithTheReplyOnly(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	a := NewPartAccumulator()
	for range 20_000 {
		a.Add("text", line, nil)
	}
	parts := a.Parts()
	runtime.ReadMemStats(&after)
	require.Len(t, parts, 1)
	require.Len(t, parts[0].Content, 2_000_000)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(50_000_000))

	a.Add("text", "tail", nil)
	require.Len(t, a.Parts()[0].Content, 2_000_004, "text after a look at the parts is kept")
	a.Add("tool_call", "ls", nil)
	a.Add("text", "next", nil)
	require.Equal(t, "next", a.Parts()[2].Content)
}

// copyingParts is the earlier way of joining deltas.
type copyingParts struct {
	parts    []Part
	openType string
}

func (c *copyingParts) add(kind, content string) {
	streamed := kind == "text" || kind == "thinking"
	if streamed && c.openType == kind {
		c.parts[len(c.parts)-1].Content += content
		return
	}
	if kind == "status" {
		return
	}
	c.parts, c.openType = append(c.parts, Part{Type: kind, Content: content}), ""
	if streamed {
		c.openType = kind
	}
}

func TestPartAccumulatorKeepsEveryByte(t *testing.T) {
	kinds := []string{"text", "text", "text", "thinking", "tool_call", "tool_result", "image", "status"}
	whole := "příliš žluťoučký 🐎\n\x00 kůň"
	for seed := range int64(300) {
		r := rand.New(rand.NewSource(seed))
		a, old := NewPartAccumulator(), &copyingParts{}
		for range 200 {
			from := r.Intn(len(whole)) // cuts characters apart as well
			kind, content := kinds[r.Intn(len(kinds))], whole[from:from+r.Intn(len(whole)-from+1)]
			a.Add(kind, content, nil)
			old.add(kind, content)
			if r.Intn(10) == 0 {
				require.Equal(t, old.parts, a.Parts(), "seed %d, in between", seed)
			}
		}
		require.Equal(t, old.parts, a.Parts(), "seed %d", seed)
	}
}

// An accumulator made without its constructor has no open part either, so it
// must not empty the first tool event.
func TestPartAccumulatorZeroValueKeepsTheFirstToolEvent(t *testing.T) {
	for _, kind := range []string{"tool_call", "tool_result", "image", "text"} {
		var a PartAccumulator
		a.Add(kind, "first", nil)
		if got := a.Parts(); len(got) != 1 || got[0].Content != "first" {
			t.Errorf("%s: %+v", kind, got)
		}
	}
}
