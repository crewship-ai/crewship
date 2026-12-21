package managedipc

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
)

// Port is the managed IPC TLS port on the server's crew-bridge address.
const Port = 9443

// AddrEnv overrides the server's fixed address on the internal crew bridge
// (default IP). The Compose file sets the same value as the server's
// ipv4_address; change both, with the bridge subnet, when 172.30.245.0/24
// collides with a network on the host.
const AddrEnv = "CREWSHIP_MANAGED_IPC_ADDR"

// Endpoint is where the managed IPC listener binds and where sidecars reach
// it: the server's fixed private IPv4 address on the internal crew bridge.
type Endpoint struct{ ip netip.Addr }

// DefaultEndpoint is 172.30.245.2, the address the managed overlay reserves.
func DefaultEndpoint() Endpoint { return Endpoint{ip: netip.MustParseAddr(IP)} }

// ParseEndpoint accepts a private (RFC 1918) IPv4 address. Anything else —
// a host name, IPv6, loopback, link-local or a public address — is refused:
// the endpoint must be an address only the internal crew bridge carries.
func ParseEndpoint(raw string) (Endpoint, error) {
	ip, err := netip.ParseAddr(raw)
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return Endpoint{}, fmt.Errorf("managed IPC address %q must be a private IPv4 address", raw)
	}
	return Endpoint{ip: ip}, nil
}

// EndpointFromEnv reads AddrEnv, falling back to DefaultEndpoint.
func EndpointFromEnv(getenv func(string) string) (Endpoint, error) {
	if raw := getenv(AddrEnv); raw != "" {
		return ParseEndpoint(raw)
	}
	return DefaultEndpoint(), nil
}

// OriginEndpoint recovers the endpoint from a managed origin as crewshipd
// hands it to a sidecar: exactly https://<private IPv4>:9443.
func OriginEndpoint(origin string) (Endpoint, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return Endpoint{}, errors.New("managed IPC origin must be https://<private IPv4>:9443")
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || port != strconv.Itoa(Port) {
		return Endpoint{}, errors.New("managed IPC origin must be https://<private IPv4>:9443")
	}
	return ParseEndpoint(host)
}

func (e Endpoint) valid() bool { return e.ip.IsValid() }

// IP is the endpoint address.
func (e Endpoint) IP() string { return e.ip.String() }

// Address is IP:9443.
func (e Endpoint) Address() string { return net.JoinHostPort(e.IP(), strconv.Itoa(Port)) }

// Origin is https://IP:9443.
func (e Endpoint) Origin() string { return "https://" + e.Address() }
