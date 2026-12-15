// Package plist implements XML and binary (bplist00) plist encoding with no
// external dependencies. Used for Info.plist (XML) and any embedded plist
// blobs macOS expects.
package plist

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Value is one of: string, bool, int64, uint64, float64, Data, time.Time,
// Array, Dict.
type Value interface{}

type Dict map[string]Value
type Array []Value
type Data []byte

// ---------------------------------------------------------------------------
// XML
// ---------------------------------------------------------------------------

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

func xmlValue(b *bytes.Buffer, indent string, v Value) error {
	switch t := v.(type) {
	case string:
		fmt.Fprintf(b, "%s<string>%s</string>\n", indent, xmlEscaper.Replace(t))
	case bool:
		fmt.Fprintf(b, "%s<%t/>\n", indent, t)
	case int:
		// Callers routinely write <integer> as an int literal ("weight": 10);
		// rejecting it just because the documented contract names int64 is a
		// needless trap.
		fmt.Fprintf(b, "%s<integer>%d</integer>\n", indent, t)
	case int32:
		fmt.Fprintf(b, "%s<integer>%d</integer>\n", indent, t)
	case int64:
		fmt.Fprintf(b, "%s<integer>%d</integer>\n", indent, t)
	case uint:
		fmt.Fprintf(b, "%s<integer>%d</integer>\n", indent, t)
	case uint64:
		fmt.Fprintf(b, "%s<integer>%d</integer>\n", indent, t)
	case float64:
		fmt.Fprintf(b, "%s<real>%s</real>\n", indent, strconvFormatFloat(t))
	case Data:
		// <data> in XML plists is base64 (RFC 4648); Apple's writer wraps at
		// 76 chars per line.
		const b64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
		b.WriteString(indent + "<data>")
		raw := []byte(t)
		for i := 0; i < len(raw); i += 57 { // 57 bytes -> 76 base64 chars
			end := i + 57
			if end > len(raw) {
				end = len(raw)
			}
			chunk := raw[i:end]
			var enc []byte
			for j := 0; j < len(chunk); j += 3 {
				n := len(chunk) - j
				var b0, b1, b2 byte
				switch {
				case n >= 3:
					b0, b1, b2 = chunk[j], chunk[j+1], chunk[j+2]
				case n == 2:
					b0, b1 = chunk[j], chunk[j+1]
				case n == 1:
					b0 = chunk[j]
				}
				var out [4]byte
				out[0] = b64[b0>>2]
				out[1] = b64[(b0&0x03)<<4|(b1>>4)]
				switch n {
				case 1:
					out[2], out[3] = '=', '='
				case 2:
					out[2] = b64[(b1&0x0f)<<2|(b2>>6)]
					out[3] = '='
				default:
					out[2] = b64[(b1&0x0f)<<2|(b2>>6)]
					out[3] = b64[b2&0x3f]
				}
				enc = append(enc, out[:]...)
			}
			if i > 0 {
				b.WriteString("\n" + indent)
			}
			b.Write(enc)
		}
		b.WriteString("</data>\n")
	case time.Time:
		fmt.Fprintf(b, "%s<date>%s</date>\n", indent, t.UTC().Format(time.RFC3339))
	case Dict:
		b.WriteString(indent + "<dict>\n")
		for _, k := range sortedKeys(t) {
			fmt.Fprintf(b, "%s\t<key>%s</key>\n", indent, xmlEscaper.Replace(k))
			if err := xmlValue(b, indent+"\t", t[k]); err != nil {
				return err
			}
		}
		b.WriteString(indent + "</dict>\n")
	case Array:
		b.WriteString(indent + "<array>\n")
		for _, e := range t {
			if err := xmlValue(b, indent+"\t", e); err != nil {
				return err
			}
		}
		b.WriteString(indent + "</array>\n")
	default:
		return fmt.Errorf("plist/xml: unsupported %T", v)
	}
	return nil
}

func strconvFormatFloat(f float64) string {
	s := fmt.Sprintf("%v", f)
	return s
}

func sortedKeys(d Dict) []string {
	ks := make([]string, 0, len(d))
	for k := range d {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// MarshalXML renders a complete XML plist document.
func MarshalXML(v Value) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<plist version=\"1.0\">\n")
	if err := xmlValue(&b, "", v); err != nil {
		return nil, err
	}
	b.WriteString("</plist>\n")
	return b.Bytes(), nil
}

// ---------------------------------------------------------------------------
// Binary bplist00
// ---------------------------------------------------------------------------

// MarshalBinary renders v as a binary plist.
//
// Layout: header "bplist00", object table, offset table, 32-byte trailer.
// Object references are index-based; dict/array entries reference children
// by object ID, so the classic approach is: assign IDs during a recursive
// flatten, then emit bytes.
func MarshalBinary(v Value) ([]byte, error) {
	var body bytes.Buffer
	var offsets []uint32 // offsets[id] = byte offset of object id

	// Flatten: every node gets an object ID; children written after parents
	// requires knowing sizes, so we use the standard "write recursively and
	// patch refs" approach instead: two passes with a memo of refs.

	// Pass 1: serialize every object into `body` in post-order, collecting
	// refs. Containers need child refs before children are written, so we
	// write placeholder refs and patch them afterwards.
	type pending struct {
		at      int   // byte position in body of the first child ref
		childID []int // object ids of children in order
	}
	var pendings []pending
	ids := map[Value]int{} // identity for scalars is fine; containers unique
	nextID := 0

	// For container child refs we need 1 or 2 byte refs; we compute object
	// count first to decide ref size.
	objCount := 0
	countObjects(v, &objCount)
	// ref size depends on total object count; decided BEFORE writeObj so slot
	// reservation uses the same width.
	refSize := 1
	if objCount > 255 {
		refSize = 2
	}
	refSlotWidth := refSize

	// NOTE: recursive Dict/Array cannot be map keys; ids only memoizes
	// immutable scalars, so containers never hit the ids lookup with
	// unhashable values.

	var writeObj func(v Value) (id int, err error)
	writeObj = func(v Value) (int, error) {
		// Containers are not hashable and always unique instances; only
		// scalars may be memoized.
		switch v.(type) {
		case Dict, Array, Data:
		default:
			if id, ok := ids[v]; ok {
				return id, nil
			}
		}
		id := nextID
		nextID++
		switch h := v.(type) {
		case Dict, Array, Data, time.Time:
			// unhashable or non-canonical: never memoize
		default:
			ids[h] = id
		}
		// note: offsets must be recorded when the object's bytes start; we
		// handle that below by prepending marker first.
		switch t := v.(type) {
		case bool:
			offsets = append(offsets, uint32(body.Len()))
			body.WriteByte(boolMarker(t))
		case int64:
			offsets = append(offsets, uint32(body.Len()))
			writeBInt(&body, 0x10, uint64(t))
		case uint64:
			offsets = append(offsets, uint32(body.Len()))
			writeBInt(&body, 0x10, t)
		case float64:
			offsets = append(offsets, uint32(body.Len()))
			body.WriteByte(0x22)
			var tmp [8]byte
			binary.BigEndian.PutUint64(tmp[:], math.Float64bits(t))
			body.Write(tmp[:])
		case string:
			offsets = append(offsets, uint32(body.Len()))
			writeBSized(&body, 0x50, []byte(t)) // ASCII string (0x60 is UTF-16BE)
		case Data:
			offsets = append(offsets, uint32(body.Len()))
			writeBSized(&body, 0x40, t)
		case time.Time:
			offsets = append(offsets, uint32(body.Len()))
			body.WriteByte(0x33)
			sec := float64(t.Unix()) + float64(t.Nanosecond())/1e9
			var tmp [8]byte
			binary.BigEndian.PutUint64(tmp[:], math.Float64bits(sec))
			body.Write(tmp[:])
		case Dict:
			offsets = append(offsets, uint32(body.Len()))
			ks := sortedKeys(t)
			writeBSizedMarker(&body, 0xD0, len(ks))
			p := pending{at: body.Len()}
			// Reserve ALL ref slots first so the dict's ref region is
			// contiguous; children bytes are written after this region.
			// Slot width equals refSize (1 or 2 bytes), decided up-front.
			for i := 0; i < 2*len(ks); i++ {
				for j := 0; j < refSlotWidth; j++ {
					body.WriteByte(0)
				}
			}
			for _, k := range ks {
				kid, err := writeObj(k)
				if err != nil {
					return 0, err
				}
				p.childID = append(p.childID, kid)
			}
			for _, k := range ks {
				vid, err := writeObj(t[k])
				if err != nil {
					return 0, err
				}
				p.childID = append(p.childID, vid)
			}
			pendings = append(pendings, p)
		case Array:
			offsets = append(offsets, uint32(body.Len()))
			writeBSizedMarker(&body, 0xA0, len(t))
			p := pending{at: body.Len()}
			// reserve ref slots before recursing (width = refSlotWidth)
			cids := make([]int, 0, len(t))
			for i := 0; i < len(t); i++ {
				for j := 0; j < refSlotWidth; j++ {
					body.WriteByte(0)
				}
			}
			for _, e := range t {
				cid, err := writeObj(e)
				if err != nil {
					return 0, err
				}
				cids = append(cids, cid)
			}
			p.childID = cids
			pendings = append(pendings, p)
		default:
			return 0, fmt.Errorf("plist/bin: unsupported %T", v)
		}
		return id, nil
	}

	// IMPORTANT: the recursion above is subtly wrong for offsets: offsets[id]
	// was appended when the object STARTED writing, but children bytes are
	// written during the same call AFTER the marker, so parent start is
	// correct and children follow. But offsets slices get appended in
	// recursive order — parent first, then children — which equals the byte
	// order. Good.

	rootID, err := writeObj(v)
	if err != nil {
		return nil, err
	}

	// patch pendings
	for _, p := range pendings {
		pos := p.at
		for _, cid := range p.childID {
			writeRefPatch(body.Bytes(), pos, cid, refSize)
			pos += refSize
		}
	}

	// offset table
	offSize := 1
	if body.Len() > 255 {
		offSize = 2
	}
	if body.Len() > 65535 {
		offSize = 4
	}
	var out bytes.Buffer
	out.WriteString("bplist00")
	out.Write(body.Bytes())
	offTablePos := out.Len()
	// offsets are body-relative; shift by the 8-byte header to be file-relative
	for _, o := range offsets {
		writeUIntSized(&out, uint64(o)+8, offSize)
	}
	// trailer
	// trailer (32 bytes, per CF-XMLBPListFormat.h):
	// unused(6) | offsetIntSize(1)@6 | objectRefSize(1)@7 |
	// numObjects(8)@8 | topObject(8)@16 | offsetTableOffset(8)@24
	var tr [32]byte
	tr[6] = byte(offSize)
	tr[7] = byte(refSize)
	binary.BigEndian.PutUint64(tr[8:], uint64(nextID))
	binary.BigEndian.PutUint64(tr[16:], uint64(rootID))
	binary.BigEndian.PutUint64(tr[24:], uint64(offTablePos))
	out.Write(tr[:])
	return out.Bytes(), nil
}

func writeRefPatch(buf []byte, pos int, cid int, size int) {
	if size == 1 {
		buf[pos] = byte(cid)
	} else {
		binary.BigEndian.PutUint16(buf[pos:], uint16(cid))
	}
}

func boolMarker(b bool) byte {
	if b {
		return 0x09
	}
	return 0x08
}

func writeBInt(b *bytes.Buffer, marker byte, u uint64) {
	// int marker size nibble = log2(bytes): 1B=0, 2B=1, 4B=2, 8B=3
	switch {
	case u <= 0xFF:
		b.WriteByte(marker)
		b.WriteByte(byte(u))
	case u <= 0xFFFF:
		b.WriteByte(marker | 0x01)
		b.WriteByte(byte(u >> 8))
		b.WriteByte(byte(u))
	case u <= 0xFFFFFFFF:
		b.WriteByte(marker | 0x02)
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], uint32(u))
		b.Write(tmp[:])
	default:
		b.WriteByte(marker | 0x03)
		var tmp [8]byte
		binary.BigEndian.PutUint64(tmp[:], u)
		b.Write(tmp[:])
	}
}

func writeBSized(b *bytes.Buffer, marker byte, data []byte) {
	n := len(data)
	if n < 15 {
		b.WriteByte(marker | byte(n))
	} else {
		b.WriteByte(marker | 0x0F)
		writeBInt(b, 0x10, uint64(n))
	}
	b.Write(data)
}

func writeBSizedMarker(b *bytes.Buffer, marker byte, n int) {
	if n < 15 {
		b.WriteByte(marker | byte(n))
	} else {
		b.WriteByte(marker | 0x0F)
		writeBInt(b, 0x10, uint64(n))
	}
}

func writeUIntSized(out *bytes.Buffer, u uint64, size int) {
	switch size {
	case 1:
		out.WriteByte(byte(u))
	case 2:
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], uint16(u))
		out.Write(tmp[:])
	default:
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], uint32(u))
		out.Write(tmp[:])
	}
}

func countObjects(v Value, n *int) {
	switch t := v.(type) {
	case Dict:
		for k, e := range t {
			_ = k
			*n++ // key string
			countObjects(e, n)
		}
	case Array:
		for _, e := range t {
			countObjects(e, n)
		}
	default:
		*n++
	}
}
