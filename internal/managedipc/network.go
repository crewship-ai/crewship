package managedipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"time"
)

type bridge struct {
	Id, Name, Driver string
	Internal         bool
	IPAM             struct {
		Config []struct{ Subnet, IPRange, Gateway string }
	}
	Containers map[string]struct{ IPv4Address string }
}

func (b bridge) validate(id, network string, local []net.Addr) error {
	denied := errors.New("managed IPC requires the dedicated internal crewship-agents bridge and exclusive 172.30.245.2 outside its allocation pool")
	if len(id) != 64 || len(network) != 64 || b.Id != network || b.Name != "crewship-agents" || !b.Internal || b.Driver != "bridge" || len(b.IPAM.Config) != 1 {
		return denied
	}
	pool := b.IPAM.Config[0]
	if pool.Subnet != "172.30.245.0/24" || pool.IPRange != "172.30.245.128/25" || pool.Gateway != "172.30.245.1" || b.Containers[id].IPv4Address != IP+"/24" {
		return denied
	}
	for key, c := range b.Containers {
		if key != id && strings.SplitN(c.IPv4Address, "/", 2)[0] == IP {
			return denied
		}
	}
	for _, addr := range local {
		if addr.String() == IP+"/24" {
			return nil
		}
	}
	return denied
}

// Check the daemon's exact network ID, the local interface and the
// default Docker hostname without reading any container environment.
func Inspect(ctx context.Context) error {
	host, err := os.Hostname()
	if err != nil || len(host) != 12 || os.Geteuid() != 1003 || os.Getegid() != 1003 || os.Getenv("DOCKER_HOST") != "tcp://docker-socket-proxy:2375" {
		return errors.New("managed IPC requires the dedicated server user, Docker hostname and proxy")
	}
	id, network, b, local, err := inspectOwnBridge(ctx, host)
	if err != nil {
		return err
	}
	return b.validate(id, network, local)
}

// InspectEndpoint is the CREWSHIP_MANAGED_IPC check: this server's container,
// found by its default Docker hostname, must hold ep on the internal
// crewship-agents bridge, outside the range Docker hands out dynamically, and
// no other container may hold it. Unlike Inspect it does not require the
// managed overlay's server user or its fixed subnet.
func InspectEndpoint(ctx context.Context, ep Endpoint) error {
	host, err := os.Hostname()
	if err != nil || len(host) != 12 {
		return errors.New("managed IPC requires Docker's default container hostname")
	}
	id, network, b, local, err := inspectOwnBridge(ctx, host)
	if err != nil {
		return err
	}
	return b.validateEndpoint(id, network, ep, local)
}

func inspectOwnBridge(ctx context.Context, host string) (id, network string, b bridge, local []net.Addr, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "/usr/local/bin/docker", "inspect", "--type", "container", "--format", `{{.Id}} {{(index .NetworkSettings.Networks "crewship-agents").NetworkID}}`, host).Output()
	fields := strings.Fields(string(raw))
	if err != nil || len(fields) != 2 || !strings.HasPrefix(fields[0], host) {
		return "", "", bridge{}, nil, errors.New("managed IPC cannot identify this server on crewship-agents")
	}
	raw, err = exec.CommandContext(ctx, "/usr/local/bin/docker", "network", "inspect", fields[1]).Output()
	var result []bridge
	if err != nil || json.Unmarshal(raw, &result) != nil || len(result) != 1 {
		return "", "", bridge{}, nil, errors.New("managed IPC cannot inspect the dedicated network through the proxy")
	}
	local, err = net.InterfaceAddrs()
	if err != nil {
		return "", "", bridge{}, nil, err
	}
	return fields[0], fields[1], result[0], local, nil
}

// DiscoverEndpoint is the CREWSHIP_MANAGED_IPC endpoint when no address is
// configured: this server's own IPv4 address on the internal crewship-agents
// bridge, as Docker assigned it. The Compose network keeps whatever subnet it
// was created with, so an upgrade never has to recreate it under running
// crews. The address can change when the server restarts; sidecars verify
// the server by TLS against the installation root, so a container that later
// holds an old address cannot pass as the server, and a sidecar booted for
// another origin reports a different fingerprint and is replaced.
func DiscoverEndpoint(ctx context.Context) (Endpoint, error) {
	host, err := os.Hostname()
	if err != nil || len(host) != 12 {
		return Endpoint{}, errors.New("managed IPC requires Docker's default container hostname")
	}
	id, network, b, local, err := inspectOwnBridge(ctx, host)
	if err != nil {
		return Endpoint{}, err
	}
	own, err := netip.ParsePrefix(b.Containers[id].IPv4Address)
	if err != nil {
		return Endpoint{}, errors.New("managed IPC cannot find this server's address on crewship-agents")
	}
	ep, err := ParseEndpoint(own.Addr().String())
	if err != nil {
		return Endpoint{}, err
	}
	return ep, b.validateOwn(id, network, ep, local, false)
}

func (b bridge) validateEndpoint(id, network string, ep Endpoint, local []net.Addr) error {
	return b.validateOwn(id, network, ep, local, true)
}

// validateOwn checks that this server holds ep on the internal crewship-agents
// bridge and no other container does. A pinned (configured) address must also
// lie outside the bridge's ip_range, so Docker cannot hand it to a crew
// container started before the server.
func (b bridge) validateOwn(id, network string, ep Endpoint, local []net.Addr, pinned bool) error {
	denied := fmt.Errorf("managed IPC requires this server to hold %s alone on the internal crewship-agents bridge", ep.IP())
	if pinned {
		denied = fmt.Errorf("managed IPC requires the internal crewship-agents bridge with %s reserved for this server outside the bridge's ip_range (see %s)", ep.IP(), AddrEnv)
	}
	if !ep.valid() || len(id) != 64 || len(network) != 64 || b.Id != network || b.Name != "crewship-agents" || !b.Internal || b.Driver != "bridge" || len(b.IPAM.Config) == 0 {
		return denied
	}
	var subnet netip.Prefix
	for _, pool := range b.IPAM.Config {
		if p, err := netip.ParsePrefix(pool.Subnet); err == nil && p.Addr().Is4() && p.Contains(ep.ip) {
			subnet = p
			if pinned {
				// Without an explicit allocation range Docker may hand the
				// address to a crew container started before the server.
				ipRange, err := netip.ParsePrefix(pool.IPRange)
				if err != nil || ipRange.Contains(ep.ip) || pool.Gateway == ep.IP() {
					return denied
				}
			}
		}
	}
	if !subnet.IsValid() || subnet.Masked().Addr() == ep.ip {
		return denied
	}
	own := netip.PrefixFrom(ep.ip, subnet.Bits()).String()
	if b.Containers[id].IPv4Address != own {
		return denied
	}
	for key, c := range b.Containers {
		if key != id && strings.SplitN(c.IPv4Address, "/", 2)[0] == ep.IP() {
			return denied
		}
	}
	for _, addr := range local {
		if addr.String() == own {
			return nil
		}
	}
	return denied
}
