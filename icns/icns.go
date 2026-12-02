// Package icns writes Apple .icns icon containers by embedding PNG data
// directly (ic07/ic08/ic09/ic10/ic11..ic14 types). PNG embedding preserves
// the alpha channel exactly, which is what third-party icns converters
// historically broke (black-background icons).
package icns

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// errNoLargeEnoughMaster is returned when the master PNG is too small to be
// a reasonable icon source.
var errNoLargeEnoughMaster = errors.New("icns: master PNG too small (need >= 16px)")

// IconType is a 4-byte OSType, e.g. "ic09" (512px PNG).
type IconType string

// PNG-carrying icon types (macOS 10.5+ reads all of these).
const (
	Type16     IconType = "icp4" // 16x16 PNG
	Type32     IconType = "icp5" // 32x32 PNG
	Type128    IconType = "ic07" // 128x128 PNG
	Type256    IconType = "ic08" // 256x256 PNG
	Type512    IconType = "ic09" // 512x512 PNG
	Type1024   IconType = "ic10" // 1024x1024 PNG (retina "hqd")
	Type256Ret IconType = "ic11" // 256x256 @2x (i.e. 512px PNG)
	Type512Ret IconType = "ic12" // 512x512 @2x (i.e. 1024px PNG)
	Type32Ret  IconType = "ic13" // 32x32 @2x (64px PNG)
	Type128Ret IconType = "ic14" // 128x128 @2x (256px PNG)
)

// PNG is one icon entry: the OSType plus raw PNG bytes.
type PNG struct {
	Type IconType
	Data []byte
}

// Encode writes an ICNS container around the given PNG entries. The format:
// magic "icns", total length (u32 BE), then per entry OSType + length(u32 BE,
// including the 8-byte header) + PNG data.
func Encode(icons []PNG) ([]byte, error) {
	var body bytes.Buffer
	for _, ic := range icons {
		if len(ic.Type) != 4 {
			return nil, fmt.Errorf("icns: bad type %q", ic.Type)
		}
		if len(ic.Data) == 0 {
			return nil, fmt.Errorf("icns: empty PNG for %s", ic.Type)
		}
		body.WriteString(string(ic.Type))
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(ic.Data)+8))
		body.Write(hdr[:])
		body.Write(ic.Data)
	}
	var out bytes.Buffer
	out.WriteString("icns")
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(body.Len()+8))
	out.Write(hdr[:])
	out.Write(body.Bytes())
	return out.Bytes(), nil
}
