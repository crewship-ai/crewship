package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// A hung process writes nothing, so only Close can end the attachment.
func TestExecReaderCloseReleasesConnection(t *testing.T) {
	released := make(chan error, 1)
	p := newCovProviderTCP(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/cid/exec") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"e1"}`))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		_ = buf.Flush()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err = io.Copy(io.Discard, buf.Reader) // nil once the client closed
		released <- err
	})
	res, err := p.Exec(t.Context(), provider.ExecConfig{ContainerID: "cid", Cmd: []string{"hang"}, User: "1001:1001"})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // callers close on cancellation and again on return
		if err := res.Reader.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-released; err != nil {
		t.Fatalf("the connection outlived its reader: %v", err)
	}
}
