package blobhold

import (
	"testing"
	"time"
)

func removalAllowed() bool {
	done, ok := BeginRemoval()
	if ok {
		done()
	}
	return ok
}

func TestOverlappingHoldsStopRemovalsUntilTheLastRelease(t *testing.T) {
	if !removalAllowed() {
		t.Fatal("removal refused without a hold")
	}
	first, second := Hold(), Hold()
	first()
	first()
	if removalAllowed() {
		t.Fatal("removal allowed while the second hold is taken")
	}
	second()
	if !removalAllowed() {
		t.Fatal("removal refused after the last release")
	}
}

func TestHoldWaitsForARemovalUnderWay(t *testing.T) {
	done, ok := BeginRemoval()
	if !ok {
		t.Fatal("removal refused without a hold")
	}
	held := make(chan func(), 1)
	go func() { held <- Hold() }()
	select {
	case release := <-held:
		release()
		done()
		t.Fatal("hold taken in the middle of a removal")
	case <-time.After(50 * time.Millisecond):
	}
	done()
	release := <-held
	defer release()
	if removalAllowed() {
		t.Fatal("removal allowed during the hold")
	}
}
