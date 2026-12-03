// Package dsstore writes Finder .DS_Store files (the "Bud1" buddy-allocator
// format) entirely in Go: window settings, icon-view parameters (with an
// embedded background-image alias), icon positions, and the per-file
// location records — everything appdmg-style DMG dressing needs.
//
// Format (per the ds_store/dmgbuild reference implementation and observed
// macOS output):
//
//	header 32 bytes: magic1=1, "Bud1", rootOffset, rootSize, offset2,
//	16 unknown bytes; ALL data lives at file offset + 4.
//	root block: block count, unknown, 256-padded offset table (offset|width),
//	  TOC (name -> block number), then 32 free-lists (count, offsets).
//	DSDB superblock: root node, levels, records, nodes, page size.
//	tree nodes: [next u32][count u32][mode u32] + entries; index nodes carry
//	  a child pointer per entry; the last child pointer trails the entries.
package dsstore

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"unicode/utf16"
)

const (
	pageSize = 4096
	// all data is stored at file offset + 4 (the "fixed offset of four
	// bytes" quirk of the format)
	headerSize = 32
)

// Entry is one .DS_Store record: filename, 4-char code, type, value.
type Entry struct {
	Filename string
	Code     string // "Iloc", "bwsp", "icvp", "vSrn", ...
	Type     string // "blob", "long", "bool", "ustr", ...
	Value    []byte // encoded value bytes
}

// entries sorts before writing: filename case-insensitive, then code.
func sortEntries(es []Entry) {
	sort.Slice(es, func(a, b int) bool {
		fa, fb := fold(es[a].Filename), fold(es[b].Filename)
		if fa != fb {
			return fa < fb
		}
		return es[a].Code < es[b].Code
	})
}

func fold(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		lr := rune(int(r) | 0x20)
		if 'a' <= lr && lr <= 'z' || lr >= 0x80 {
			out = append(out, lr)
		} else {
			out = append(out, r)
		}
	}
	return string(out)
}

func entryBytes(e Entry) []byte {
	var b bytes.Buffer
	name := utf16.Encode([]rune(e.Filename))
	var t [4]byte
	binary.BigEndian.PutUint32(t[:], uint32(len(name)))
	b.Write(t[:])
	for _, u := range name {
		binary.BigEndian.PutUint16(t[:2], uint16(u))
		b.Write(t[:2])
	}
	b.WriteString(e.Code)
	b.WriteString(e.Type)
	switch e.Type {
	case "long", "shor":
		binary.BigEndian.PutUint32(t[:], binary.BigEndian.Uint32(e.Value))
		b.Write(t[:])
	case "bool":
		b.WriteByte(boolByte(len(e.Value) > 0 && e.Value[0] != 0))
	case "blob":
		binary.BigEndian.PutUint32(t[:], uint32(len(e.Value)))
		b.Write(t[:])
		b.Write(e.Value)
	case "ustr":
		v := utf16.Encode([]rune(string(e.Value)))
		binary.BigEndian.PutUint32(t[:], uint32(len(v)))
		b.Write(t[:])
		for _, u := range v {
			binary.BigEndian.PutUint16(t[:2], uint16(u))
			b.Write(t[:2])
		}
	case "type":
		b.Write(e.Value[:4])
	case "comp", "dutc":
		b.Write(e.Value[:8])
	default:
		panic("dsstore: unknown type " + e.Type)
	}
	return b.Bytes()
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// Build renders the .DS_Store bytes for the given entries.
func Build(entries []Entry) ([]byte, error) {
	for _, e := range entries {
		if len(e.Code) != 4 || len(e.Type) != 4 {
			return nil, fmt.Errorf("dsstore: code/type must be 4 chars: %q %q", e.Code, e.Type)
		}
	}
	sortEntries(entries)

	// pack entries into leaf nodes (fixed page size)
	type node struct {
		entries  []Entry
		rawBytes [][]byte
	}
	var leaves []node
	var cur node
	for _, e := range entries {
		b := entryBytes(e)
		// header 12 + 4 next ptr + entries + 4 trailing child ptr (index)
		// leaf: 12 header + entries; keep margin
		if len(cur.rawBytes) > 0 && 12+len(b)+sumLen(cur.rawBytes) > pageSize-8 {
			leaves = append(leaves, cur)
			cur = node{}
		}
		cur.entries = append(cur.entries, e)
		cur.rawBytes = append(cur.rawBytes, b)
	}
	if len(cur.rawBytes) > 0 {
		leaves = append(leaves, cur)
	}

	// buddy allocator state: offsets are multiples of 32; width = log2 size.
	// We place: root block at 2048 (width 11), DSDB superblock (width 5, 32B),
	// tree nodes at 4096-multiples (width 12).
	// Offsets in the table are (offset | width).
	type block struct {
		offset uint32
		width  uint32
		data   []byte
		name   string // TOC name, empty = unnamed
	}
	var blocks []block
	addBlock := func(offset, width uint32, data []byte, name string) int {
		blocks = append(blocks, block{offset: offset, width: width, data: data, name: name})
		return len(blocks) - 1
	}

	// 1. root block placeholder (index 0)
	rootBlockIdx := addBlock(2048, 11, nil, "")
	// 2. DSDB superblock placeholder (index 1)
	dsdbIdx := addBlock(32, 5, nil, "DSDB")
	// 3. tree nodes
	nodeIdx := make([]int, len(leaves))
	for i, ln := range leaves {
		var b bytes.Buffer
		var t [4]byte
		binary.BigEndian.PutUint32(t[:], 0) // next
		b.Write(t[:])
		binary.BigEndian.PutUint32(t[:], uint32(len(ln.entries))) // count
		b.Write(t[:])
		binary.BigEndian.PutUint32(t[:], 0) // mode
		b.Write(t[:])
		for _, raw := range ln.rawBytes {
			b.Write(raw)
		}
		// tree nodes are full 4 KiB pages
		nd := b.Bytes()
		if len(nd) < pageSize {
			nd = append(nd, make([]byte, pageSize-len(nd))...)
		}
		nodeIdx[i] = addBlock(uint32(8192+i*pageSize), 12, nd, "")
	}
	// DSDB superblock content: root node (= first leaf), levels, records,
	// nodes, page size
	var sb bytes.Buffer
	var t [4]byte
	rootNode := uint32(2) // block number of the first tree node (0=root,1=DSDB)
	binary.BigEndian.PutUint32(t[:], rootNode)
	sb.Write(t[:])
	binary.BigEndian.PutUint32(t[:], 1) // levels
	sb.Write(t[:])
	binary.BigEndian.PutUint32(t[:], uint32(len(entries)))
	sb.Write(t[:])
	binary.BigEndian.PutUint32(t[:], uint32(len(leaves)))
	sb.Write(t[:])
	binary.BigEndian.PutUint32(t[:], pageSize)
	sb.Write(t[:])
	blocks[dsdbIdx].data = sb.Bytes()

	// root block content: offsets table, TOC, free lists
	var rb bytes.Buffer
	binary.BigEndian.PutUint32(t[:], uint32(len(blocks)))
	rb.Write(t[:])
	binary.BigEndian.PutUint32(t[:], 0) // unknown2
	rb.Write(t[:])
	// offsets padded to a multiple of 256 entries
	pad := (len(blocks) + 255) & ^255
	for i := 0; i < pad; i++ {
		if i < len(blocks) {
			binary.BigEndian.PutUint32(t[:], blocks[i].offset|blocks[i].width)
		} else {
			binary.BigEndian.PutUint32(t[:], 0)
		}
		rb.Write(t[:])
	}
	// TOC: sorted by name; unnamed blocks never appear
	names := []string{}
	for _, b := range blocks {
		if b.name != "" {
			names = append(names, b.name)
		}
	}
	sort.Strings(names)
	binary.BigEndian.PutUint32(t[:], uint32(len(names)))
	rb.Write(t[:])
	for _, n := range names {
		rb.WriteByte(byte(len(n)))
		rb.WriteString(n)
		var val uint32
		for i, b := range blocks {
			if b.name == n {
				val = uint32(i)
			}
		}
		binary.BigEndian.PutUint32(t[:], val)
		rb.Write(t[:])
	}
	// free lists (widths 0..31): one free block each for widths 5..30 at
	// power-of-two offsets, mirroring the reference layout
	for w := 0; w < 32; w++ {
		if w >= 5 && w <= 30 {
			// free blocks at 2^w (but skip those we allocated: 32, 2048,
			// 8192..)
			off := uint32(1) << uint(w)
			switch off {
			case 32, 2048:
				binary.BigEndian.PutUint32(t[:], 0)
			default:
				if off >= 8192 && off < uint32(8192+len(leaves)*pageSize) {
					binary.BigEndian.PutUint32(t[:], 0)
				} else {
					binary.BigEndian.PutUint32(t[:], 1)
					rb.Write(t[:])
					binary.BigEndian.PutUint32(t[:], off)
					continue
				}
			}
		} else {
			binary.BigEndian.PutUint32(t[:], 0)
		}
		rb.Write(t[:])
	}
	rbData := rb.Bytes()
	if len(rbData) < 2048 {
		rbData = append(rbData, make([]byte, 2048-len(rbData))...)
	}
	blocks[rootBlockIdx].data = rbData

	// serialize: header + 4-byte-shifted blocks
	var out bytes.Buffer
	var h [4]byte
	binary.BigEndian.PutUint32(h[:], 1)
	out.Write(h[:])
	out.WriteString("Bud1")
	binary.BigEndian.PutUint32(h[:], 2048)
	out.Write(h[:])
	binary.BigEndian.PutUint32(h[:], uint32(len(blocks[0].data)))
	out.Write(h[:])
	binary.BigEndian.PutUint32(h[:], 2048)
	out.Write(h[:])
	// 16 unknown bytes (observed pattern)
	out.Write([]byte{0x00, 0x00, 0x10, 0x0c, 0x00, 0x00, 0x00, 0x87, 0x00, 0x00, 0x20, 0x0b, 0x00, 0x00, 0x00, 0x00})
	// pad to 2048+4 region: header occupies 32 bytes; blocks live at
	// offset+4. Fill gaps with zeros up to the highest block end.
	maxEnd := 0
	for _, b := range blocks {
		end := int(b.offset) + len(b.data)
		if end > maxEnd {
			maxEnd = end
		}
	}
	body := make([]byte, maxEnd)
	for _, b := range blocks {
		copy(body[b.offset:], b.data)
	}
	out.Write(body)
	// data shift: total = 4 (magic1) + 28 rest-of-header + body, but every
	// block offset maps to file offset+4. The reference writes the header
	// (32B) then zeros to 2048+4? No: it writes header then the body where
	// each block sits at (offset+4). body[0..4) overlaps the header tail.
	// Rebuild precisely: file = header(32) + padding to make root block sit
	// at 2048+4.
	res := make([]byte, 0, len(body)+40)
	res = append(res, out.Bytes()...)
	// root at file offset 2048+4; pad between header and root
	if len(res) < 2048+4 {
		res = append(res, make([]byte, 2048+4-len(res))...)
	}
	for _, b := range blocks {
		if b.offset == 2048 {
			copy(res[2048+4:], b.data)
		}
	}
	// other blocks at offset+4
	for _, b := range blocks {
		if b.offset == 2048 {
			continue
		}
		end := int(b.offset) + 4 + len(b.data)
		if len(res) < end {
			res = append(res, make([]byte, end-len(res))...)
		}
		copy(res[int(b.offset)+4:], b.data)
	}
	return res, nil
}

func sumLen(bs [][]byte) int {
	n := 0
	for _, b := range bs {
		n += len(b)
	}
	return n
}
