package sidecar

// An injected provider credential never travels over plaintext HTTP. There
// are two places the proxy injects one:
//
//  1. handleHTTP, the HTTP_PROXY forward path. The agent sends the absolute
//     form http://api.<vendor>/…, which arrives with Scheme "http". It is
//     upgraded to https (the matched hosts are fixed vendor APIs).
//  2. reverseProxyToProvider, the loopback /llm/… path. Only a credential-
//     supplied upstream (OPENAI_COMPAT) can be http; a credential carrying a
//     token, grace token or headers is refused there with a 502.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestForwardProxy_InjectedCredentialNeverPlaintext(t *testing.T) {
	cases := []struct {
		name, url, host, wantHost string
	}{
		{"openai absolute http", "http://api.openai.com/v1/chat/completions", "api.openai.com", "api.openai.com"},
		{"anthropic absolute http", "http://api.anthropic.com/v1/messages", "api.anthropic.com", "api.anthropic.com"},
		{"explicit port 80 dropped", "http://api.openai.com:80/v1/chat/completions", "api.openai.com:80", "api.openai.com"},
	}
	creds := []Credential{
		{ID: "o1", Provider: ProviderOpenAI, Token: "sk-proj-REALOPENAIKEY"},
		{ID: "a1", Provider: ProviderAnthropic, Token: "sk-ant-api03-REALKEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var upstream *http.Request
			proxy := newGoldenProxy(t, creds, &upstream)
			req := httptest.NewRequest("POST", tc.url, strings.NewReader(`{}`))
			req.Host = tc.host
			w := httptest.NewRecorder()
			proxy.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
			}
			if upstream == nil {
				t.Fatal("upstream transport never called")
			}
			if upstream.URL.Scheme != "https" {
				t.Fatalf("scheme = %q: a request carrying an injected key must go upstream over TLS", upstream.URL.Scheme)
			}
			if upstream.URL.Host != tc.wantHost || upstream.Host != tc.wantHost {
				t.Fatalf("host = %q / %q, want %q", upstream.URL.Host, upstream.Host, tc.wantHost)
			}
		})
	}
}

// A forward request that injects nothing keeps its scheme: the proxy is a
// plain HTTP forward proxy for allowlisted non-LLM hosts.
func TestForwardProxy_NoCredentialKeepsScheme(t *testing.T) {
	var upstream *http.Request
	proxy := newGoldenProxy(t, nil, &upstream)
	req := httptest.NewRequest("GET", "http://example.com/plain", nil)
	req.Host = "example.com"
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)
	if upstream == nil {
		t.Fatalf("upstream transport never called, status %d", w.Code)
	}
	if upstream.URL.Scheme != "http" {
		t.Fatalf("scheme = %q, want http for a request with no injected credential", upstream.URL.Scheme)
	}
}

func TestCompatProxy_SecretNeverSentOverPlaintext(t *testing.T) {
	cases := []struct {
		name    string
		cred    *Credential
		allowed string
	}{
		{"token over http", compatCred("http://llm.internal.example/v1", nil), "llm.internal.example"},
		{"headers only over http", &Credential{ID: "c-h", Provider: ProviderOpenAICompat, BaseURL: "http://llm.internal.example/v1", Headers: map[string]string{"X-Key": "secret-header"}}, "llm.internal.example"},
		// No loopback / private-network exemption: from the sidecar,
		// 127.0.0.1 is the agent's own network namespace.
		{"token over http loopback", compatCred("http://127.0.0.1:11434/v1", nil), "127.0.0.1"},
		{"token over http private", compatCred("http://192.168.1.222:11434/v1", nil), "192.168.1.222"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var upstream *http.Request
			proxy, events := compatProxy(t, tc.cred, []string{tc.allowed}, false, &upstream)

			req := httptest.NewRequest("POST", "http://127.0.0.1:9119/llm/openai-compat/chat/completions", strings.NewReader(`{}`))
			req.Host = "127.0.0.1:9119"
			req.RemoteAddr = "127.0.0.1:54321"
			w := httptest.NewRecorder()
			proxy.ServeHTTP(w, req)

			if upstream != nil {
				t.Fatalf("request was forwarded to %s://%s; a secret must never be sent over plaintext http", upstream.URL.Scheme, upstream.URL.Host)
			}
			if w.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", w.Code)
			}
			if !strings.Contains(w.Body.String(), "https") {
				t.Errorf("error should tell the operator to use https: %q", w.Body.String())
			}
			for _, s := range []string{"sk-my_gateway", "secret-header", "old-secret"} {
				if strings.Contains(w.Body.String(), s) {
					t.Fatalf("error body leaks secret material: %q", w.Body.String())
				}
			}
			if len(*events) != 1 || !(*events)[0].denied {
				t.Errorf("egress events = %+v, want one denied event", *events)
			}
		})
	}
}

// A bare endpoint (no token, grace token or headers) has nothing to leak and
// keeps working over http — the unauthenticated LAN Ollama case.
func TestCompatProxy_BareEndpointOverHTTPStillForwarded(t *testing.T) {
	var upstream *http.Request
	cred := &Credential{ID: "c-bare", Provider: ProviderOpenAICompat, BaseURL: "http://llm.internal.example/v1"}
	proxy, _ := compatProxy(t, cred, []string{"llm.internal.example"}, false, &upstream)

	req := httptest.NewRequest("POST", "http://127.0.0.1:9119/llm/openai-compat/chat/completions", strings.NewReader(`{}`))
	req.Host = "127.0.0.1:9119"
	req.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	if upstream == nil || upstream.URL.Scheme != "http" {
		t.Fatalf("bare endpoint should be forwarded over http, got %+v", upstream)
	}
}
