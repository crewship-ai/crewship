package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
)

// compressingProxy stands before the server as nginx, Apache or Caddy does:
// it compresses what it passes on and renames the tag.
func compressingProxy(t *testing.T, origin string, rename func(string) string) string {
	t.Helper()
	target, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(r *http.Response) error {
		if r.StatusCode != 200 {
			return nil
		}
		plain, packed := r.Body, new(strings.Builder)
		w := gzip.NewWriter(packed)
		if _, err := io.Copy(w, plain); err != nil {
			return err
		}
		_ = plain.Close()
		_ = w.Close()
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(packed.String())), int64(packed.Len())
		r.Header.Del("Content-Length")
		r.Header.Set("Content-Encoding", "gzip")
		if tag := r.Header.Get("ETag"); tag != "" {
			r.Header.Set("ETag", rename(tag))
		}
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv.URL
}

// The preview through the whole router and a proxy: nothing on the way may keep
// it, its tag survives compression, and it confirms only what the person who
// sends it may read now.
func TestPreviewThroughTheRouterAndAProxy(t *testing.T) {
	m, _ := filesMatrix(t)
	wantCode(t, m.do("wsowner", "POST", templateURL, `{"slug":"garden","name":"Garden","template":"garden","language":"en","time_zone":"Europe/Prague"}`), 201, "App")
	wantCode(t, m.do("wsowner", "POST", "/api/v1/pages/garden/artifact/share", `{"base_version":1,"version":1}`), 200, "share")
	wantCode(t, m.do("wsowner", "PUT", "/api/v1/pages/garden/grants", `{"subject_type":"user","subject":"reader","level":"read"}`), 200, "grant")
	origin := httptest.NewServer(m.f.r)
	defer origin.Close()

	for name, rename := range map[string]func(string) string{
		"no change":     func(tag string) string { return tag },
		"weak":          func(tag string) string { return "W/" + tag },
		"encoding":      func(tag string) string { return strings.TrimSuffix(tag, `"`) + `-gzip"` },
		"weak encoding": func(tag string) string { return "W/" + strings.TrimSuffix(tag, `"`) + `-br"` },
	} {
		t.Run(name, func(t *testing.T) {
			proxy := compressingProxy(t, origin.URL, rename)
			ask := func(user, tag string) (int, string, string) {
				t.Helper()
				r, err := http.NewRequestWithContext(t.Context(), "GET", proxy+"/api/v1/pages/garden/preview?workspace_id="+rbacWS, nil)
				if err != nil {
					t.Fatal(err)
				}
				if user != "" {
					r.Header.Set("Authorization", "Bearer "+m.tokens[user])
				}
				if tag != "" {
					r.Header.Set("If-None-Match", tag)
				}
				w, err := http.DefaultClient.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				defer w.Body.Close()
				body, err := io.ReadAll(w.Body)
				if err != nil {
					t.Fatal(err)
				}
				if got := w.Header.Get("Cache-Control"); user != "" && got != "private, no-store" {
					t.Errorf("%s, %d: Cache-Control %q", user, w.StatusCode, got)
				}
				return w.StatusCode, w.Header.Get("ETag"), string(body)
			}
			code, tag, body := ask("reader", "")
			if code != 200 || tag == "" || !strings.Contains(body, `"state":"ready"`) || !strings.Contains(body, `"images"`) {
				t.Fatalf("%d, tag %q, %.300s", code, tag, body)
			}
			for _, held := range []string{tag, `"other", ` + tag} {
				if code, _, body = ask("reader", held); code != 304 || body != "" {
					t.Errorf("held %s: %d, %d bytes", held, code, len(body))
				}
			}
			for _, held := range []string{"*", `"other"`, `""`, `"-gzip"`} {
				if code, _, _ = ask("reader", held); code != 200 {
					t.Errorf("held %s: %d", held, code)
				}
			}
			// The tag opens nothing to anybody else.
			for _, user := range []string{"member", "wsadmin"} {
				if code, next, _ := ask(user, tag); code != 404 || next != "" {
					t.Errorf("%s, who has no access: %d, tag %q", user, code, next)
				}
			}
			if code, next, _ := ask("", tag); code != 401 || next != "" {
				t.Errorf("nobody signed in: %d, tag %q", code, next)
			}
		})
	}
}
