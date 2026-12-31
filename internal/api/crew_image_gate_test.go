package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/crewstart"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// EnsureCrewImage is the gate crewstart consults on every crew start
// (cmd_start wires it). The paths that reach it know only the crew id — a
// routine step, a scheduled run, a webhook — so it resolves the workspace
// itself, then waits for the build exactly like a dispatch would.

func TestEnsureCrewImageWaitsForTheBuildOfACrewWithoutAnImage(t *testing.T) {
	h := newTestProvisioningHandler(t)
	h.provisioner = testProvisioner()
	userID := seedTestUser(t, h.db)
	wsID := seedTestWorkspace(t, h.db, userID)
	crewID := seedCrewRow(t, h.db, "crew-gate-build", wsID, "G", "gate-build")

	_, err := awaitCrewImageBuild(t, h, crewID, nil, "")
	if err != nil {
		t.Fatalf("want nil once the build completes, got %v", err)
	}
}

// Keep the build running until the gate has reached the wait for completion.
// With real sleeps a slow database lookup could outlast the fixture and
// the gate would enqueue an entirely new build.
func awaitCrewImageBuild(t *testing.T, h *ProvisioningHandler, crewID string, failure error, image string) (string, error) {
	t.Helper()
	type result struct {
		image string
		err   error
	}
	var got result
	synctest.Test(t, func(t *testing.T) {
		job := &ProvisionJob{CrewID: crewID, Status: "running", StartedAt: time.Now()}
		h.mu.Lock()
		h.jobs[crewID] = job
		h.mu.Unlock()
		done := make(chan result, 1)
		go func() {
			img, err := h.EnsureCrewImage(t.Context(), crewID)
			done <- result{img, err}
		}()
		synctest.Wait()
		// The gate must remain blocked while the job is running.
		time.Sleep(15 * time.Millisecond)
		synctest.Wait()
		select {
		case early := <-done:
			t.Fatalf("gate returned (%q, %v) before the build finished", early.image, early.err)
		default:
		}
		if image != "" {
			if _, err := h.db.Exec(`UPDATE crews SET cached_image = ? WHERE id = ?`, image, crewID); err != nil {
				t.Fatal(err)
			}
		}
		h.mu.Lock()
		if h.jobs[crewID] != job {
			h.mu.Unlock()
			t.Fatal("gate replaced the running build")
		}
		if failure == nil {
			job.finishLocked("completed")
		}
		h.mu.Unlock()
		if failure != nil {
			h.markJobFailed(job, "", failure)
		}
		synctest.Wait()
		select {
		case got = <-done:
		default:
			t.Fatal("image gate still waiting after the build finished")
		}
	})
	return got.image, got.err
}

func TestEnsureCrewImageReportsAFailedBuild(t *testing.T) {
	h := newTestProvisioningHandler(t)
	h.provisioner = testProvisioner()
	userID := seedTestUser(t, h.db)
	wsID := seedTestWorkspace(t, h.db, userID)
	crewID := seedCrewRow(t, h.db, "crew-gate-fail", wsID, "G", "gate-fail")
	_, err := awaitCrewImageBuild(t, h, crewID, errors.New("npm ERR"), "")
	if err == nil || !strings.Contains(err.Error(), "environment setup failed") || strings.Contains(err.Error(), "npm ERR") {
		t.Fatalf("err = %v, want the build failure without its output", err)
	}
	// What a real build leaves in the job arrives whole: the step and the kind.
	for i, failure := range []error{
		setupfail.Exit("postCreateCommand", "", 7, "MARK: no space left on device", nil).At(2, 3),
		setupfail.AtStep("image_build", errors.New("npm ERR MARK")),
	} {
		crew := seedCrewRow(t, h.db, fmt.Sprintf("crew-gate-real-%d", i), wsID, "G", fmt.Sprintf("gate-real-%d", i))
		_, err := awaitCrewImageBuild(t, h, crew, failure, "")
		if err == nil || !strings.HasSuffix(err.Error(), safeSetupError(failure).Error()) || !strings.Contains(err.Error(), " at step ") || strings.Contains(err.Error(), "MARK") {
			t.Errorf("err = %v, want %v", err, failure)
		}
	}
}

func TestEnsureCrewImageLeavesUnknownAndDeletedCrewsToTheStart(t *testing.T) {
	h := newTestProvisioningHandler(t)
	h.provisioner = testProvisioner()
	userID := seedTestUser(t, h.db)
	wsID := seedTestWorkspace(t, h.db, userID)
	crewID := seedCrewRow(t, h.db, "crew-gate-del", wsID, "G", "gate-del")
	if _, err := h.db.Exec(`UPDATE crews SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?`, crewID); err != nil {
		t.Fatalf("delete crew: %v", err)
	}
	for _, id := range []string{"no-such-crew", crewID} {
		if img, err := h.EnsureCrewImage(context.Background(), id); err != nil || img != "" {
			t.Errorf("crew %s: want (\"\", nil) — nothing to provision against, got (%q, %v)", id, img, err)
		}
		h.mu.Lock()
		job := h.jobs[id]
		h.mu.Unlock()
		if job != nil {
			t.Errorf("crew %s: a build was enqueued", id)
		}
	}
}

func TestEnsureCrewImageIsANoOpWithoutProvisioning(t *testing.T) {
	var h *ProvisioningHandler
	if _, err := h.EnsureCrewImage(context.Background(), "x"); err != nil {
		t.Fatalf("nil handler: %v", err)
	}
}

// After the image gate, crewstart refuses any completer error that is not
// marked partial. An undecodable services column must stay partial, or every
// crew with a broken services_json would stop starting at all.
func TestCompleterMarksUnresolvedServicesAsAPartialConfig(t *testing.T) {
	h := newTestProvisioningHandler(t)
	userID := seedTestUser(t, h.db)
	wsID := seedTestWorkspace(t, h.db, userID)
	crewID := seedCrewRow(t, h.db, "crew-gate-partial", wsID, "P", "gate-partial")
	if _, err := h.db.Exec(`UPDATE crews SET cached_image = ?, services_json = ? WHERE id = ?`,
		"crewship-cache:partial", `[{"name":`, crewID); err != nil {
		t.Fatal(err)
	}
	resolved, err := NewCrewConfigCompleter(h.db).CompleteCrewConfig(context.Background(), provider.CrewConfig{ID: crewID})
	if !errors.Is(err, ErrCrewServicesUnresolved) || !errors.Is(err, crewstart.ErrPartialConfig) {
		t.Fatalf("err = %v, want ErrCrewServicesUnresolved marked crewstart.ErrPartialConfig", err)
	}
	if resolved.CachedImage != "crewship-cache:partial" {
		t.Errorf("CachedImage = %q, want the resolved image alongside the partial error", resolved.CachedImage)
	}
}

func TestEnsureCrewImageReturnsTheImageAfterTheBuild(t *testing.T) {
	// The tag the build wrote is what the gate hands to a caller without a
	// completer; the one the crew had before the build is stale.
	h := newTestProvisioningHandler(t)
	h.provisioner = testProvisioner()
	userID := seedTestUser(t, h.db)
	wsID := seedTestWorkspace(t, h.db, userID)
	crewID := seedCrewRow(t, h.db, "crew-gate-tag", wsID, "G", "gate-tag")
	img, err := awaitCrewImageBuild(t, h, crewID, nil, "crewship-cache:rebuilt")
	if err != nil || img != "crewship-cache:rebuilt" {
		t.Fatalf("EnsureCrewImage = (%q, %v), want crewship-cache:rebuilt", img, err)
	}
}

func TestEnsureProvisionedWaitersHaveIndependentDeadlines(t *testing.T) {
	h := newTestProvisioningHandler(t)
	h.provisioner = testProvisioner()
	ws := seedTestWorkspace(t, h.db, seedTestUser(t, h.db))
	crew := seedCrewRow(t, h.db, "crew-wait", ws, "Wait", "wait")
	synctest.Test(t, func(t *testing.T) {
		job := &ProvisionJob{CrewID: crew, Status: "running"}
		h.mu.Lock()
		h.jobs[crew] = job
		h.mu.Unlock()
		wait := func(ctx context.Context, timeout time.Duration) <-chan error {
			result := make(chan error, 1)
			go func() { result <- h.EnsureProvisioned(ctx, crew, ws, timeout) }()
			synctest.Wait()
			return result
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first, second := wait(t.Context(), 0), wait(t.Context(), 0)
		short, canceled := wait(t.Context(), time.Second), wait(ctx, 0)
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
		if err := <-short; err == nil || !strings.Contains(err.Error(), "did not finish within 1s") {
			t.Fatalf("timeout: %v", err)
		}
		h.mu.Lock()
		job.finishLocked("completed")
		h.mu.Unlock()
		synctest.Wait()
		for _, result := range []<-chan error{first, second} {
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("completion did not wake every remaining waiter")
			}
		}
	})
}

func TestProvisionWaitAcrossAheadReplacement(t *testing.T) {
	for _, timing := range []string{"before registration", "after wake"} {
		for _, ready := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ready=%t", timing, ready), func(t *testing.T) {
				h, _, _, ws := aheadRig(t)
				crew := seedCrewRow(t, h.db, "crew-next", ws, "Next", "next")
				synctest.Test(t, func(t *testing.T) {
					a := &ProvisionJob{CrewID: crew, Status: "running"}
					b := &ProvisionJob{CrewID: crew, Status: "running", ahead: &aheadBuild{}}
					h.mu.Lock()
					h.jobs[crew] = a
					h.mu.Unlock()
					res, err := h.EnqueueForCrew(t.Context(), crew, ws)
					if err != nil || res.job != a {
						t.Fatalf("join A: %v", err)
					}
					result := make(chan error, 1)
					start := func() {
						go func() { result <- h.waitForProvisionJob(t.Context(), res.job, ws, time.Minute) }()
						synctest.Wait()
					}
					if timing == "after wake" {
						start()
					}
					if ready {
						mustExec(t, h.db, "UPDATE crews SET cached_image='image-a' WHERE id=?", crew)
					}
					h.mu.Lock()
					a.finishLocked("completed")
					h.jobs[crew] = b
					h.mu.Unlock()
					if timing == "before registration" {
						start()
					}
					synctest.Wait()
					withdrawn := h.withdrawAhead(b, errNoRoomAhead)
					if withdrawn != ready {
						t.Errorf("B withdrawn = %t, want %t", withdrawn, ready)
					}
					if ready {
						// With B gone, even a completed C cannot wake a waiter
						// stranded on B's channel.
						h.mu.Lock()
						h.jobs[crew] = &ProvisionJob{CrewID: crew, Status: "completed"}
						h.mu.Unlock()
					} else {
						select {
						case <-result:
							t.Fatal("returned before replacement was ready")
						default:
						}
						h.mu.Lock()
						b.finishLocked("completed")
						h.mu.Unlock()
					}
					synctest.Wait()
					select {
					case err := <-result:
						if err != nil {
							t.Fatal(err)
						}
					default:
						t.Fatal("waiter stranded on the replacement")
					}
				})
			})
		}
	}
}

type blockedImageInspect struct{ started chan struct{} }

func (tr blockedImageInspect) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/images/image-a/json") {
		return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
	}
	close(tr.started)
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestProvisionWaitCanceledDuringReplacementInspect(t *testing.T) {
	for _, mode := range []string{"deadline", "parent cancellation"} {
		t.Run(mode, func(t *testing.T) {
			h, _, _, ws := aheadRig(t)
			crew := seedCrewRow(t, h.db, "crew-inspect", ws, "Inspect", "inspect")
			mustExec(t, h.db, "UPDATE crews SET cached_image='image-a' WHERE id=?", crew)
			synctest.Test(t, func(t *testing.T) {
				tr := blockedImageInspect{started: make(chan struct{})}
				cli, err := client.New(client.WithAPIVersion("1.45"), client.WithHTTPClient(&http.Client{Transport: tr}))
				if err != nil {
					t.Fatal(err)
				}
				defer cli.Close()
				h.docker = cli
				a := &ProvisionJob{CrewID: crew, Status: "completed"}
				h.mu.Lock()
				h.jobs[crew] = &ProvisionJob{CrewID: crew, Status: "running", ahead: &aheadBuild{}}
				h.mu.Unlock()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() { result <- h.waitForProvisionJob(ctx, a, ws, time.Second) }()
				select {
				case <-tr.started:
				case err := <-result:
					t.Fatalf("did not inspect image: %v", err)
				}
				if mode == "parent cancellation" {
					cancel()
					if err := <-result; !errors.Is(err, context.Canceled) {
						t.Fatalf("want cancellation, got %v", err)
					}
				} else if err := <-result; err == nil || !strings.Contains(err.Error(), "did not finish within 1s") {
					t.Fatalf("want timeout, got %v", err)
				}
			})
		})
	}
}
