package wordcraft

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/png"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

func testPicture(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// pictureFiles is a context whose host has these files.
func pictureFiles(t *testing.T, files map[string][]byte) context.Context {
	t.Helper()
	var ctx context.Context
	scoped := craftagent.EngineScoped{Adapter: catch{ctx: &ctx}, Files: func(_ context.Context, source string, _ int64) ([]byte, error) {
		if b, ok := files[source]; ok {
			return b, nil
		}
		return nil, craftagent.Refuse(craftagent.ReasonSource, nil)
	}}
	_, _ = scoped.EngineTools(t.Context(), craftagent.Document{})
	return ctx
}

type catch struct {
	craftagent.Adapter
	ctx *context.Context
}

func (c catch) EngineTools(ctx context.Context, _ craftagent.Document) ([]craftagent.EngineTool, error) {
	*c.ctx = ctx
	return nil, nil
}

func TestPictureBlocksArePlanned(t *testing.T) {
	m, err := parseModel(raw(t, blockBase()))
	if err != nil {
		t.Fatal(err)
	}
	p, err := planBlocks(m, json.RawMessage(`{"after":1,"blocks":[{"picture":"attachment:a1","alt":"Logo","width":5,"align":"right","caption":"Obrázek 1"},{"picture":"/output/eva/b.png","alt":"Graf"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range p.commands {
		names = append(names, c.name)
	}
	if !slices.Equal(p.pictures, []string{"attachment:a1", "/output/eva/b.png"}) || !slices.Equal(p.at, []int{2, 4}) || !slices.Contains(names, "para.keepNext") {
		t.Errorf("%v %v %v", p.pictures, p.at, names)
	}
	// This document has no style Caption: the caption gets its look directly.
	if i := slices.Index(names, "format.set"); i < 1 || names[i-1] != "select.range" || strings.Count(strings.Join(names, " "), "format.set") != 1 {
		t.Errorf("the caption's look: %v", names)
	}
	if !strings.Contains(string(p.stored), `"pictures":[2,4]`) || p.changes[0].Count != 3 {
		t.Errorf("%s %+v", p.stored, p.changes)
	}
	for _, bad := range []string{
		`{"picture":"attachment:a"}`, `{"picture":"attachment:a","alt":" "}`, `{"picture":"attachment:a","alt":"x","text":"y"}`,
		`{"picture":"attachment:a","alt":"x","style":"Title"}`, `{"picture":"attachment:a","alt":"x","width":0.1}`, `{"picture":"attachment:a","alt":"x","width":-3}`,
		`{"picture":"attachment:a","alt":"x","caption":"a\nb"}`, `{"picture":"attachment:a","alt":"x","align":"top"}`, `{"text":"x","alt":"y"}`, `{"text":"x","width":3}`,
	} {
		if _, err := planBlocks(m, json.RawMessage(`{"after":1,"blocks":[`+bad+`]}`)); err == nil || craftagent.AsRefusal(err).Reason != craftagent.ReasonInvalid {
			t.Errorf("%s: %v", bad, err)
		}
	}
	many := strings.TrimSuffix(strings.Repeat(`{"picture":"attachment:a","alt":"x"},`, maxBlockPictures+1), ",")
	if _, err := planBlocks(m, json.RawMessage(`{"after":1,"blocks":[`+many+`]}`)); err == nil {
		t.Error("too many pictures")
	}
}

func TestThePictureSavedIsTheOneAskedFor(t *testing.T) {
	logo, other := testPicture(t, 40, 20), testPicture(t, 41, 20)
	// The attachment has a private PNG text chunk. Only its cleaned copy may be saved.
	text := []byte("tEXtLocation\x00Private")
	source := binary.BigEndian.AppendUint32(bytes.Clone(logo[:33]), uint32(len(text)-4))
	source = append(source, text...)
	source = binary.BigEndian.AppendUint32(source, crc32.ChecksumIEEE(text))
	source = append(source, logo[33:]...)
	ctx := pictureFiles(t, map[string][]byte{"attachment:a1": source})
	const params = `{"after":1,"blocks":[{"picture":"attachment:a1","alt":"Logo","width":5}]}`
	const width = 141.73
	result := func(change func(d, object map[string]any)) []byte {
		d := blockBase()
		object := map[string]any{"type": "image", "media": "image9.png", "w": width, "h": width / 2, "alt": "Logo", "float": map[string]any{"wrap": "inline"}, "crop": []any{0, 0, 0, 0}}
		media, _ := d["media"].(map[string]any)
		all := map[string]any{"image9.png": base64.StdEncoding.EncodeToString(logo)}
		for k, v := range media {
			all[k] = v
		}
		d["media"] = all

		picture := map[string]any{"kind": "para", "text": "\ufffc", "runs": []any{map[string]any{"len": 3}}, "objects": []any{object}, "props": map[string]any{"style": "Normal"}}
		d["body"] = slices.Insert(slices.Clone(body(d)), 2, picture)
		change(d, object)
		return raw(t, d)
	}
	check := func(b []byte) error {
		if err := verify("insert_blocks", raw(t, blockBase()), b); err != nil {
			return err
		}
		return verifyBlocks(ctx, json.RawMessage(params), raw(t, blockBase()), b)
	}
	if err := check(result(func(_, _ map[string]any) {})); err != nil {
		t.Fatalf("%+v", err)
	}
	// A narrow page makes a picture smaller, never larger.
	if err := check(result(func(_, o map[string]any) { o["w"], o["h"] = 100.0, 50.0 })); err != nil {
		t.Errorf("narrower: %+v", err)
	}
	for name, change := range map[string]func(d, o map[string]any){
		"unsanitized source": func(d, _ map[string]any) {
			d["media"].(map[string]any)["image9.png"] = base64.StdEncoding.EncodeToString(source)
		},
		"other bytes": func(d, _ map[string]any) {
			d["media"].(map[string]any)["image9.png"] = base64.StdEncoding.EncodeToString(other)
		},
		"a file more": func(d, _ map[string]any) {
			d["media"].(map[string]any)["image10.png"] = base64.StdEncoding.EncodeToString(other)
		},
		"no file":       func(d, _ map[string]any) { delete(d["media"].(map[string]any), "image9.png") },
		"alt":           func(_, o map[string]any) { o["alt"] = "" },
		"wider":         func(_, o map[string]any) { o["w"], o["h"] = 200.0, 100.0 },
		"stretched":     func(_, o map[string]any) { o["h"] = 10.0 },
		"cut":           func(_, o map[string]any) { o["crop"] = []any{0.2, 0, 0, 0} },
		"floating":      func(_, o map[string]any) { o["float"] = map[string]any{"wrap": "square"} },
		"not a picture": func(_, o map[string]any) { o["type"] = "field" },
	} {
		if err := check(result(change)); err == nil || craftagent.AsRefusal(err).Reason != craftagent.ReasonLostFidelity {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The file is gone, or no longer the person's to show, before the save.
	ctx = pictureFiles(t, nil)
	if err := check(result(func(_, _ map[string]any) {})); err == nil || craftagent.AsRefusal(err).Reason != craftagent.ReasonSource {
		t.Errorf("%v", err)
	}
}

func TestPicturesThatMakeTheDocumentTooLargeAreRefused(t *testing.T) {
	ctx := pictureFiles(t, map[string][]byte{"a": testPicture(t, 4, 4)})
	p := plan{pictures: []string{"a"}}
	if _, files, err := p.readPictures(ctx, 100); err != nil || len(files) != 1 || files[0].name != "picture1" {
		t.Errorf("%+v %v", files, err)
	}
	if _, _, err := p.readPictures(ctx, MaxDocumentBytes); err == nil || craftagent.AsRefusal(err).Reason != craftagent.ReasonTooLarge {
		t.Errorf("%v", err)
	}
}
