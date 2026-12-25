package sheetedit

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// StoredEntries looks at what a write that lets the engine read texts made of
// them. refusal says why the file must not be kept: a text a formula
// calculates with, or a date with its day and month swapped. told is for the
// agent.
func StoredEntries(ctx context.Context, file []byte, written []Text) (refusal string, told []string, err error) {
	suspects := make([]Text, 0, 8)
	for _, t := range written {
		t.Text = strings.TrimPrefix(t.Text, "'")
		if _, ok := EntryOf(t.Text); ok {
			suspects = append(suspects, t)
		}
	}
	if len(suspects) == 0 {
		return "", nil, nil
	}
	places := make([]sheetproof.Place, len(suspects))
	for i, t := range suspects {
		places[i] = t.Place
	}
	stored, err := sheetresults.StoredIn(file, at(places))
	if err != nil {
		return "", nil, err
	}
	var texts []Text
	for _, t := range suspects {
		is, holds := stored[sheetresults.Cell{Sheet: t.Sheet, Column: t.Col, Row: t.Row}]
		if !holds {
			continue
		}
		if is.Text {
			texts = append(texts, t)
			continue
		}
		text := strings.TrimSpace(t.Text)
		if m := entryDate.FindStringSubmatch(text); m != nil && m[1] != "" && m[1] != m[2] {
			d, _ := strconv.Atoi(m[1])
			mo, _ := strconv.Atoi(m[2])
			y, _ := strconv.Atoi(m[3])
			if is.Value == strconv.Itoa(serial(y, d, mo)) {
				e, _ := EntryOf(text)
				return fmt.Sprintf("%s: the engine reads %q with the month first, as %s; %s", t.Place, text, time.Date(y, time.Month(d), mo, 0, 0, 0, 0, time.UTC).Format("2 January 2006"), e.how()), nil, nil
			}
		} else if entryUnclear.MatchString(text) && strings.Contains(text, ",") {
			told = append(told, fmt.Sprintf("%s: %q was saved as the number %s; if a decimal comma was meant, send the number with a decimal point", t.Place, text, is.Value))
		}
	}
	refusal, more, err := TextInsteadOfValue(ctx, file, texts)
	for _, m := range more {
		told = append(told, "stored as text: "+m)
	}
	if n := len(told) - maxSaidTaken; n > 0 {
		told = append(told[:maxSaidTaken], fmt.Sprintf("%d more like these", n))
	}
	return refusal, told, err
}

// serial is the number Excel stores for a day.
func serial(y, m, d int) int {
	return int(time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC).Sub(time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)).Hours() / 24)
}
