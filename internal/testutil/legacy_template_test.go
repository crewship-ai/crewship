package testutil

import "testing"

func TestBeforeWaitpointIdentitiesCopiesArePrivate(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "")
	first := BeforeWaitpointIdentities(t)
	if _, err := first.Exec("CREATE TABLE private_change(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	second := BeforeWaitpointIdentities(t)
	var n int
	if err := second.QueryRow(`SELECT
 (SELECT count(*) FROM sqlite_schema WHERE name='private_change') +
 (SELECT count(*) FROM _migrations WHERE name='convert_waitpoint_identities')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("unexpected private change or waitpoint migration in second copy: %d, %v", n, err)
	}
}
