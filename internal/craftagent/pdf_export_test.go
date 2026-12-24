package craftagent

import "testing"

func TestMissingTextIgnoresOrderAndCase(t *testing.T) {
	for _, c := range []struct {
		want, got      string
		missing, total int
	}{
		{"Faktura č. 12", "12 FAKTURA č.\n• x", 0, 10},
		{"konﬁgurace", "konfigurace", 0, 11},
		{"abc", "ab", 1, 3},
		{"aab", "ab ", 1, 3},
		{" .\ufffc", "", 0, 0},
	} {
		if missing, total := MissingText(c.want, c.got); missing != c.missing || total != c.total {
			t.Errorf("%q in %q: %d of %d", c.want, c.got, missing, total)
		}
	}
}
