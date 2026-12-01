package api

import (
	"testing"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
)

// The task review scenario adopts only the mission the seed creates. A rename
// on either side would leave the scenario without its board.
func TestDemoTaskReviewMatchesTheSeededBoard(t *testing.T) {
	for _, c := range []struct{ server, seed string }{
		{demoBoardMission, seeddata.BoardMission},
		{demoBoardMarker, seeddata.BoardDescription},
		{demoBoardReview, seeddata.BoardReview},
		{demoBoardPublish, seeddata.BoardPublish},
	} {
		if c.server != c.seed {
			t.Errorf("server expects %q, seed creates %q", c.server, c.seed)
		}
	}
}
