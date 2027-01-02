package ws

import (
	"context"
	"encoding/json"
	"time"
)

// run_state: the server's answer to every authorized resume (chat recovery,
// PRD 6.0 O2 and O5).
//
// Resume used to say nothing when no run was in flight, so a client could not
// tell "nothing happened" from "the run finished between your history read and
// this subscribe". That gap lost replies: the history GET read the transcript
// before the reply was persisted, the run then completed and ended its replay
// buffer, and the resume that followed found nothing to replay. Now every
// authorized resume is answered with exactly one run_state frame naming the
// chat's run status and its transcript revision. A client that rendered an
// older revision reloads history; a client that is current does nothing.

// RunStateProvider computes the run_state payload for a chat. active reports
// whether this hub has a run in flight on the chat's session channel. The
// returned value must marshal to JSON; it is sent as the frame's payload
// verbatim. Implementations must not block for long: they run on a goroutine
// per resume, bounded by runStateTimeout.
type RunStateProvider interface {
	ChatRunState(ctx context.Context, chatID string, active bool) (any, error)
}

// runStateTimeout bounds one provider call. A slow transcript read must not
// hold a goroutine per resume indefinitely; a client that hears nothing keeps
// its previous behaviour (no extra reload).
const runStateTimeout = 5 * time.Second

// SetRunStateProvider installs the provider. Without one the frame still goes
// out, carrying only the live in-flight status.
func (h *Hub) SetRunStateProvider(p RunStateProvider) {
	h.baseCtxMu.Lock()
	h.runState = p
	h.baseCtxMu.Unlock()
}

func (h *Hub) runStateProvider() RunStateProvider {
	h.baseCtxMu.RLock()
	defer h.baseCtxMu.RUnlock()
	return h.runState
}

// SessionRunActive reports whether a run is in flight on chatID's session
// channel on this hub.
func (h *Hub) SessionRunActive(chatID string) bool {
	if h == nil || chatID == "" {
		return false
	}
	return h.streams.active("session:" + chatID)
}

// active reports whether channel has a run in flight.
func (s *sessionStreams) active(channel string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.streams[channel]
	return st != nil && st.activeRuns > 0
}

// EnvironmentWait is the notice of a saved message that runs once its crew's
// environment is built. The notice itself is streamed when the message is
// sent, and is in neither the transcript nor, once the send has returned, the
// replay. A page that opens the chat afterwards (a new chat opens only when its
// first message is saved) hears of the wait from run_state.
type EnvironmentWait struct {
	CrewID   string `json:"crew_id"`
	CrewSlug string `json:"crew_slug,omitempty"`
	Status   string `json:"status,omitempty"`
	Content  string `json:"content"`
}

// withEnvironmentWait adds the person's own waiting message to a run_state
// payload. Nobody else's page is told: only its author can withdraw it.
func (c *Client) withEnvironmentWait(chatID string, payload any) any {
	if c.hub.environmentWaits == nil {
		return payload
	}
	wait, ok := c.hub.environmentWaits(c.userID, chatID)
	if !ok || c.hub.SessionRunActive(chatID) {
		return payload // a run that is going on speaks for itself
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return payload
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return payload
	}
	if fields["environment_wait"], err = json.Marshal(wait); err != nil {
		return payload
	}
	return fields
}

// sendRunState answers an authorized resume with the chat's run state. It runs
// after the replay frames were queued, so a client always has the replayed
// stream before it hears the state that describes it.
func (c *Client) sendRunState(chatID string) {
	channel := "session:" + chatID
	provider := c.hub.runStateProvider()
	if provider == nil {
		status := "idle"
		if c.hub.SessionRunActive(chatID) {
			status = "running"
		}
		c.writeRunState(channel, c.withEnvironmentWait(chatID, map[string]any{"session_id": chatID, "status": status}))
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(c.ctx, runStateTimeout)
		defer cancel()
		payload, err := provider.ChatRunState(ctx, chatID, c.hub.SessionRunActive(chatID))
		if err != nil {
			if c.ctx.Err() == nil {
				c.hub.logger.Warn("chat run state unavailable", "user_id", c.userID, "channel", channel, "error", err)
			}
			return
		}
		c.writeRunState(channel, c.withEnvironmentWait(chatID, payload))
	}()
}

func (c *Client) writeRunState(channel string, payload any) {
	data, err := json.Marshal(ServerMessage{Type: "run_state", Channel: channel, Payload: payload})
	if err != nil {
		return
	}
	c.safeSend(data)
}

// AnnounceRun tells everybody who has the chat open the id of the run that is
// going on. run_begin comes before the run has one, and without it an open page
// cannot tell a run that works from one that never started. The caller is the
// run itself, after it was recorded, so the frame always precedes its end. It
// carries no revision: nothing in the transcript changed, and a page must not
// reload for it.
func (h *Hub) AnnounceRun(chatID, runID string) {
	if runID == "" || !h.SessionRunActive(chatID) {
		return
	}
	channel := "session:" + chatID
	data, err := json.Marshal(ServerMessage{Type: "run_state", Channel: channel,
		Payload: map[string]any{"session_id": chatID, "status": "running", "run_id": runID}})
	if err == nil {
		h.dispatch(channel, data, nil)
	}
}

// PublishRunState tells everybody who has the chat open its current state.
func (h *Hub) PublishRunState(chatID string) { h.publishRunState(chatID, nil) }

func (h *Hub) publishRunState(chatID string, origin *Client) {
	provider := h.runStateProvider()
	if provider == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), runStateTimeout)
		defer cancel()
		payload, err := provider.ChatRunState(ctx, chatID, false)
		if err != nil {
			h.logger.Warn("chat run state unavailable after a stop", "chat_id", chatID, "error", err)
			return
		}
		if h.SessionRunActive(chatID) {
			return // the next run has begun and speaks for itself
		}
		channel := "session:" + chatID
		data, err := json.Marshal(ServerMessage{Type: "run_state", Channel: channel, Payload: payload})
		if err != nil {
			return
		}
		if origin != nil {
			origin.safeSend(data)
		}
		h.dispatch(channel, data, func(c *Client) bool { return c != origin })
	}()
}
