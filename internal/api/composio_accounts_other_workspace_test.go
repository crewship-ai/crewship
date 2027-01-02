package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
)

// An account connected with the key of one workspace is out of reach of
// another: its id is asked for with the caller's own key, which the provider
// does not know it by. The workspace it belongs to does all three.
func TestComposioAccountOfAnotherWorkspace(t *testing.T) {
	c := newComposioServerKeyRig(t)
	c.save(t, "wa", "ak_wa", "")
	c.save(t, "wb", "ak_wb", "")
	var mu sync.Mutex
	touched := map[string][]string{} // key -> what the provider did with ca_b
	var keys []string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := r.Header.Get("x-api-key")
		keys = append(keys, key)
		w.Header().Set("Content-Type", "application/json")
		if key != "ak_wb" || !strings.Contains(r.URL.Path, "/ca_b") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"connected account not found"}}`))
			return
		}
		touched[key] = append(touched[key], r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	t.Cleanup(provider.Close)
	h := NewComposioHandler(c.h.db, newComposioTestLogger(), &config.ComposioConfig{Enabled: true, APIKey: composioTestServerKey, BaseURL: provider.URL})
	account := map[string]string{"accountId": "ca_b"}
	routes := []composioRoute{
		{"refresh", "POST", "", account, h.RefreshAccount},
		{"revoke", "POST", "", account, h.RevokeAccount},
		{"delete", "DELETE", "", account, h.DeleteAccount},
	}
	for _, rt := range routes {
		keys = nil
		if rr := c.do(rt, "own-wa", "wa"); rr.Code < 400 {
			t.Errorf("%s of another workspace's account: %d %s", rt.name, rr.Code, rr.Body)
		}
		if len(keys) == 0 {
			t.Errorf("%s never asked the provider, so it proves nothing", rt.name)
		}
		for _, key := range keys {
			if key != "ak_wa" {
				t.Errorf("%s asked with key %q", rt.name, key)
			}
		}
		if len(touched) != 0 {
			t.Fatalf("%s reached the account: %v", rt.name, touched)
		}
	}
	for i, rt := range routes {
		if rr := c.do(rt, "own-wb", "wb"); rr.Code/100 != 2 || len(touched["ak_wb"]) != i+1 {
			t.Errorf("own %s: %d %s, %v", rt.name, rr.Code, rr.Body, touched)
		}
	}
}
