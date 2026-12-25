package photo

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// modelWith is a 3D model whose JSON has more in it, such as `"extras":{}`.
func modelWith(more string) []byte {
	b := modelOf("image/png")
	n := binary.LittleEndian.Uint32(b[12:])
	text := strings.TrimSpace(string(b[20 : 20+n]))
	text = strings.TrimSuffix(text, "}") + "," + more + "}"
	text += strings.Repeat(" ", (4-len(text)%4)%4)
	out := append([]byte("glTF\x02\x00\x00\x00"), 0, 0, 0, 0)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(text)))
	out = append(append(append(out, "JSON"...), text...), b[20+n:]...)
	binary.LittleEndian.PutUint32(out[8:], uint32(len(out)))
	return out
}

func quoted(text string) string {
	raw, _ := json.Marshal(text)
	return string(raw)
}

func TestModelNotes(t *testing.T) {
	xmp := func(packet string) string {
		return `"extensionsUsed":["KHR_xmp_json_ld"],"extensions":{"KHR_xmp_json_ld":{"packets":[` + packet + `]}}`
	}
	for name, c := range map[string]struct {
		more string
		want Finding
	}{
		"XMP":                    {xmp(`{"@context":{"exif":"http://ns.adobe.com/exif/1.0/"},"exif:GPSLatitude":"50,5.25N"}`), HasLocation},
		"XMP, another prefix":    {xmp(`{"@context":{"e":"http://ns.adobe.com/exif/1.0/"},"e:GPSLongitude":"14,2.1E"}`), HasLocation},
		"XMP, a city":            {xmp(`{"photoshop:City":"Prague"}`), HasLocation},
		"XMP, geo":               {xmp(`{"geo:lat":50.1}`), HasLocation},
		"XMP, a renamed term":    {xmp(`{"@context":{"x":"http://www.w3.org/2003/01/geo/wgs84_pos#lat"},"x":50.1}`), Unchecked},
		"XMP without a place":    {xmp(`{"@context":{"dc":"http://purl.org/dc/elements/1.1/"},"dc:title":{"@set":["Garden"]},"dc:creator":"Jana"}`), NoLocation},
		"latitude":               {`"extras":{"site":{"Latitude":50.0755}}`, HasLocation},
		"GPS in a list":          {`"extras":{"gps":[50.0755,14.4378]}`, HasLocation},
		"short names":            {`"extras":{"siteLat":50.0755,"siteLng":14.4378}`, HasLocation},
		"geolocation":            {`"extras":{"geo_location":{"x":50.0755}}`, HasLocation},
		"GeoJSON":                {`"extras":{"type":"Point","coordinates":[14.4378,50.0755]}`, HasLocation},
		"globe":                  {`"extensions":{"CESIUM_RTC":{"center":[3969000.1,1024000.2,4870000.3]}}`, HasLocation},
		"GPS in a text":          {`"extras":{"comment":"GPS: 50.0755 14.4378"}`, HasLocation},
		"degrees":                {`"extras":{"comment":"50°4'31.8\"N 14°26'16\"E"}`, HasLocation},
		"as in a video":          {`"extras":{"comment":"+50.0755+014.4378/"}`, HasLocation},
		"map":                    {`"extras":{"source":"https://www.google.com/maps/@50.0755,14.4378,17z"}`, HasLocation},
		"address of a place":     {`"extras":{"source":"geo:50.0755,14.4378"}`, HasLocation},
		"XMP in a text":          {`"extras":{"xmp":` + quoted(`<rdf:Description exif:GPSLatitude="50,5N"/>`) + `}`, HasLocation},
		"JSON in a text":         {`"extras":{"note":` + quoted(`{"lat":50.0755,"lon":14.4378}`) + `}`, HasLocation},
		"damaged JSON in a text": {`"extras":{"note":` + quoted(`{"latitude":`) + `}`, Unchecked},
		"two numbers":            {`"extras":{"note":"50.0755, 14.4378"}`, Unchecked},
		"geo numbers":            {`"extras":{"geo":[50.0755,14.4378]}`, Unchecked},
		"picture as text":        {`"extras":{"preview":"data:image/jpeg;base64,/9j/4AAQ"}`, Unchecked},
		"name twice":             {`"extras":{"a":1,"a":2}`, Unchecked},

		"no place in it": {`"extras":{"gps":null,"latitude":"","geotag":false,"GPSInfo":{}}`, NoLocation},
		"names of parts": {`"materials":[{"name":"north wall"},{"name":"Long side, east"},{"name":"GPS antenna 3"},{"name":"flat_geo"}]`, NoLocation},
		"Blender":        {`"extras":{"geo":"box","flat":50.1,"longest":14.2,"location":[50.0755,14.4378,1],"_RNA_UI":{"min":0.5},"glTF2ExportSettings":{"export_apply":1}}`, NoLocation},
		"SketchUp":       {`"extras":{"GeoReference":{"UsesGeoReferencing":false,"GeoReferenceNorthAngle":0.0},"sku":"12.3456"}`, NoLocation},
		"sphere":         {`"extras":{"latitudeSegments":16,"longitude_bands":32}`, NoLocation},
		"vector as text": {`"extras":{"axis":"0.5000,0.5000","size":"12.5000 14.2500 1.0000"}`, NoLocation},
	} {
		if got := Embedded(t.Context(), modelWith(c.more)); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
	chunk := append(modelWith(`"extras":{}`), "\x04\x00\x00\x00NOTEabcd"...)
	binary.LittleEndian.PutUint32(chunk[8:], uint32(len(chunk)))
	if got := Embedded(t.Context(), chunk); got != Unchecked {
		t.Errorf("a part of an unknown kind: %d", got)
	}
}

func TestModelNotesEnd(t *testing.T) {
	// Names that ask again and again whether there is anything in the rest.
	deep := `"extras":` + strings.Repeat(`{"gps":`, 5000) + `[` + strings.TrimSuffix(strings.Repeat("[],", 200_000), ",") + `]` + strings.Repeat("}", 5000)
	if got := Embedded(t.Context(), modelWith(deep)); got != Unchecked {
		t.Errorf("repeated: %d", got)
	}
	many := modelWith(`"extras":[` + strings.TrimSuffix(strings.Repeat("1,", 100_000), ",") + `]`)
	ctx := &looked{t.Context(), 0, 5}
	if got := Embedded(ctx, many); got != Unchecked || ctx.times > 10 {
		t.Errorf("after the request ended: %d, %d looks", got, ctx.times)
	}
}

func TestOrdinaryModelsPass(t *testing.T) {
	for _, name := range []string{"../../cmd/crewship/seeddata/showcase/app/harbour-office/models/office.glb", "../../examples/app-kit/garden/models/garden.glb"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := Embedded(t.Context(), b); got != NoLocation {
			t.Errorf("%s: %d", name, got)
		}
	}
}
