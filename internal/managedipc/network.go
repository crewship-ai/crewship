package managedipc

import (
	"context"
	"encoding/json"
	"errors"
	"net"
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
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	host, err := os.Hostname()
	if err != nil || len(host) != 12 || os.Geteuid() != 1003 || os.Getegid() != 1003 || os.Getenv("DOCKER_HOST") != "tcp://docker-socket-proxy:2375" {
		return errors.New("managed IPC requires the dedicated server user, Docker hostname and proxy")
	}
	raw, err := exec.CommandContext(ctx, "/usr/local/bin/docker", "inspect", "--type", "container", "--format", `{{.Id}} {{(index .NetworkSettings.Networks "crewship-agents").NetworkID}}`, host).Output()
	fields := strings.Fields(string(raw))
	if err != nil || len(fields) != 2 || !strings.HasPrefix(fields[0], host) {
		return errors.New("managed IPC cannot identify this server on crewship-agents")
	}
	raw, err = exec.CommandContext(ctx, "/usr/local/bin/docker", "network", "inspect", fields[1]).Output()
	var result []bridge
	if err != nil || json.Unmarshal(raw, &result) != nil || len(result) != 1 {
		return errors.New("managed IPC cannot inspect the dedicated network through the proxy")
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		return err
	}
	return result[0].validate(fields[0], fields[1], local)
}
