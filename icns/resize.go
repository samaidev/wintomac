package icns

import (
	"bytes"
	"image"
	"image/png"
)

// FromPNGs builds an .icns from ready-made PNG bytes at specific sizes.
// Entries are emitted in the canonical order (16..1024, then @2x variants).
func FromPNGs(pngs map[IconType][]byte) ([]byte, error) {
	var entries []PNG
	for _, t := range []IconType{Type16, Type32, Type128, Type256, Type512, Type1024, Type256Ret, Type512Ret, Type32Ret, Type128Ret} {
		if d, ok := pngs[t]; ok && len(d) > 0 {
			entries = append(entries, PNG{Type: t, Data: d})
		}
	}
	return Encode(entries)
}

// Resample resizes an RGBA image with box averaging (good enough for icons;
// it also handles downscaling with proper coverage rather than point sampling).
func Resample(src image.Image, w, h int) *image.NRGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// map destination pixel to source box
			x0 := x * sw / w
			x1 := (x + 1) * sw / w
			y0 := y * sh / h
			y1 := (y + 1) * sh / h
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if y1 <= y0 {
				y1 = y0 + 1
			}
			var sr, sg, sb, sa uint64
			var n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					r, g, bb, a := src.At(b.Min.X+sx, b.Min.Y+sy).RGBA()
					sr += uint64(r)
					sg += uint64(g)
					sb += uint64(bb)
					sa += uint64(a)
					n++
				}
			}
			if n == 0 {
				continue
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i+0] = uint8(sr / n >> 8)
			dst.Pix[i+1] = uint8(sg / n >> 8)
			dst.Pix[i+2] = uint8(sb / n >> 8)
			dst.Pix[i+3] = uint8(sa / n >> 8)
		}
	}
	return dst
}

// BuildFromPNG decodes one master PNG and emits an icns with all standard
// icon types resized from it. Sizes larger than the master image are skipped
// (upscaled entries would look blurry on Retina displays).
func BuildFromPNG(master []byte) ([]byte, error) {
	img, err := png.Decode(bytes.NewReader(master))
	if err != nil {
		return nil, err
	}
	mw := img.Bounds().Dx()
	pngs := map[IconType][]byte{}
	sizes := map[IconType]int{
		Type16: 16, Type32: 32, Type128: 128, Type256: 256,
		Type512: 512, Type1024: 1024,
		Type256Ret: 512, Type512Ret: 1024, Type32Ret: 64, Type128Ret: 256,
	}
	for t, px := range sizes {
		if px > mw {
			continue
		}
		out := Resample(img, px, px)
		var buf bytes.Buffer
		if err := png.Encode(&buf, out); err != nil {
			return nil, err
		}
		pngs[t] = buf.Bytes()
	}
	if len(pngs) == 0 {
		return nil, errNoLargeEnoughMaster
	}
	return FromPNGs(pngs)
}
