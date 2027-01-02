package api

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

func TestChatUploadRejectsInvalidSizeBeforeOpen(t *testing.T) {
	for _, size := range []int64{-1, maxChatAttachmentBytes + 1} {
		data, err := readChatUpload(&multipart.FileHeader{Size: size})
		if err != multipart.ErrMessageTooLarge || data != nil {
			t.Errorf("size %d: got %d bytes and %v, want size rejection", size, len(data), err)
		}
	}
}

func TestChatUploadBodyCapScope(t *testing.T) {
	const base = "/api/v1/agents/a/chats/"
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{"POST", base + "start", true},
		{"POST", base + "c/attachments", true},
		{"PUT", base + "c/attachments", false},
		{"GET", base + "start", false},
		{"POST", base + "start/", false},
		{"POST", base + "c/attachments/id", false},
		{"POST", base + "c/d/attachments", false},
		{"POST", base + "/attachments", false},
		{"POST", base + "c%2Fd/attachments", false},
		{"POST", "/api/v1/agents//chats/start", false},
		{"POST", "/api/v1/crews/c/issues/i/attachments", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if bodyCapExempt(r) {
			t.Errorf("unexpected exemption without multipart for %s", tc.path)
		}
		r.Header.Set("Content-Type", "multipart/form-data; boundary=example")
		if bodyCapExempt(r) != tc.want {
			t.Errorf("%s %s want exempt=%t", tc.method, tc.path, tc.want)
		}
	}
}

func TestChatUploadRouterLimits(t *testing.T) {
	proxy := newProxyHandlerForTest(t, "")
	db := proxy.db
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	agent, chat := seedChatForAttachment(t, proxy, ws, user)
	const secret = "test-secret-for-jwt-signing-32chars!!"
	limits := ratelimitcfg.New(db)
	router, err := NewRouter(db, secret, newTestLogger(), WithRateLimitStore(limits), WithStoragePath(proxy.storagePath), WithSocketPath("/tmp/chat-upload-test.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer router.Shutdown()
	v, err := auth.NewJWTValidator(secret)
	if err != nil {
		t.Fatal(err)
	}
	session, err := sessions.NewDBStore(db).Create(t.Context(), user, "test", "127.0.0.1", auth.RefreshTokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	token, err := v.IssueAccessToken(user, session.ID, user, "test@example.com")
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/agents/" + agent + "/chats/"
	const mib = 1 << 20
	const limit = int(maxChatAttachmentBytes)
	data := make([]byte, limit+1)
	for _, n := range []int{20_000_000, 30_000_000, 30 * mib, limit} {
		data[n-1] = 42
	}
	type uploadCase struct {
		name  string
		sizes []int
		want  int
	}
	cases := []uploadCase{
		{"twenty", []int{20_000_000}, 201},
		{"thirty", []int{30_000_000}, 201},
		{"thirtyMiB", []int{30 * mib}, 201},
		{"limit", []int{limit}, 201},
		{"over", []int{limit + 1}, 413},
		{"batch", []int{limit, limit}, 201},
		{"batchOver", []int{limit, limit, 1}, 413},
		{"badSecond", []int{1, limit + 1}, 413},
	}
	if os.Getenv("CREWSHIP_TEST_LARGE_XLSX") == "1" {
		cases = append(cases, uploadCase{"configured", []int{81 * mib}, 201})
	}
	for _, tc := range cases {
		if tc.name == "configured" {
			if err := limits.Set(t.Context(), ratelimitcfg.KeyUploadFileMiB, 81, user); err != nil {
				t.Fatal(err)
			}
			data = sizedExcelFile(t, 81*mib, "attached")
		}
		for _, route := range []string{"start", chat + "/attachments"} {
			if len(tc.sizes) > 1 && route != "start" {
				continue
			}
			for _, unknown := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/unknown=%t", tc.name, route, unknown), func(t *testing.T) {
					var body bytes.Buffer
					size := 1024
					for _, n := range tc.sizes {
						size += n
					}
					body.Grow(size)
					mw := multipart.NewWriter(&body)
					key := fmt.Sprintf("upload-%s-%t-%t", tc.name, unknown, route == "start")
					if err := mw.WriteField("client_request_id", key); err != nil {
						t.Fatal(err)
					}
					if route != "start" {
						if err := mw.WriteField("share", "crew"); err != nil {
							t.Fatal(err)
						}
					}
					for i, n := range tc.sizes {
						part, err := mw.CreateFormFile("file", fmt.Sprintf("%s-%d.xlsx", key, i))
						if err != nil {
							t.Fatal(err)
						}
						if _, err = part.Write(data[:n]); err != nil {
							t.Fatal(err)
						}
					}
					if err := mw.Close(); err != nil {
						t.Fatal(err)
					}
					req := httptest.NewRequest(http.MethodPost, base+route+"?workspace_id="+ws, &body)
					if unknown {
						req.ContentLength = -1
					}
					req.Header.Set("Content-Type", mw.FormDataContentType())
					req.Header.Set("Authorization", "Bearer "+token)
					rr := httptest.NewRecorder()
					router.ServeHTTP(rr, req)
					if rr.Code != tc.want {
						t.Fatalf("status %d want %d: %.300s", rr.Code, tc.want, rr.Body.String())
					}
					if tc.want == 413 {
						var rows int
						if err := db.QueryRow("SELECT count(*) FROM attachments WHERE filename LIKE ?", key+"-%").Scan(&rows); err != nil || rows != 0 {
							t.Fatalf("published %d files on refusal: %v", rows, err)
						}
						return
					}
					for i, n := range tc.sizes {
						var id, digest string
						if err := db.QueryRow("SELECT id,sha256 FROM attachments WHERE filename=? AND state=? LIMIT 1", fmt.Sprintf("%s-%d.xlsx", key, i), attachmentStateStored).Scan(&id, &digest); err != nil {
							t.Fatal(err)
						}
						if digest != attachmentDigest(data[:n]) {
							t.Fatal("wrong uploaded digest")
						}
						if route != "start" && tc.name == "thirtyMiB" {
							get := httptest.NewRequest(http.MethodGet, "/api/v1/crews/crew-ipc/shared-files/"+id+"?workspace_id="+ws, nil)
							get.Header.Set("Authorization", "Bearer "+token)
							out := httptest.NewRecorder()
							router.ServeHTTP(out, get)
							if out.Code != 200 || !bytes.Equal(out.Body.Bytes(), data[:n]) {
								t.Fatalf("shared download status %d, size %d", out.Code, out.Body.Len())
							}
						}
					}
				})
			}
		}
	}
}
