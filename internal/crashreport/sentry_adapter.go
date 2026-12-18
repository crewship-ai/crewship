package crashreport

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/google/uuid"
)

var (
	keyPattern  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	pathPattern = regexp.MustCompile(`^(/[a-zA-Z0-9_-]+)*/[0-9]+$`)
)

func destination(raw string) *sentry.Dsn {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.Hostname() == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !pathPattern.MatchString(u.EscapedPath()) || !keyPattern.MatchString(u.User.Username()) {
		return nil
	}
	if _, ok := u.User.Password(); ok {
		return nil
	}
	dsn, err := sentry.NewDsn(raw)
	if err != nil || dsn.GetPort() < 1 || dsn.GetPort() > 65535 {
		return nil
	}
	return dsn
}

var client = &http.Client{
	Timeout:       3 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Use the SDK's DSN parser only. Construct the envelope from a closed set
// of fields, so no SDK integrations, global hub, environment defaults,
// request context, host metadata or SDK-generated reports can attach.
func send(ctx context.Context, dsn *sentry.Dsn, version, area string) {
	nonce := uuid.New()
	id := hex.EncodeToString(nonce[:])
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	_ = enc.Encode(map[string]string{"event_id": id})
	_ = enc.Encode(map[string]string{"type": "event"})
	_ = enc.Encode(map[string]any{
		"event_id": id, "timestamp": time.Now().Unix(), "level": "error", "platform": "go", "message": "HTTP_HANDLER_PANIC",
		"release": version, "tags": map[string]string{"area": area},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dsn.GetAPIURL().String(), &buf)
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-sentry-envelope")
	req.Header.Set("X-Sentry-Auth", "Sentry sentry_version=7, sentry_key="+dsn.GetPublicKey())
	if res, err := client.Do(req); err == nil {
		res.Body.Close()
	}
}
