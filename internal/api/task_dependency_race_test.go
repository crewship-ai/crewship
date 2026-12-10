package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/ws"
)

// Both unblock paths read the candidates first and update them one by one. The
// triggers commit a change between those two steps: as soon as one sibling is
// unblocked, the other is no longer eligible.
func TestUnblock_RechecksEachTaskWhenWriting(t *testing.T) {
	for _, race := range []struct{ name, then, loser string }{
		{"sibling cancelled", `UPDATE mission_tasks SET status = 'CANCELLED' WHERE status = 'BLOCKED'`, "CANCELLED"},
		{"dependency reopened", `UPDATE mission_tasks SET status = 'IN_PROGRESS' WHERE status = 'COMPLETED'`, "BLOCKED"},
		{"dependency added", `UPDATE mission_tasks SET depends_on = json_insert(depends_on, '$[#]', NEW.id) WHERE status = 'BLOCKED'`, "BLOCKED"},
	} {
		for _, path := range []string{"completion", "restart"} {
			t.Run(race.name+"/"+path, func(t *testing.T) {
				h, _, wsID, _, _, missionID := newMissionHandlerForTasks(t)
				covMRTInsertTask(t, h.db, "dep", missionID, "COMPLETED", "[]")
				covMRTInsertTask(t, h.db, "one", missionID, "BLOCKED", `["dep"]`)
				covMRTInsertTask(t, h.db, "two", missionID, "BLOCKED", `["dep"]`)
				execOrFatal(t, h.db, `CREATE TRIGGER race AFTER UPDATE OF status ON mission_tasks WHEN NEW.status = 'PENDING' BEGIN `+race.then+`; END`)

				hub := ws.NewHub(newTestLogger(), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				go hub.Run(ctx)
				channel := "mission:" + missionID
				observer := hub.AddObserver(channel, "u", 16)
				t.Cleanup(func() { hub.RemoveObserver(channel, observer) })
				h.hub = hub

				req := withWorkspaceUser(httptest.NewRequest("POST", "/", nil), "u", wsID, "OWNER")
				announced := 1
				if path == "completion" {
					h.unblockDependentTasks(req, missionID, "dep")
				} else {
					h.unblockCompletedDeps(req, missionID)
					announced = 0
				}

				got := map[string]int{}
				for _, id := range []string{"one", "two"} {
					got[covMRTTaskStatus(t, h.db, id)]++
				}
				if got["PENDING"] != 1 || got[race.loser] != 1 {
					t.Errorf("statuses = %v, want one PENDING and one %s", got, race.loser)
				}

				hub.BroadcastChannel("mission", missionID, "test.end", nil)
				events := 0
				for {
					select {
					case frame := <-observer.Frames():
						if strings.Contains(string(frame), "test.end") {
							if events != announced {
								t.Errorf("announced %d tasks, want %d", events, announced)
							}
							return
						}
						events++
					case <-time.After(5 * time.Second):
						t.Fatal("no frame from the hub")
					}
				}
			})
		}
	}
}
