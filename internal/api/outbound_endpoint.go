package api

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// Outbound guard for the endpoints a workspace member names: OAuth discovery,
// dynamic client registration, the OAuth token exchange and the MCP "test
// connection" probe.
//
// Every one of these runs in the daemon, on the host network, against a URL a
// member supplied or a remote server chose. They use the shared httpsafe list,
// not one of their own, and always the strict tier: link-local, cloud
// metadata, multicast, reserved, NAT64, RFC1918, CGNAT, loopback and IPv6 ULA
// are all refused. CREWSHIP_ALLOW_PRIVATE_ENDPOINTS does not open them. It is
// a ceiling for model endpoints; here it would let any MANAGER map the
// daemon host's own services, and the MCP runtime (the sidecar gateway) is
// strict anyway, so a lenient test would report OK for a server the agent
// can never reach.

// outboundEndpointDialTimeout bounds the connect, not the request.
const outboundEndpointDialTimeout = 10 * time.Second

// outboundEndpointTransport resolves the host, refuses the dial when any
// resolved address is blocked, and dials the address it checked, so a DNS
// rebind cannot swap the target. It never uses an ambient HTTP(S)_PROXY: with a proxy the check would see the proxy,
// not the target.
func outboundEndpointTransport() *http.Transport {
	tr := httpsafe.SafeTransport()
	tr.Proxy = nil
	tr.DialContext = httpsafe.SafeDialContext(outboundEndpointDialTimeout)
	return tr
}

// validateOutboundEndpointURL is the no-network check that runs before the
// first request and again on every redirect hop: http or https, no userinfo,
// no localhost, and no literal address the dialer would refuse.
func validateOutboundEndpointURL(raw string) (*url.URL, error) {
	return httpsafe.ValidateURL(raw, "http", "https")
}

// checkOutboundEndpointRedirect re-validates each redirect target, so a
// public host cannot bounce the request onto an address the first URL could
// not have named. The dial guard still runs on the new hop as well.
func checkOutboundEndpointRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if _, err := validateOutboundEndpointURL(req.URL.String()); err != nil {
		return err
	}
	return nil
}

// outboundEndpointErrorMessage turns a transport error into a fixed message.
// The raw error tells a refused port from a timeout from a TLS failure, which
// turns the probe into a scanner for whoever can call it.
func outboundEndpointErrorMessage(err error) string {
	if errors.Is(err, httpsafe.ErrBlocked) || errors.Is(err, httpsafe.ErrInvalidURL) {
		return "the endpoint address is not allowed"
	}
	return "could not reach the server"
}
