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

func TestManagedIPCLifecycle(t *testing.T) {
	dir := t.TempDir()
	id, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	cert, err := id.certificate(before)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Load(dir)
	if err != nil || !bytes.Equal(again.Trust(), id.Trust()) {
		t.Fatal("installation changed across restart", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(again.root)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	verify := func(leaf *x509.Certificate, ip string, at time.Time) error {
		_, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: ip, CurrentTime: at})
		return err
	}
	later := before.Add(8 * 24 * time.Hour)
	if verify(leaf, IP, before) != nil || verify(leaf, "172.30.245.3", before) == nil || verify(leaf, IP, later) == nil {
		t.Fatal("wrong IP SAN or expiration handling")
	}
	renewed, err := id.certificate(later)
	if err != nil {
		t.Fatal(err)
	}
	next, err := x509.ParseCertificate(renewed.Certificate[0])
	if err != nil || verify(next, IP, later) != nil || bytes.Equal(next.Raw, leaf.Raw) {
		t.Fatal("leaf renewal failed")
	}
	if _, err := id.certificate(id.root.NotAfter); err == nil {
		t.Fatal("expired installation root accepted")
	}
}

func TestManagedIPCRefusesDamagedState(t *testing.T) {
	for _, kind := range []string{"permissions", "missing", "invalid", "symlink", "existing database"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "managed-ipc", "identity.pem")
			if kind != "existing database" {
				if _, err := Load(dir); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch kind {
			case "permissions":
				err = os.Chmod(file, 0644)
			case "missing":
				err = os.Remove(file)
			case "invalid":
				err = os.WriteFile(file, []byte("broken"), 0600)
			case "symlink":
				if err = os.Rename(file, file+".saved"); err == nil {
					err = os.Symlink(file+".saved", file)
				}
			default:
				err = os.WriteFile(filepath.Join(dir, "crewship.db"), nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Load(dir); err == nil {
				t.Fatal("silently accepted or replaced invalid state")
			}
		})
	}
}

func TestManagedIPCNetwork(t *testing.T) {
	id, network := strings.Repeat("a", 64), strings.Repeat("b", 64)
	b := bridge{Id: network, Name: "crewship-agents", Driver: "bridge", Internal: true}
	b.IPAM.Config = []struct{ Subnet, IPRange, Gateway string }{{"172.30.245.0/24", "172.30.245.128/25", "172.30.245.1"}}
	b.Containers = map[string]struct{ IPv4Address string }{id: {IP + "/24"}}
	local := []net.Addr{&net.IPNet{IP: net.ParseIP(IP), Mask: net.CIDRMask(24, 32)}}
	if b.validate(id, network, local) != nil {
		t.Fatal("valid network rejected")
	}
	if b.validate(id, network, nil) == nil || b.validate(id, id, local) == nil {
		t.Fatal("accepted wrong interface or network")
	}
	b.Containers["other"] = b.Containers[id]
	if b.validate(id, network, local) == nil {
		t.Fatal("address collision accepted")
	}
	delete(b.Containers, "other")
	b.IPAM.Config[0].IPRange = "172.30.245.0/24"
	if b.validate(id, network, local) == nil {
		t.Fatal("accepted overlapping pool")
	}
}
