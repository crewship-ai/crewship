//go:build linux || darwin

package main

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

// These are conclusions from an independent history review, not flags read
// from the installation or an interface for production authorization.
type history struct {
	instance, nonce                          string
	archive                                  [32]byte
	complete, neverEnrolled, issuedOrPending bool
	knownFingerprint                         string
}

type decision string

const (
	stopBootstrap decision = "restore bootstrap"
	stopUnknown   decision = "unverified history"
	stopLost      decision = "recover original trust"
	stopConflict  decision = "contradictory trust"
	reuseRoot     decision = "preserve recorded trust"
	firstReview   decision = "eligible for separate first issuance approval"
)

func classify(t *testing.T, root string, r *rehearsal, h history) decision {
	t.Helper()
	home := filepath.Join(root, "bootstrap")
	nonce, err := installationNonce(filepath.Join(root, "data/crewship.db"))
	if err != nil || checkInstallation(filepath.Join(home, "installations"), nonce, testInstance) != nil {
		return stopBootstrap
	}
	if checkTree(root, "bootstrap", uint32(os.Geteuid()), uint32(os.Getegid()), func(string) bool { return true }) != nil || checkFiles(root, "bootstrap") != nil {
		return stopBootstrap
	}
	if h.issuedOrPending {
		return stopLost
	}
	if !h.complete || h.instance != testInstance || h.nonce != nonce || h.archive != sha256.Sum256(r.archive) {
		return stopUnknown
	}
	dir := filepath.Join(home, "managed-ipc")
	_, err = os.Lstat(dir)
	if h.knownFingerprint != "" {
		if h.neverEnrolled {
			return stopConflict
		}
		if checkTLS(filepath.Join(home, tlsFile), h.knownFingerprint) != nil {
			return stopLost
		}
		return reuseRoot
	}
	if !h.neverEnrolled {
		return stopUnknown
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return stopConflict
	}
	return firstReview
}

func TestComposeEnrollmentEvidence(t *testing.T) {
	r := newRehearsal(t, false)
	h := history{instance: testInstance, nonce: testNonce, archive: sha256.Sum256(r.archive), complete: true, neverEnrolled: true}
	for _, tc := range []struct {
		name   string
		want   decision
		change func(*history)
	}{
		{"complete independent history", firstReview, func(*history) {}},
		{"history gap", stopUnknown, func(h *history) { h.complete = false }},
		{"no positive evidence", stopUnknown, func(h *history) { h.neverEnrolled = false }},
		{"foreign instance", stopUnknown, func(h *history) { h.instance = testNonce }},
		{"foreign nonce", stopUnknown, func(h *history) { h.nonce = testInstance }},
		{"stale approval", stopUnknown, func(h *history) { h.archive[0] ^= 1 }},
		{"prior enrollment", stopLost, func(h *history) { h.neverEnrolled = false; h.knownFingerprint = testNonce }},
		{"interrupted issuance", stopLost, func(h *history) { h.issuedOrPending = true }},
		{"inconsistent records", stopConflict, func(h *history) { h.knownFingerprint = testNonce }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := h
			tc.change(&evidence)
			before := snapshot(t, r.source)
			if got := classify(t, r.source, r, evidence); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
			if !reflect.DeepEqual(before, snapshot(t, r.source)) {
				t.Fatal("classification mutated source")
			}
		})
	}
	existing := newRehearsal(t, true)
	h.archive = sha256.Sum256(existing.archive)
	if classify(t, existing.source, existing, h) != stopConflict {
		t.Fatal("existing CA treated as first use")
	}
	h.neverEnrolled = false
	h.knownFingerprint = existing.fingerprint
	if classify(t, existing.source, existing, h) != reuseRoot {
		t.Fatal("original CA rejected")
	}
	must(t, os.Remove(filepath.Join(existing.source, "bootstrap", tlsFile)))
	if classify(t, existing.source, existing, h) != stopLost {
		t.Fatal("missing CA treated as first use")
	}
	must(t, os.Rename(filepath.Join(existing.source, "bootstrap"), filepath.Join(existing.source, "missing")))
	if classify(t, existing.source, existing, h) != stopBootstrap {
		t.Fatal("missing bootstrap treated as missing TLS only")
	}
}

func TestComposeFirstEnrollmentRehearsal(t *testing.T) {
	r := newRehearsal(t, false)
	before := snapshot(t, r.source)
	h := history{instance: testInstance, nonce: testNonce, archive: sha256.Sum256(r.archive), complete: true, neverEnrolled: true}
	if classify(t, r.source, r, h) != firstReview {
		t.Fatal("fixture not eligible")
	}
	// Complete an independent source-layout restore before the simulated
	// approval. Never call Load on a restored installation.
	prior := r.unpack(t, false, "")
	if classify(t, prior, r, h) != stopBootstrap {
		t.Fatal("unfinished restore eligible")
	}
	r.finishLegacy(t, prior)
	if classify(t, prior, r, h) != firstReview {
		t.Fatal("unexpected trust in restored source")
	}

	// Model a consumed approval. Only an empty, isolated test directory
	// receives the initial issuance. Its identity survives a staging failure.
	h.issuedOrPending = true
	escrow := t.TempDir()
	id, err := managedipc.Load(escrow)
	must(t, err)
	fp := managedipc.Fingerprint(id.Trust())
	pair, err := os.ReadFile(filepath.Join(escrow, tlsFile))
	must(t, err)
	interrupted := r.unpack(t, true, "data/crewship.db")
	if inspectFixture(interrupted, fp) == nil || classify(t, r.source, r, h) != stopLost {
		t.Fatal("interruption allowed boot or re-issuance")
	}

	target := r.unpack(t, true, "")
	must(t, verifyCopy(target, "data", r.keys))
	must(t, probeStartup(t, target))
	must(t, os.Mkdir(filepath.Join(target, "data/managed-ipc"), 0700))
	dest := filepath.Join(target, "data", tlsFile)
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	must(t, err)
	_, err = f.Write(pair)
	must(t, err)
	must(t, f.Close())
	must(t, checkTLS(dest, fp))
	must(t, os.Remove(filepath.Join(target, "data/recovery-incomplete")))
	must(t, inspectFixture(target, fp))

	// A rollback restores the old layout without injecting the new root.
	rollback := r.unpack(t, false, "")
	r.finishLegacy(t, rollback)
	if _, err := os.Lstat(filepath.Join(rollback, "bootstrap/managed-ipc")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("rollback acquired target trust")
	}
	if classify(t, rollback, r, h) != stopLost {
		t.Fatal("rollback forgot pending issuance")
	}
	if !reflect.DeepEqual(before, snapshot(t, r.source)) {
		t.Fatal("source changed")
	}
}
