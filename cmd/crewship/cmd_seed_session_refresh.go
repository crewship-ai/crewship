package main

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
)

// seedSessionTransport keeps a seeded account's browser session usable for a
// whole seed. A first full seed runs longer than the session lifetime, so a
// request refused with session_expired signs the same account in again once
// and repeats the request with the new session. Other refusals pass through.
type seedSessionTransport struct {
	base  http.RoundTripper
	login func() (string, error)

	mu      sync.Mutex
	initial string
	current string
}

func newSeedSessionTransport(base http.RoundTripper, token string, login func() (string, error)) *seedSessionTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &seedSessionTransport{base: base, login: login, initial: token, current: token}
}

func (t *seedSessionTransport) token() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current
}

// renew signs in again unless another request already replaced the expired
// session.
func (t *seedSessionTransport) renew(expired string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current != expired {
		return t.current, nil
	}
	fresh, err := t.login()
	if err != nil {
		return "", err
	}
	t.current = fresh
	return fresh, nil
}

func (t *seedSessionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Only requests carrying this account's session are managed; the client
	// attaches the session it was created with.
	if req.Header.Get("Authorization") != "Bearer "+t.initial {
		return t.base.RoundTrip(req)
	}
	used := t.token()
	first := req.Clone(req.Context())
	first.Header.Set("Authorization", "Bearer "+used)
	resp, err := t.base.RoundTrip(first)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || (req.Body != nil && req.GetBody == nil) {
		return resp, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if readErr != nil || !strings.Contains(string(body)+resp.Header.Get("WWW-Authenticate"), "session_expired") {
		return resp, nil
	}
	fresh, err := t.renew(used)
	if err != nil {
		return resp, nil
	}
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		if retry.Body, err = req.GetBody(); err != nil {
			return resp, nil
		}
	}
	retry.Header.Set("Authorization", "Bearer "+fresh)
	return t.base.RoundTrip(retry)
}
