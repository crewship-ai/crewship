package sidecar

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	githubDecoy = "ghp_" + "DECOYdecoyDECOYdecoyDECOYdecoy000001"
	runHolder   = "placeholder-of-a-live-run"
)

// githubRig is the broker in front of a server that stands in for GitHub. It
// records what arrived there, so a test can say that nothing did.
type githubRig struct {
	broker *githubBroker
	log    *bytes.Buffer
	mu     sync.Mutex
	got    []*http.Request
	live   bool
}

func newGitHubRig(t *testing.T, trusted bool) *githubRig {
	t.Helper()
	rig := &githubRig{live: true, log: &bytes.Buffer{}}
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		rig.mu.Lock()
		rig.got = append(rig.got, r)
		rig.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/moved") {
			http.Redirect(w, r, "https://elsewhere.test/x", http.StatusFound)
			return
		}
		fmt.Fprintf(w, "%d bytes", n)
	}))
	up.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug)
	up.StartTLS()
	t.Cleanup(up.Close)
	grant := func(_ context.Context, p string) (string, bool) { return githubDecoy, rig.live && p == runHolder }
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "api.github.com:443" && addr != "github.com:443" {
			t.Errorf("dialled %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
	}
	rig.broker = newGitHubBroker(grant, dial, slog.New(slog.NewTextHandler(rig.log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if trusted {
		pool := x509.NewCertPool()
		pool.AddCert(up.Certificate())
		cfg := rig.broker.transport.(*http.Transport).TLSClientConfig
		// The stand-in's certificate names example.com; the chain is still checked.
		cfg.RootCAs, cfg.ServerName = pool, "example.com"
	}
	return rig
}

func (g *githubRig) requests() []*http.Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]*http.Request(nil), g.got...)
}

func basicAuth(password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+password))
}

// raw sends the text as it stands, so nothing on the way tidies it up.
func (g *githubRig) raw(t *testing.T, h http.Handler, tlsName, text string) *http.Response {
	t.Helper()
	r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(text)))
	if err != nil {
		t.Fatalf("%q: %v", text, err)
	}
	if tlsName != "" {
		r.TLS = &tls.ConnectionState{ServerName: tlsName}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Result()
}

func TestGitHubBrokerPutsTheTokenInForALiveRun(t *testing.T) {
	g := newGitHubRig(t, true)
	for _, scheme := range []string{"token", "Bearer"} {
		res := g.raw(t, g.broker.API(), "", "GET /repos/acme/site/contents/a%2Fb?ref=main HTTP/1.1\r\nHost: api.github.com\r\nAccept: application/json\r\nCookie: c=1\r\nX-Forwarded-Host: elsewhere.test\r\nConnection: X-Drop\r\nX-Drop: 1\r\nAuthorization: "+scheme+" "+runHolder+"\r\n\r\n")
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", scheme, res.StatusCode)
		}
	}
	got := g.requests()
	if len(got) != 2 {
		t.Fatalf("%d requests arrived", len(got))
	}
	r := got[0]
	if r.Header.Get("Authorization") != "Bearer "+githubDecoy || r.Host != "api.github.com" || r.RequestURI != "/repos/acme/site/contents/a%2Fb?ref=main" || r.Header.Get("Accept") != "application/json" {
		t.Errorf("arrived as %s %s %v", r.Host, r.RequestURI, r.Header)
	}
	for _, h := range []string{"Cookie", "X-Forwarded-Host", "X-Drop"} {
		if r.Header.Get(h) != "" {
			t.Errorf("%s went on to GitHub", h)
		}
	}
}

func TestGitHubBrokerSendsNothingWithoutAGrant(t *testing.T) {
	auth := "Authorization: token " + runHolder + "\r\n"
	cases := []struct {
		name, text string
		ended      bool
	}{
		{"the socket alone", "GET /user HTTP/1.1\r\nHost: api.github.com\r\n\r\n", false},
		{"another placeholder", "GET /user HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: token other\r\n\r\n", false},
		{"two logins", "GET /user HTTP/1.1\r\nHost: api.github.com\r\n" + auth + auth + "\r\n", false},
		{"an unknown scheme", "GET /user HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: Digest " + runHolder + "\r\n\r\n", false},
		{"the run ended", "GET /user HTTP/1.1\r\nHost: api.github.com\r\n" + auth + "\r\n", true},
		{"another host", "GET /user HTTP/1.1\r\nHost: elsewhere.test\r\n" + auth + "\r\n", false},
		{"a host that looks alike", "GET /user HTTP/1.1\r\nHost: api.github.com.elsewhere.test\r\n" + auth + "\r\n", false},
		{"another port", "GET /user HTTP/1.1\r\nHost: api.github.com:8443\r\n" + auth + "\r\n", false},
		{"an absolute address elsewhere", "GET http://elsewhere.test/user HTTP/1.1\r\nHost: api.github.com\r\n" + auth + "\r\n", false},
		{"a tunnel", "CONNECT api.github.com:443 HTTP/1.1\r\nHost: api.github.com:443\r\n" + auth + "\r\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newGitHubRig(t, true)
			g.live = !c.ended
			if res := g.raw(t, g.broker.API(), "", c.text); res.StatusCode != http.StatusForbidden {
				t.Errorf("status %d", res.StatusCode)
			}
			if n := len(g.requests()); n != 0 {
				t.Errorf("%d requests reached GitHub", n)
			}
		})
	}
}

func TestGitHubBrokerAsksForTheGrantEveryTime(t *testing.T) {
	g := newGitHubRig(t, true)
	text := "GET /user HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: token " + runHolder + "\r\n\r\n"
	first := g.raw(t, g.broker.API(), "", text).StatusCode
	g.live = false
	second := g.raw(t, g.broker.API(), "", text).StatusCode
	if first != 200 || second != 403 || len(g.requests()) != 1 {
		t.Errorf("first %d, after the grant ended %d, %d requests", first, second, len(g.requests()))
	}
}

func TestGitHubBrokerPassesOnlyGit(t *testing.T) {
	auth := "Host: github.com\r\nAuthorization: " + basicAuth(runHolder) + "\r\n"
	post := "Content-Type: application/x-git-receive-pack-request\r\nContent-Length: 0\r\n\r\n"
	const refs = "/info/refs?service=git-upload-pack HTTP/1.1\r\n"
	cases := []struct {
		name, sni, text string
		want            int
	}{
		{"fetch", "github.com", "GET /acme/site.git" + refs + auth + "\r\n", 200},
		{"fetch without .git", "github.com", "GET /acme/site" + refs + auth + "\r\n", 200},
		{"push", "github.com", "POST /acme/site.git/git-receive-pack HTTP/1.1\r\n" + auth + post, 200},
		{"no login yet", "github.com", "GET /acme/site.git" + refs + "Host: github.com\r\n\r\n", 401},
		{"another placeholder", "github.com", "GET /acme/site.git" + refs + "Host: github.com\r\nAuthorization: " + basicAuth("other") + "\r\n\r\n", 403},
		{"a page", "github.com", "GET /settings/tokens HTTP/1.1\r\n" + auth + "\r\n", 403},
		{"an encoded slash", "github.com", "GET /acme%2Fother/site.git" + refs + auth + "\r\n", 403},
		{"an encoded letter", "github.com", "GET /acm%65/site.git" + refs + auth + "\r\n", 403},
		{"a way up", "github.com", "GET /acme/../site.git" + refs + auth + "\r\n", 403},
		{"a repository named by dots", "github.com", "GET /acme/.." + refs + auth + "\r\n", 403},
		{"a double slash", "github.com", "GET //acme/site.git" + refs + auth + "\r\n", 403},
		{"a longer path", "github.com", "GET /acme/site.git/x" + refs + auth + "\r\n", 403},
		{"two services", "github.com", "GET /acme/site.git/info/refs?service=git-upload-pack&service=git-receive-pack HTTP/1.1\r\n" + auth + "\r\n", 403},
		{"another service", "github.com", "GET /acme/site.git/info/refs?service=git-upload-archive HTTP/1.1\r\n" + auth + "\r\n", 403},
		{"no service", "github.com", "GET /acme/site.git/info/refs HTTP/1.1\r\n" + auth + "\r\n", 403},
		{"a push with a query", "github.com", "POST /acme/site.git/git-receive-pack?x=1 HTTP/1.1\r\n" + auth + post, 403},
		{"a push of another type", "github.com", "POST /acme/site.git/git-upload-pack HTTP/1.1\r\n" + auth + post, 403},
		{"large files", "github.com", "POST /acme/site.git/info/lfs/objects/batch HTTP/1.1\r\n" + auth + "Content-Length: 0\r\n\r\n", 403},
		{"another name in TLS", "elsewhere.test", "GET /acme/site.git" + refs + auth + "\r\n", 421},
		{"another host", "github.com", "GET /acme/site.git" + refs + strings.Replace(auth, "github.com", "api.github.com", 1) + "\r\n", 421},
		{"no TLS", "", "GET /acme/site.git" + refs + auth + "\r\n", 421},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newGitHubRig(t, true)
			if res := g.raw(t, http.HandlerFunc(g.broker.git), c.sni, c.text); res.StatusCode != c.want {
				t.Errorf("status %d, want %d", res.StatusCode, c.want)
			}
			got := g.requests()
			if c.want != 200 {
				if len(got) != 0 {
					t.Errorf("%d requests reached GitHub", len(got))
				}
				return
			}
			if len(got) != 1 || got[0].Header.Get("Authorization") != basicAuth(githubDecoy) || got[0].Host != "github.com" {
				t.Errorf("arrived %v", got)
			}
		})
	}
}

func TestGitHubBrokerHandsARedirectBack(t *testing.T) {
	g := newGitHubRig(t, true)
	res := g.raw(t, g.broker.API(), "", "GET /moved HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: token "+runHolder+"\r\n\r\n")
	if res.StatusCode != 302 || res.Header.Get("Location") != "https://elsewhere.test/x" || len(g.requests()) != 1 {
		t.Errorf("%d %q, %d requests", res.StatusCode, res.Header.Get("Location"), len(g.requests()))
	}
	if strings.Contains(fmt.Sprint(res.Header), githubDecoy) {
		t.Error("the answer holds the token")
	}
}

func TestGitHubBrokerSendsNoTokenToAServerItCannotVerify(t *testing.T) {
	g := newGitHubRig(t, false)
	res := g.raw(t, g.broker.API(), "", "GET /user HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: token "+runHolder+"\r\n\r\n")
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 502 || len(g.requests()) != 0 {
		t.Errorf("%d, %d requests", res.StatusCode, len(g.requests()))
	}
	if strings.Contains(string(body)+g.log.String(), githubDecoy) || g.log.Len() == 0 {
		t.Errorf("answer %q log %q", body, g.log)
	}
}

// gitThrough opens the tunnel as git does and speaks TLS inside it.
func gitThrough(t *testing.T, proxy, target, sni string, pool *x509.CertPool) (*tls.Conn, int, error) {
	t.Helper()
	conn, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	r := bufio.NewReader(conn)
	res, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		return nil, res.StatusCode, nil
	}
	c := tls.Client(&bufferedConn{Conn: conn, r: r}, &tls.Config{ServerName: sni, RootCAs: pool})
	return c, 200, c.Handshake()
}

func TestGitHubBrokerTunnel(t *testing.T) {
	g := newGitHubRig(t, true)
	ca, err := newGitHubCA()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- g.broker.serveGit(ctx, ln, ca) }()
	proxy := ln.Addr().String()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.pem)

	for _, target := range []string{"api.github.com:443", "elsewhere.test:443", "github.com:22", "github.com.elsewhere.test:443"} {
		if _, status, _ := gitThrough(t, proxy, target, "github.com", pool); status != 403 {
			t.Errorf("%s: %d", target, status)
		}
	}
	if _, _, err := gitThrough(t, proxy, "github.com:443", "elsewhere.test", pool); err == nil {
		t.Error("another name was served inside the tunnel")
	}
	if _, _, err := gitThrough(t, proxy, "github.com:443", "github.com", x509.NewCertPool()); err == nil {
		t.Error("a program without the certificate accepted it")
	}

	c, _, err := gitThrough(t, proxy, "github.com:443", "github.com", pool)
	if err != nil {
		t.Fatal(err)
	}
	// Larger than the limit of the general proxy, in chunks as git sends it.
	const size = maxRequestBodyBytes + 1<<20
	req, _ := http.NewRequest("POST", "https://github.com/acme/site.git/git-receive-pack", io.LimitReader(zeros{}, size))
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	req.Header.Set("Authorization", basicAuth(runHolder))
	go func() { _ = req.Write(c) }()
	res, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	if want := fmt.Sprintf("%d bytes", size); res.StatusCode != 200 || string(body) != want {
		t.Errorf("%d %q, want %q", res.StatusCode, body, want)
	}
	if got := g.requests(); len(got) != 1 || got[0].Header.Get("Authorization") != basicAuth(githubDecoy) {
		t.Errorf("%d requests arrived", len(got))
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("stopping: %v", err)
	}
	if strings.Contains(g.log.String(), githubDecoy) {
		t.Error("the log holds the token")
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// The certificate git trusts must not vouch for any other name.
func TestGitHubCASignsOnlyGitHub(t *testing.T) {
	ca, err := newGitHubCA()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.certificate(&tls.ClientHelloInfo{ServerName: "elsewhere.test"}); err == nil {
		t.Error("signed another name")
	}
	if len(ca.cert.PermittedDNSDomains) != 1 || ca.cert.PermittedDNSDomains[0] != "github.com" || !ca.cert.PermittedDNSDomainsCritical {
		t.Errorf("the certificate is not limited to github.com: %v", ca.cert.PermittedDNSDomains)
	}
	if bytes.Contains(ca.pem, []byte("PRIVATE")) {
		t.Error("the file for git holds the key")
	}
}
