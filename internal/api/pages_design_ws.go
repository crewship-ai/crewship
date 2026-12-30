package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/design"
	"github.com/gorilla/websocket"
)

// designRun is the only Design engine entry of this package; tests observe it.
var designRun = design.Run

// Close codes. 1008 means only that this socket's authority is no longer
// current; the browser re-admits on it, so a refused update or a protocol
// condition must never use it, or the client loops forever as "denied".
const (
	designCloseRejected    = 4400 // the engine refused the update; resending it cannot succeed
	designCloseRateLimited = 4429 // sync step 1 requests beyond the per-connection bucket
	designCloseStorageFull = 4009 // aggregate storage is full; the browser keeps its local changes
)

var (
	errDesignProtocol    = errors.New("invalid Design protocol message")
	errDesignRateLimited = errors.New("Design sync requests are rate limited")
	// Another person's live connection holds this awareness client ID. The
	// frame is dropped; the connection and its document sync stay open.
	errDesignAwarenessHeld = errors.New("awareness identity held by another actor")
)

// Sync step 1 requests are a token bucket per connection: a burst of
// designSyncBurst, then one per designSyncRefill. A standard client sends one
// on open and occasionally a resync; a flood would spawn one engine process per
// frame while holding the room lock, so it closes the socket instead.
const (
	designSyncBurst  = 5
	designSyncRefill = time.Second
)

func (client *designClient) allowSyncRequest(now time.Time) bool {
	if client.syncChecked.IsZero() {
		client.syncTokens = designSyncBurst
	} else {
		client.syncTokens = min(designSyncBurst, client.syncTokens+now.Sub(client.syncChecked).Seconds()/designSyncRefill.Seconds())
	}
	client.syncChecked = now
	if client.syncTokens < 1 {
		return false
	}
	client.syncTokens--
	return true
}

func designCloseFor(err error) (int, string) {
	err = artifacts.StorageBudgetError(err)
	switch {
	case errors.Is(err, artifacts.ErrStorageQuota):
		return designCloseStorageFull, "Design storage capacity full"
	case errors.Is(err, errDesignAccess), errors.Is(err, artifacts.ErrVersionAuthority), errors.Is(err, sql.ErrNoRows), errors.Is(err, artifacts.ErrDisabled):
		return websocket.ClosePolicyViolation, "Design permissions changed"
	case errors.Is(err, design.ErrInvalid), errors.Is(err, artifacts.ErrVersionInvalid):
		return designCloseRejected, "Design update rejected"
	case errors.Is(err, errDesignProtocol):
		return websocket.CloseProtocolError, "Invalid Design protocol message"
	case errors.Is(err, errDesignRateLimited):
		return designCloseRateLimited, "Design sync rate exceeded"
	default:
		return websocket.CloseInternalServerErr, "Design operation failed; changes are not acknowledged"
	}
}

type designClient struct {
	conn        *websocket.Conn
	out         chan []byte
	actor       string
	displayName string
	canEdit     bool
	canReadLive bool
	awareness   []byte
	// awarenessShared is awareness without live-canvas fields (selection),
	// sent to clients that may read only the shared version.
	awarenessShared []byte
	clientID, clock uint64
	hasID           bool
	retired         bool // replaced by the same actor's newer connection
	syncTokens      float64
	syncChecked     time.Time
}

func (client *designClient) enqueue(frame []byte) error {
	select {
	case client.out <- frame:
		return nil
	default:
		if client.conn != nil {
			_ = client.conn.Close()
		}
		return errors.New("Design client is too slow")
	}
}
func (room *designRoom) broadcast(frame []byte, except *designClient) {
	for client := range room.clients {
		if client != except {
			if len(frame) > 0 && frame[0] == 0 && !client.canEdit && !client.canReadLive {
				continue
			}
			_ = client.enqueue(frame)
		}
	}
}

// broadcastAwareness sends a client's awareness to the room: the full state
// to those who may read the live canvas, the state without live-canvas fields
// to those who may read only the shared version.
func (room *designRoom) broadcastAwareness(from *designClient) {
	for client := range room.clients {
		if client != from {
			_ = client.enqueue(from.awarenessFor(client))
		}
	}
}

// awarenessFor is the awareness frame of c that the recipient may see.
func (c *designClient) awarenessFor(recipient *designClient) []byte {
	if recipient.canEdit || recipient.canReadLive || c.awarenessShared == nil {
		return c.awareness
	}
	return c.awarenessShared
}

// designMaxSelection bounds the selected layer ID in awareness; layer IDs are
// at most 128 characters.
const designMaxSelection = 128

// designMaxSelected bounds how many layer IDs one multi-selection names (#5217).
const designMaxSelected = 200

// The standard JavaScript peers represent protocol integers exactly through 2^53-1.
const designMaxSafeUint uint64 = 1<<53 - 1

func designUint(raw []byte, index *int) (uint64, error) {
	var n uint64
	for shift := uint(0); shift < 56; shift += 7 {
		if *index >= len(raw) {
			return 0, io.ErrUnexpectedEOF
		}
		b := raw[*index]
		*index++
		n |= uint64(b&127) << shift
		if n > designMaxSafeUint {
			return 0, errors.New("protocol integer exceeds JavaScript safe range")
		}
		if b < 128 {
			return n, nil
		}
	}
	return 0, errors.New("invalid protocol integer")
}

// y-protocols sync update message: envelope 0, subtype 2, varuint8array.
func designUpdateFrame(update []byte) []byte {
	out := []byte{0, 2}
	out = designAppendUint(out, uint64(len(update)))
	return append(out, update...)
}
func designAppendUint(raw []byte, n uint64) []byte {
	for n >= 128 {
		raw = append(raw, byte(n)|128)
		n >>= 7
	}
	return append(raw, byte(n))
}
func designBytes(raw []byte, index *int) ([]byte, error) {
	n, e := designUint(raw, index)
	if e != nil || n > uint64(len(raw)-*index) {
		return nil, io.ErrUnexpectedEOF
	}
	b := raw[*index : *index+int(n)]
	*index += int(n)
	return b, nil
}
func designSyncKind(raw []byte) (uint64, uint64, error) {
	i := 0
	t, e := designUint(raw, &i)
	if e != nil {
		return 0, 0, e
	}
	if t != 0 {
		return t, 0, nil
	}
	s, e := designUint(raw, &i)
	if s > 2 {
		return 0, 0, errors.New("unknown sync type")
	}
	return t, s, e
}

// Awareness is the standard y-protocols payload. One connection owns one client
// ID. Names are taken from host authority; arbitrary client names aren't trusted.
func designAwareness(raw []byte, client *designClient, room *designRoom) ([]byte, error) {
	i := 0
	kind, e := designUint(raw, &i)
	if e != nil || kind != 1 {
		return nil, errors.New("invalid awareness frame")
	}
	payload, e := designBytes(raw, &i)
	if e != nil || i != len(raw) {
		return nil, errors.New("invalid awareness length")
	}
	i = 0
	n, e := designUint(payload, &i)
	if e != nil || n != 1 {
		return nil, errors.New("one awareness identity per connection required")
	}
	id, e := designUint(payload, &i)
	if e != nil {
		return nil, e
	}
	clock, e := designUint(payload, &i)
	if e != nil {
		return nil, e
	}
	state, e := designBytes(payload, &i)
	if e != nil || i != len(payload) {
		return nil, errors.New("invalid awareness state")
	}
	if client.hasID && client.clientID != id {
		return nil, errors.New("awareness identity changed")
	}
	// A client ID is bound to the actor holding it. Another actor claiming it
	// is ignored rather than closing anybody, so a reader who learned an
	// editor's ID from presence cannot lock that editor out. The same actor
	// claiming it is a reconnect while the server still holds the old socket:
	// the old connection is retired without announcing the shared ID as gone.
	for c := range room.clients {
		if c == client || !c.hasID || c.clientID != id {
			continue
		}
		if c.actor != client.actor {
			return nil, errDesignAwarenessHeld
		}
		c.hasID, c.retired = false, true
		delete(room.clients, c)
		if c.conn != nil {
			_ = c.conn.Close()
		}
	}
	var value map[string]any
	if string(state) != "null" {
		if json.Unmarshal(state, &value) != nil || value == nil {
			return nil, errors.New("invalid awareness JSON")
		}
		user, _ := value["user"].(map[string]any)
		if user == nil {
			user = map[string]any{}
		}
		user["name"] = client.displayName
		user["id"] = client.actor
		value["user"] = user
		// The selected layers are live-canvas state: only someone who reads the
		// live canvas may send them, as a bounded layer ID, a bounded list of
		// layer IDs (a multi-selection, #5217) or null.
		if selection, ok := value["selection"]; ok {
			if !client.canReadLive || !designValidSelection(selection) {
				delete(value, "selection")
			}
		}
		state, _ = json.Marshal(value)
	}
	client.hasID = true
	client.clientID = id
	client.clock = clock
	client.awareness = designAwarenessFrame(id, clock, state)
	client.awarenessShared = nil
	if value != nil {
		if _, ok := value["selection"]; ok {
			delete(value, "selection")
			shared, _ := json.Marshal(value)
			client.awarenessShared = designAwarenessFrame(id, clock, shared)
		}
	}
	return client.awareness, nil
}

func designValidSelection(selection any) bool {
	validID := func(value any) bool {
		text, ok := value.(string)
		return ok && text != "" && len(text) <= designMaxSelection
	}
	switch value := selection.(type) {
	case nil:
		return true
	case []any:
		if len(value) == 0 || len(value) > designMaxSelected {
			return false
		}
		for _, id := range value {
			if !validID(id) {
				return false
			}
		}
		return true
	default:
		return validID(value)
	}
}

func designAwarenessFrame(id, clock uint64, state []byte) []byte {
	out := designAppendUint(nil, 1)
	out = designAppendUint(out, id)
	out = designAppendUint(out, clock)
	out = designAppendUint(out, uint64(len(state)))
	out = append(out, state...)
	frame := designAppendUint(nil, 1)
	frame = designAppendUint(frame, uint64(len(out)))
	return append(frame, out...)
}
func designAwarenessGone(c *designClient) []byte {
	p := designAppendUint(nil, 1)
	p = designAppendUint(p, c.clientID)
	clock := c.clock
	// y-protocols permits a null removal at the current clock. At the maximum
	// safe clock, use that rule instead of emitting an unrepresentable value.
	if clock < designMaxSafeUint {
		clock++
	}
	p = designAppendUint(p, clock)
	p = designAppendUint(p, 4)
	p = append(p, []byte("null")...)
	out := designAppendUint(nil, 1)
	out = designAppendUint(out, uint64(len(p)))
	return append(out, p...)
}
func (h *PageHandler) DesignWebsocket(w http.ResponseWriter, r *http.Request) {
	if h.refuseOtherDesignSession(w, r) {
		return
	}
	k, r, ok := h.designKey(w, r)
	if !ok {
		return
	}
	// Standard same-origin credentialed websocket. A foreign browser origin never
	// obtains a socket, even when it would send ambient session cookies.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, e := url.Parse(origin)
		if e != nil || !strings.EqualFold(u.Host, r.Host) {
			replyError(w, 403, "same-origin Design websocket required")
			return
		}
	}
	expectedRevision := r.URL.Query().Get("authority_revision")
	room := h.designRoom(k)
	room.mu.Lock()
	var actor, displayName, admittedRevision string
	var initial design.Result
	var initialState []byte
	canEdit := false
	canReadLive := false
	err := h.designTx(r, k, false, func(ctx context.Context, tx *sql.Tx, a string) error {
		actor = a
		var epochErr error
		admittedRevision, epochErr = designAuthorityRevision(ctx, tx, k.WorkspaceID)
		if epochErr != nil {
			return epochErr
		}
		// Browser transport renewal must not replay an old document after a
		// grant changes between its metadata read and websocket admission.
		if expectedRevision != "" && expectedRevision != admittedRevision {
			return errDesignAccess
		}
		if e := tx.QueryRowContext(ctx, `SELECT coalesce(nullif(full_name,''),email,id) FROM users WHERE id=?`, UserFromContext(ctx).ID).Scan(&displayName); e != nil {
			return e
		}
		_, e := h.designAuthority(r, k, true)(ctx, tx)
		canEdit = e == nil
		canReadLive = canEdit
		if !canReadLive {
			canReadLive, e = h.designManagerRead(ctx, tx, k)
			if e != nil {
				return e
			}
		}
		if canReadLive {
			return tx.QueryRowContext(ctx, `SELECT state FROM artifact_design_documents WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&initialState)
		}
		return nil
	})
	// The engine never runs under the database writer fence: the fence is
	// global, and holding it for a Node process stalls every writer. The room
	// lock keeps this state ordered with the room's updates, and every frame is
	// delivered through the fenced send below, so a revocation in between still
	// stops delivery.
	if err == nil && canReadLive {
		initial, err = designRun(r.Context(), design.Request{State: initialState})
	}
	room.mu.Unlock()
	if err != nil {
		designError(w, err)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), designAdmissionKey{}, designAdmission{WorkspaceID: k.WorkspaceID, Revision: admittedRevision}))
	upgrader := websocket.Upgrader{Subprotocols: []string{designProtocol}, CheckOrigin: func(*http.Request) bool { return true }, ReadBufferSize: 8192, WriteBufferSize: 8192}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(4 << 20)
	_ = conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(60 * time.Second)) })
	client := &designClient{conn: conn, out: make(chan []byte, 64), actor: actor, displayName: displayName, canEdit: canEdit, canReadLive: canReadLive}
	room.mu.Lock()
	if canReadLive {
		_ = client.enqueue(initial.Hello)
	}
	room.clients[client] = true
	for c := range room.clients {
		if c != client && len(c.awareness) > 0 {
			if client.enqueue(c.awarenessFor(client)) != nil {
				delete(room.clients, client)
				room.mu.Unlock()
				return
			}
		}
	}
	room.mu.Unlock()
	defer func() {
		room.mu.Lock()
		delete(room.clients, client)
		if client.hasID {
			room.broadcast(designAwarenessGone(client), nil)
		}
		room.mu.Unlock()
	}()
	incoming := make(chan []byte, 16)
	done := make(chan struct{})
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		defer close(done)
		for {
			typ, b, e := conn.ReadMessage()
			if e != nil {
				return
			}
			if typ != websocket.BinaryMessage {
				return
			}
			select {
			case incoming <- b:
			case <-r.Context().Done():
				return
			}
		}
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	closeWith := func(err error) {
		logDesignEngineUnavailable(err)
		code, reason := designCloseFor(err)
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	}
	// Every content delivery is protected by the writer fence too: a committed
	// revocation cannot leave a queued update readable on an old socket.
	send := func(frame []byte) error {
		return h.designTx(r, k, false, func(_ context.Context, _ *sql.Tx, _ string) error {
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			return conn.WriteMessage(websocket.BinaryMessage, frame)
		})
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-done:
			return
		case frame := <-client.out:
			if e := send(frame); e != nil {
				closeWith(e)
				return
			}
		case <-ping.C:
			if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				return
			}
		case <-ticker.C:
			e := h.designTx(r, k, canEdit, func(_ context.Context, _ *sql.Tx, _ string) error { return nil })
			if e != nil {
				closeWith(e)
				return
			}
			if canEdit {
				room.mu.Lock()
				var revision, saved int64
				var updated string
				e = h.db.QueryRowContext(r.Context(), `SELECT revision,saved_revision,updated_at FROM artifact_design_documents WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&revision, &saved, &updated)
				stamp, _ := time.Parse(time.RFC3339Nano, updated)
				if e == nil && revision > saved && time.Since(stamp) > 10*time.Second {
					_, _ = h.designSnapshotLocked(r, k, "Automatic Design checkpoint")
				}
				room.mu.Unlock()
			}
		case frame := <-incoming:
			kind, sub, e := designSyncKind(frame)
			if e != nil {
				closeWith(fmt.Errorf("%w: %v", errDesignProtocol, e))
				return
			}
			room.mu.Lock()
			if client.retired {
				room.mu.Unlock()
				return
			}
			if kind == 1 {
				e = h.designTx(r, k, false, func(_ context.Context, _ *sql.Tx, _ string) error { return nil })
				if e == nil {
					_, e = designAwareness(frame, client, room)
					switch {
					case e == nil:
						room.broadcastAwareness(client)
					case errors.Is(e, errDesignAwarenessHeld):
						e = nil
					default:
						e = fmt.Errorf("%w: %v", errDesignProtocol, e)
					}
				}
			} else if kind == 0 {
				if sub != 0 {
					if !canEdit {
						e = errDesignAccess
					} else {
						var result design.Result
						result, e = h.designApplyLocked(newDesignAdminAuditRequest(r, "write"), k, design.Request{Frame: frame})
						if e == nil {
							room.broadcast(designUpdateFrame(result.Update), client)
							if len(result.Response) > 0 {
								e = client.enqueue(result.Response)
							}
						}
					}
				} else if !client.allowSyncRequest(time.Now()) {
					e = errDesignRateLimited
				} else {
					// Read the state under the fence, run the engine outside it,
					// and deliver through the fenced send (see admission).
					var state []byte
					e = h.designTx(r, k, false, func(ctx context.Context, tx *sql.Tx, _ string) error {
						if canReadLive {
							return tx.QueryRowContext(ctx, `SELECT state FROM artifact_design_documents WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&state)
						}
						var x error
						state, x = designSharedState(ctx, tx, k)
						return x
					})
					var result design.Result
					if e == nil {
						result, e = designRun(r.Context(), design.Request{State: state, Frame: frame})
					}
					if e == nil && len(result.Response) > 0 {
						e = client.enqueue(result.Response)
					}
				}
			} else {
				e = errDesignProtocol
			}
			room.mu.Unlock()
			if e != nil {
				closeWith(e)
				return
			}
		}
	}
}
