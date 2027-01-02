package wordcraft

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// The agent is told what the person can do only where it helps: a new upload
// still loses extension markup, so it promises no edits then.
func TestImportDroppedDetailAdvises(t *testing.T) {
	const mark = "http://schemas.openxmlformats.org/wordprocessingml/2006/main#trPr/ins"
	const again, edit = "accept or reject those in Word and attach the file to a chat again", "you can edit the new document"
	for name, c := range map[string]struct {
		names       []string
		again, edit bool
		unchecked   string
	}{
		"tracked rows":     {[]string{mark}, true, true, ""},
		"extension markup": {[]string{"urn:x-zz"}, false, false, ""},
		"both":             {[]string{"urn:x-zz", mark}, true, false, ""},
		"unchecked":        {[]string{mooring.UncheckedTableMark}, false, false, "could not be checked in full. The person"},
		"mark, unchecked":  {[]string{mark, mooring.UncheckedTableMark}, true, false, "Nobody could check"},
	} {
		why, _ := importDroppedDetail([]mooring.WordDroppedMarkup{{Part: "word/document.xml", Namespaces: c.names}})["why"].(string)
		if strings.Contains(why, again) != c.again || strings.Contains(why, edit) != c.edit || !strings.Contains(why, c.unchecked) {
			t.Errorf("%s: %s", name, why)
		}
	}
}
