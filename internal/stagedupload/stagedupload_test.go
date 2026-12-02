package stagedupload

import "testing"

func TestKey(t *testing.T) {
	cases := []struct {
		crew, key, want string
		ok              bool
	}{
		{"c1", "c1/alex/attachments/chat/a1/x.png", ".staged-uploads/c1/alex/attachments/chat/a1/x.png", true},
		{"c1", "c1/alex/attachments/chat/x.png", ".staged-uploads/c1/alex/attachments/chat/x.png", true},
		{"c1", "c1/alex/notes.md", "", false},
		{"c1", "c2/alex/attachments/chat/x.png", "", false},
		{"c1", "c1/alex/attachments/../../x/attachments/y", "", false},
		{"c1", "crews/c1/shared/attachments/a/b", "", false},
		{"..", "../alex/attachments/chat/x", "", false},
	}
	for _, c := range cases {
		got, ok := Key(c.crew, c.key)
		if got != c.want || ok != c.ok {
			t.Errorf("Key(%q, %q) = %q %v, want %q %v", c.crew, c.key, got, ok, c.want, c.ok)
		}
	}
}
