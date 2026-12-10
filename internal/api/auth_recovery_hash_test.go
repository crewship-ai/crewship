package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestReset_HashesOutsideTheWriteTransaction(t *testing.T) {
	live := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name         string
		token, email string
		expires      time.Time
		during       string // statement another caller commits while the hash runs
		status       int
		hashes       int
	}{
		{name: "valid", token: "t", email: "hash@example.com", expires: live, status: http.StatusOK, hashes: 1},
		{name: "unknown token", token: "other", email: "hash@example.com", expires: live, status: http.StatusBadRequest},
		{name: "expired token", token: "t", email: "hash@example.com", expires: time.Now().Add(-time.Hour), status: http.StatusBadRequest},
		{name: "account gone", token: "t", email: "nobody@example.com", expires: live, status: http.StatusBadRequest},
		{name: "token spent while hashing", token: "t", email: "hash@example.com", expires: live,
			during: `DELETE FROM verification_tokens`, status: http.StatusBadRequest, hashes: 1},
		{name: "token expired while hashing", token: "t", email: "hash@example.com", expires: live,
			during: `UPDATE verification_tokens SET expires = '2020-01-01T00:00:00Z'`, status: http.StatusBadRequest, hashes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			userID := seedTestUserWithPassword(t, db, "hash@example.com", "originalpw")
			h := newRecoveryHandler(t, db, &stubMailer{configured: true}, nil)
			cov2ARSeedToken(t, db, tc.email, "t", tc.expires)
			hashes := 0
			h.hashPassword = func(password []byte, cost int) ([]byte, error) {
				hashes++
				if n := db.Stats().InUse; n != 0 {
					t.Errorf("%d database connections held while hashing", n)
				} else if tc.during != "" {
					execOrFatal(t, db, tc.during)
				}
				return bcrypt.GenerateFromPassword(password, cost)
			}
			rr := httptest.NewRecorder()
			h.Reset(rr, cov2ARResetReq(tc.token, "brandnewpw12"))
			if rr.Code != tc.status || hashes != tc.hashes {
				t.Fatalf("status = %d after %d hashes, want %d after %d; body = %s", rr.Code, hashes, tc.status, tc.hashes, rr.Body.String())
			}
			want := "originalpw"
			if tc.status == http.StatusOK {
				want = "brandnewpw12"
			}
			var stored string
			if err := db.QueryRow(`SELECT hashed_password FROM users WHERE id = ?`, userID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if err := bcrypt.CompareHashAndPassword([]byte(stored), []byte(want)); err != nil {
				t.Errorf("stored password is not %q: %v", want, err)
			}
		})
	}
}

// One link sent many times at once must not buy a bcrypt per request.
func TestReset_ParallelRedemptionsHashOnce(t *testing.T) {
	db := setupTestDB(t)
	seedTestUserWithPassword(t, db, "once@example.com", "originalpw")
	h := newRecoveryHandler(t, db, &stubMailer{configured: true}, nil)
	cov2ARSeedToken(t, db, "once@example.com", "once", time.Now().Add(time.Hour))
	var hashes, accepted atomic.Int32
	h.hashPassword = func(password []byte, cost int) ([]byte, error) {
		hashes.Add(1)
		return bcrypt.GenerateFromPassword(password, cost)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			rr := httptest.NewRecorder()
			h.Reset(rr, cov2ARResetReq("once", "brandnewpw12"))
			if rr.Code == http.StatusOK {
				accepted.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	if hashes.Load() != 1 || accepted.Load() != 1 {
		t.Errorf("%d hashes and %d accepted, want 1 and 1", hashes.Load(), accepted.Load())
	}
}
