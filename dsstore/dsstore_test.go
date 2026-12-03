package dsstore

import (
	"encoding/binary"
	"testing"
)

// parseDSStore is a minimal independent parser (mirrors the reference
// layout) used to prove our writer's structure round-trips.
func parseDSStore(t *testing.T, d []byte) (map[string]map[string][]byte, int) {
	t.Helper()
	if string(d[4:8]) != "Bud1" {
		t.Fatalf("bad magic %q", d[4:8])
	}
	rootOff := int(binary.BigEndian.Uint32(d[8:12]))
	rootSize := int(binary.BigEndian.Uint32(d[12:16]))
	root := d[rootOff+4 : rootOff+4+rootSize]
	nBlocks := int(binary.BigEndian.Uint32(root[0:4]))
	// offsets padded to 256
	pad := (nBlocks + 255) & ^255
	offs := make([]uint32, nBlocks)
	for i := 0; i < nBlocks; i++ {
		offs[i] = binary.BigEndian.Uint32(root[8+4*i:])
	}
	pos := 8 + 4*pad
	tocN := int(binary.BigEndian.Uint32(root[pos:]))
	pos += 4
	toc := map[string]int{}
	for i := 0; i < tocN; i++ {
		l := int(root[pos])
		pos++
		name := string(root[pos : pos+l])
		pos += l
		toc[name] = int(binary.BigEndian.Uint32(root[pos:]))
		pos += 4
	}
	dsdb, ok := toc["DSDB"]
	if !ok {
		t.Fatal("no DSDB in TOC")
	}
	sbAddr := offs[dsdb]
	sbOff := int(sbAddr & ^uint32(0x1F))
	sb := d[sbOff+4 : sbOff+4+32]
	rootnode := binary.BigEndian.Uint32(sb[0:4])
	records := binary.BigEndian.Uint32(sb[8:12])
	psize := binary.BigEndian.Uint32(sb[16:20])

	// walk tree nodes (single leaf level from our writer)
	result := map[string]map[string][]byte{}
	var walk func(num uint32)
	walk = func(num uint32) {
		addr := offs[num]
		off := int(addr & ^uint32(0x1F))
		blk := d[off+4 : off+4+int(psize)]
		next := binary.BigEndian.Uint32(blk[0:4])
		count := binary.BigEndian.Uint32(blk[4:8])
		pos := 12
		for i := uint32(0); i < count; i++ {
			nlen := binary.BigEndian.Uint32(blk[pos:])
			pos += 4
			name := string(blockDecodeUTF16(blk[pos : pos+2*int(nlen)]))
			pos += 2 * int(nlen)
			code := string(blk[pos : pos+4])
			typ := string(blk[pos+4 : pos+8])
			pos += 8
			var val []byte
			switch typ {
			case "long":
				val = blk[pos : pos+4]
				pos += 4
			case "bool":
				val = blk[pos : pos+1]
				pos++
			case "blob":
				vlen := int(binary.BigEndian.Uint32(blk[pos:]))
				pos += 4
				val = blk[pos : pos+vlen]
				pos += vlen
			case "ustr":
				ulen := int(binary.BigEndian.Uint32(blk[pos:]))
				pos += 4
				val = blk[pos : pos+2*ulen]
				pos += 2 * ulen
			}
			if result[name] == nil {
				result[name] = map[string][]byte{}
			}
			result[name][code+":"+typ] = val
		}
		if next != 0 {
			walk(next)
		}
	}
	walk(rootnode)
	return result, int(records)
}

func blockDecodeUTF16(b []byte) []rune {
	out := make([]rune, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		out = append(out, rune(binary.BigEndian.Uint16(b[i:i+2])))
	}
	return out
}

func TestBuildRoundtrip(t *testing.T) {
	entries := []Entry{
		WindowPosition(100, 100, 600, 450),
		VersionStamp(),
		Iloc("MyTool.app", 180, 180),
		Iloc("Applications", 420, 180),
	}
	icvp, err := ViewOptions(128, nil, 1.0, 1.0, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	entries = append(entries, icvp)
	d, err := Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(d) == 0 || string(d[4:8]) != "Bud1" {
		t.Fatal("bad file")
	}
	res, records := parseDSStore(t, d)
	if records != 5 {
		t.Errorf("records %d != 5", records)
	}
	if res["."]["vSrn:long"] == nil {
		t.Error("vSrn missing")
	}
	if res["."]["bwsp:blob"] == nil || res["."]["icvp:blob"] == nil {
		t.Error("window/view blobs missing")
	}
	if res["MyTool.app"]["Iloc:blob"] == nil {
		t.Error("MyTool.app Iloc missing")
	}
	if res["Applications"]["Iloc:blob"] == nil {
		t.Error("Applications Iloc missing")
	}
	// icon positions decode correctly
	loc := res["MyTool.app"]["Iloc:blob"]
	x := binary.BigEndian.Uint32(loc[0:4])
	y := binary.BigEndian.Uint32(loc[4:8])
	if x != 180 || y != 180 {
		t.Errorf("Iloc position (%d,%d) != (180,180)", x, y)
	}
}

func TestBuildWithBackground(t *testing.T) {
	bg := Alias("MyTool", "background.png")
	if len(bg) < 64 || string(bg[:4]) != "book" {
		t.Fatalf("bad alias blob %d bytes", len(bg))
	}
	icvp, err := ViewOptions(128, bg, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Build([]Entry{icvp, VersionStamp()})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := parseDSStore(t, d)
	blob := res["."]["icvp:blob"]
	if blob == nil {
		t.Fatal("icvp missing")
	}
	// the plist embeds the base64 alias
	if !contains(blob, []byte("backgroundImageAlias")) {
		t.Error("icvp lacks backgroundImageAlias key")
	}
	if !contains(blob, []byte("<data>")) {
		t.Error("icvp lacks base64 data element")
	}
}

func contains(haystack, needle []byte) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
