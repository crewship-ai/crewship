package sidecar

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

var errIPCPeer = errors.New("managed IPC peer could not be authenticated")

// The production bootstrap calls this before constructing any workers.
// Neither the process-wide roots nor proxy environment participate.
func (ipc *IPCConfig) PrepareManagedIPC(ctx context.Context) error {
	if ipc == nil || (ipc.BaseURL != managedipc.Origin && len(ipc.InstallationRoot) == 0) {
		return nil
	}
	if ipc.BaseURL != managedipc.Origin {
		return errIPCPeer
	}
	if err := ipc.configureTrust(); err != nil {
		return err
	}
	if !ipc.ready(ctx) {
		return errIPCPeer
	}
	return nil
}

func (ipc *IPCConfig) configureTrust() error {
	root, err := managedipc.ParseRoot(ipc.InstallationRoot, time.Now())
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	ipc.transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: managedipc.IP, MinVersion: tls.VersionTLS13}, TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: 30 * time.Second}
	ipc.trustID = managedipc.Fingerprint(root.Raw)
	return nil
}

func (ipc *IPCConfig) ready(ctx context.Context) bool {
	if ipc == nil || ipc.transport == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, managedipc.Origin+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := ipc.client(ipcClient).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

type ipcTransport struct{ inner *http.Transport }

func (t ipcTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.inner == nil || r.URL.Scheme != "https" || r.URL.Host != managedipc.Address || r.Host != managedipc.Address || r.URL.User != nil {
		return nil, errIPCPeer
	}
	resp, err := t.inner.RoundTrip(r)
	if err != nil {
		// Unverified runs never use the unreachable-host grace window when
		// the managed transport cannot establish an authenticated connection.
		return nil, errors.Join(errIPCPeer, err)
	}
	return resp, nil
}

func (ipc *IPCConfig) client(base *http.Client) *http.Client {
	if ipc == nil || (ipc.BaseURL != managedipc.Origin && len(ipc.InstallationRoot) == 0 && ipc.transport == nil) {
		return base
	}
	return &http.Client{Timeout: base.Timeout, Transport: ipcTransport{ipc.transport}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (ipc *IPCConfig) fingerprint(ctx context.Context) string {
	if ipc == nil || ipc.transport == nil {
		return ""
	}
	// The outer --health-json client gives the whole request two seconds.
	// Report a live but unverified sidecar before that client times out.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if !ipc.ready(ctx) {
		return "unavailable"
	}
	return ipc.trustID
}
