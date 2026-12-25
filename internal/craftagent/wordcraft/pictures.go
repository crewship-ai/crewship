package wordcraft

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// The pictures of insert_blocks: read through the host, put next to the
// document for the engine, and compared with the saved document byte for byte.
// Both insertion and verification use the same cleaned, oriented copy.

func pictureName(n int) string { return "picture" + strconv.Itoa(n) }

// readPictures reads the plan's pictures. document is the size of the document
// they go into, which holds them as base64.
func (p *plan) readPictures(ctx context.Context, document int) ([]craftagent.Picture, []inputFile, error) {
	pictures, err := craftagent.ReadPictures(ctx, p.pictures)
	if err != nil {
		return nil, nil, err
	}
	var files []inputFile
	for i, picture := range pictures {
		document += base64.StdEncoding.EncodedLen(len(picture.Data))
		files = append(files, inputFile{pictureName(i + 1), picture.Data})
	}
	if len(files) != 0 && document > MaxDocumentBytes {
		r := craftagent.Refuse(craftagent.ReasonTooLarge, map[string]int{"max_bytes": MaxDocumentBytes})
		r.Message = "The document would be too large with these pictures; nothing was saved."
		r.Hint = "Make the pictures smaller first."
		return nil, nil, r
	}
	return pictures, files, nil
}

// storedPicture is a picture in the native document.
type storedPicture struct {
	Type  string  `json:"type"`
	Media string  `json:"media"`
	W     float64 `json:"w"`
	H     float64 `json:"h"`
	Alt   string  `json:"alt"`
	Float struct {
		Wrap string `json:"wrap"`
	} `json:"float"`
	Crop []float64 `json:"crop"`
}

func pictureOf(paragraph json.RawMessage) (storedPicture, bool) {
	var b struct {
		Objects []storedPicture `json:"objects"`
	}
	if json.Unmarshal(paragraph, &b) != nil || len(b.Objects) != 1 {
		return storedPicture{}, false
	}
	return b.Objects[0], true
}

// narrowed says which pictures the engine made narrower than asked, because
// the text is no wider.
func (p *plan) narrowed(result []byte) []string {
	m, err := parseModel(result)
	if err != nil {
		return nil
	}
	var body []json.RawMessage
	if json.Unmarshal(m.top["body"], &body) != nil {
		return nil
	}
	var out []string
	n := 0
	for _, c := range p.commands {
		if c.picture == 0 {
			continue
		}
		at := p.at[n]
		n++
		if at >= len(body) || c.width == 0 {
			continue
		}
		if got, ok := pictureOf(body[at]); ok && got.W < c.width-1 {
			out = append(out, fmt.Sprintf("The picture in block %d is %.1f cm wide: the text there is no wider.", at, got.W/pointsPerCm))
		}
	}
	return out
}

// newMedia reads the result's embedded files. All of the base are still there
// unchanged, and each new one is one of the pictures asked for.
func newMedia(a, b *model, pictures []craftagent.Picture) (map[string][]byte, error) {
	was, is := map[string]string{}, map[string]string{}
	if len(a.top["media"]) != 0 && json.Unmarshal(a.top["media"], &was) != nil || len(b.top["media"]) != 0 && json.Unmarshal(b.top["media"], &is) != nil {
		return nil, lostFidelity("media unreadable")
	}
	out := map[string][]byte{}
	for name, old := range was {
		if now, ok := is[name]; !ok || now != old {
			return nil, lostFidelity("the engine changed media")
		}
	}
	for name, encoded := range is {
		_, old := was[name]
		if old && len(pictures) == 0 {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			if old {
				continue // compared as it stands above
			}
			return nil, lostFidelity("media unreadable")
		}
		asked := false
		for _, p := range pictures {
			asked = asked || p.Data != nil && bytes.Equal(p.Data, data)
		}
		if !old && !asked {
			return nil, lostFidelity("the document gained a file nobody asked for")
		}
		if asked {
			out[name] = data
		}
	}
	return out, nil
}

// pictureDiffers compares the picture of a paragraph with what was asked for.
func (w newBlock) pictureDiffers(paragraph json.RawMessage, asked craftagent.Picture, media map[string][]byte) string {
	got, ok := pictureOf(paragraph)
	switch {
	case !ok || got.Type != "image" || !bytes.Equal(media[got.Media], asked.Data):
		return "not the picture asked for"
	case got.Alt != w.alt:
		return "the picture's alternative text differs"
	case got.Float.Wrap != "" && got.Float.Wrap != "inline":
		return "the picture does not stand in the text"
	case got.W <= 0 || got.H <= 0 || w.width != 0 && got.W > max(w.width, 4)+0.1:
		return "the picture's width differs"
	case math.Abs(got.W*float64(asked.Height)/(got.H*float64(asked.Width))-1) > 0.01:
		return "the picture is out of proportion"
	}
	for _, c := range got.Crop {
		if c != 0 {
			return "the picture is cut"
		}
	}
	return ""
}
