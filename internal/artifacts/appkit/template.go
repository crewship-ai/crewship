package appkit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"time"

	appkitsamples "github.com/crewship-ai/crewship/examples/app-kit"
	"github.com/crewship-ai/crewship/internal/artifacts"
)

// Template is everything a new App starts with.
type Template struct {
	Sources  map[string]artifacts.VersionFile
	Attached map[string][]byte
	Rows     map[string][]artifacts.DataWrite
}

// ErrTemplate marks a template or a language that does not exist.
var ErrTemplate = errors.New("no such template")

const maxHeroTitle = 120

// sampleDay is the Monday on which the dates in the sample rows are "today".
var sampleDay = time.Date(2027, time.April, 12, 0, 0, 0, 0, time.UTC)

// gardenTitles are the sample's names of the App and of its first picture. The
// name that a person gives takes the place of both.
var gardenTitles = map[string][2]string{
	"en": {"Garden by the lake (sample)", "Garden by the lake"},
	"cs": {"Zahrada u jezera (ukázka)", "Zahrada u jezera"},
}

// NewTemplate makes the App called name. The dates in its rows are moved to
// around now, whose location decides which day it is and what a time means.
func NewTemplate(template, lang, name string, now time.Time) (Template, error) {
	titles, ok := gardenTitles[lang]
	if template != "garden" || !ok {
		return Template{}, fmt.Errorf("%w: use the template garden with the language en or cs", ErrTemplate)
	}
	out := Template{Sources: map[string]artifacts.VersionFile{}, Attached: map[string][]byte{}, Rows: map[string][]artifacts.DataWrite{}}
	err := fs.WalkDir(appkitsamples.Garden, "garden", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		file := strings.TrimPrefix(path, "garden/")
		czech, isCzech := strings.CutPrefix(file, "cs/")
		if isCzech {
			file = czech
		}
		inLanguage := file == EntryPoint || strings.HasPrefix(file, "rows/") || strings.HasPrefix(file, "docs/")
		if inLanguage && isCzech != (lang == "cs") {
			return nil
		}
		content, err := appkitsamples.Garden.ReadFile(path)
		if err != nil {
			return err
		}
		if row, ok := strings.CutPrefix(file, "rows/"); ok {
			batch, err := artifacts.DecodeDataBatch(MoveSampleDates(content, now))
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			out.Rows[strings.TrimSuffix(row, ".json")] = batch.Documents
			return nil
		}
		switch file {
		case EntryPoint:
			content, err = rename(content, titles, name)
			fallthrough
		case dashboardFile:
			out.Sources[file] = artifacts.VersionFile{Content: content, MediaType: "application/json"}
		default:
			out.Attached[file] = content
		}
		return err
	})
	return out, err
}

func rename(app []byte, titles [2]string, name string) ([]byte, error) {
	hero := []rune(name)
	if len(hero) > maxHeroTitle {
		hero = append(slices.Clone(hero[:maxHeroTitle-1]), '…')
	}
	for i, title := range []string{name, string(hero)} {
		was := []byte(`"title": "` + titles[i] + `"`)
		if bytes.Count(app, was) != 1 {
			return nil, fmt.Errorf("the sample does not have one title %q", titles[i])
		}
		var is bytes.Buffer
		encoder := json.NewEncoder(&is)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(title); err != nil {
			return nil, err
		}
		app = bytes.Replace(app, was, append([]byte(`"title": `), bytes.TrimSpace(is.Bytes())...), 1)
	}
	return app, nil
}

var sampleDate = regexp.MustCompile(`"\d{4}-\d{2}-\d{2}(T\d{2}:\d{2}:\d{2}Z)?"`)

// MoveSampleDates moves dates and times by whole weeks, so a Friday stays a Friday
// and what was past or ahead on sampleDay still is. A time in the sample is the
// time on the clock where the person is.
func MoveSampleDates(rows []byte, now time.Time) []byte {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	days := int(today.Sub(sampleDay) / (24 * time.Hour))
	weeks := days / 7
	if days%7 < 0 {
		weeks--
	}
	return sampleDate.ReplaceAllFunc(rows, func(quoted []byte) []byte {
		text := string(quoted[1 : len(quoted)-1])
		if day, err := time.Parse(time.DateOnly, text); err == nil {
			return []byte(`"` + day.AddDate(0, 0, 7*weeks).Format(time.DateOnly) + `"`)
		}
		at, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return quoted
		}
		at = time.Date(at.Year(), at.Month(), at.Day()+7*weeks, at.Hour(), at.Minute(), at.Second(), 0, now.Location())
		return []byte(`"` + at.UTC().Format(time.RFC3339) + `"`)
	})
}
