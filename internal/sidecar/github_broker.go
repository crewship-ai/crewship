package sidecar

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The GitHub broker lets an agent use gh and git without holding the GitHub
// token. The agent has a placeholder that is worth nothing outside its own run;
// the broker checks the run and the grant on every request and puts the token
// in on the way out.
//
// It protects the VALUE of the token, not what the token may do: an agent can
// still make every call the token allows, writes included. Agents of one crew
// share a user, so one of them can use another's placeholder while that run
// lasts.

const (
	githubAPIHost = "api.github.com"
	githubGitHost = "github.com"
)

// githubGrant answers whether the holder of a placeholder may use GitHub right
// now, and with which token. It is asked for every request, so a run that ended
// or a grant that was withdrawn stops the next one.
type githubGrant func(ctx context.Context, placeholder string) (token string, ok bool)

type githubBroker struct {
	grant     githubGrant
	transport http.RoundTripper
	// permit answers a request to a domain the crew may not reach; seen records
	// the others. Both are optional.
	permit func(w http.ResponseWriter, r *http.Request, host string) bool
	seen   func(host, method string, status int, denied bool)
	logger *slog.Logger
}

// newGitHubBroker takes the dialer the sidecar's proxy uses, which refuses
// internal addresses. The connection to GitHub is always verified against the
// system's certificates.
func newGitHubBroker(grant githubGrant, dial func(ctx context.Context, network, addr string) (net.Conn, error), logger *slog.Logger) *githubBroker {
	return &githubBroker{grant: grant, logger: logger, transport: &http.Transport{
		DialContext:           dial,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		// The client asked for the encoding it wants; the answer passes as it is.
		DisableCompression: true,
	}}
}

// githubPlaceholder returns the one placeholder a request carries. Two
// Authorization headers are refused rather than chosen between.
func githubPlaceholder(r *http.Request) string {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	if _, password, ok := r.BasicAuth(); ok {
		return password
	}
	scheme, value, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "token") && !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	return strings.TrimSpace(value)
}

// API answers requests that gh sends through its unix socket. Reaching the
// socket grants nothing.
func (b *githubBroker) API() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostIs(r, githubAPIHost, "80", "443") || r.Method == http.MethodConnect || !strings.HasPrefix(r.URL.Path, "/") {
			refuseGitHub(w, http.StatusForbidden, "Crewship passes only requests for api.github.com here")
			return
		}
		token, ok := b.allowed(w, r, githubAPIHost)
		if !ok {
			return
		}
		out := r.Header.Clone()
		for _, h := range hopByHopHeaders {
			out.Del(h)
		}
		for _, h := range strings.Split(r.Header.Get("Connection"), ",") {
			out.Del(strings.TrimSpace(h))
		}
		for h := range out {
			if h == "Cookie" || h == "Forwarded" || strings.HasPrefix(h, "X-Forwarded-") || strings.HasPrefix(h, "Proxy-") {
				out.Del(h)
			}
		}
		out.Set("Authorization", "Bearer "+token)
		b.forward(w, r, githubAPIHost, out)
	})
}

var (
	githubOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)
	githubRepo  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// gitRequestAllowed accepts exactly the requests of git's smart HTTP protocol,
// for a path that has only one reading: /owner/repo, nothing encoded and
// nothing to normalise.
func gitRequestAllowed(r *http.Request) bool {
	path, query, hasQuery := strings.Cut(r.RequestURI, "?")
	if path != r.URL.Path {
		return false
	}
	parts := strings.Split(path, "/")
	if len(parts) < 4 || parts[0] != "" || !githubOwner.MatchString(parts[1]) || !githubRepo.MatchString(parts[2]) {
		return false
	}
	if name := strings.TrimSuffix(parts[2], ".git"); name == "" || name == "." || name == ".." {
		return false
	}
	switch rest := strings.Join(parts[3:], "/"); rest {
	case "info/refs":
		return r.Method == http.MethodGet && (query == "service=git-upload-pack" || query == "service=git-receive-pack")
	case "git-upload-pack", "git-receive-pack":
		return r.Method == http.MethodPost && !hasQuery && r.Header.Get("Content-Type") == "application/x-"+rest+"-request"
	}
	return false
}

// gitHeaders are the only headers of git's that go on to GitHub.
var gitHeaders = []string{"Accept", "Accept-Encoding", "Accept-Language", "Content-Encoding", "Content-Type", "Git-Protocol", "User-Agent"}

func (b *githubBroker) git(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || r.TLS.ServerName != githubGitHost || !hostIs(r, githubGitHost, "443") {
		refuseGitHub(w, http.StatusMisdirectedRequest, "the request does not match the connection")
		return
	}
	if !gitRequestAllowed(r) {
		refuseGitHub(w, http.StatusForbidden, "Crewship passes only git fetch and push of a repository here")
		return
	}
	if len(r.Header.Values("Authorization")) == 0 {
		// git asks without a login first and sends one when told to.
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		refuseGitHub(w, http.StatusUnauthorized, "a login is needed")
		return
	}
	token, ok := b.allowed(w, r, githubGitHost)
	if !ok {
		return
	}
	out := http.Header{}
	for _, h := range gitHeaders {
		if v := r.Header.Values(h); len(v) > 0 {
			out[h] = v
		}
	}
	(&http.Request{Header: out}).SetBasicAuth("x-access-token", token)
	b.forward(w, r, githubGitHost, out)
}

func (b *githubBroker) allowed(w http.ResponseWriter, r *http.Request, host string) (string, bool) {
	if b.permit != nil && !b.permit(w, r, host) {
		return "", false
	}
	if placeholder := githubPlaceholder(r); placeholder != "" {
		if token, ok := b.grant(r.Context(), placeholder); ok && token != "" {
			return token, true
		}
	}
	refuseGitHub(w, http.StatusForbidden, "this run may not use GitHub: it ended, or the credential is not granted to this agent")
	return "", false
}

// forward sends the request to a host of ours, never to one the request names,
// and hands a redirect back instead of following it.
func (b *githubBroker) forward(w http.ResponseWriter, r *http.Request, host string, header http.Header) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL.Scheme, out.URL.Host, out.URL.User, out.Host = "https", host, nil, host
	out.Header = header
	out.Trailer = nil
	res, err := b.transport.RoundTrip(out)
	if b.seen != nil {
		status := 0
		if err == nil {
			status = res.StatusCode
		}
		b.seen(host, r.Method, status, false)
	}
	if err != nil {
		// The error can quote the request, so only its kind is logged.
		b.logger.Error("GitHub request failed", "host", host, "method", r.Method, "error_type", fmt.Sprintf("%T", err))
		refuseGitHub(w, http.StatusBadGateway, "GitHub could not be reached")
		return
	}
	defer res.Body.Close()
	for k, v := range res.Header {
		if k != "Set-Cookie" {
			w.Header()[k] = v
		}
	}
	for _, h := range hopByHopHeaders {
		w.Header().Del(h)
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(flushWriter{w, http.NewResponseController(w)}, res.Body)
}

// flushWriter passes git's progress on as it comes.
type flushWriter struct {
	w io.Writer
	c *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	_ = f.c.Flush()
	return n, err
}

func refuseGitHub(w http.ResponseWriter, status int, message string) {
	http.Error(w, "crewship: "+message, status)
}

// hostIs compares the Host header, and the address of an absolute request, with
// the one host a listener serves.
func hostIs(r *http.Request, host string, ports ...string) bool {
	is := func(v string) bool {
		if v == host {
			return true
		}
		for _, p := range ports {
			if v == host+":"+p {
				return true
			}
		}
		return false
	}
	return is(r.Host) && (r.URL.Host == "" || is(r.URL.Host))
}

// githubCA signs one name, github.com, for git alone. The key never leaves this
// process and the certificate is not added to the system's.
type githubCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte

	mu   sync.Mutex
	leaf *tls.Certificate
	till time.Time
}

func newGitHubCA() (*githubCA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "Crewship git access to github.com"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(5, 0, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: []string{githubGitHost},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &githubCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}, nil
}

func (c *githubCA) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello.ServerName != githubGitHost {
		return nil, errors.New("only github.com is served here")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.leaf != nil && now.Before(c.till) {
		return c.leaf, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: githubGitHost}, DNSNames: []string{githubGitHost},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, c.cert, &key.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	c.leaf, c.till = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, now.Add(24*time.Hour)
	return c.leaf, nil
}

// serveGit is the proxy git is pointed at for https://github.com/ only. It ends
// the TLS of that one host and refuses to connect anywhere else.
func (b *githubBroker) serveGit(ctx context.Context, ln net.Listener, ca *githubCA) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inner := &connListener{conns: make(chan net.Conn), done: ctx.Done(), addr: ln.Addr()}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, GetCertificate: ca.certificate}
	quiet := slog.NewLogLogger(b.logger.Handler(), slog.LevelDebug)
	gitServer := &http.Server{Handler: http.HandlerFunc(b.git), ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second, ErrorLog: quiet}
	front := &http.Server{ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.RequestURI != githubGitHost+":443" || r.Host != githubGitHost+":443" {
			refuseGitHub(w, http.StatusForbidden, "this proxy connects only to github.com")
			return
		}
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			refuseGitHub(w, http.StatusInternalServerError, "the connection cannot be taken over")
			return
		}
		_ = conn.SetDeadline(time.Time{})
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			conn.Close()
			return
		}
		inner.put(tls.Server(&bufferedConn{Conn: conn, r: buffered.Reader}, tlsConfig))
	})}
	go func() { _ = gitServer.Serve(inner) }()
	go func() { <-ctx.Done(); _ = front.Close(); _ = gitServer.Close() }()
	if err := front.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// connListener hands accepted tunnels to an http.Server.
type connListener struct {
	conns chan net.Conn
	done  <-chan struct{}
	addr  net.Addr
}

func (l *connListener) put(c net.Conn) {
	select {
	case l.conns <- c:
	case <-l.done:
		c.Close()
	}
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *connListener) Close() error   { return nil }
func (l *connListener) Addr() net.Addr { return l.addr }
