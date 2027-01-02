package managedipc

import (
	"bytes"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEndpointParsing(t *testing.T) {
	for raw, ok := range map[string]bool{
		"172.30.245.2": true, "10.99.0.2": true, "192.168.77.2": true,
		"": false, "crewship": false, "8.8.8.8": false, "127.0.0.1": false,
		"169.254.169.254": false, "fd00::2": false, "172.30.245.2:9443": false,
	} {
		if _, err := ParseEndpoint(raw); (err == nil) != ok {
			t.Errorf("ParseEndpoint(%q) err=%v, want ok=%v", raw, err, ok)
		}
	}
	ep, err := EndpointFromEnv(func(string) string { return "" })
	if err != nil || ep.Origin() != Origin || ep.Address() != Address {
		t.Fatalf("default endpoint %q, %v", ep.Origin(), err)
	}
	ep, err = EndpointFromEnv(func(k string) string {
		if k == AddrEnv {
			return "10.99.0.2"
		}
		return ""
	})
	if err != nil || ep.Origin() != "https://10.99.0.2:9443" {
		t.Fatalf("configured endpoint %q, %v", ep.Origin(), err)
	}
	for origin, ok := range map[string]bool{
		"https://10.99.0.2:9443": true, Origin: true, Origin + "/": true,
		"http://10.99.0.2:9443": false, "https://10.99.0.2:8443": false, "https://10.99.0.2": false,
		"https://host.docker.internal:9443": false, "https://8.8.8.8:9443": false,
		"https://u@10.99.0.2:9443": false, "https://10.99.0.2:9443/api": false,
	} {
		if _, err := OriginEndpoint(origin); (err == nil) != ok {
			t.Errorf("OriginEndpoint(%q) err=%v, want ok=%v", origin, err, ok)
		}
	}
	if FingerprintFor("https://10.99.0.2:9443", []byte("root")) == Fingerprint([]byte("root")) {
		t.Fatal("a root served on another address must be a different trust")
	}
}

// LoadOrInit names its endpoint in the leaf and creates the identity beside an
// existing database only when the directory has never existed.
func TestLoadOrInit(t *testing.T) {
	ep, _ := ParseEndpoint("10.99.0.2")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "crewship.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatal("the overlay's Load created an identity beside an existing database")
	}
	id, err := LoadOrInit(dir, ep)
	if err != nil {
		t.Fatalf("first enable on an existing installation: %v", err)
	}
	again, err := LoadOrInit(dir, ep)
	if err != nil || !bytes.Equal(again.Trust(), id.Trust()) {
		t.Fatal("identity changed across restart", err)
	}
	cert, err := id.certificate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	pool := x509.NewCertPool()
	pool.AddCert(id.root)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "10.99.0.2"}); err != nil {
		t.Fatalf("leaf does not name the configured endpoint: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: IP}); err == nil {
		t.Fatal("leaf still names the default endpoint")
	}
	// A directory that exists but lost its file still needs recovery.
	if err := os.Remove(filepath.Join(dir, "managed-ipc", "identity.pem")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrInit(dir, ep); err == nil {
		t.Fatal("damaged identity was silently replaced")
	}
	if _, err := LoadOrInit(t.TempDir(), Endpoint{}); err == nil {
		t.Fatal("accepted an unconfigured endpoint")
	}
}

func TestManagedIPCNetworkEndpoint(t *testing.T) {
	ep, _ := ParseEndpoint("10.99.0.2")
	id, network := strings.Repeat("a", 64), strings.Repeat("b", 64)
	fresh := func() bridge {
		b := bridge{Id: network, Name: "crewship-agents", Driver: "bridge", Internal: true}
		b.IPAM.Config = []struct{ Subnet, IPRange, Gateway string }{{"10.99.0.0/24", "10.99.0.128/25", "10.99.0.1"}}
		b.Containers = map[string]struct{ IPv4Address string }{id: {"10.99.0.2/24"}}
		return b
	}
	local := []net.Addr{&net.IPNet{IP: net.ParseIP("10.99.0.2"), Mask: net.CIDRMask(24, 32)}}
	if err := fresh().validateEndpoint(id, network, ep, local); err != nil {
		t.Fatalf("valid configured network rejected: %v", err)
	}
	for name, mutate := range map[string]func(*bridge){
		"not internal":         func(b *bridge) { b.Internal = false },
		"other name":           func(b *bridge) { b.Name = "bridge" },
		"outside subnet":       func(b *bridge) { b.IPAM.Config[0].Subnet = "10.98.0.0/24" },
		"inside dynamic range": func(b *bridge) { b.IPAM.Config[0].IPRange = "10.99.0.0/25" },
		"no dynamic range":     func(b *bridge) { b.IPAM.Config[0].IPRange = "" },
		"gateway address":      func(b *bridge) { b.IPAM.Config[0].Gateway = "10.99.0.2" },
		"server elsewhere":     func(b *bridge) { b.Containers[id] = struct{ IPv4Address string }{"10.99.0.3/24"} },
		"address taken":        func(b *bridge) { b.Containers["other"] = struct{ IPv4Address string }{"10.99.0.2/24"} },
	} {
		b := fresh()
		mutate(&b)
		if b.validateEndpoint(id, network, ep, local) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if fresh().validateEndpoint(id, network, ep, nil) == nil {
		t.Error("accepted an address missing from the local interfaces")
	}
}

// A discovered address needs no reserved range: it is whatever Docker gave
// this server on the existing bridge, which an upgrade must not recreate.
func TestManagedIPCNetworkDiscovered(t *testing.T) {
	ep, _ := ParseEndpoint("172.19.0.2")
	id, network := strings.Repeat("a", 64), strings.Repeat("b", 64)
	fresh := func() bridge {
		b := bridge{Id: network, Name: "crewship-agents", Driver: "bridge", Internal: true}
		b.IPAM.Config = []struct{ Subnet, IPRange, Gateway string }{{"172.19.0.0/16", "", "172.19.0.1"}}
		b.Containers = map[string]struct{ IPv4Address string }{id: {"172.19.0.2/16"}, "crew": {"172.19.0.3/16"}}
		return b
	}
	local := []net.Addr{&net.IPNet{IP: net.ParseIP("172.19.0.2"), Mask: net.CIDRMask(16, 32)}}
	if err := fresh().validateOwn(id, network, ep, local, false); err != nil {
		t.Fatalf("Compose-created bridge rejected: %v", err)
	}
	if fresh().validateOwn(id, network, ep, local, true) == nil {
		t.Fatal("a pinned address without a reserved range was accepted")
	}
	for name, mutate := range map[string]func(*bridge){
		"not internal":  func(b *bridge) { b.Internal = false },
		"address taken": func(b *bridge) { b.Containers["crew"] = struct{ IPv4Address string }{"172.19.0.2/16"} },
		"other subnet":  func(b *bridge) { b.IPAM.Config[0].Subnet = "172.20.0.0/16" },
	} {
		b := fresh()
		mutate(&b)
		if b.validateOwn(id, network, ep, local, false) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if fresh().validateOwn(id, network, ep, nil, false) == nil {
		t.Error("accepted an address missing from the local interfaces")
	}
}
