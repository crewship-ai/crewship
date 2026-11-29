package mooring

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
)

// HostedMCPReadProof binds receipts and invocation IDs to one authorized run, document and engine.
type HostedMCPReadProof struct {
	key []byte
}

// A run has one logical MCP session per attachment and engine pin. Reconnects
// preserve invocation identity. A reused RPC ID must match the durable claim.
func NewHostedMCPReadProof(master, application string, scope ...string) HostedMCPReadProof {
	h := hmac.New(sha256.New, []byte(master))
	encoded, _ := json.Marshal(scope)
	h.Write([]byte("crewship/" + application + "-mcp/v1\x00"))
	h.Write(encoded)
	return HostedMCPReadProof{key: h.Sum(nil)}
}

func (p HostedMCPReadProof) Session() string {
	return p.sign("session")
}

func (p HostedMCPReadProof) sign(value string) string {
	h := hmac.New(sha256.New, p.key)
	h.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (p HostedMCPReadProof) Receipt(version int64) string {
	v := strconv.FormatInt(version, 10)
	return v + "." + p.sign("read:"+v)
}

func (p HostedMCPReadProof) Verify(receipt string) (int64, bool) {
	v, _, ok := strings.Cut(receipt, ".")
	version, err := strconv.ParseInt(v, 10, 64)
	return version, ok && err == nil && version > 0 && hmac.Equal([]byte(receipt), []byte(p.Receipt(version)))
}

func (p HostedMCPReadProof) Invocation(id json.RawMessage) string {
	if len(id) == 0 || len(id) > 256 {
		return ""
	}
	var visit string
	if id[0] == '"' {
		var value string
		if json.Unmarshal(id, &value) != nil {
			return ""
		}
		visit = "s:" + value
	} else {
		n, err := strconv.ParseInt(string(id), 10, 64)
		if err != nil {
			return ""
		}
		visit = "n:" + strconv.FormatInt(n, 10)
	}
	return p.sign("invocation:" + visit)
}
