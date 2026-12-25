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
		if value, why := monthFirst(t); why != "" {
			if is.Value == value {
				return why, nil, nil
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

// monthFirst is the number the engine makes of a date such as 5.6.2026, whose
// day can be a month, and what to say about it; "" for any other text.
func monthFirst(t Text) (value, why string) {
	text := strings.TrimSpace(t.Text)
	m := entryDate.FindStringSubmatch(text)
	if m == nil || m[1] == "" {
		return "", ""
	}
	d, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	y, _ := strconv.Atoi(m[3])
	e, ok := EntryOf(text)
	if !ok || d == mo || d > 12 {
		return "", ""
	}
	return strconv.Itoa(serial(y, d, mo)), fmt.Sprintf("%s: the engine reads %q with the month first, as %s; %s", t.Place, text, time.Date(y, time.Month(d), mo, 0, 0, 0, 0, time.UTC).Format("2 January 2006"), e.how())
}

// MonthFirst says so of the first such date among texts the engine reads, for
// a write that failed; "" when there is none.
func MonthFirst(written []Text) string {
	for _, t := range written {
		if _, why := monthFirst(t); why != "" {
			return why
		}
	}
	return ""
}

// serial is the number Excel stores for a day.
func serial(y, m, d int) int {
	return int(time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC).Sub(time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)).Hours() / 24)
}
