package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestCraftCLIWorkbookTransferDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, timeout string
		want          time.Duration
	}{
		{"default", "", cliUploadTimeout},
		{"explicit", "45", 45 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_HTTP_TIMEOUT", tc.timeout)
			stub := pageStub(t)
			const base = "/api/v1/pages/health/craft"
			stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
				return 201, []byte(`{"session_token":"` + strings.Repeat("d", 64) + `","session_id":"public"}`), "application/json"
			})
			// Inspect the actual request deadline without sleeping for the default timeout.
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			var transfers int
			http.DefaultTransport = artifactAgentRoundTripper(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case base + "/initialize", base + "/document/versions/1":
					transfers++
					deadline, ok := r.Context().Deadline()
					if left := time.Until(deadline); !ok || left > tc.want || left < tc.want-time.Second {
						t.Errorf("%s: deadline in %v, want %v", r.URL.Path, left, tc.want)
					}
					if r.Body != nil {
						r.Body.Close()
					}
					return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"/unexpected"}}, Body: http.NoBody, Request: r}, nil
				default:
					return transport.RoundTrip(r)
				}
			})
			if _, err := runPageCLI(t, "PK\x03\x04test", "craft", "initialize", "health", "--application", "sheet", "--file", "-"); err == nil {
				t.Fatal("accepted initialization redirect")
			}
			if _, err := runPageCLI(t, "", "craft", "version", "health", "1", "--output", "-"); err == nil {
				t.Fatal("accepted download redirect")
			}
			if transfers != 2 {
				t.Fatalf("got %d workbook requests, want 2", transfers)
			}
		})
	}
}

func TestCraftCLIWorkbookTransfer(t *testing.T) {
	// This tests the opaque transport. Workbook validation belongs to the server.
	const prefix = "PK\x03\x04\xff\x00xl/vbaProject.bin"
	const size = 81 << 20
	dir := t.TempDir()
	input := filepath.Join(dir, "input.xlsm")
	output := filepath.Join(dir, "saved.xlsm")
	if err := os.WriteFile(input, []byte(prefix), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(input, size); err != nil {
		t.Fatal(err)
	}
	digest := func(r io.Reader) string {
		h := sha256.New()
		if _, err := io.Copy(h, r); err != nil {
			t.Error(err)
		}
		return string(h.Sum(nil))
	}
	fileDigest := func(path string) string {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return digest(f)
	}
	want := fileDigest(input)
	secret := strings.Repeat("b", 64)
	const base = "/api/v1/pages/health/craft"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST " + base + "/initialize":
			meta, err := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Craft-Metadata"))
			if err != nil || string(meta) != `{"application_id":"gridcraft"}` || r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("Content-Encoding") != "" || r.Header.Get("X-Craft-Session") != "" {
				t.Error("wrong workbook headers")
			}
			if r.ContentLength != size || digest(r.Body) != want {
				t.Error("workbook changed on upload")
			}
			w.WriteHeader(201)
			io.WriteString(w, `{"session_token":"`+secret+`","session_id":"public","application_id":"gridcraft","page_id":"p","generation":"7","version":"1"}`)
		case "POST " + base + "/lease/release":
			raw, _ := io.ReadAll(r.Body)
			if r.Header.Get("X-Craft-Session") != secret || !bytes.Contains(raw, []byte(`"generation":"7"`)) {
				t.Error("release lost issued lease")
			}
			io.WriteString(w, `{"holder":null}`)
		case "POST " + base + "/sessions":
			w.WriteHeader(201)
			io.WriteString(w, `{"session_token":"`+secret+`","session_id":"public"}`)
		case "GET " + base + "/document/versions/1":
			if r.Header.Get("Accept") != "application/octet-stream" || r.Header.Get("X-Craft-Session") != secret {
				t.Error("missing negotiated private read")
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			meta := `{"applicationId":"gridcraft","version":"1","session_token":"` + secret + `"}`
			binary.Write(w, binary.BigEndian, uint32(len(meta)))
			io.WriteString(w, meta)
			f, err := os.Open(input)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			if _, err := io.Copy(w, f); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	guardCLIState(t)
	saveCLIState(t)
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("server: "+server.URL+"\ntoken: page-acceptance-token\nworkspace: "+covWSCli3+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREWSHIP_CONFIG", cfg)
	t.Setenv("HOME", dir)
	out, err := runPageCLI(t, `{"action":"release","generation":"7"}`+"\n", "craft", "initialize", "health", "--application", "sheet", "--file", input)
	if err != nil || !strings.Contains(out, "holder") || strings.Contains(out, secret) {
		t.Fatalf("initialize or release failed: %v", err)
	}
	out, err = runPageCLI(t, "", "craft", "version", "health", "1", "--output", output)
	if err != nil || strings.Contains(out, secret) || !strings.Contains(out, "gridcraft") || fileDigest(output) != want {
		t.Fatalf("version transfer failed: %v", err)
	}
}

func TestCraftCLIWorkbookStdin(t *testing.T) {
	checkTemp := checkUploadScratch(t, "crewship-workbook-*")
	stub := pageStub(t)
	const data = "PK\x03\x04\xff\x00\n"
	stub.OnPost("/api/v1/pages/health/craft/initialize", func(r *http.Request, b []byte) (int, []byte, string) {
		checkTemp(1)
		if string(b) != data || r.ContentLength != int64(len(data)) || r.Header.Get("Content-Type") != craftWorkbookMedia {
			t.Error("stdin changed")
		}
		return 201, []byte(`{"session_token":"` + strings.Repeat("d", 64) + `","session_id":"public","application_id":"gridcraft","page_id":"p","generation":"7","version":"1"}`), "application/json"
	})
	if _, err := runPageCLI(t, data, "craft", "initialize", "health", "--application", "sheet", "--file", "-"); err != nil {
		t.Fatal(err)
	}
	checkTemp(0)
}

func TestCraftWorkbookRejectsInvalidFrame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.xlsx")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	meta := `{"applicationId":"gridcraft","version":"1"}`
	frame := string(binary.BigEndian.AppendUint32(nil, uint32(len(meta)))) + meta
	for _, body := range []string{"\xff\xff\xff\xff", frame[:8], frame, strings.Replace(frame, "1", "2", 1) + "data", frame + "partial"} {
		r := &http.Response{StatusCode: 200, ContentLength: -1, Body: io.NopCloser(strings.NewReader(body))}
		if strings.HasSuffix(body, "partial") {
			r.Body = io.NopCloser(io.MultiReader(strings.NewReader(body), iotest.ErrReader(io.ErrUnexpectedEOF)))
		}
		if err := craftWorkbookVersion(newCraftCommand(), r, "1", path, ""); err == nil {
			t.Fatal("accepted invalid frame")
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "old" {
			t.Fatal("overwrote destination")
		}
	}
}

func TestCraftCLIVersionOutputNegotiation(t *testing.T) {
	stub := pageStub(t)
	const base = "/api/v1/pages/health/craft"
	stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + strings.Repeat("d", 64) + `","session_id":"public"}`), "application/json"
	})
	const payload = "PK\x03\x04\xff\x00"
	stub.OnGet(base+"/document/versions/1", func(*http.Request, []byte) (int, []byte, string) {
		meta := `{"applicationId":"gridcraft","version":"1"}`
		return 200, append(binary.BigEndian.AppendUint32(nil, uint32(len(meta))), meta+payload...), craftWorkbookMedia
	})
	stub.OnGet(base+"/document/versions/2", func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte(`{"applicationId":"wordcraft","version":"2","bytes":"e30="}`), "application/json"
	})
	for version, want := range map[string]string{"1": payload, "2": "{}"} {
		out, err := runPageCLI(t, "", "craft", "version", "health", version, "--output", "-")
		if err != nil || out != want {
			t.Fatalf("version %s stdout changed: %v", version, err)
		}
	}
}

func TestCraftCLIWorkbookCeiling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "huge.xlsx")
	if err := os.WriteFile(path, []byte("PK\x03\x04"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, craftWorkbookLimit+1); err != nil {
		t.Fatal(err)
	}
	_, err := runPageCLI(t, "", "craft", "initialize", "health", "--application", "sheet", "--file", path)
	if err == nil || !strings.Contains(err.Error(), "workbook exceeds") {
		t.Fatalf("missing local size error: %v", err)
	}
}
