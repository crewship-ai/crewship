package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

func TestAStartThatCannotBeCheckedSaysWhetherToTryAgain(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"busy":        {pipeline.NewStartCheckFailed(context.DeadlineExceeded), http.StatusServiceUnavailable, "start_check_unavailable"},
		"broken":      {pipeline.NewStartCheckFailed(errors.New("no such table: secret_name")), http.StatusInternalServerError, "start_check_failed"},
		"not a check": {errors.New("boom"), http.StatusOK, ""},
	} {
		rr := httptest.NewRecorder()
		answered := writeForeignAuthorCrew(rr, fmt.Errorf("start: %w", c.err))
		if answered != (c.code != "") || rr.Code != c.status || !strings.Contains(rr.Body.String(), c.code) || strings.Contains(rr.Body.String(), "secret_name") {
			t.Errorf("%s: %v %d %s", name, answered, rr.Code, rr.Body)
		}
		if again := rr.Header().Get("Retry-After") != ""; again != (c.status == http.StatusServiceUnavailable) {
			t.Errorf("%s: Retry-After %v", name, again)
		}
	}
}
