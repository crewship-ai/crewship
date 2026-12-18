package skills

import "testing"

// Reserved names and vendors are compared after NFKC folding with format
// characters removed, so a look-alike spelling is refused like the original.
func TestReservedName_FoldsLookAlikes(t *testing.T) {
	ReserveSlugs("zz-reserved-test")
	for _, tc := range []struct {
		name, vendor string
		want         bool
	}{
		{"zz-reserved-test", "", true},
		{"ZZ-Reserved-Test", "", true},
		{"ｚｚ-ｒｅｓｅｒｖｅｄ-ｔｅｓｔ", "", true},
		{"zz-reserved\u200b-test", "", true},
		{" zz-reserved-test\ufeff", "", true},
		{"zz-reserved-tests", "", false},
		{"free-name", "crewship", true},
		{"free-name", "Anthropic", true},
		{"free-name", "ＣＲＥＷＳＨＩＰ", true},
		{"free-name", "crew\u200bship", true},
		{"free-name", "anthro\u00adpic", true},
		{"free-name", "community", false},
		{"free-name", "", false},
		{"", "", false},
	} {
		if got := ReservedName(tc.name, tc.vendor); got != tc.want {
			t.Errorf("ReservedName(%q, %q) = %v, want %v", tc.name, tc.vendor, got, tc.want)
		}
	}
}
