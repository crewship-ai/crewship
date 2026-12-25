// Package glb checks a 3D model before it is attached to an artifact. A GLB
// file is a glTF 2.0 scene with everything it needs inside, and it is opened by
// the browser of every reader, often on a phone. So it may name no other file,
// and its size when drawn is limited, not only its size on disk.
package glb

import (
	"bytes"
	"encoding/binary"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // read the size of the textures
	_ "image/png"
	"io"
	"slices"

	_ "golang.org/x/image/webp"
)

// MediaType is what a model that passed Check is stored and served as.
const MediaType = "model/gltf-binary"

// The limits are for a phone with 4 GB of memory, where a browser closes a page
// that takes more than a few hundred MB.
const (
	// MaxTriangles counts each copy of a repeated part, as it is drawn.
	MaxTriangles = 1_000_000
	// MaxParts are separate draws of one frame. They cost more than triangles.
	MaxParts = 5_000
	// MaxTextureSide is what every phone with WebGL 2 can hold.
	MaxTextureSide = 4096
	// MaxTexturePixels of all textures take 4/3 of 4 bytes each: 256 MB.
	MaxTexturePixels = 48 << 20
	// maxNumbers is how many numbers all accessors may unpack to.
	maxNumbers = 40_000_000
	maxJSON    = 8 << 20
	maxItems   = 100_000
)

// Error says what is wrong with a model and what to do about it.
type Error struct {
	// Problem is one of the Problem constants, for a page that says it in the
	// words of its reader.
	Problem, Message string
}

// What is wrong. All but a damaged file are still models that another program
// opens.
const (
	ProblemDamaged    = "damaged"
	ProblemCompressed = "compressed"
	ProblemLinked     = "linked"
	ProblemExtension  = "extension"
	ProblemHeavy      = "heavy"
	ProblemTextures   = "textures"
	ProblemEmpty      = "empty"
)

func (e *Error) Error() string { return e.Message }

func refuse(problem, format string, args ...any) error {
	return &Error{problem, fmt.Sprintf(format, args...)}
}

var errDamaged = &Error{ProblemDamaged, "This is not a complete GLB file. Export the model again as GLB (binary glTF 2.0)."}

const compressed = "This model uses compression that Crewship cannot open yet. Export the model again without compression."

type document struct {
	Asset struct {
		Version string `json:"version"`
	} `json:"asset"`
	Used     []string `json:"extensionsUsed"`
	Required []string `json:"extensionsRequired"`
	Buffers  []struct {
		ByteLength int64 `json:"byteLength"`
	} `json:"buffers"`
	Views []struct {
		Buffer int   `json:"buffer"`
		Offset int64 `json:"byteOffset"`
		Length int64 `json:"byteLength"`
	} `json:"bufferViews"`
	Accessors []struct {
		Count int64  `json:"count"`
		Type  string `json:"type"`
	} `json:"accessors"`
	Images []struct {
		View     *int   `json:"bufferView"`
		MimeType string `json:"mimeType"`
	} `json:"images"`
	Meshes []struct {
		Primitives []struct {
			Attributes map[string]int `json:"attributes"`
			Indices    *int           `json:"indices"`
			Mode       *int           `json:"mode"`
		} `json:"primitives"`
	} `json:"meshes"`
	Nodes []struct {
		Mesh     *int  `json:"mesh"`
		Children []int `json:"children"`
	} `json:"nodes"`
	Scenes []struct {
		Nodes []int `json:"nodes"`
	} `json:"scenes"`
}

// Extensions that need a decoder or multiply what is drawn. The browser would
// use them also when the file calls them optional.
var refused = map[string]string{
	"KHR_draco_mesh_compression": compressed,
	"EXT_meshopt_compression":    compressed,
	"KHR_meshopt_compression":    compressed,
	"KHR_texture_basisu":         compressed,
	"EXT_mesh_gpu_instancing":    "This model repeats its parts by GPU instancing, which Crewship cannot open yet. Export it again without instancing.",
	"EXT_texture_avif":           "This model has AVIF textures. Export it again with PNG, JPEG or WebP textures.",
}

// Extensions a model may depend on: the ones the browser draws by itself.
var known = []string{
	"KHR_lights_punctual", "KHR_materials_anisotropy", "KHR_materials_clearcoat", "KHR_materials_dispersion", "KHR_materials_emissive_strength",
	"KHR_materials_ior", "KHR_materials_iridescence", "KHR_materials_sheen", "KHR_materials_specular", "KHR_materials_transmission",
	"KHR_materials_unlit", "KHR_materials_volume", "KHR_mesh_quantization", "KHR_texture_transform", "EXT_materials_bump", "EXT_texture_webp",
}

var numbersOf = map[string]int64{"SCALAR": 1, "VEC2": 2, "VEC3": 3, "VEC4": 4, "MAT2": 4, "MAT3": 9, "MAT4": 16}

// Check reads a GLB file of this size. A model that must not be attached
// returns *Error; any other error is one of reading.
func Check(r io.ReaderAt, size int64) error {
	var head [20]byte
	if size < int64(len(head)) {
		return errDamaged
	}
	if _, err := r.ReadAt(head[:], 0); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	word := func(at int) int64 { return int64(binary.LittleEndian.Uint32(head[at:])) }
	if string(head[:4]) != "glTF" || word(4) != 2 || word(8) != size || string(head[16:20]) != "JSON" {
		return errDamaged
	}
	length := word(12)
	if length > maxJSON {
		return refuse(ProblemHeavy, "This model has too many parts. Join or simplify them and export it again.")
	}
	if 20+length > size {
		return errDamaged
	}
	raw := make([]byte, length)
	if _, err := r.ReadAt(raw, 20); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	// Exact names and no name twice, so the browser cannot read it otherwise.
	var tree any
	var doc document
	if jsonv2.Unmarshal(raw, &tree) != nil || jsonv2.Unmarshal(raw, &doc) != nil || len(doc.Asset.Version) < 2 || doc.Asset.Version[:2] != "2." {
		return errDamaged
	}
	if namesFile(tree) {
		return refuse(ProblemLinked, "This model loads some of its parts from other files or addresses. Export it again as one GLB file with everything inside.")
	}
	if err := checkExtensions(doc); err != nil {
		return err
	}
	data, room := 20+length+8, int64(0)
	if data <= size {
		var chunk [8]byte
		if _, err := r.ReadAt(chunk[:], data-8); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		room = int64(binary.LittleEndian.Uint32(chunk[:]))
		if string(chunk[4:]) != "BIN\x00" || room > size-data {
			return errDamaged
		}
	}
	if len(doc.Buffers) > 1 || len(doc.Buffers) == 1 && (doc.Buffers[0].ByteLength < 0 || doc.Buffers[0].ByteLength > room) {
		return errDamaged
	}
	for _, v := range doc.Views {
		if v.Buffer != 0 || v.Offset < 0 || v.Length < 0 || v.Offset > room || v.Length > room-v.Offset {
			return errDamaged
		}
	}
	if err := checkShapes(doc); err != nil {
		return err
	}
	return checkTextures(r, data, doc)
}

// Textures are the pictures inside a model that passes Check.
func Textures(b []byte) ([][]byte, error) {
	if err := Check(bytes.NewReader(b), int64(len(b))); err != nil {
		return nil, err
	}
	data := 20 + int64(binary.LittleEndian.Uint32(b[12:]))
	var doc document
	if err := jsonv2.Unmarshal(b[20:data], &doc); err != nil {
		return nil, err
	}
	out := make([][]byte, len(doc.Images))
	for i, texture := range doc.Images {
		view := doc.Views[*texture.View]
		from := data + 8 + view.Offset
		out[i] = b[from : from+view.Length]
	}
	return out, nil
}

func checkExtensions(doc document) error {
	for _, name := range slices.Concat(doc.Used, doc.Required) {
		if why := refused[name]; why != "" {
			problem := ProblemCompressed
			switch name {
			case "EXT_mesh_gpu_instancing":
				problem = ProblemExtension
			case "EXT_texture_avif":
				problem = ProblemTextures
			}
			return refuse(problem, "%s", why)
		}
	}
	for _, name := range doc.Required {
		if !slices.Contains(known, name) {
			return refuse(ProblemExtension, "This model needs a glTF extension that Crewship does not know (%.60q). Export it again without it.", name)
		}
	}
	return nil
}

// namesFile finds a uri anywhere the viewer could follow it. Notes of the
// author are in extras, which nothing loads.
func namesFile(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		for name, value := range v {
			if name == "uri" || name != "extras" && namesFile(value) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, namesFile)
	}
	return false
}

func checkShapes(doc document) error {
	if len(doc.Nodes) > maxItems || len(doc.Accessors) > maxItems {
		return refuse(ProblemHeavy, "This model has too many parts. Join or simplify them and export it again.")
	}
	var numbers int64
	for _, a := range doc.Accessors {
		per := numbersOf[a.Type]
		if per == 0 || a.Count < 0 {
			return errDamaged
		}
		if a.Count > maxNumbers/per {
			return tooDetailed(0)
		}
		if numbers += a.Count * per; numbers > maxNumbers {
			return tooDetailed(0)
		}
	}
	type cost struct{ triangles, parts int64 }
	meshes := make([]cost, len(doc.Meshes))
	for i, mesh := range doc.Meshes {
		for _, p := range mesh.Primitives {
			at, ok := p.Attributes["POSITION"]
			if p.Indices != nil {
				at, ok = *p.Indices, true
			}
			if !ok || at < 0 || at >= len(doc.Accessors) {
				return errDamaged
			}
			count, mode := doc.Accessors[at].Count, 4
			if p.Mode != nil {
				mode = *p.Mode
			}
			switch mode {
			case 4:
				count /= 3
			case 5, 6:
				count = max(0, count-2)
			}
			meshes[i].triangles += count
			meshes[i].parts++
		}
	}
	// Every node has one parent at most and a scene starts at the top, so what
	// the viewer walks through is a tree.
	child := make([]bool, len(doc.Nodes))
	var drawn cost
	for _, node := range doc.Nodes {
		for _, at := range node.Children {
			if at < 0 || at >= len(child) || child[at] {
				return errDamaged
			}
			child[at] = true
		}
		if node.Mesh == nil {
			continue
		}
		if *node.Mesh < 0 || *node.Mesh >= len(meshes) {
			return errDamaged
		}
		drawn.triangles += meshes[*node.Mesh].triangles
		drawn.parts += meshes[*node.Mesh].parts
	}
	for _, scene := range doc.Scenes {
		for _, at := range scene.Nodes {
			if at < 0 || at >= len(child) || child[at] {
				return errDamaged
			}
		}
	}
	if drawn.parts == 0 || len(doc.Scenes) == 0 {
		return refuse(ProblemEmpty, "There is nothing to see in this model. Export it again with its objects included.")
	}
	if drawn.triangles > MaxTriangles {
		return tooDetailed(drawn.triangles)
	}
	if drawn.parts > MaxParts {
		return refuse(ProblemHeavy, "This model is made of %d separate parts and a phone can draw at most %d. Join them by material and export it again.", drawn.parts, MaxParts)
	}
	return nil
}

func tooDetailed(triangles int64) error {
	if triangles == 0 {
		return refuse(ProblemHeavy, "This model is too detailed for a phone. Simplify it to at most %d triangles and export it again.", MaxTriangles)
	}
	return refuse(ProblemHeavy, "This model has %d triangles and a phone can draw at most %d. Simplify it and export it again.", triangles, MaxTriangles)
}

func checkTextures(r io.ReaderAt, data int64, doc document) error {
	var pixels int64
	for i, texture := range doc.Images {
		if texture.View == nil || *texture.View < 0 || *texture.View >= len(doc.Views) {
			return errDamaged
		}
		if !slices.Contains([]string{"image/png", "image/jpeg", "image/webp"}, texture.MimeType) {
			return refuse(ProblemTextures, "Texture %d of this model is not PNG, JPEG or WebP. Convert it and export the model again.", i+1)
		}
		view := doc.Views[*texture.View]
		size, kind, err := image.DecodeConfig(io.NewSectionReader(r, data+view.Offset, view.Length))
		if err != nil || "image/"+kind != texture.MimeType {
			return refuse(ProblemTextures, "Texture %d of this model is damaged. Export the model again.", i+1)
		}
		if size.Width > MaxTextureSide || size.Height > MaxTextureSide {
			return refuse(ProblemTextures, "Texture %d of this model is %d × %d pixels and a phone can hold at most %d on a side. Make it smaller and export the model again.", i+1, size.Width, size.Height, MaxTextureSide)
		}
		if pixels += int64(size.Width) * int64(size.Height); pixels > MaxTexturePixels {
			return refuse(ProblemTextures, "The textures of this model are too large together for a phone. Halve their size and export the model again.")
		}
	}
	return nil
}
