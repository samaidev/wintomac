package icns

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

// gradientPNG returns a w x h NRGBA image whose alpha runs 0 (left) -> 255
// (right), encoded as PNG.
func gradientPNG(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: 200, G: 30, B: 40, A: uint8(x * 255 / (w - 1))})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func decodeICNSEntries(t *testing.T, icns []byte) map[IconType][]byte {
	t.Helper()
	if string(icns[0:4]) != "icns" {
		t.Fatalf("bad icns magic %q", icns[0:4])
	}
	total := int(binaryLen(icns[4:8]))
	if total != len(icns) {
		t.Fatalf("icns total length %d != %d", total, len(icns))
	}
	entries := map[IconType][]byte{}
	i := 8
	for i+8 <= len(icns) {
		typ := IconType(icns[i : i+4])
		n := int(binaryLen(icns[i+4 : i+8]))
		if n < 8 || i+n > len(icns) {
			t.Fatalf("bad entry length %d at %d", n, i)
		}
		entries[typ] = icns[i+8 : i+n]
		i += n
	}
	return entries
}

func binaryLen(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func TestBuildFromPNGAlphaPreserved(t *testing.T) {
	master := gradientPNG(512, 512)
	icns, err := BuildFromPNG(master)
	if err != nil {
		t.Fatal(err)
	}
	entries := decodeICNSEntries(t, icns)
	// a 512 master must produce all sizes <= 512 and skip 1024
	for _, typ := range []IconType{Type16, Type32, Type128, Type256, Type512} {
		if _, ok := entries[typ]; !ok {
			t.Errorf("missing entry %s", typ)
		}
	}
	for _, typ := range []IconType{Type1024, Type512Ret} {
		if _, ok := entries[typ]; ok {
			t.Errorf("upscaled entry %s should be skipped", typ)
		}
	}
	// decode the 512 entry: alpha channel must survive exactly
	img, err := png.Decode(bytes.NewReader(entries[Type512]))
	if err != nil {
		t.Fatal(err)
	}
	if img.At(0, 256).(color.NRGBA).A != 0 {
		t.Error("left edge alpha != 0 (alpha channel was lost)")
	}
	if img.At(511, 256).(color.NRGBA).A != 255 {
		t.Error("right edge alpha != 255")
	}
}

func TestBuildFromPNG1024Master(t *testing.T) {
	icns, err := BuildFromPNG(gradientPNG(1024, 1024))
	if err != nil {
		t.Fatal(err)
	}
	entries := decodeICNSEntries(t, icns)
	if _, ok := entries[Type1024]; !ok {
		t.Error("1024 master should emit ic10")
	}
	if _, ok := entries[Type512Ret]; !ok {
		t.Error("1024 master should emit ic12 (512@2x)")
	}
}

func TestBuildFromPNGTooSmall(t *testing.T) {
	if _, err := BuildFromPNG(gradientPNG(8, 8)); err == nil {
		t.Fatal("expected error for 8px master")
	}
}

func TestEncodeRejectsBadInput(t *testing.T) {
	if _, err := Encode([]PNG{{Type: "toolong", Data: []byte("x")}}); err == nil {
		t.Fatal("expected error for bad OSType")
	}
	if _, err := Encode([]PNG{{Type: Type512, Data: nil}}); err == nil {
		t.Fatal("expected error for empty PNG")
	}
}
