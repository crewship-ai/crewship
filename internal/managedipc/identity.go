// Package managedipc authenticates the private Docker server endpoint.
// Only the public installation root crosses the sidecar boot channel.
package managedipc

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	IP      = "172.30.245.2"
	Address = IP + ":9443"
	Origin  = "https://" + Address
)

type Identity struct {
	root *x509.Certificate
	key  ed25519.PrivateKey
	mu   sync.Mutex
	leaf *tls.Certificate
}

func (id *Identity) Trust() []byte { return id.root.Raw }

func Fingerprint(root []byte) string {
	if len(root) == 0 {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte(Origin+"\x00"), root...)))
}

// Load creates an installation CA only before the first database exists.
// An incomplete directory, missing key or malformed file requires recovery.
func Load(data string) (*Identity, error) {
	dir := filepath.Join(data, "managed-ipc")
	file := filepath.Join(dir, "identity.pem")
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(filepath.Join(data, "crewship.db")); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("existing database requires its original managed IPC identity")
		}
		if err := os.Mkdir(dir, 0700); err != nil {
			return nil, err
		}
		if err := initialize(dir, file, time.Now()); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("managed IPC directory must be private")
	}
	info, err = os.Lstat(file)
	if err != nil || info.Mode() != 0600 || info.Size() > 8192 {
		return nil, errors.New("restore the original managed IPC identity with mode 0600")
	}
	dataPEM, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(dataPEM, dataPEM)
	if err != nil || len(pair.Certificate) != 1 {
		return nil, errors.New("invalid managed IPC identity")
	}
	root, err := ParseRoot(pair.Certificate[0], time.Now())
	if err != nil {
		return nil, err
	}
	key, ok := pair.PrivateKey.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("unexpected managed IPC key type")
	}
	return &Identity{root: root, key: key}, nil
}

func ParseRoot(raw []byte, now time.Time) (*x509.Certificate, error) {
	cert, err := x509.ParseCertificate(raw)
	if err != nil || !cert.IsCA || cert.CheckSignatureFrom(cert) != nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return nil, errors.New("invalid or expired managed IPC installation root")
	}
	return cert, nil
}

func initialize(dir, file string, now time.Time) error {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Crewship installation IPC"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(30, 0, 0)}
	raw, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		return err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".identity-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	for _, block := range []*pem.Block{{Type: "CERTIFICATE", Bytes: raw}, {Type: "PRIVATE KEY", Bytes: encoded}} {
		if err := pem.Encode(temp, block); err != nil {
			return err
		}
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Link(temp.Name(), file)
}

func (id *Identity) ServerTLS() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, SessionTicketsDisabled: true, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return id.certificate(time.Now()) }}
}

func (id *Identity) certificate(now time.Time) (*tls.Certificate, error) {
	id.mu.Lock()
	defer id.mu.Unlock()
	if now.Before(id.root.NotBefore) || !now.Before(id.root.NotAfter) {
		return nil, errors.New("managed IPC root outside validity period")
	}
	if id.leaf != nil && now.Add(24*time.Hour).Before(id.leaf.Leaf.NotAfter) {
		return id.leaf, nil
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	cert := &x509.Certificate{IPAddresses: []net.IP{net.ParseIP(IP)}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(7 * 24 * time.Hour)}
	if cert.NotAfter.After(id.root.NotAfter) {
		cert.NotAfter = id.root.NotAfter
	}
	raw, err := x509.CreateCertificate(rand.Reader, cert, id.root, pub, id.key)
	if err != nil {
		return nil, err
	}
	id.leaf = &tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key, Leaf: cert}
	return id.leaf, nil
}
