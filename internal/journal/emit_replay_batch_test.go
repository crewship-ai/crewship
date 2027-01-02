package journal

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEmitReplayBatchRecordsEachEntryOnce(t *testing.T) {
	db := openTestDB(t)
	w := NewWriter(db, quietLogger(), WriterOptions{})
	t.Cleanup(func() { _ = w.Close() })
	batch := make([]Entry, 5)
	for i := range batch {
		batch[i] = replayEntryFixture()
		batch[i].ID, batch[i].SpanID = fmt.Sprintf("line-%d", i), fmt.Sprintf("line-%d", i)
	}
	count := func() (n int) {
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE id LIKE 'line-%'`).Scan(&n))
		return n
	}
	require.NoError(t, w.EmitReplayBatchSync(t.Context(), batch[:3]))
	require.Equal(t, 3, count())
	require.NoError(t, w.EmitReplayBatchSync(t.Context(), batch), "an overlap is checked entry by entry")
	require.Equal(t, 5, count())
	batch[4].Summary = "changed"
	require.True(t, errors.Is(w.EmitReplayBatchSync(t.Context(), batch), ErrReplayConflict))
	require.Equal(t, 5, count())
}
