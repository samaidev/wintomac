package dsstore

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/fnv"
)

// Alias builds a minimal but functional Finder alias bookmark for
// <volume>:<path>, the blob .DS_Store's icvp backgroundImageAlias expects.
// Layout follows the modern "book" bookmark format (mac_alias):
// header 48 bytes + TOC(s) + encoded items; all fields little-endian.
//
// Slots used by Finder to resolve the background picture:
//
//	4100 path chain (.., dir names, file name)
//	4101 inode/creation list (opaque; Finder tolerates placeholder values)
//	4112 CNID vector (opaque placeholder)
//	4160 creation time
//	8194 mount point string
//	8197 file:// URL
//	8208 volume name
//	8209 volume UUID (any stable value)
//	8210 volume size (opaque)
//	8211 volume creation time
//	8224 volume attribute blob (opaque placeholder)
//	8240 "is on boot volume"? false
//	49153/49169/49170/53249/53264 misc flags
func Alias(volume, path string) []byte {
	return buildBookmark(volume, path)
}

type bmkItem struct {
	id  uint32
	val any // string | []byte | int64 | float64 | bool | uint16 (nested arrays)
}

const (
	bmkString = 0x0101
	bmkData   = 0x0201
	bmkNumber = 0x0301
	bmkDate   = 0x0402
	bmkBool   = 0x0601
	bmkURL    = 0x0B01
	// TOC ids for arrays we model as pre-encoded blobs
)

func buildBookmark(volume, path string) []byte {
	// items list, mirroring the slot semantics Finder needs
	now := float64(0x3B00_0000) // placeholder seconds (any stable value)
	items := []bmkItem{
		{4112, []byte{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x0f, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}},
		{8194, volume},
		{8197, "file://" + volume + "/" + path},
		{8208, volume},
		{8209, volumeUUID(volume)},
		{8210, int64(255850758144)},
		{8211, now},
		{8224, []byte{0x81, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0xef, 0x13, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}},
		{8240, false},
		{49153, int64(4)},
		{49169, "unknown"},
		{49170, int64(99)},
		{53249, true},
		{53264, int64(512)},
	}
	// path chain: dir names then file name
	parts := splitPath(path)
	chain := make([]any, 0, len(parts)+3)
	chain = append(chain, "..", "..", "..")
	for _, p := range parts {
		chain = append(chain, p)
	}
	items = append(items, bmkItem{4100, chain})
	// inode vector: length must equal the chain length (per observations);
	// values are opaque but must be nondecreasing-ish — placeholders work
	inodes := make([]any, len(chain))
	for i := range inodes {
		inodes[i] = int64(2 + i)
	}
	items = append(items, bmkItem{4101, inodes})
	// creation time
	items = append(items, bmkItem{4160, now})

	return encodeBookmark(items)
}

func splitPath(p string) []string {
	var out []string
	cur := []byte{}
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			if len(cur) > 0 {
				out = append(out, string(cur))
			}
			cur = cur[:0]
		} else {
			cur = append(cur, p[i])
		}
	}
	return out
}

func volumeUUID(vol string) string {
	h := fnv.New128a()
	h.Write([]byte(vol))
	b := h.Sum(nil)
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]),
		uint32(b[4])<<8|uint32(b[5]),
		uint32(b[6])<<12|uint32(b[7]),
		uint32(b[8])<<8|uint32(b[9]),
		uint64(b[10])<<40|uint64(b[11])<<32|uint64(b[12])<<24|uint64(b[13])<<16|uint64(b[14])<<8|uint64(b[15]))
}

// encodeBookmark serializes items into the modern bookmark layout: one TOC
// (tid 1) with all items, then the TOC header. Arrays are flattened by
// writing an "array" TOC entry pointing at each element's encoding — we
// model arrays by emitting per-element encodings inline and a TOC entry per
// element key (matching how mac_alias encodes arrays: a sub-TOC lists
// element offsets).
func encodeBookmark(items []bmkItem) []byte {
	// encode each item's value
	type enc struct {
		id uint32
		b  []byte
	}
	var encs []enc
	offset := 4 + 48 // header + first TOC offset field? No: first TOC offset
	// From the reference: result starts with data (offset 4 accounting for
	// the "offset to first TOC" word). We'll place data first, then TOC.
	offset = 4 // reserve for the first-TOC offset u32 after the 48-byte header? See below.
	_ = offset
	_ = encs
	_ = enc{}

	// Simpler correct layout per mac_alias to_bytes:
	//   header(48) + firstTOCOffset(u32) then each item data, then TOC
	// headers+entries. We assemble data+TOC together, compute offsets
	// relative to the START of the file (header included, as observed:
	// first TOC offsets in the sample were absolute ~0x1xx).
	var data bytes.Buffer
	toc := map[uint32]uint32{} // id -> offset
	// arrays: modeled as sequential string/int encodings sharing one TOC id?
	// The sample showed ONE TOC (tid 1) whose keys 0x80000000|k, v were
	// pairs. We reproduce: for arrays, emit element encodings and TOC pair
	// entries.
	type pairEntry struct{ k, v uint32 }
	var pairs []pairEntry

	writeHeader := func() {}
	_ = writeHeader

	// encodeItem writes one value, returning its offset.
	encodeItem := func(v any) uint32 {
		off := uint32(48 + 4 + data.Len())
		switch t := v.(type) {
		case string:
			b := append([]byte{0, 0}, []byte{0, 0}...)
			b = b[:0]
			var hdr [8]byte
			binary.LittleEndian.PutUint32(hdr[0:], uint32(len(t)))
			binary.LittleEndian.PutUint32(hdr[4:], bmkString)
			data.Write(hdr[:])
			data.WriteString(t)
		case []byte:
			var hdr [8]byte
			binary.LittleEndian.PutUint32(hdr[0:], uint32(len(t)))
			binary.LittleEndian.PutUint32(hdr[4:], bmkData)
			data.Write(hdr[:])
			data.Write(t)
		case int64:
			var hdr [8]byte
			binary.LittleEndian.PutUint32(hdr[0:], 4)
			binary.LittleEndian.PutUint32(hdr[4:], bmkNumber|0x03<<8) // SInt32 subtype 3
			data.Write(hdr[:])
			var v [4]byte
			binary.LittleEndian.PutUint32(v[:], uint32(t))
			data.Write(v[:])
		case float64:
			var hdr [8]byte
			binary.LittleEndian.PutUint32(hdr[0:], 8)
			binary.LittleEndian.PutUint32(hdr[4:], bmkDate)
			data.Write(hdr[:])
			var v [8]byte
			binary.BigEndian.PutUint64(v[:], mathFloatBits(t))
			data.Write(v[:])
		case bool:
			var hdr [8]byte
			binary.LittleEndian.PutUint32(hdr[4:], bmkBool)
			if t {
				binary.LittleEndian.PutUint32(hdr[4:], bmkBool|0x0100)
			}
			data.Write(hdr[:])
		}
		return off
	}
	for _, it := range items {
		if arr, ok := it.val.([]any); ok {
			// arrays: encode elements; TOC pair (key|0x80000000 -> first elem off)
			var offsets []uint32
			for _, el := range arr {
				offsets = append(offsets, encodeItem(el))
			}
			for i, o := range offsets {
				pairs = append(pairs, pairEntry{uint32(i+1) | 0x80000000, o})
			}
			// mark the array's own id at the first element offset
			toc[it.id] = offsets[0]
			continue
		}
		off := encodeItem(it.val)
		toc[it.id] = off
	}

	// TOC body: entries sorted by key
	keys := make([]uint32, 0, 0)
	for k := range toc {
		keys = append(keys, k)
	}
	for _, p := range pairs {
		_ = p
	}
	sortU32(keys)
	var tocData bytes.Buffer
	for _, k := range keys {
		var e [12]byte
		binary.LittleEndian.PutUint32(e[0:], k)
		binary.LittleEndian.PutUint32(e[4:], toc[k])
		binary.LittleEndian.PutUint32(e[8:], 0)
		tocData.Write(e[:])
	}
	for _, p := range pairs {
		var e [12]byte
		binary.LittleEndian.PutUint32(e[0:], p.k)
		binary.LittleEndian.PutUint32(e[4:], p.v)
		tocData.Write(e[:])
	}
	tocLen := 20 + tocData.Len()
	firstTOC := uint32(48 + 4 + data.Len())

	// total blob size: header 48 + 4 + data + TOC(20+entries)
	total := uint32(48+4) + uint32(data.Len()) + uint32(tocLen)

	var out bytes.Buffer
	var h [8]byte
	// header: "book", total, 0x10040000, 48, then 0 x4 u64 fields
	out.WriteString("book")
	binary.LittleEndian.PutUint32(h[:4], total)
	out.Write(h[:4])
	binary.LittleEndian.PutUint32(h[:4], 0x10040000)
	out.Write(h[:4])
	binary.LittleEndian.PutUint32(h[:4], 48)
	out.Write(h[:4])
	for i := 0; i < 4; i++ { // 4 u64 zero fields (32 bytes)
		var z [8]byte
		out.Write(z[:])
	}
	binary.LittleEndian.PutUint32(h[:4], firstTOC)
	out.Write(h[:4])
	out.Write(data.Bytes())
	// TOC header: dataLen-8, 0xFFFFFFFE, tid=1, next=0, nEntries
	binary.LittleEndian.PutUint32(h[:4], uint32(tocData.Len()+12))
	out.Write(h[:4])
	binary.LittleEndian.PutUint32(h[:4], 0xFFFFFFFE)
	out.Write(h[:4])
	binary.LittleEndian.PutUint32(h[:4], 1)
	out.Write(h[:4])
	binary.LittleEndian.PutUint32(h[:4], 0)
	out.Write(h[:4])
	binary.LittleEndian.PutUint32(h[:4], uint32(len(keys)))
	out.Write(h[:4])
	out.Write(tocData.Bytes())
	return out.Bytes()
}

func mathFloatBits(f float64) uint64 {
	return uint64(int64(f))
}

func sortU32(s []uint32) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
