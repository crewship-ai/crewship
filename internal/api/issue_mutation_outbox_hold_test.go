package api

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/quiesce"
)

// A mention made while queued work is on hold starts nobody, keeps all its
// attempts and is delivered once after the resume.
func TestIssueOutboxKeepsAMentionWhileTheQueueIsHeld(t *testing.T) {
	f := setupMentionFixture(t)
	dispatch := &loseMentionAck{delegate: f.assign}
	f.issues.SetMentionDispatcher(dispatch)
	previous := quiesce.DefaultHolds().List()
	quiesce.DefaultHolds().Replace([]quiesce.Hold{{Key: quiesce.HoldQueue, Reason: "test"}})
	t.Cleanup(func() { quiesce.DefaultHolds().Replace(previous) })

	rr := httptest.NewRecorder()
	f.issues.CreateComment(rr, outboxCommentRequest(f, "held", mentionToken("lead", f.target)+" review this"))
	require.Equal(t, 201, rr.Code, rr.Body.String())
	_ = f.issues.DrainIssueMutationOutbox(t.Context(), 50)
	require.Zero(t, dispatch.calls.Load(), "a mention started an agent under the hold")
	require.Zero(t, f.assignments(t))
	var state string
	var attempts int
	require.NoError(t, f.db.QueryRow(`SELECT state,attempts FROM issue_mutation_outbox WHERE kind='mention'`).Scan(&state, &attempts))
	require.Equal(t, "pending", state)
	require.Zero(t, attempts)
	require.NoError(t, f.db.QueryRow(`SELECT count(*) FROM issue_mutation_outbox WHERE kind='journal' AND state='pending' AND attempts=0`).Scan(&attempts))
	require.Zero(t, attempts, "the hold stopped the history of the issue")

	quiesce.DefaultHolds().Replace(previous)
	_ = f.issues.DrainIssueMutationOutbox(t.Context(), 50)
	f.assign.WaitDispatches()
	_ = f.issues.DrainIssueMutationOutbox(t.Context(), 50)
	require.EqualValues(t, 1, dispatch.calls.Load())
	require.Equal(t, 1, f.assignments(t))
}
