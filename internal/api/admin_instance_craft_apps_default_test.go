package api

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// craftAutoInstallRouter is a router whose Word and Sheet are pinned, on by
// default and not installed; install is the package download.
func craftAutoInstallRouter(t *testing.T, policy *craftapps.Policy, autoInstall bool, install CraftComponentInstall) (*Router, *CraftAppsAdminHandler) {
	t.Helper()
	first, longest := craftInstallRetryFirst, craftInstallRetryMax
	craftInstallRetryFirst, craftInstallRetryMax = 5*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { craftInstallRetryFirst, craftInstallRetryMax = first, longest })
	f, _, _ := craftNativeHTTPFixture(t)
	router, err := NewRouter(f.db, "native-agent-task-original-secret-32", newTestLogger(), WithCraftNativeHTTP(CraftNativeHTTPConfig{
		Enabled: true, Install: install, AutoInstall: autoInstall, Policy: policy,
		Components: map[string]craftapps.Component{
			craftapps.Word:  {Reason: craftapps.ReasonNotInstalled},
			craftapps.Sheet: {Reason: craftapps.ReasonNotInstalled},
		},
		newOwnerClock: workingClock(t)}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	return router, &CraftAppsAdminHandler{r: router}
}

type recordedInstalls struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordedInstalls) add(app string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, app)
	n := 0
	for _, c := range r.calls {
		if c == app {
			n++
		}
	}
	return n
}

func (r *recordedInstalls) count(app string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c == app {
			n++
		}
	}
	return n
}

func waitCraft(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A fresh install: every pinned application is on by default and is
// downloaded at startup, except one an administrator turned off, which stays
// off and is not downloaded.
func TestStartCraftInstallsInstallsDefaultOnButNotAdminOff(t *testing.T) {
	word := testCraftProfile(t, craftapps.Word, true)
	var installs recordedInstalls
	install := func(_ context.Context, app string, archive io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
		installs.add(app)
		if archive != nil || app != craftapps.Word {
			return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("unexpected install of " + app)
		}
		return word, craftapps.Component{Available: true, Runtime: craftengine.RuntimeWASM, EngineSHA256: word.Engine.SHA256(), EditorBundle: word.EditorBundle}, nil
	}
	policy := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Word: true, craftapps.Sheet: true}}
	router, h := craftAutoInstallRouter(t, policy, true, install)
	// The administrator turned Sheet off on an earlier version.
	if _, _, err := policy.Set(t.Context(), router.db, craftapps.Sheet, craftapps.Disabled, "admin", 0); err != nil {
		t.Fatal(err)
	}
	router.StartCraftInstalls()
	waitCraft(t, "Word installed", func() bool { return h.component(craftapps.Word).Available })
	v, err := h.view(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range v.Applications {
		switch a.ID {
		case craftapps.Word:
			if a.State != craftapps.StateReady || a.Desired != craftapps.Enabled || a.Source != craftapps.SourceDefault {
				t.Fatalf("Word = %+v", a)
			}
		case craftapps.Sheet:
			if a.Desired != craftapps.Disabled || a.Source != craftapps.SourceAdmin || a.Reason != craftapps.ReasonNotInstalled {
				t.Fatalf("Sheet = %+v", a)
			}
		}
	}
	if v.Agents.Desired != craftapps.Disabled {
		t.Fatalf("agents defaulted on: %+v", v.Agents)
	}
	time.Sleep(50 * time.Millisecond) // a few retry periods
	if installs.count(craftapps.Word) != 1 || installs.count(craftapps.Sheet) != 0 {
		t.Fatalf("installs = %v", installs.calls)
	}
}

// Offline: startup does not wait for the download, Admin shows the failure
// and why, and the server keeps retrying until the package arrives.
func TestStartCraftInstallsOfflineDoesNotBlockAndRetries(t *testing.T) {
	word := testCraftProfile(t, craftapps.Word, true)
	var installs recordedInstalls
	offline := make(chan struct{})
	install := func(ctx context.Context, app string, _ io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
		if app != craftapps.Word {
			return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("not reachable")
		}
		if installs.add(app) < 3 {
			<-offline // the first attempt hangs until the test lets it fail
			return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("dial tcp: network is unreachable")
		}
		return word, craftapps.Component{Available: true, Runtime: craftengine.RuntimeWASM, EngineSHA256: word.Engine.SHA256(), EditorBundle: word.EditorBundle}, nil
	}
	policy := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Word: true}}
	router, h := craftAutoInstallRouter(t, policy, true, install)
	started := time.Now()
	router.StartCraftInstalls()
	if time.Since(started) > time.Second {
		t.Fatal("StartCraftInstalls waited for the download")
	}
	waitCraft(t, "Word installing", func() bool { return h.component(craftapps.Word).Reason == craftapps.ReasonInstalling })
	close(offline)
	waitCraft(t, "Word installed after retries", func() bool { return h.component(craftapps.Word).Available })
	if n := installs.count(craftapps.Word); n != 3 {
		t.Fatalf("Word attempts = %d, want 3", n)
	}
	// Sheet is not pinned on by default here and is never attempted.
	if c := h.component(craftapps.Sheet); c.Reason != craftapps.ReasonNotInstalled {
		t.Fatalf("Sheet = %+v", c)
	}
}

// A failed download leaves Admin a clear state with the error, which the
// Install button (Retry) can try again at once.
func TestStartCraftInstallsFailureShowsInAdmin(t *testing.T) {
	install := func(context.Context, string, io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
		return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("dial tcp: network is unreachable")
	}
	policy := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Word: true}}
	router, h := craftAutoInstallRouter(t, policy, true, install)
	craftInstallRetryFirst = time.Hour // only the first attempt runs in this test
	router.StartCraftInstalls()
	waitCraft(t, "Word failed", func() bool { return h.component(craftapps.Word).Reason == craftapps.ReasonInstallFailed })
	c := h.component(craftapps.Word)
	if c.Detail == "" || !h.installable(craftapps.Word) {
		t.Fatalf("after a failed download = %+v", c)
	}
}

// Without a download address (or with AutoInstall off) startup installs
// nothing; the administrator installs from Admin or a file.
func TestStartCraftInstallsNeedsAutoInstall(t *testing.T) {
	var installs recordedInstalls
	install := func(_ context.Context, app string, _ io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
		installs.add(app)
		return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("unused")
	}
	policy := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Word: true, craftapps.Sheet: true}}
	router, h := craftAutoInstallRouter(t, policy, false, install)
	router.StartCraftInstalls()
	time.Sleep(50 * time.Millisecond)
	if n := installs.count(craftapps.Word) + installs.count(craftapps.Sheet); n != 0 || h.component(craftapps.Word).Reason != craftapps.ReasonNotInstalled {
		t.Fatalf("installed without AutoInstall: %d attempts", n)
	}
}

// Documents that cannot open without their package come first.
func TestStartCraftInstallsStartsWithDocumentsThatCannotOpen(t *testing.T) {
	order := craftInstallOrder()
	if want := []string{craftapps.Sheet, craftapps.CAD, craftapps.Fig, craftapps.Word, craftapps.PDF}; !slices.Equal(order[:len(want)], want) {
		t.Fatalf("order = %v", order)
	}
	sorted, all := slices.Sorted(slices.Values(order)), slices.Sorted(slices.Values(craftapps.Applications))
	if !slices.Equal(sorted, all) {
		t.Fatalf("order %v is not every application once: %v", sorted, all)
	}

	var installs recordedInstalls
	install := func(_ context.Context, app string, _ io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
		installs.add(app)
		return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("offline")
	}
	policy := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Word: true, craftapps.Sheet: true}}
	router, h := craftAutoInstallRouter(t, policy, true, install)
	craftInstallRetryFirst = time.Hour // one round
	router.StartCraftInstalls()
	waitCraft(t, "both attempts", func() bool { return h.component(craftapps.Word).Reason == craftapps.ReasonInstallFailed })
	installs.mu.Lock()
	defer installs.mu.Unlock()
	if !slices.Equal(installs.calls, []string{craftapps.Sheet, craftapps.Word}) {
		t.Fatalf("installed in the order %v", installs.calls)
	}
}
