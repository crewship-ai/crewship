package glb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"
)

func file(json string, data []byte) []byte {
	for len(json)%4 != 0 {
		json += " "
	}
	for len(data)%4 != 0 {
		data = append(data, 0)
	}
	out := binary.LittleEndian.AppendUint32([]byte("glTF"), 2)
	out = binary.LittleEndian.AppendUint32(out, uint32(12+8+len(json)+8+len(data)))
	out = append(binary.LittleEndian.AppendUint32(out, uint32(len(json))), "JSON"+json...)
	out = append(binary.LittleEndian.AppendUint32(out, uint32(len(data))), "BIN\x00"...)
	return append(out, data...)
}

func texture(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

const scene = `{"asset":{"version":"2.0","extras":{"uri":"https://example.com/source"}},"buffers":[{"byteLength":36}],"bufferViews":[{"buffer":0,"byteLength":36}],` +
	`"accessors":[{"bufferView":0,"componentType":5126,"count":3,"type":"VEC3"}],"meshes":[{"primitives":[{"attributes":{"POSITION":0}}]}],"nodes":[{"children":[1]},{"mesh":0}],"scenes":[{"nodes":[0]}]}`

func check(content []byte) error { return Check(bytes.NewReader(content), int64(len(content))) }

func TestCheckAcceptsACompleteModel(t *testing.T) {
	if err := check(file(scene, make([]byte, 36))); err != nil {
		t.Fatal(err)
	}
	picture := texture(t, 64, 32)
	json := strings.Replace(scene, `"bufferViews":[`, fmt.Sprintf(`"images":[{"bufferView":0,"mimeType":"image/png"}],"bufferViews":[{"buffer":0,"byteOffset":36,"byteLength":%d},`, len(picture)), 1)
	json = strings.NewReplacer(`"byteLength":36}],"images"`, fmt.Sprintf(`"byteLength":%d}],"images"`, 36+len(picture)), `"accessors":[{"bufferView":0`, `"accessors":[{"bufferView":1`).Replace(json)
	if err := check(file(json, append(make([]byte, 36), picture...))); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRefuses(t *testing.T) {
	const incomplete = "not a complete GLB"
	for name, c := range map[string]struct{ old, new, want string }{
		"another file as a buffer":  {`{"byteLength":36}]`, `{"byteLength":36,"uri":"garden.bin"}]`, "one GLB file"},
		"a picture from an address": {`"meshes":`, `"images":[{"uri":"https://evil.example/a.png"}],"meshes":`, "one GLB file"},
		"an address in extensions":  {`"meshes":`, `"extensions":{"X_y":{"deep":[{"uri":"//evil.example"}]}},"meshes":`, "one GLB file"},
		"Draco, also when optional": {`"meshes":`, `"extensionsUsed":["KHR_draco_mesh_compression"],"meshes":`, "Export the model again without compression."},
		"meshopt":                   {`"meshes":`, `"extensionsRequired":["EXT_meshopt_compression"],"meshes":`, "Export the model again without compression."},
		"KTX2":                      {`"meshes":`, `"extensionsUsed":["KHR_texture_basisu"],"meshes":`, "Export the model again without compression."},
		"an unknown need":           {`"meshes":`, `"extensionsRequired":["X_y"],"meshes":`, `"X_y"`},
		"too many triangles":        {`"count":3`, `"count":3000003`, "1000001 triangles"},
		"numbers without data":      {`{"bufferView":0,"componentType":5126,"count":3,`, `{"componentType":5126,"count":4000000000,`, "too detailed"},
		"many copies of one part":   {`"nodes":[{"children":[1]},`, `"nodes":[{"children":[1]},` + strings.Repeat(`{"mesh":0},`, MaxParts), "separate parts"},
		"a circle of parts":         {`{"mesh":0}]`, `{"mesh":0,"children":[0]}]`, incomplete},
		"two parents":               {`"children":[1]`, `"children":[1,1]`, incomplete},
		"a part that is not there":  {`"mesh":0}`, `"mesh":7}`, incomplete},
		"data past the end":         {`"buffer":0,"byteLength":36`, `"buffer":0,"byteOffset":8,"byteLength":36`, incomplete},
		"a name twice":              {`"asset":`, `"asset":{"version":"2.0"},"asset":`, incomplete},
		"glTF 1":                    {`"version":"2.0"`, `"version":"1.0"`, incomplete},
		"nothing in it":             {`{"mesh":0}`, `{}`, "nothing to see"},
		"an SVG texture":            {`"meshes":`, `"images":[{"bufferView":0,"mimeType":"image/svg+xml"}],"meshes":`, "not PNG, JPEG or WebP"},
		"a texture that is none":    {`"meshes":`, `"images":[{"bufferView":0,"mimeType":"image/png"}],"meshes":`, "damaged"},
	} {
		if !strings.Contains(scene, c.old) {
			t.Fatalf("%s: nothing to change", name)
		}
		err := check(file(strings.Replace(scene, c.old, c.new, 1), make([]byte, 36)))
		var refusal *Error
		if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, c.want) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if (refusal.Problem == ProblemDamaged) != (c.want == incomplete) || refusal.Problem == "" {
			t.Errorf("%s: problem %q", name, refusal.Problem)
		}
	}
}

func TestCheckRefusesALargeTexture(t *testing.T) {
	picture := texture(t, MaxTextureSide+1, 1)
	json := fmt.Sprintf(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":%[1]d}],"bufferViews":[{"buffer":0,"byteLength":%[1]d}],"images":[{"bufferView":0,"mimeType":"image/png"}],`+
		`"accessors":[{"count":3,"type":"VEC3"}],"meshes":[{"primitives":[{"attributes":{"POSITION":0}}]}],"nodes":[{"mesh":0}],"scenes":[{"nodes":[0]}]}`, len(picture))
	if err := check(file(json, picture)); err == nil || !strings.Contains(err.Error(), "4097 × 1 pixels") {
		t.Fatal(err)
	}
}

func TestCheckRefusesACutFile(t *testing.T) {
	whole := file(scene, make([]byte, 36))
	for _, n := range []int{0, 3, 12, 19, 20, 40, len(whole) - 1} {
		if err := check(whole[:n]); !errors.Is(err, errDamaged) {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
	if err := check(append(whole, 0, 0, 0, 0)); !errors.Is(err, errDamaged) {
		t.Errorf("more than the file says: %v", err)
	}
	lies := bytes.Clone(whole)
	binary.LittleEndian.PutUint32(lies[12:], 0xfffffff0)
	if err := check(lies); err == nil {
		t.Error("a length beyond the file passed")
	}
}
