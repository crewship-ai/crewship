//go:build linux && mooring_rust_integration

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/testutil"
	protocol "github.com/crewship-ai/crewship/mooring/protocol/generated/go"
	"golang.org/x/net/websocket"
)

// Actual HTTP RequireAuth (real signed access token/session rows), two canonical
// human subjects, native process, FULL SQL, one-use joins and gated WS snapshot.
// Uses actual pinned SDK emissions and native transport; the assertions below
// distinguish original public receipts and per-atomic SQL-backed peer cuts.
func TestMooringHTTPActualSDKWholeGroupSavedAndPeer(t *testing.T) {
	runMooringHTTPActualSDK(t, false)
}
func TestMooringHTTPActualSDKUnobservedPeerDeletePreservesOriginal(t *testing.T) {
	runMooringHTTPActualSDK(t, true)
}

// #5019. The native lease is anchored at the renewal REQUEST, the SQL gate at the
// host's REPLY, so a renewal delayed past 5s leaves the row renewed while the
// child has closed that recipient for good: it stops asking, and holds Saved
// frames for a new gate. Both recipients here stay quiet, so nothing but the
// host can ask for that gate. Same receive loop and assertions as the whole-group
// test; only the renewal timing differs.
func TestMooringHTTPActualLateRenewalReopensQuietRecipients(t *testing.T) {
	runMooringHTTPActualSDK(t, false, "late-renewal")
}

// Keep the actual SQL authority, signed HTTP requests, native controls, both
// sockets and SDK replay. Only the host's monotonic clock is advanced explicitly.
func TestMooringHTTPActualSavedShortGate(t *testing.T) {
	runMooringHTTPActualSDK(t, false, "short-saved")
}

type mooringSavedClock struct {
	boot string
	now  atomic.Int64
}

func (c *mooringSavedClock) Now() (string, time.Duration, error) {
	return c.boot, time.Duration(c.now.Load()), nil
}

// Keep just the fixed check name from logAdmissionDenial. Never copy the
// admission reference, a wire message, credential, or callback error.
type mooringGateDiagnostics struct {
	slog.Handler
	first   atomic.Pointer[string]
	onShort atomic.Pointer[func()]
}

func (h *mooringGateDiagnostics) Enabled(context.Context, slog.Level) bool { return true }
func (h *mooringGateDiagnostics) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "mooring admission denied" {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key != "failed_check" {
				return true
			}
			check := a.Value.String()
			h.first.CompareAndSwap(nil, &check)
			if check == "send_gate_horizon" {
				if f := h.onShort.Swap(nil); f != nil {
					(*f)()
				}
			}
			return false
		})
	}
	return nil
}

// Install before either Open, using the same publication barrier as late renewal.
// All host grants start at the same tick. Drain any in-flight renewal before
// advancing into the last 249 ms, then let the first pre-write refusal advance
// to expiry. Never block management behind the resulting Leave/Open.
func (clock *mooringSavedClock) arm(d *collaborationHTTPDocument, h *mooringGateDiagnostics) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var renew sync.Mutex
	delivery, output := d.pump.handlers.DeliveryControl, d.pump.handlers.OutputControl
	d.pump.handlers.DeliveryControl = func(ctx context.Context, token mooring.SessionControl, q protocol.DeliveryRenew) error {
		renew.Lock()
		defer renew.Unlock()
		return delivery(ctx, token, q)
	}
	var injected atomic.Bool
	d.pump.handlers.OutputControl = func(ctx context.Context, token mooring.SessionControl, q protocol.SessionParticipantOutput) error {
		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(q.Message, &header) == nil && header.Type == "document_update" && injected.CompareAndSwap(false, true) {
			renew.Lock()
			release := sync.OnceFunc(renew.Unlock)
			defer release()
			const remaining = 249 * time.Millisecond
			clock.now.Add(int64(mooringActualNativeLease - remaining))
			expired := func() { clock.now.Add(int64(remaining)); release() }
			h.onShort.Store(&expired)
		}
		return output(ctx, token, q)
	}
	_ = d.cell.runtime.Err()
}

// #5019. A rotation can overtake a Pending still queued for the old gate, so its
// receipt arrives on the new gate while the Pending's token is held. That one
// output must not read as a reused ID, which would end the session for everyone.
func TestMooringHTTPActualRotationKeepsQueuedPendingAndItsReceipt(t *testing.T) {
	runMooringHTTPActualSDK(t, false, "late-renewal-queued-pending")
}

// #5019. A recipient can disconnect after its reopen was sent and before Joined
// was captured. Only that recipient goes away: the Open cannot be taken back, but
// the other collaborator keeps the session and receives everything.
func TestMooringHTTPActualDisconnectDuringReopenKeepsOtherRecipients(t *testing.T) {
	runMooringHTTPActualSDK(t, false, "late-renewal-disconnect")
}

// mooringActualNativeLease is session_control::DELIVERY_LEASE_MS.
const mooringActualNativeLease = 5 * time.Second

// mooringActualFrameDeadline bounds one quiet read. A recipient whose native lease
// was lost is reopened only once its SQL gate lapses, up to one lease after that
// gate's last renewal, plus one watch tick. The rest is scheduling margin for a
// loaded runner; this is a limit on delivery, not an allowance for losing a frame.
const mooringActualFrameDeadline = mooringActualNativeLease + collaborationGateWatchInterval + 9*time.Second

// mooringLateRenewal holds the serial renewal path and the commit until every
// native lease has certainly lapsed, as the slow writer did in run 42147570666.
type mooringLateRenewal struct {
	armed   atomic.Bool
	release chan struct{}
	// Only with queued Pending: commit after both rotations, and hold the first
	// Pending until both commits have returned and their receipts have left.
	rotated, committed chan struct{}
	commits            atomic.Int32
}

// mooringActualReceiptSettle lets the child's receipts reach the host reader. A
// slow runner can only make the queued-Pending test pass without the overlap.
const mooringActualReceiptSettle = 500 * time.Millisecond

func (l *mooringLateRenewal) wait(ctx context.Context) {
	if !l.armed.Load() {
		return
	}
	select {
	case <-l.release:
	case <-ctx.Done():
	}
}

// arm returns once the leases can no longer be live. Any renewal the child sent
// before arming was anchored no later than now, and every later one is held. The
// direct row update stands in for a renewal that reached SQL on time and came
// back to the child too late, which is the only window that leaves no trigger:
// a held renewal that finds the row already expired rotates the gate by itself.
func (l *mooringLateRenewal) arm(t *testing.T, db *sql.DB) func() {
	t.Helper()
	l.armed.Store(true)
	armedAt := time.Now()
	return func() {
		t.Helper()
		time.Sleep(time.Until(armedAt.Add(mooringActualNativeLease + 250*time.Millisecond)))
		mustExec(t, db, `UPDATE mooring_delivery_gates SET expires_ns=expires_ns+?`, int64(2*time.Second))
		close(l.release)
	}
}

func runMooringHTTPActualSDK(t *testing.T, peerDelete bool, grantChange ...string) {
	shortSaved := len(grantChange) != 0 && grantChange[0] == "short-saved"
	lateRenewal := len(grantChange) != 0 && strings.HasPrefix(grantChange[0], "late-renewal")
	queuedPending := lateRenewal && grantChange[0] == "late-renewal-queued-pending"
	disconnectDuringReopen := lateRenewal && grantChange[0] == "late-renewal-disconnect"
	if lateRenewal || shortSaved {
		grantChange = nil
	}
	started := time.Now()
	phase := func(name string) { t.Logf("phase %s elapsed=%s", name, time.Since(started)) }
	copy := testutil.MigratedDB(t)
	path := copy.Path()
	if e := copy.Close(); e != nil {
		t.Fatal(e)
	}
	full, e := database.Open("file:" + path)
	if e != nil {
		t.Fatal(e)
	}
	defer full.Close()
	rig := pagesTransferSetupWithDB(t, full)
	lateTicket := len(grantChange) != 0 && grantChange[0] == "late-ticket"
	if lateTicket {
		mustExec(t, rig.db, `INSERT INTO users(id,email,full_name) VALUES('late-ticket-unrelated','late-ticket-unrelated@example.invalid','Unrelated fixture')`)
		mustExec(t, rig.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('late-ticket-unrelated-member',?,'late-ticket-unrelated','MEMBER')`, rig.wsID)
	}

	rig.seedPage(t, "http-native-page", "http-native-page", "Native", rig.adminID, "")
	if len(grantChange) == 0 {
		mustExec(t, rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('http-native-page','user',?,'write',?)`, rig.userID, rig.adminID)
	}
	v, e := auth.NewJWTValidator("http-native-actual-fixture-signing-32characters")
	if e != nil {
		t.Fatal(e)
	}
	sessionsDB := sessions.NewDBStore(rig.db)
	tokens := map[string]string{}
	sessionIDs := map[string]string{}
	for _, user := range []string{rig.adminID, rig.userID} {
		s, e := sessionsDB.Create(t.Context(), user, "", "", time.Hour)
		if e != nil {
			t.Fatal(e)
		}
		sessionIDs[user] = s.ID
		tokens[user], e = v.IssueAccessToken(user, s.ID, "", "")
		if e != nil {
			t.Fatal(e)
		}
	}
	r := &Router{db: rig.db, pages: NewPageHandler(rig.db, nil, newTestLogger()), logger: newTestLogger(), mux: newRouteMux(), authMw: NewAuthMiddleware(v, sessionsDB, rig.db, newTestLogger()), mooringHTTPConfig: MooringHTTPConfig{Enabled: true, Binary: os.Getenv("MOORING_SESSION_BINARY"), BinarySHA256: os.Getenv("MOORING_SESSION_BINARY_SHA256"), DeliveryTTL: 5 * time.Second, SDKPrefix: mooringActualSDKPrefix(t), EditorBundle: func(req *http.Request) (string, string) {
		if u := UserFromContext(req.Context()); u != nil && u.ID == rig.adminID {
			return strings.Repeat("c", 64), "https://editor.invalid/exact-release/index.html"
		}
		return "partial-metadata-must-not-appear", ""
	}}}
	if len(grantChange) != 0 {
		r.registerPageRoutes()
	}
	diagnostics := &mooringGateDiagnostics{Handler: slog.DiscardHandler}
	if lateRenewal || shortSaved {
		r.pages.logger = slog.New(diagnostics)
		defer func() {
			if check := diagnostics.first.Load(); check != nil {
				t.Logf("failed_check=%s", *check)
			}
		}()
	}
	r.registerMooringRoutes()
	if r.mooringHTTP == nil {
		t.Fatal("actual controller missing pinned runtime")
	}
	var controlled mooringSavedClock
	if shortSaved {
		boot, now, err := r.mooringHTTP.clock.Now()
		if err != nil {
			t.Fatal("host clock unavailable")
		}
		controlled.boot = boot
		controlled.now.Store(int64(now))
		r.mooringHTTP.clock = &controlled
		r.mooringHTTP.owners = mooring.NewOwnerStore(rig.db, true, &controlled, time.Minute)
	}
	defer r.mooringHTTP.Close()
	server := httptest.NewServer(r.mux)
	defer server.Close()
	defer func() {
		testutil.SnapshotActualFailure(t, full.DB, filepath.Join(filepath.Dir(path), "before-close.sqlite"))
	}()
	setGrant := func(level string) error {
		subject := rig.userID
		if level == "unrelated-read" {
			subject = "late-ticket-unrelated"
			level = "read"
		}
		method, body, query := "PUT", "", ""
		if level == "" {
			method = "DELETE"
			query = "&subject_type=user&subject=" + rig.userID + "&level=write"
		} else {
			raw, _ := json.Marshal(map[string]string{"subject_type": "user", "subject": subject, "level": level})
			body = string(raw)
		}
		req, _ := http.NewRequest(method, server.URL+"/api/v1/pages/http-native-page/grants?workspace_id="+rig.wsID+query, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokens[rig.adminID])
		resp, err := server.Client().Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("ordinary grant API %s %s: HTTP%d %s", method, level, resp.StatusCode, raw)
		}
		return nil
	}
	grant := func(level string) {
		t.Helper()
		if err := setGrant(level); err != nil {
			t.Fatal(err)
		}
	}

	if len(grantChange) != 0 {
		grant("write")
		if grantChange[0] == "bounded-reader" {
			// Establish independent READ before writer admission and its positive Saved baseline.
			grant("read")
		}
	}
	cp, e := os.ReadFile(os.Getenv("MOORING_SESSION_CHECKPOINT"))
	if e != nil || fmt.Sprintf("%x", sha256.Sum256(cp)) != mooringActualFixtureSHA(t, "MOORING_SESSION_CHECKPOINT_SHA256") {
		t.Fatal("checkpoint pin unavailable", e)
	}
	type opening struct {
		Session     string            `json:"session_id"`
		Participant string            `json:"participant_ref"`
		Ticket      string            `json:"ticket"`
		Ref         string            `json:"connection_ref"`
		Origin      string            `json:"origin"`
		Revision    string            `json:"checkpoint_revision"`
		WSPath      string            `json:"websocket_path"`
		Versions    protocol.Versions `json:"versions"`
		SDKPrefix   string            `json:"sdk_prefix"`
		Editor      *struct {
			URL    string `json:"url"`
			Digest string `json:"bundle_digest"`
		} `json:"editor"`
	}
	start := func(user string, initial bool, reader ...bool) opening {
		t.Helper()
		body := map[string]any{"write": len(reader) == 0}
		if initial {
			body["checkpoint_base64"] = base64.StdEncoding.EncodeToString(cp)
		}
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", server.URL+"/api/v1/pages/http-native-page/mooring/session?workspace_id="+rig.wsID, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+tokens[user])
		resp, e := server.Client().Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("start %s HTTP%d %s", user, resp.StatusCode, data)
		}
		var result opening
		if json.Unmarshal(data, &result) != nil || result.Ref == "" || result.Revision == "" || result.SDKPrefix != r.mooringHTTPConfig.SDKPrefix {
			t.Fatal("missing bootstrap metadata")
		}
		return result
	}
	first, second := start(rig.adminID, true), start(rig.userID, false)
	phase("bootstrap")
	if first.Editor == nil || first.Editor.Digest != strings.Repeat("c", 64) || first.Editor.URL != "https://editor.invalid/exact-release/index.html" || second.Editor != nil {
		t.Fatal("trusted editor metadata missing or partial callback reflected")
	}
	if first.Session != second.Session || first.Origin == second.Origin || first.Participant == second.Participant {
		t.Fatal("connections not independently bound")
	}
	// The complete baseline comes from the actual activated native inventory,
	// never a caller list or the assigned numeric writer label.
	key := mooring.SessionKey{WorkspaceID: rig.wsID, ArtifactID: "http-native-page", ApplicationID: "wordcraft"}
	r.mooringHTTP.mu.Lock()
	document := r.mooringHTTP.docs[key]
	r.mooringHTTP.mu.Unlock()
	if document == nil || document.activation.RequireHumanNativePrepare() != nil {
		t.Fatal("actual human capability not activated")
	}
	if shortSaved {
		controlled.arm(document, diagnostics)
	}
	late := &mooringLateRenewal{release: make(chan struct{})}
	var disconnectPeer atomic.Pointer[func()]
	peerClosed := make(chan struct{})
	if lateRenewal {
		// Same barrier as the late-ticket fixture below: installed before any Open.
		document.mu.Lock()
		originalDelivery, originalSubmit := document.pump.handlers.DeliveryControl, document.pump.handlers.Submit
		document.pump.handlers.DeliveryControl = func(ctx context.Context, token mooring.SessionControl, q protocol.DeliveryRenew) error {
			late.wait(ctx)
			return originalDelivery(ctx, token, q)
		}
		document.pump.handlers.Submit = func(ctx context.Context, q protocol.SessionSubmitBatch) (protocol.SessionCommitResult, error) {
			late.wait(ctx)
			if disconnectDuringReopen {
				defer late.commits.Add(1)
			}
			if !queuedPending {
				return originalSubmit(ctx, q)
			}
			select {
			case <-late.rotated:
			case <-ctx.Done():
			}
			result, err := originalSubmit(ctx, q)
			if late.commits.Add(1) == 2 {
				close(late.committed)
			}
			return result, err
		}
		if disconnectDuringReopen {
			originalTicket := document.pump.handlers.TicketControl
			document.pump.handlers.TicketControl = func(ctx context.Context, token mooring.SessionControl, q protocol.TicketValidationRequest) error {
				document.mu.Lock()
				peer := document.connections[second.Ref]
				document.mu.Unlock()
				if peer != nil {
					peer.mu.Lock()
					reopening := peer.transition != nil && peer.ticket == q.Ticket
					peer.mu.Unlock()
					if disconnect := disconnectPeer.Load(); reopening && disconnect != nil && disconnectPeer.CompareAndSwap(disconnect, nil) {
						// The physical Open is out and no ticket has been answered. Both
						// groups finish first: a sealed group whose author has left ends
						// the session on its own path, which is not what this test proves.
						for start := time.Now(); late.commits.Load() < 2 && time.Since(start) < mooringActualNativeLease; {
							time.Sleep(10 * time.Millisecond)
						}
						(*disconnect)()
						phase("peer-disconnected")
						for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(10 * time.Millisecond) {
							peer.mu.Lock()
							closed := peer.closed
							peer.mu.Unlock()
							if closed || peer.tearingDown.Load() || ctx.Err() != nil {
								break
							}
						}
						if !peer.tearingDown.Load() {
							t.Error("peer teardown did not start while the reopen ticket was held")
						}
					}
				}
				return originalTicket(ctx, token, q)
			}
		}
		if queuedPending {
			late.rotated, late.committed = make(chan struct{}), make(chan struct{})
			originalOutput := document.pump.handlers.OutputControl
			var held atomic.Bool
			document.pump.handlers.OutputControl = func(ctx context.Context, token mooring.SessionControl, q protocol.SessionParticipantOutput) error {
				var header struct {
					Type string `json:"type"`
				}
				_ = json.Unmarshal(q.Message, &header)
				if late.armed.Load() && header.Type == "changes_received" && held.CompareAndSwap(false, true) {
					select {
					case <-late.committed:
						time.Sleep(mooringActualReceiptSettle)
					case <-ctx.Done():
					}
				}
				return originalOutput(ctx, token, q)
			}
			go func() {
				// The only writers are the two rotations; closing unblocks the commits.
				for t.Context().Err() == nil {
					var gates int
					if rig.db.QueryRow(`SELECT COUNT(*) FROM mooring_delivery_gates`).Scan(&gates) == nil && gates >= 4 {
						close(late.rotated)
						return
					}
					time.Sleep(50 * time.Millisecond)
				}
			}()
		}
		_ = document.cell.runtime.Err()
		document.mu.Unlock()
	}
	var beforeTicket atomic.Pointer[func(protocol.TicketValidationRequest)]
	lateMutation := make(chan error, 1)
	if lateTicket {
		// Install BEFORE any WS/Open: no TicketControl read can yet exist. Future
		// token.Frame obtains this same runtime mutex after the publication barrier.
		// Later arming uses atomic.Pointer; no handler pointer is changed live.
		document.mu.Lock()
		for _, c := range document.connections {
			c.mu.Lock()
			used := c.used || c.participantPending != nil
			c.mu.Unlock()
			if used {
				document.mu.Unlock()
				t.Fatal("late-ticket fixture installed after Open")
			}
		}
		originalTicket := document.pump.handlers.TicketControl
		document.pump.handlers.TicketControl = func(ctx context.Context, token mooring.SessionControl, q protocol.TicketValidationRequest) error {
			if hook := beforeTicket.Load(); hook != nil {
				(*hook)(q)
			}
			return originalTicket(ctx, token, q)
		}
		_ = document.cell.runtime.Err() // publication HB before every future Frame lock
		document.mu.Unlock()
	}
	document.mu.Lock()
	original := document.connections[first.Ref]
	document.mu.Unlock()
	allocated := 0
	e = document.humans.runHumanOperation(original.request, original.admission.participant, func(ctx context.Context) error {
		snapshot, err := document.cell.store.ReadFullCheckpoint(ctx, document.owner)
		if err != nil {
			return err
		}
		basis := mooring.FullCheckpointBasis{Revision: string(snapshot.Checkpoint.Revision), Digest: string(snapshot.Checkpoint.Digest)}
		return document.cell.store.WithSessionOrigins(ctx, document.activation, basis, func(scoped context.Context, tx *sql.Tx, proof *mooring.SessionOriginInventory) error {
			return proof.Visit(scoped, tx, document.cell.store, document.owner, basis, func(origin uint64, _ uint32) error {
				allocated++
				r.mooringHTTP.mu.Lock()
				_, found := r.mooringHTTP.usedOrigins[key][origin]
				r.mooringHTTP.mu.Unlock()
				if !found || first.Origin == jsonNumber(origin) || second.Origin == jsonNumber(origin) {
					t.Fatal("source allocation ignored actual baseline namespace")
				}
				return nil
			})
		})
	})
	if e != nil || allocated == 0 {
		t.Fatal("complete native baseline was not qualified", allocated, e)
	}
	dial := func(o opening, user string) (*websocket.Conn, error) {
		cfg, e := websocket.NewConfig("ws"+strings.TrimPrefix(server.URL, "http")+o.WSPath+"&connection_ref="+o.Ref, server.URL)
		if e != nil {
			return nil, e
		}
		cfg.Header.Set("Authorization", "Bearer "+tokens[user])
		return websocket.DialConfig(cfg)
	}
	if stolen, e := dial(first, rig.userID); e == nil {
		stolen.Close()
		t.Fatal("foreign credential used original connection")
	}
	joinedBytes := map[string]json.RawMessage{}
	join := func(o opening, user string) *websocket.Conn {
		t.Helper()
		ws, e := dial(o, user)
		if e != nil {
			t.Fatal("WS upgrade", e)
		}
		t.Cleanup(func() { ws.Close() })
		ws.SetDeadline(time.Now().Add(8 * time.Second))
		raw, _ := json.Marshal(protocol.SessionJoin{Type: "session_join", RequestID: protocol.Identifier("join-" + o.Participant), Ticket: o.Ticket, Versions: o.Versions})
		if e = websocket.Message.Send(ws, string(raw)); e != nil {
			t.Fatal(e)
		}
		var received []byte
		if e = websocket.Message.Receive(ws, &received); e != nil {
			t.Fatal("native joined", e)
		}
		var j protocol.SessionJoined
		if json.Unmarshal(received, &j) != nil || j.Type != "session_joined" || string(j.ParticipantRef) != o.Participant || string(j.SessionID) != o.Session || j.GateID == "" {
			t.Fatal("uncorrelated joined")
		}
		joinedBytes[o.Ref] = append([]byte(nil), received...)
		return ws
	}
	a, b := join(first, rig.adminID), join(second, rig.userID)
	phase("joined")
	var peerSocket *collaborationHTTPConnection
	if disconnectDuringReopen {
		document.mu.Lock()
		peerSocket = document.connections[second.Ref]
		document.mu.Unlock()
		if peerSocket == nil {
			t.Fatal("peer already absent after join")
		}
		defer func() {
			if t.Failed() {
				for role, c := range map[string]*collaborationHTTPConnection{"survivor": original, "peer": peerSocket} {
					document.mu.Lock()
					registered := document.connections[c.ref] == c
					document.mu.Unlock()
					c.mu.Lock()
					t.Logf("recipient=%s registered=%v joined=%v bound=%v reopening=%v pending=%v teardown=%v closed=%v commits=%d",
						role, registered, c.joinedDelivered, c.participantBinding != nil, c.transition != nil, c.participantPending != nil, c.tearingDown.Load(), c.closed, late.commits.Load())
					c.mu.Unlock()
				}
			}
		}()
	}

	read := func(ws *websocket.Conn, o opening) protocol.Checkpoint {
		t.Helper()
		raw, _ := json.Marshal(protocol.CheckpointRequest{Type: "checkpoint_request", RequestID: protocol.Identifier("read-" + o.Participant), Scope: document.wireScope(), Revision: protocol.Counter(o.Revision)})
		if err := ws.SetWriteDeadline(time.Now().Add(8 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := websocket.Message.Send(ws, string(raw)); err != nil {
			t.Fatal(err)
		}
		var data []byte
		if err := websocket.Message.Receive(ws, &data); err != nil {
			t.Fatal(err)
		}
		var result protocol.CheckpointResult
		if json.Unmarshal(data, &result) != nil || result.Type != "checkpoint_result" {
			t.Fatal("checkpoint missing")
		}
		return result.Checkpoint
	}
	firstCP, secondCP := read(a, first), read(b, second)
	sdkDirs := map[string]string{}
	generate := func(o opening, checkpoint protocol.Checkpoint, count int, prefix string) []protocol.AtomicChange {
		t.Helper()
		dir := t.TempDir()
		sdkDirs[o.Ref] = dir
		inputs := []struct{ env, name, hash string }{
			{"MOORING_SDK_JS", "sdk.mjs", mooringActualFixtureSHA(t, "MOORING_SDK_JS_SHA256")},
			{"MOORING_SDK_WASM", "sdk.wasm", mooringActualFixtureSHA(t, "MOORING_SDK_WASM_SHA256")},
		}
		for _, input := range inputs {
			raw, err := os.ReadFile(os.Getenv(input.env))
			if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != input.hash {
				t.Fatal("SDK pin unavailable", input.env, err)
			}
			if err = os.WriteFile(filepath.Join(dir, input.name), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		request, _ := json.Marshal(map[string]any{"joined": json.RawMessage(joinedBytes[o.Ref]), "checkpoint": checkpoint, "origin": o.Origin, "count": count, "prefix": prefix, "peer_delete": peerDelete && prefix == "peer-http"})
		if err := os.WriteFile(filepath.Join(dir, "input.json"), request, 0600); err != nil {
			t.Fatal(err)
		}
		const script = `import fs from 'node:fs'; import * as sdk from './sdk.mjs';
await sdk.default({module_or_path:fs.readFileSync(new URL('./sdk.wasm',import.meta.url))});
const i=JSON.parse(fs.readFileSync(new URL('./input.json',import.meta.url)));
const cp=sdk.validate_host_bootstrap(JSON.stringify(i.joined),JSON.stringify(i.checkpoint));
const draft=new sdk.WordCraftLocalDraft(cp,i.origin,'writer'); const changes=[];
for(let n=0;n<i.count;n++){
 const id=i.prefix+'-op-'+n;
 const command=i.peer_delete ? {kind:'text.delete',target_id:'qualified-d1-0',start:{kind:'start'},end:{kind:'end'}} : {kind:'text.insert',target_id:'qualified-d1-0',at:{kind:'start'},text:i.prefix+n,properties:{bold:false,italic:true}};
 const proposal=draft.edit(id,JSON.stringify(command));
 const payload=JSON.parse(proposal.human_payload_json(draft.optimistic_checkpoint()));
 const atomic={change_id:i.prefix+'-change-'+n,membership_hash:'sha256:'+'0'.repeat(64),operations:[{op_id:id,fingerprint:'sha256:'+'0'.repeat(64),participant_ref:i.joined.participant_ref,base_revision:i.checkpoint.revision,dependencies:[],read_preconditions:[],payload}]};
 changes.push(JSON.parse(sdk.bind_agent_change(JSON.stringify(i.joined.scope),JSON.stringify(atomic))));
}
process.stdout.write(JSON.stringify(changes));`
		if err := os.WriteFile(filepath.Join(dir, "generate.mjs"), []byte(script), 0600); err != nil {
			t.Fatal(err)
		}
		output, err := exec.CommandContext(t.Context(), "node", filepath.Join(dir, "generate.mjs")).CombinedOutput()
		if err != nil {
			t.Fatalf("actual SDK: %v %s", err, output)
		}
		var result []protocol.AtomicChange
		if json.Unmarshal(output, &result) != nil || len(result) != count {
			t.Fatal("SDK output malformed", string(output))
		}
		return result
	}
	own := generate(first, firstCP, 2, "own-http")
	peerCount := 1
	if len(grantChange) != 0 {
		peerCount = 2
	}
	peer := generate(second, secondCP, peerCount, "peer-http")
	phase("SDK-originals-generated")
	send := func(ws *websocket.Conn, o opening, id string, changes []protocol.AtomicChange) {
		t.Helper()
		raw, _ := json.Marshal(protocol.SubmitChanges{Type: "submit_changes", RequestID: protocol.Identifier(id), Scope: document.wireScope(), SessionID: protocol.Identifier(o.Session), Versions: o.Versions, Changes: changes})
		if err := ws.SetWriteDeadline(time.Now().Add(8 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := websocket.Message.Send(ws, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if len(grantChange) != 0 {
		runMooringPageGrantTransition(t, grantChange[0], mooringPageGrantProbe{
			db: rig.db, owner: a, bob: b,
			submitBob: func(index int) error {
				raw, _ := json.Marshal(protocol.SubmitChanges{Type: "submit_changes", RequestID: protocol.Identifier(fmt.Sprintf("bob-grant-%d", index)), Scope: document.wireScope(), SessionID: protocol.Identifier(second.Session), Versions: second.Versions, Changes: peer[index : index+1]})
				_ = b.SetWriteDeadline(time.Now().Add(8 * time.Second))
				return websocket.Message.Send(b, string(raw))
			},
			changeGrant: func(mode string) time.Time {
				if mode == "late-ticket" {
					hook := func(q protocol.TicketValidationRequest) {
						document.mu.Lock()
						bob := document.connections[second.Ref]
						document.mu.Unlock()
						if bob == nil {
							return
						}
						bob.mu.Lock()
						match := bob.transition != nil && bob.ticket == q.Ticket
						bob.mu.Unlock()
						if !match || beforeTicket.Swap(nil) == nil {
							return
						}
						t.Log("actual native TicketValidate after physical Bob Open; ordinary Page DELETE before final current-rights check")
						lateMutation <- setGrant("")
					}
					beforeTicket.Store(&hook)
					grant("unrelated-read")
					// Force current-gate requalification even if a newer owner floor has
					// already suppressed old renewals. This is the SAME original B packet.
					send(b, second, "bob-grant-1", peer[1:2])
					select {
					case err := <-lateMutation:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(8 * time.Second):
						t.Fatal("actual late Ticket barrier absent")
					}
					return time.Now()
				}
				if mode == "reader" && grantChange[0] != "bounded-reader" {
					grant("read")
				}
				changedAt := time.Now() // Before canonical DELETE and its SQL commit.
				grant("")
				return changedAt
			},
			ownerContinue: func() { send(a, first, "owner-after-grant", own[:1]) },
			oldTicket: func() error {
				ws, err := dial(second, rig.userID)
				if err != nil {
					return err
				}
				defer ws.Close()
				_ = ws.SetDeadline(time.Now().Add(8 * time.Second))
				raw, _ := json.Marshal(protocol.SessionJoin{Type: "session_join", RequestID: "old-ticket-after-grant", Ticket: second.Ticket, Versions: second.Versions})
				if err = websocket.Message.Send(ws, string(raw)); err != nil {
					return err
				}
				var received []byte
				return websocket.Message.Receive(ws, &received)
			},
			newReader: func() {
				opening := start(rig.userID, false, true)
				ws := join(opening, rig.userID)
				_ = read(ws, opening)
			},
		})
		return
	}
	framesByRef := map[string][]json.RawMessage{}
	peerAlreadySaved := false
	if peerDelete {
		// A/B were emitted by their actual SDK BEFORE this unobserved peer delete.
		// Wait for C's real SQL receipt, without applying C to that original draft.
		send(b, second, "original-peer-request", peer)
		for !peerAlreadySaved || len(framesByRef[second.Ref]) < 1 {
			_ = b.SetReadDeadline(time.Now().Add(15 * time.Second))
			var raw []byte
			if err := websocket.Message.Receive(b, &raw); err != nil {
				t.Fatal("peer delete SQL confirmation", err)
			}
			var header struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(raw, &header)
			switch header.Type {
			case "changes_received":
				var pending protocol.ChangesReceived
				_ = json.Unmarshal(raw, &pending)
				if pending.RequestID != "original-peer-request" || pending.State != "pending" {
					t.Fatal("peer delete pending relabelled")
				}
			case "document_update":
				var update protocol.DocumentUpdate
				_ = json.Unmarshal(raw, &update)
				if update.FromRevision != "0" || update.ToRevision != "1" {
					t.Fatal("peer delete cut not first")
				}
				framesByRef[second.Ref] = append(framesByRef[second.Ref], append(json.RawMessage(nil), raw...))
			case "commit_result":
				var receipt protocol.CommitResult
				_ = json.Unmarshal(raw, &receipt)
				if receipt.RequestID != "original-peer-request" || receipt.Revision != "1" || len(receipt.Changes) != 1 || receipt.Changes[0].Status != "saved" {
					t.Fatal("peer delete not actually Saved")
				}
				peerAlreadySaved = true
			default:
				t.Fatal("unexpected peer delete output", string(raw))
			}
		}
		send(a, first, "original-own-request", own)
	} else if lateRenewal {
		leasesLapsed := late.arm(t, rig.db)
		send(a, first, "original-own-request", own)
		send(b, second, "original-peer-request", peer)
		if disconnectDuringReopen {
			disconnect := func() {
				// Close writes its own frame. The submit deadline may have
				// elapsed while waiting for the native leases to lapse.
				if err := b.SetWriteDeadline(time.Now().Add(8 * time.Second)); err != nil {
					t.Errorf("peer close deadline: %v", err)
				}
				if err := b.Close(); err != nil {
					t.Errorf("peer socket close: %v", err)
				}
				close(peerClosed)
			}
			disconnectPeer.Store(&disconnect)
		}
		leasesLapsed()
	} else {
		send(a, first, "original-own-request", own)
		send(b, second, "original-peer-request", peer)
	}
	phase("original-groups-sent")
	recipients := []struct {
		ws    *websocket.Conn
		id    string
		count int
		ref   string
	}{{a, "original-own-request", 2, first.Ref}, {b, "original-peer-request", 1, second.Ref}}
	if disconnectDuringReopen {
		recipients = recipients[:1]
	}
	for _, recipient := range recipients {
		receivedReceipt, updates := recipient.ref == second.Ref && peerAlreadySaved, len(framesByRef[recipient.ref])
		for !receivedReceipt || updates < 3 {
			_ = recipient.ws.SetReadDeadline(time.Now().Add(mooringActualFrameDeadline))
			var raw []byte
			if err := websocket.Message.Receive(recipient.ws, &raw); err != nil {
				phase("receive-failed")
				if failure := document.pump.firstFailure.Load(); failure != nil {
					t.Logf("first host failure stage=%s", *failure)
				}
				t.Logf("runtime error=%v stage=%s", document.cell.runtime.Err(), document.cell.runtime.FailureStage())
				_, now, clockErr := document.manager.clock.Now()
				rows, queryErr := rig.db.QueryContext(t.Context(), `SELECT expires_ns,closed FROM mooring_delivery_gates WHERE page_id='http-native-page'`)
				if queryErr == nil {
					for rows.Next() {
						var expires int64
						var closed bool
						if scanErr := rows.Scan(&expires, &closed); scanErr == nil {
							t.Logf("gate remaining=%s closed=%v clockError=%v", time.Duration(expires-int64(now)), closed, clockErr)
						}
					}
					_ = rows.Close()
				}
				document.originals.mu.Lock()
				for id, slot := range document.originals.changes {
					t.Logf("slot %s captured=%v captureError=%v group=%v saved=%v retired=%v", id, slot.captured, slot.captureErr, slot.group != nil, slot.saved != nil, slot.source.retired)
				}
				for _, group := range document.originals.groups {
					t.Logf("group captured=%v sent=%v pending=%v published=%v", group.captured, group.sent, group.pendingPrivate != nil, group.receipt != nil)
				}
				document.originals.mu.Unlock()

				// The counter only ever grows: it is submits accepted, not frames unsent.
				t.Fatalf("actual receipt/peer %s updates=%d submitsAccepted=%d: %v", recipient.id, updates, document.pump.queuedMutations.Load(), err)
			}
			var header struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(raw, &header)
			switch header.Type {
			case "changes_received":
				var pending protocol.ChangesReceived
				_ = json.Unmarshal(raw, &pending)
				if string(pending.RequestID) != recipient.id || pending.State != "pending" || len(pending.ChangeIds) != recipient.count {
					t.Fatal("pending group relabelled")
				}
			case "commit_result":
				var receipt protocol.CommitResult
				_ = json.Unmarshal(raw, &receipt)
				if string(receipt.RequestID) != recipient.id || len(receipt.Changes) != recipient.count {
					t.Fatal("original whole group relabelled", string(raw))
				}
				for _, change := range receipt.Changes {
					if change.Status != "saved" {
						t.Fatal("actual SDK not Saved", string(raw))
					}
				}
				receivedReceipt = true
			case "document_update":
				var update protocol.DocumentUpdate
				_ = json.Unmarshal(raw, &update)
				if update.RequestID != protocol.Identifier("actor-update:"+string(update.ToRevision)) || update.Encoding != "json" {
					t.Fatal("peer cut uncorrelated")
				}
				framesByRef[recipient.ref] = append(framesByRef[recipient.ref], append(json.RawMessage(nil), raw...))
				updates++
			default:
				t.Fatal("unexpected output", string(raw))
			}
		}
	}

	phase("socket-receipts-captured")
	if shortSaved {
		if check := diagnostics.first.Load(); check == nil || *check != "send_gate_horizon" || diagnostics.onShort.Load() != nil {
			t.Fatal("Saved did not exercise the short gate")
		}
	}
	currentOpening := first
	currentOpening.Revision = "3"
	actualCurrent := read(a, currentOpening)
	openings := []opening{first, second}
	if disconnectDuringReopen {
		openings = openings[:1]
		// Claiming the ticket precedes both commits and the actual socket close.
		// On a live document the WS handler cancels its operation context only
		// after its deferred close has finished retiring the participant.
		peerSocket.mu.Lock()
		retired := peerSocket.request.Context().Done()
		peerSocket.mu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), mooringActualFrameDeadline)
		defer cancel()
		if err := waitMooringPeerDeparture(ctx, peerClosed, retired, original, peerSocket); err != nil {
			t.Fatal(err)
		}
		if err := document.cell.runtime.Err(); err != nil {
			t.Fatal("one recipient's disconnect ended the runtime", err)
		}
	}
	for _, o := range openings {
		dir := sdkDirs[o.Ref]
		input, _ := json.Marshal(map[string]any{"frames": framesByRef[o.Ref], "expected": actualCurrent.State, "peer_delete": peerDelete})
		if err := os.WriteFile(filepath.Join(dir, "replay.json"), input, 0600); err != nil {
			t.Fatal(err)
		}
		const replayScript = `import fs from 'node:fs';import assert from 'node:assert/strict';import * as sdk from './sdk.mjs';
await sdk.default({module_or_path:fs.readFileSync(new URL('./sdk.wasm',import.meta.url))});
const i=JSON.parse(fs.readFileSync(new URL('./input.json',import.meta.url)));const replay=JSON.parse(fs.readFileSync(new URL('./replay.json',import.meta.url)));
const bytes=sdk.validate_host_bootstrap(JSON.stringify(i.joined),JSON.stringify(i.checkpoint));
const reader=new sdk.WordCraftLocalDraft(bytes,i.origin,'reader');let expectedFrom=i.checkpoint.revision;
for(const frame of replay.frames){const data=sdk.validate_host_peer_document_update(JSON.stringify(i.joined),expectedFrom,JSON.stringify(frame));reader.apply_verified_document_update(data);expectedFrom=frame.to_revision;}
assert.equal(expectedFrom,'3');const actual=JSON.parse(reader.native_json());const expected=JSON.parse(sdk.WordCraftModel.restore(Buffer.from(replay.expected,'base64')).native_json());
assert.deepEqual(actual,expected);const text=JSON.stringify(actual);for(const marker of (replay.peer_delete ? ['own-http0','own-http1'] : ['own-http0','own-http1','peer-http0']))assert.ok(text.includes(marker),marker);
if(replay.peer_delete)assert.ok(!actual.body[0].text.includes('Český zkušební dokument'));`
		if err := os.WriteFile(filepath.Join(dir, "replay.mjs"), []byte(replayScript), 0600); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.CommandContext(t.Context(), "node", filepath.Join(dir, "replay.mjs")).CombinedOutput(); err != nil {
			t.Fatalf("actual peer SDK vs SQL native: %v %s", err, output)
		}
	}
	var operations int
	if err := rig.db.QueryRow(`SELECT COUNT(*) FROM mooring_collab_operations WHERE page_id='http-native-page'`).Scan(&operations); err != nil || operations != 3 {
		t.Fatal("actual SQL missing changes", operations, err)
	}
	t.Log("actual SDK original two-atomic group + independent human Saved and three correlated native peer cuts per recipient")
}
