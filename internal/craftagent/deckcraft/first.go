package deckcraft

import (
	"context"
	"encoding/xml"
	"errors"
)

var errFound = errors.New("found")

// FirstShown is the place, from 0, of the first slide that shows when presenting, or -1 when all are
// hidden. An error that is not ctx's is the file's fault.
func FirstShown(ctx context.Context, raw []byte) (int, error) {
	places, _, err := shown(ctx, raw, true)
	if err != nil || len(places) == 0 {
		return -1, err
	}
	return places[0], nil
}

// Shown are the places, from 0, of the slides that show when presenting, and how many are hidden. An error
// that is not ctx's is the file's fault.
func Shown(ctx context.Context, raw []byte) (places []int, hidden int, err error) {
	return shown(ctx, raw, false)
}

// shown stops at the first slide that shows when that is all that is asked.
func shown(ctx context.Context, raw []byte, first bool) (places []int, hiddenSlides int, err error) {
	p, err := openPackage(ctx, raw)
	if err != nil {
		return nil, 0, err
	}
	root, err := p.relations("")
	if err != nil {
		return nil, 0, err
	}
	main := ""
	for _, r := range sorted(root) {
		if r.Kind == "officeDocument" && !r.External {
			main = r.Target
		}
	}
	rels, err := p.relations(main)
	if err != nil {
		return nil, 0, err
	}
	var slides []string
	err = p.each(main, func(tok xml.Token, _ int) error {
		switch el := tok.(type) {
		case xml.EndElement:
			if el.Name.Local == "sldIdLst" { // sections list the same slides again after it
				return errFound
			}
		case xml.StartElement:
			if el.Name.Local != "sldId" {
				return nil
			}
			r, ok := rels[relationID(el)]
			if !ok || r.External || r.Kind != "slide" {
				return errUnreadable
			}
			if slides = append(slides, r.Target); len(slides) > maxSlides {
				return errTooMuch
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, errFound) {
		return nil, 0, err
	}
	for i, s := range slides {
		hidden := false
		err := p.each(s, func(tok xml.Token, _ int) error {
			el, ok := tok.(xml.StartElement)
			if !ok {
				return nil
			}
			show := attr(el, "show")
			hidden = show == "0" || show == "false"
			return errFound // the slide's own element is the first
		})
		if !errors.Is(err, errFound) {
			return nil, 0, errors.Join(err, errUnreadable)
		}
		if hidden {
			hiddenSlides++
			continue
		}
		if places = append(places, i); first {
			break
		}
	}
	return places, hiddenSlides, nil
}
