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

func TestPrivateArtifactContextCopiesArePrivate(t *testing.T) {
	first := BeforePrivateArtifactContext(t)
	if _, err := first.Exec("ALTER TABLE chats ADD COLUMN private_artifact_author_user_id TEXT"); err != nil {
		t.Fatal(err)
	}
	second := BeforePrivateArtifactContext(t)
	var n, fk int
	if err := second.QueryRow(`SELECT count(*), (SELECT foreign_keys FROM pragma_foreign_keys)
 FROM pragma_table_info('chats') WHERE name='private_artifact_author_user_id'`).Scan(&n, &fk); err != nil || n != 0 || fk != 1 || second.Stats().MaxOpenConnections != 1 {
		t.Fatalf("legacy chats copy: marker columns=%d foreign_keys=%d pool=%d err=%v", n, fk, second.Stats().MaxOpenConnections, err)
	}
}
