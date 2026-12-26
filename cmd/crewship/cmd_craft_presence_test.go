package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCraftCLIPresence(t *testing.T) {
	stub := pageStub(t)
	var sent string
	stub.OnPost("/api/v1/pages/health/craft/presence", func(_ *http.Request, body []byte) (int, []byte, string) {
		sent = string(body)
		return 200, []byte(`{"peers":[{"name":"Jana","kind":"human","editing":true}]}`), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "presence", "health", "--client", "my-script-tab")
	if err != nil || !strings.Contains(out, "Jana") || !strings.Contains(sent, `"client":"my-script-tab"`) {
		t.Fatalf("%v %q %q", err, out, sent)
	}
	if _, err := runPageCLI(t, "", "craft", "presence", "health", "--client", "x"); err == nil {
		t.Fatal("a short tab id was sent")
	}
}

func TestCraftCLIPresenceWatch(t *testing.T) {
	stub := pageStub(t)
	var calls atomic.Int32
	var tab string
	stub.OnPost("/api/v1/pages/health/craft/presence", func(_ *http.Request, body []byte) (int, []byte, string) {
		var req struct {
			Client string
			Leave  bool
		}
		if json.Unmarshal(body, &req) != nil || req.Client == "" || req.Leave {
			t.Errorf("unexpected heartbeat: %s", body)
		}
		n := calls.Add(1)
		if n == 1 {
			tab = req.Client
		} else if tab != req.Client {
			t.Error("changed tab while watching")
		}
		if n >= 3 {
			return 404, []byte(`{"error":"not found"}`), "application/json"
		}
		return 200, []byte(fmt.Sprintf(`{"interval_ms":1000,"ttl_ms":6000,"version":"%d","peers":[]}`, n)), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "presence", "health", "--watch")
	if err == nil || calls.Load() != 3 || !strings.Contains(out, `"version":"1"`) || !strings.Contains(out, `"version":"2"`) {
		t.Fatalf("calls=%d err=%v output=%q", calls.Load(), err, out)
	}
}

func TestCraftCLIPresenceLeaveNeedsClient(t *testing.T) {
	stub := pageStub(t)
	stub.OnPost("/api/v1/pages/health/craft/presence", func(_ *http.Request, _ []byte) (int, []byte, string) {
		t.Error("cannot leave a randomly generated tab")
		return 200, []byte("{}"), "application/json"
	})
	if _, err := runPageCLI(t, "", "craft", "presence", "health", "--leave"); err == nil {
		t.Fatal("missing --client accepted")
	}
}

func TestCraftCLIPresenceWatchCancellationLeavesSameTab(t *testing.T) {
	stub := pageStub(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	stub.OnPost("/api/v1/pages/health/craft/presence", func(_ *http.Request, body []byte) (int, []byte, string) {
		var req struct {
			Client string
			Leave  bool
		}
		n := calls.Add(1)
		if json.Unmarshal(body, &req) != nil || req.Client != "watcher-01" || req.Leave != (n == 2) {
			t.Errorf("request %d: %s", n, body)
		}
		if n == 1 {
			cancel()
		} else if !req.Leave {
			return 400, []byte("{}"), "application/json"
		}
		return 200, []byte(`{"interval_ms":2000,"ttl_ms":6000,"peers":[]}`), "application/json"
	})
	cmd, _, err := rootCmd.Find([]string{"craft", "presence"})
	if err != nil {
		t.Fatal(err)
	}
	defer cmd.SetContext(cmd.Context())
	cmd.SetContext(ctx)
	if _, err := runPageCLI(t, "", "craft", "presence", "health", "--watch", "--client", "watcher-01"); !errors.Is(err, context.Canceled) || calls.Load() != 2 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}
