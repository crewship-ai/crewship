package appkit

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

func entryApp(blocks string) []byte {
	return []byte(`{"schema_version":1,"title":"Garden","screens":[{"id":"s","title":"S","blocks":[` + blocks + `]}]}`)
}

const diaryCards = `{"id":"d","type":"cards","source":{"collection":"diary","sort":"-date"},"fields":{"title":"title","subtitle":"date","text":"note","image":"photo","image_alt":"alt","status":"weather","state":"level"}}`

// A diary people write with a form takes an agent's entries only while each of
// them says who wrote it and nobody outside the team writes there.
func TestEntryPlacesTakeATeamDiaryOnly(t *testing.T) {
	const cards = `{"id":"d","type":"cards","source":{"collection":"diary","sort":"-sent_at"},"fields":{"title":"what","date":"sent_at","text":"note"}}`
	form := func(id, collection, more string) string {
		return fmt.Sprintf(`,{"id":%q,"type":"form","title":"F",%s%s"fields":[{"name":"what","label":"W","kind":"text","required":true},{"name":"note","label":"N","kind":"text"}]}`, id, collection, more)
	}
	const diary, author = `"collection":"diary",`, `"author":true,`
	team := cards + form("f", diary, author)
	for name, tc := range map[string]struct {
		blocks string
		want   int
	}{
		"team diary":                       {team, 1},
		"two forms that name the author":   {team + form("g", diary, author), 1},
		"answers of clients kept apart":    {team + form("g", "", `"answers":true,`), 1},
		"no author":                        {cards + form("f", diary, ""), 0},
		"one form without the author":      {team + form("g", diary, ""), 0},
		"author is not true":               {cards + form("f", diary, `"author":false,`), 0},
		"answers of clients in the diary":  {cards + form("f", diary, `"answers":true,`+author), 0},
		"another form for clients over it": {team + form("g", diary, `"answers":true,`), 0},
		"list of tasks":                    {team + `,{"id":"t","type":"tasks","title":"T","source":{"collection":"diary"},"done":"done","fields":{"title":"what"}}`, 0},
		"ticks of tasks":                   {team + `,{"id":"t","type":"tasks","title":"T","source":{"collection":"jobs"},"done":"diary","fields":{"title":"what"}}`, 0},
		"a form nobody could send":         {cards + form("f", diary, author+`"wrong":1,`), 0},
	} {
		places := EntryPlaces(entryApp(tc.blocks))
		if len(places) != tc.want || tc.want == 1 && (places[0].Collection != "diary" || places[0].DateField != FormSentAt || !places[0].Author) {
			t.Errorf("%s: %+v", name, places)
		}
	}
	place := EntryPlaces(entryApp(team))[0]
	if place.Fields[0].Kind != "text" || !place.Fields[0].Required || place.Fields[1].Kind != "text" {
		t.Errorf("the form does not say what its fields are: %+v", place.Fields)
	}
	row, err := place.Row("2026-12-22", map[string]any{"what": "Planting"})
	if want := map[string]any{"what": "Planting", "sent_at": "2026-12-22", "show_author": true}; err != nil || !reflect.DeepEqual(row, want) {
		t.Errorf("got %v %v, want %v", row, err, want)
	}
	var invalid *FormError
	if _, err := place.Row("2026-12-22", map[string]any{"what": "a", "show_author": false}); !errors.As(err, &invalid) {
		t.Errorf("an entry without its author: %v", err)
	}
}

// Of the sample garden, an agent can be let into the diary and nothing else,
// also when cards show the other rows with a day.
func TestEntryPlacesOfTheGarden(t *testing.T) {
	for _, path := range []string{"garden", "garden/cs"} {
		source, err := os.ReadFile("../../../examples/app-kit/" + path + "/app.json")
		if err != nil {
			t.Fatal(err)
		}
		if use := UseOf(source); len(use.Collections["tasks"].Done) != 1 || !use.Collections["diary"].Diary {
			t.Fatalf("%s shows neither tasks nor a diary: %+v", path, use)
		}
		blocks := `"blocks": [`
		for i, name := range []string{"tasks", "tasks-done"} {
			blocks += strings.NewReplacer(`"d"`, fmt.Sprintf(`"extra%d"`, i), `"diary"`, fmt.Sprintf("%q", name)).Replace(diaryCards) + ","
		}
		for _, app := range [][]byte{source, []byte(strings.Replace(string(source), `"blocks": [`, blocks, 1))} {
			if places := EntryPlaces(app); len(places) != 1 || places[0].Collection != "diary" || !places[0].Author || len(places[0].Fields) < 2 {
				t.Errorf("%s: %+v", path, places)
			}
		}
	}
}

func TestEntryPlaces(t *testing.T) {
	const table = `{"id":"t","type":"table","title":"T","source":{"collection":"%s"},"columns":[%s]}`
	for name, tc := range map[string]struct {
		blocks string
		want   string
	}{
		"cards":                {diaryCards, "diary/date title:text! note:long_text weather:text level:choice"},
		"cards with photos":    {strings.Replace(diaryCards, `"type":"cards"`, `"type":"cards","photos":true`, 1), "diary/date+photos title:text! note:long_text weather:text level:choice"},
		"photos on one of two": {strings.Replace(diaryCards, `"type":"cards"`, `"type":"cards","photos":true`, 1) + "," + strings.Replace(diaryCards, `"d"`, `"e"`, 1), "diary/date+photos title:text! note:long_text weather:text level:choice"},
		"photos off":           {strings.Replace(diaryCards, `"type":"cards"`, `"type":"cards","photos":false`, 1), "diary/date title:text! note:long_text weather:text level:choice"},
		"nested in tabs": {`{"id":"x","type":"tabs","tabs":[{"id":"a","title":"A","blocks":[` + diaryCards + `]},{"id":"b","title":"B","blocks":[{"id":"h","type":"heading","text":"a","level":1}]}]}`,
			"diary/date title:text! note:long_text weather:text level:choice"},
		"table": {fmt.Sprintf(table, "log", `{"field":"on","label":"On","format":"date"},{"field":"hours","label":"H","format":"number"},{"field":"what","label":"W"},{"field":"sent_at","label":"S","format":"datetime"}`),
			"log/on hours:number what:long_text"},
		// What people send with a form is theirs, also where the App shows it.
		"form and cards": {diaryCards + `,{"id":"f","type":"form","title":"F","collection":"diary","fields":[{"name":"note","label":"N","kind":"text","required":true},{"name":"date","label":"D","kind":"date"}]}`,
			""},
		// Before the check knows tasks, and after.
		"tasks": {strings.ReplaceAll(diaryCards, "diary", "jobs") + `,` + strings.ReplaceAll(strings.ReplaceAll(diaryCards, `"d"`, `"e"`), "diary", "ticks") + `,` + strings.ReplaceAll(diaryCards, `"d"`, `"g"`) + `,{"id":"t","type":"tasks","title":"To do","source":{"collection":"jobs"},"done":"ticks","fields":{"title":"title"}}`,
			"diary/date title:text! note:long_text weather:text level:choice"},
		"cards with a date": {strings.Replace(diaryCards, `"subtitle":"date"`, `"date":"on","subtitle":"place"`, 1),
			"diary/on title:text! place:text note:long_text weather:text level:choice"},
		"a form nobody sees":  {`{"id":"f","type":"form","title":"F","collection":"box","fields":[{"name":"date","label":"D","kind":"date"},{"name":"a","label":"A","kind":"text"}]}`, ""},
		"nothing with a day":  {fmt.Sprintf(table, "deals", `{"field":"name","label":"N"},{"field":"amount","label":"A","format":"number"}`), ""},
		"only the day":        {fmt.Sprintf(table, "days", `{"field":"date","label":"D","format":"date"}`), ""},
		"a number named day":  {fmt.Sprintf(table, "n", `{"field":"day","label":"D","format":"number"},{"field":"a","label":"A"}`), ""},
		"metric and chart":    {`{"id":"m","type":"metric","label":"M","source":{"collection":"totals","document":"now"},"fields":{"value":"date"}}`, ""},
		"block with an error": {strings.Replace(diaryCards, `"title":"title",`, "", 1), ""},
	} {
		var got []string
		for _, place := range EntryPlaces(entryApp(tc.blocks)) {
			line := place.Collection + "/" + place.DateField
			if place.Photos {
				line += "+photos"
			}
			for _, f := range place.Fields {
				line += " " + f.Name + ":" + f.Kind
				if f.Required {
					line += "!"
				}
			}
			got = append(got, line)
		}
		if strings.Join(got, "\n") != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
	if EntryPlaces([]byte(`{"schema_version":2}`)) != nil || EntryPlaces([]byte(`{`)) != nil {
		t.Error("read something that is not an App")
	}
}

func TestEntryRow(t *testing.T) {
	place := EntryPlaces(entryApp(diaryCards))[0]
	row, err := place.Row("2026-12-22", map[string]any{"title": " Planting ", "note": "Two <b>birches</b>\r\nand a hedge", "date": "2026-12-22"})
	want := map[string]any{"title": "Planting", "note": "Two <b>birches</b>\nand a hedge", "date": "2026-12-22"}
	if err != nil || !reflect.DeepEqual(row, want) {
		t.Fatalf("%v %v", row, err)
	}
	for name, values := range map[string]map[string]any{
		"another day":     {"title": "a", "date": "2026-12-21"},
		"no title":        {"note": "a"},
		"unknown field":   {"title": "a", "photo": "x.jpg"},
		"wrong state":     {"title": "a", "level": "great"},
		"server's field":  {"title": "a", "sent_at": "now"},
		"nothing at all":  {},
		"text too long":   {"title": strings.Repeat("a", 201)},
		"not even a text": {"title": 4.0},
	} {
		var invalid *FormError
		if _, err := place.Row("2026-12-22", values); !errors.As(err, &invalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The owner reads on the card which list the agent adds to.
func TestEntryPlacesNameWhatPeopleSee(t *testing.T) {
	titled := strings.Replace(diaryCards, `"type":"cards"`, `"type":"cards","title":"Work diary"`, 1)
	heading := `{"id":"h","type":"heading","level":2,"text":"What we did"}`
	for name, tc := range map[string]struct{ blocks, want string }{
		"own title":     {heading + "," + titled, "Work diary"},
		"heading above": {heading + "," + diaryCards, "What we did"},
		"section":       {heading + `,{"id":"x","type":"section","title":"Progress","blocks":[` + diaryCards + `]}`, "Progress"},
		"tab":           {`{"id":"x","type":"tabs","tabs":[{"id":"a","title":"Days","blocks":[` + diaryCards + `]},{"id":"b","title":"B","blocks":[` + heading + `]}]}`, "Days"},
		"screen":        {diaryCards + "," + heading, "S"},
	} {
		if places := EntryPlaces(entryApp(tc.blocks)); len(places) != 1 || places[0].Label != tc.want {
			t.Errorf("%s: %+v", name, places)
		}
	}
}
