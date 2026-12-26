package ws

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/websocket"

	"github.com/crewship-ai/crewship/internal/auth"
)

// Use the real write pump and a WebSocket on an in-memory pipe. Both the
// heartbeat ticker and the delivery check's deadline run on the test clock.
type heartbeatUpgrade struct {
	http.ResponseWriter
	conn net.Conn
	rw   *bufio.ReadWriter
}

func (u heartbeatUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return u.conn, u.rw, nil
}

type heartbeatBusy struct{}

func (heartbeatBusy) Error() string { return "busy" }
func (heartbeatBusy) Code() int     { return 517 } // SQLITE_BUSY_SNAPSHOT

type heartbeatGate struct {
	allowAllAuthorizer
	checks []string
}

func (g *heartbeatGate) CanDeliver(ctx context.Context, _, _ string) (bool, error) {
	if len(g.checks) == 0 {
		return false, nil
	}
	step := g.checks[0]
	g.checks = g.checks[1:]
	switch step {
	case "timeout":
		<-ctx.Done()
		return false, ctx.Err()
	case "busy":
		return false, heartbeatBusy{}
	case "error":
		return false, errors.New("query failed")
	case "allow":
		return true, nil
	default:
		return false, nil
	}
}

func TestHeartbeatDeliveryCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks []string
		pings  []int
		closed int
	}{
		{"build", []string{"allow", "allow", "timeout", "allow", "allow", "deny"}, []int{30, 60, 120, 150}, 180},
		{"busy", []string{"busy", "allow", "deny"}, []int{60}, 90},
		{"credential revoked", []string{"timeout"}, nil, 45},
		{"membership denied", []string{"timeout", "deny"}, nil, 60},
		{"unavailable", []string{"timeout", "timeout", "timeout"}, nil, 92},
		{"recovered", []string{"timeout", "timeout", "allow", "timeout", "allow", "deny"}, []int{90, 150}, 180},
		{"unknown error", []string{"error"}, nil, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				server, peer := net.Pipe()
				defer peer.Close()
				gate := &heartbeatGate{checks: tc.checks}
				go func() {
					defer server.Close()
					rw := bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))
					req, err := http.ReadRequest(rw.Reader)
					if err != nil {
						t.Error(err)
						return
					}
					websocket.Handler(func(conn *websocket.Conn) {
						var credentials auth.StreamCredentials
						ctx, release := credentials.Track(t.Context(), credentials.Epoch(), "user", "", "token", time.Time{})
						defer release()
						if tc.name == "credential revoked" {
							time.AfterFunc(45*time.Second, func() { credentials.NotifyTokenRevoked("token") })
						}
						c := Client{conn: conn, ctx: ctx, hub: &Hub{channelAuth: gate}}
						c.writePump()
					}).ServeHTTP(heartbeatUpgrade{conn: server, rw: rw}, req)
				}()
				cfg, err := websocket.NewConfig("ws://localhost/ws", "http://localhost")
				if err != nil {
					t.Fatal(err)
				}
				ws, err := websocket.NewClient(cfg, peer)
				if err != nil {
					t.Fatal(err)
				}
				var frame ServerMessage
				for _, second := range tc.pings {
					err := websocket.JSON.Receive(ws, &frame)
					if err != nil || frame.Type != "ping" || time.Since(start) != time.Duration(second)*time.Second {
						t.Fatalf("want ping at %ds, got %q at %s (%v)", second, frame.Type, time.Since(start), err)
					}
				}
				if err := websocket.JSON.Receive(ws, &frame); err == nil || time.Since(start) != time.Duration(tc.closed)*time.Second {
					t.Fatalf("want close at %ds, got %q at %s (%v)", tc.closed, frame.Type, time.Since(start), err)
				}
			})
		})
	}
}

func TestHeartbeatExceptionDoesNotCoverOtherFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, frame := range [][]byte{pingMessageBytes, pongMessageBytes, []byte(`{"type":"chat_event","channel":"session:test"}`), []byte(`{"type":"ping","channel":"session:test"}`)} {
			c := Client{ctx: t.Context(), hub: &Hub{channelAuth: &heartbeatGate{checks: []string{"timeout"}}}}
			if c.writeFrame(frame) {
				t.Fatalf("kept socket after failed check for %s", frame)
			}
		}
	})
}
