package encryption

import (
	"sync"
	"sync/atomic"
)

// Decrypt observation is a test seam for the credentials v2 delivery
// invariant ("every delivery decides before it decrypts"): a test registers
// an observer and proves that a refused delivery never asks Decrypt to open
// the credential's envelope. Production code never registers one; with no
// observer the cost is one atomic load per decrypt.

var (
	decryptObserverCount atomic.Int32
	decryptObserversMu   sync.RWMutex
	decryptObservers     = map[int]func(envelope string){}
	decryptObserverSeq   int
)

// ObserveDecryptsForTesting calls fn with every envelope Decrypt,
// DecryptIfEncrypted or DecryptWithKeys is asked to open, before it is
// opened, until restore is called. Observers from parallel tests all see
// every call, so fn should filter by the envelopes its own test seeded.
// Tests only.
func ObserveDecryptsForTesting(fn func(envelope string)) (restore func()) {
	decryptObserversMu.Lock()
	decryptObserverSeq++
	id := decryptObserverSeq
	decryptObservers[id] = fn
	decryptObserverCount.Add(1)
	decryptObserversMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			decryptObserversMu.Lock()
			delete(decryptObservers, id)
			decryptObserverCount.Add(-1)
			decryptObserversMu.Unlock()
		})
	}
}

func notifyDecrypt(envelope string) {
	if decryptObserverCount.Load() == 0 {
		return
	}
	decryptObserversMu.RLock()
	fns := make([]func(string), 0, len(decryptObservers))
	for _, fn := range decryptObservers {
		fns = append(fns, fn)
	}
	decryptObserversMu.RUnlock()
	for _, fn := range fns {
		fn(envelope)
	}
}
