package api

import (
	"encoding/binary"
	"strings"
	"testing"
)

func modelGLB(more string) string {
	scene := `{"asset":{"version":"2.0"},"buffers":[{"byteLength":36` + more + `}],"bufferViews":[{"buffer":0,"byteLength":36}],"accessors":[{"bufferView":0,"componentType":5126,"count":3,"type":"VEC3"}],` +
		`"meshes":[{"primitives":[{"attributes":{"POSITION":0}}]}],"nodes":[{"mesh":0}],"scenes":[{"nodes":[0]}]}`
	scene += strings.Repeat(" ", (4-len(scene)%4)%4)
	word := func(n int) string { return string(binary.LittleEndian.AppendUint32(nil, uint32(n))) }
	return "glTF" + word(2) + word(12+8+len(scene)+8+36) + word(len(scene)) + "JSON" + scene + word(36) + "BIN\x00" + strings.Repeat("\x00", 36)
}

func TestArtifactModelIsCheckedWhenAttached(t *testing.T) {
	m, src := filesMatrix(t)
	src.files["fcrew:shared/garden.glb"] = modelGLB("")
	src.files["fcrew:shared/linked.glb"] = modelGLB(`,"uri":"https://evil.example/garden.bin"`)
	src.files["fcrew:shared/page.glb"] = "<script>1</script>"

	for _, file := range []string{"linked", "page"} {
		// The name in the artifact decides, whatever the letters.
		body := wantRefusal(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "a.png", "shared/a.png", "models/a.GLB", "shared/"+file+".glb")), 422, "model_refused")
		if text, _ := body["error"].(string); !strings.Contains(text, "Nothing was saved") || strings.Contains(text, "evil") || body["path"] != "shared/"+file+".glb" {
			t.Errorf("%s: %v", file, body)
		}
	}
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "models/garden.glb", "shared/garden.glb", "models/other.bin", "shared/linked.glb")), 200, "a model")
	for _, f := range filesOf(t, m.do("author", "GET", artifactFilesURL, "")).Files {
		want := "application/octet-stream"
		if f.Path == "models/garden.glb" {
			want = "model/gltf-binary"
		}
		h := m.do("author", "GET", artifactFilesURL+"/"+f.SHA256, "").Header()
		if f.Inline || f.MediaType != want || h.Get("Content-Type") != want || h.Get("X-Content-Type-Options") != "nosniff" ||
			!strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
			t.Errorf("%+v served as %v", f, h)
		}
	}
}
