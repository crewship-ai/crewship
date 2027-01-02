package appkit

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTemplateIsAWholeApp(t *testing.T) {
	now := time.Date(2026, time.December, 22, 9, 0, 0, 0, time.UTC)
	for lang, offer := range map[string]string{"en": "docs/offer.pdf", "cs": "docs/cenova-nabidka.pdf"} {
		made, err := NewTemplate("garden", lang, `Novák & "synové"`, now)
		if err != nil {
			t.Fatal(err)
		}
		result := CheckFiles(made.Sources)
		has := func(name string) bool { return made.Attached[name] != nil }
		if problems := append(append(result.Errors, result.Warnings...), result.MissingWarnings(has)...); len(problems) != 0 {
			t.Errorf("%s:\n%s", lang, lines(problems))
		}
		if len(result.Files) == 0 || len(made.Attached) != 9 || !has(offer) || !has("models/garden.glb") {
			t.Errorf("%s: %d attached files", lang, len(made.Attached))
		}
		var app struct {
			Lang    string
			Title   string
			Screens []struct{ Blocks []struct{ Title string } }
		}
		if err := json.Unmarshal(made.Sources[EntryPoint].Content, &app); err != nil {
			t.Fatal(err)
		}
		if app.Lang != lang || app.Title != `Novák & "synové"` || app.Screens[0].Blocks[0].Title != app.Title {
			t.Errorf("%s: %+v", lang, app)
		}
		if len(made.Rows["tasks"]) != 5 || len(made.Rows["tasks-done"]) != 2 || len(made.Rows["diary"]) != 2 {
			t.Errorf("%s: rows %v", lang, made.Rows)
		}
	}
}

func TestTemplateCutsALongNameOnlyInThePicture(t *testing.T) {
	name := strings.Repeat("ž", 150)
	made, err := NewTemplate("garden", "cs", name, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckFiles(made.Sources).Err(); err != nil {
		t.Error(err)
	}
	app := string(made.Sources[EntryPoint].Content)
	if !strings.Contains(app, `"`+name+`"`) || !strings.Contains(app, `"`+strings.Repeat("ž", 119)+`…"`) {
		t.Error("the name is missing")
	}
}

func TestTemplateRefusesWhatDoesNotExist(t *testing.T) {
	for _, pair := range [][2]string{{"house", "en"}, {"garden", "de"}, {"garden", ""}, {"../garden", "cs"}} {
		if _, err := NewTemplate(pair[0], pair[1], "Name", time.Now()); !errors.Is(err, ErrTemplate) {
			t.Errorf("%v: %v", pair, err)
		}
	}
}

func TestTemplateDatesMoveByWeeksInTheZoneOfThePerson(t *testing.T) {
	const rows = `{"due":"2027-04-23","sent_at":"2027-04-08T14:30:00Z","note":"2027-04-23 stays"}`
	prague, tokyo := time.FixedZone("", 3600), time.FixedZone("", 9*3600)
	for _, c := range []struct {
		now       time.Time
		due, sent string
	}{
		{time.Date(2027, 4, 12, 0, 0, 0, 0, time.UTC), "2027-04-23", "2027-04-08T14:30:00Z"},
		{time.Date(2027, 4, 18, 23, 0, 0, 0, time.UTC), "2027-04-23", "2027-04-08T14:30:00Z"},
		// Before the sample's own day: the week of Monday 21 December 2026.
		{time.Date(2026, 12, 22, 9, 0, 0, 0, prague), "2027-01-01", "2026-12-17T13:30:00Z"},
		{time.Date(2026, 12, 21, 0, 0, 0, 0, prague), "2027-01-01", "2026-12-17T13:30:00Z"},
		// Still Sunday in London, already Monday in Tokyo.
		{time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC), "2026-12-25", "2026-12-10T14:30:00Z"},
		{time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC).In(tokyo), "2027-01-01", "2026-12-17T05:30:00Z"},
	} {
		var got map[string]string
		if err := json.Unmarshal(MoveSampleDates([]byte(rows), c.now), &got); err != nil {
			t.Fatal(err)
		}
		if got["due"] != c.due || got["sent_at"] != c.sent || got["note"] != "2027-04-23 stays" {
			t.Errorf("%v: %v", c.now, got)
		}
	}
}
