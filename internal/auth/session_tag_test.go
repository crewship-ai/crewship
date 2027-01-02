package auth

import (
	"strings"
	"testing"
)

const tagSecret = "session-tag-test-secret-0123456789abcdef"

func tagValidator(t *testing.T, secret string) *JWTValidator {
	t.Helper()
	v, err := NewJWTValidator(secret)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSessionTagIsTheSameOnEveryReplicaAndAfterARestart(t *testing.T) {
	first, second := tagValidator(t, tagSecret), tagValidator(t, tagSecret)
	tag := first.SessionTag("session-a")
	if tag == "" || second.SessionTag("session-a") != tag || !second.IsSessionTag(tag, "session-a") {
		t.Fatalf("another process with the same secret does not know the tag %q", tag)
	}
	// Pinned: a page opened before an upgrade keeps its tag.
	if want := "Xa2DJd5qMlMPMpskHXhJhceMlM-ItobKSfHCnUE9xdw"; tag != want {
		t.Fatalf("tag = %q, want %q", tag, want)
	}
	if strings.Contains(tag, "session-a") {
		t.Fatal("the tag shows the session id")
	}
}

func TestSessionTagDiffersBySessionAndSecret(t *testing.T) {
	v := tagValidator(t, tagSecret)
	tag := v.SessionTag("session-a")
	if v.IsSessionTag(tag, "session-b") {
		t.Fatal("the tag of one session names another")
	}
	if tagValidator(t, tagSecret+"-rotated").IsSessionTag(tag, "session-a") {
		t.Fatal("the tag survived a change of the secret")
	}
	for _, bad := range []string{"", "session-a", tag[:len(tag)-1], tag + "A"} {
		if v.IsSessionTag(bad, "session-a") {
			t.Fatalf("%q was accepted", bad)
		}
	}
	if v.SessionTag("") != "" || v.IsSessionTag("", "") || (*JWTValidator)(nil).IsSessionTag(tag, "session-a") {
		t.Fatal("no session has a tag")
	}
}
