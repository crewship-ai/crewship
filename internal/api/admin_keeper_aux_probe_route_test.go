package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/keepercfg"
	"github.com/crewship-ai/crewship/internal/llm"
)

// Asking an evaluator's model a question costs money, so only an instance
// administrator does it. A workspace role, OWNER included, never dials it.
func TestKeeperAuxProbeRoute(t *testing.T) {
	f := newInstanceFixture(t) // boss: instance admin; carol: OWNER of ws-new
	carol := mintTokenFor(t, f.db, "carol", "auxprobecarol00000000000000")
	model := fakeOllama(t, fakeOllamaOpts{models: []string{"judge:1b"}, chatAnswer: `{"decision":"DENY","reason":"no bound credential","risk":8}`})
	var asked atomic.Int32
	counted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		model.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(counted.Close)

	aux := keepercfg.NewAuxStore(f.db, llm.AuxiliaryModels{})
	if err := aux.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	provider, name := keepercfg.ProviderOllama, "judge:1b"
	if _, err := aux.Apply(t.Context(), "curator", keepercfg.AuxPatch{Provider: &provider, Model: &name}, "boss"); err != nil {
		t.Fatal(err)
	}
	judge := keepercfg.New(f.db, keepercfg.Defaults{EndpointURL: counted.URL, Model: name})
	if err := judge.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithKeeperSettings(judge), WithKeeperAuxSettings(aux))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	f.r = r
	const path = "/api/v1/admin/keeper/aux/curator/probe"

	wantCode(t, f.do(f.wsAdmin, http.MethodPost, path+"?workspace_id=ws-old", ""), http.StatusForbidden, "probe as a workspace ADMIN")
	wantCode(t, f.do(carol, http.MethodPost, path+"?workspace_id=ws-new", ""), http.StatusForbidden, "probe as the OWNER of another workspace")
	wantCode(t, f.do(f.boss, http.MethodPost, "/api/v1/admin/keeper/aux/unknown/probe", ""), http.StatusBadRequest, "probe an unknown evaluator")
	if n := asked.Load(); n != 0 {
		t.Fatalf("refused requests asked the model %d times", n)
	}
	w := f.do(f.boss, http.MethodPost, path, "")
	wantCode(t, w, http.StatusOK, "probe")
	var out judgeTestResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.Model != name || out.Decision != "DENY" || asked.Load() == 0 {
		t.Fatalf("probe: %+v, model asked %d times", out, asked.Load())
	}
}
