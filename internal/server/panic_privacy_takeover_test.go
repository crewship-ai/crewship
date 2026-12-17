package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/crashreport"
)

func TestPanicRecovery_CapabilityPrivacyInCapturedEvent(t *testing.T) {
	synthetic := strings.Repeat("c3", 32)
	for _, tc := range []struct{ name, path, pattern string }{
		{"registered", "/api/v1/public/pages/" + synthetic, "GET /api/v1/public/pages/{token}"},
		{"nested", "/exposed/" + synthetic + "/private-path?token=" + synthetic, "GET /exposed/{token}/{rest...}"},
		{"unmatched", "/unregistered/" + synthetic, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := crashreport.Counts()["other"]
			logger, buf := jsonLogBuf()
			handler := http.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("secret panic payload " + synthetic) }))
			if tc.pattern != "" {
				mux := http.NewServeMux()
				mux.Handle(tc.pattern, handler)
				handler = mux
			}
			response := httptest.NewRecorder()
			panicRecoveryMiddleware(logger, handler).ServeHTTP(response, httptest.NewRequest("GET", tc.path, nil))
			if response.Code != 500 || crashreport.Counts()["other"] != before+1 {
				t.Fatal("panic not captured")
			}
			encoded, err := json.Marshal(crashreport.Counts())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), synthetic) || strings.Contains(string(encoded), "secret panic payload") {
				t.Fatal("captured event contains request/panic secrets")
			}
			if strings.Contains(buf.String(), synthetic) || strings.Contains(buf.String(), "secret panic payload") {
				t.Fatal("local panic log contains request/panic secrets")
			}
		})
	}
}
