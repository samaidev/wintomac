package dsstore

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// Iloc returns an icon-position entry (16-byte blob: x, y, 0xFFFFFFFF,
// 0xFFFF0000).
func Iloc(filename string, x, y uint32) Entry {
	v := make([]byte, 16)
	binary.BigEndian.PutUint32(v[0:], x)
	binary.BigEndian.PutUint32(v[4:], y)
	binary.BigEndian.PutUint32(v[8:], 0xFFFFFFFF)
	binary.BigEndian.PutUint32(v[12:], 0xFFFF0000)
	return Entry{Filename: filename, Code: "Iloc", Type: "blob", Value: v}
}

// ViewOptions builds the icvp plist blob: icon view settings, optionally
// with a background image alias (from Alias()) and a background color.
func ViewOptions(iconSize float64, background []byte, bgRed, bgGreen, bgBlue float64) (Entry, error) {
	d := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>`+
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`+
		`<plist version="1.0"><dict>`+
		`<key>arrangeBy</key><string>none</string>`+
		`<key>backgroundType</key><integer>%d</integer>`+
		`<key>backgroundColorRed</key><real>%g</real>`+
		`<key>backgroundColorGreen</key><real>%g</real>`+
		`<key>backgroundColorBlue</key><real>%g</real>`+
		`%s`+
		`<key>iconSize</key><real>%g</real>`+
		`<key>textPlacement</key><string>bottom</string>`+
		`<key>viewOptionsVersion</key><integer>1</integer>`+
		`</dict></plist>`,
		boolInt(len(background) > 0), bgRed, bgGreen, bgBlue, aliasTag(background), iconSize)
	return Entry{Filename: ".", Code: "icvp", Type: "blob", Value: []byte(d)}, nil
}

// WindowPosition builds the bwsp plist blob (window bounds etc).
func WindowPosition(x, y, w, h int) Entry {
	d := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>`+
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`+
		`<plist version="1.0"><dict>`+
		`<key>ShowPathbar</key><false/>`+
		`<key>ShowSidebar</key><false/>`+
		`<key>ShowStatusBar</key><false/>`+
		`<key>ShowToolbar</key><false/>`+
		`<key>SidebarWidth</key><integer>180</integer>`+
		`<key>WindowBounds</key><string>{{%d, %d}, {%d, %d}}</string>`+
		`</dict></plist>`, x, y, w, h)
	return Entry{Filename: ".", Code: "bwsp", Type: "blob", Value: []byte(d)}
}

// VersionStamp returns the vSrn entry (long 1) Finder expects.
func VersionStamp() Entry {
	v := make([]byte, 4)
	binary.BigEndian.PutUint32(v, 1)
	return Entry{Filename: ".", Code: "vSrn", Type: "long", Value: v}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func aliasTag(background []byte) string {
	if len(background) == 0 {
		return ""
	}
	return `<key>backgroundImageAlias</key><data>` + base64Encode(background) + `</data>`
}

func base64Encode(b []byte) string {
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var out bytes.Buffer
	for i := 0; i < len(b); i += 3 {
		var b0, b1, b2 byte
		n := len(b) - i
		if n >= 3 {
			b0, b1, b2 = b[i], b[i+1], b[i+2]
		} else if n == 2 {
			b0, b1 = b[i], b[i+1]
		} else {
			b0 = b[i]
		}
		out.WriteByte(chars[b0>>2])
		out.WriteByte(chars[(b0&0x03)<<4|(b1>>4)])
		switch n {
		case 1:
			out.WriteString("==")
		case 2:
			out.WriteByte(chars[(b1&0x0f)<<2|(b2>>6)])
			out.WriteByte('=')
		default:
			out.WriteByte(chars[(b1&0x0f)<<2|(b2>>6)])
			out.WriteByte(chars[b2&0x3f])
		}
	}
	return out.String()
}
