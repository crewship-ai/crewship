package composio

import "testing"

func TestToolsHash(t *testing.T) {
	want := ToolsHash([]string{"GMAIL_FETCH_EMAILS", "GMAIL_SEND_EMAIL"})
	if got := ToolsHash([]string{" gmail_send_email", "GMAIL_FETCH_EMAILS", "", "GMAIL_FETCH_EMAILS"}); got != want {
		t.Errorf("order, case and repeats changed the hash: %s, want %s", got, want)
	}
	for _, other := range [][]string{nil, {"GMAIL_FETCH_EMAILS"}, {"GMAIL_FETCH_EMAILS", "GMAIL_LIST_THREADS"}, {"GMAIL_FETCH_EMAILSGMAIL_SEND_EMAIL"}} {
		if ToolsHash(other) == want {
			t.Errorf("%v has the hash of another list", other)
		}
	}
}
