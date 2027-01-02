package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runoutput"
)

func manyLines(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "line %07d %s\n", i, strings.Repeat("x", 86))
	}
	return b.String()
}

func (c retainedChat) lines(t *testing.T, runID string) (n int) {
	t.Helper()
	require.NoError(t, c.s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type='exec.output_chunk'`, runID).Scan(&n))
	return n
}

// An agent that writes hundreds of thousands of lines must not keep its chat,
// nor the runs behind it, until each line is in the journal.
func TestRetainedLargeOutputHoldsNobody(t *testing.T) {
	const count = 300_000
	c := newRetainedChat(t, "CLAUDE_CODE", manyLines(count), 137, orchestrator.RunOutputLimit)
	home := filepath.Dir(c.run.Output.Directory)
	require.NoError(t, runoutput.RecordHostStopConfirmed(home, "actual-exec"))
	behind := seedHostOutputEnded(t, c.s, "zz_behind", "short\n", 1, "exited")
	require.NoError(t, os.Rename(filepath.Dir(behind.Output.Directory), filepath.Join(filepath.Dir(home), behind.ID)))
	c.s.orchestrator.SetHostOutputRoot(filepath.Dir(home))
	behind.Output.Directory = filepath.Join(filepath.Dir(home), behind.ID, "output")
	raw, err := json.Marshal(behind)
	require.NoError(t, err)
	require.NoError(t, c.s.state.Set(t.Context(), "agent_runs", behind.ID, raw))

	require.NoError(t, c.s.flushRetainedOutput(t.Context()))

	replies := c.replies(t)
	require.Len(t, replies, 1, "the chat waits for the history")
	require.Contains(t, failureText(replies[0]), chatbridge.OutputEndMessage(orchestrator.RunOutputLimit))
	require.NoError(t, c.nextTurn(t))
	require.Less(t, c.lines(t, c.run.ID), count)
	// A slow machine may need the whole pass to read the long reply. The next
	// one then starts behind it, however much of the long output is left.
	if c.lines(t, behind.ID) == 0 {
		require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	}
	require.Equal(t, 1, c.lines(t, behind.ID), "the run behind it waits too")
}

// The lines follow in later passes, each once, also when the server dies after
// a batch was recorded and before that was acknowledged.
func TestRetainedLargeOutputReachesTheJournalOnce(t *testing.T) {
	const count = 2_000
	c := newRetainedChat(t, "CLAUDE_CODE", manyLines(count), 137, orchestrator.RunOutputLimit)
	home := filepath.Dir(c.run.Output.Directory)
	require.NoError(t, runoutput.RecordHostStopConfirmed(home, "actual-exec"))
	ack := filepath.Join(home, "replay-ack.json")
	passes := 0
	for more := true; more; passes++ {
		require.Less(t, passes, 20)
		before, ackErr := os.ReadFile(ack) // absent before the first batch
		raw, stateErr := c.s.state.Get(t.Context(), "agent_runs", c.run.ID)
		require.NoError(t, stateErr)
		var run orchestrator.RunState
		require.NoError(t, json.Unmarshal(raw, &run))
		var err error
		more, err = c.s.projectRetainedRun(t.Context(), run, 0)
		require.NoError(t, err)
		if passes == 3 {
			require.NoError(t, ackErr)
			require.NoError(t, os.WriteFile(ack, before, 0600))
		}
		if passes == 1 {
			// The end was settled, and the server died before it noted that.
			require.NoError(t, c.s.state.Set(t.Context(), "agent_runs", c.run.ID, raw))
		}
		require.Len(t, c.replies(t), 1)
	}
	require.Equal(t, 9, passes, "eight batches, one of them twice")
	rows, err := c.s.db.Query(`SELECT json_extract(payload,'$.output') FROM journal_entries WHERE trace_id=? AND entry_type='exec.output_chunk' ORDER BY seq`, c.run.ID)
	require.NoError(t, err)
	defer rows.Close()
	var got strings.Builder
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		got.WriteString(line + "\n")
	}
	require.NoError(t, rows.Err())
	require.Equal(t, manyLines(count), got.String())
	require.Len(t, *c.events, 1)
	var ends int
	var metadata string
	require.NoError(t, c.s.db.QueryRow(`SELECT COUNT(*),MAX(payload) FROM journal_entries WHERE trace_id=? AND entry_type='run.failed'`, c.run.ID).Scan(&ends, &metadata))
	require.Equal(t, 1, ends)
	require.Contains(t, metadata, outputFollowsKey)
}
