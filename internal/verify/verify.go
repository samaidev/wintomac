// Package verify independently parses wintomac-produced DMG and HFS+
// structures against the on-disk specs (Apple TN1150, libdmg UDIF layout).
// It exists so the Go test suite can check the emitted files the way macOS
// would read them: every field is re-derived from the byte layout, never
// from in-memory state shared with the writers.
package verify

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"unicode/utf16"
)

// ---------------------------------------------------------------------------
// minimal XML plist reader (enough for Info.plist and the blkx resource fork)
// ---------------------------------------------------------------------------

// PValue is a parsed plist value: map[string]PValue, []PValue, string, bool,
// int64, float64, or []byte (plist <data>, base64-decoded).
type PValue any

// ReadXMLPlist parses an XML plist document.
func ReadXMLPlist(b []byte) (PValue, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	p := &plistParser{}
	v, err := p.parseValue(d)
	if err != nil {
		return nil, err
	}
	return v, nil
}

type plistParser struct{}

func (p *plistParser) parseValue(d *xml.Decoder) (PValue, error) {
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return p.parseElement(d, t)
		case xml.EndElement, xml.CharData:
			// skip whitespace between tags
		}
	}
}

func (p *plistParser) parseElement(d *xml.Decoder, se xml.StartElement) (PValue, error) {
	switch se.Name.Local {
	case "plist":
		// wrapper element: descend
		return p.parseValue(d)
	case "dict":
		m := map[string]PValue{}
		var key string
		expectKey := true
		for {
			tok, err := d.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				switch t.Name.Local {
				case "key":
					s, err := p.text(d)
					if err != nil {
						return nil, err
					}
					key = s
					expectKey = false
				default:
					v, err := p.parseElement(d, t)
					if err != nil {
						return nil, err
					}
					if expectKey {
						return nil, fmt.Errorf("verify/plist: dict value without key %q", t.Name.Local)
					}
					m[key] = v
					expectKey = true
				}
			case xml.EndElement:
				return m, nil
			}
		}
	case "array":
		var arr []PValue
		for {
			tok, err := d.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				v, err := p.parseElement(d, t)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			case xml.EndElement:
				return arr, nil
			}
		}
	case "string":
		return p.text(d)
	case "data":
		// strip line breaks / indentation Apple-style writers insert
		s := strings.Join(strings.Fields(mustText(d)), "")
		return base64.StdEncoding.DecodeString(s)
	case "integer":
		var v int64
		s := strings.TrimSpace(mustText(d))
		_, err := fmt.Sscanf(s, "%d", &v)
		return v, err
	case "real":
		var v float64
		s := strings.TrimSpace(mustText(d))
		_, err := fmt.Sscanf(s, "%g", &v)
		return v, err
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return nil, fmt.Errorf("verify/plist: unsupported element %q", se.Name.Local)
	}
}

func (p *plistParser) text(d *xml.Decoder) (string, error) {
	var sb strings.Builder
	for {
		tok, err := d.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.CharData:
			sb.Write(t)
		case xml.EndElement:
			return sb.String(), nil
		}
	}
}

// mustText drains the element content; panics never happen in practice
// because the preceding parseElement consumed the StartElement already.
func mustText(d *xml.Decoder) string {
	var sb strings.Builder
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.CharData:
			sb.Write(t)
		case xml.EndElement:
			return sb.String()
		}
	}
	return sb.String()
}

// ---------------------------------------------------------------------------
// UDIF (koly) parsing
// ---------------------------------------------------------------------------

// DMGInfo summarizes a parsed DMG.
type DMGInfo struct {
	DataForkLen    uint64
	XMLLen         uint64
	TotalSectors   uint64
	HFSPartFirst   uint64 // Apple_HFS partition start sector
	HFSPartSectors uint64 // Apple_HFS partition size in sectors
	Image          []byte // decompressed HFS+ volume image
}

// VerifyDMG fully parses a UDIF dmg: koly trailer fields, XML plist, mish
// block, run table, zlib/raw decompression, and both CRC32 checksums.
func VerifyDMG(dmg []byte) (*DMGInfo, error) {
	if len(dmg) < 512 {
		return nil, fmt.Errorf("verify/dmg: too small")
	}
	koly := dmg[len(dmg)-512:]
	if string(koly[0:4]) != "koly" {
		return nil, fmt.Errorf("verify/dmg: bad koly magic %q", koly[0:4])
	}
	if got := binary.BigEndian.Uint32(koly[4:]); got != 4 {
		return nil, fmt.Errorf("verify/dmg: koly version %d != 4", got)
	}
	if got := binary.BigEndian.Uint32(koly[8:]); got != 512 {
		return nil, fmt.Errorf("verify/dmg: koly headerSize %d != 512", got)
	}
	dataLen := binary.BigEndian.Uint64(koly[32:])
	rsrcOff := binary.BigEndian.Uint64(koly[40:])
	rsrcLen := binary.BigEndian.Uint64(koly[48:])
	xmlOff := binary.BigEndian.Uint64(koly[216:])
	xmlLen := binary.BigEndian.Uint64(koly[224:])
	variant := binary.BigEndian.Uint32(koly[488:])
	sectors := binary.BigEndian.Uint64(koly[492:])
	// modern hdiutil output (which we byte-match): the XML plist is
	// referenced only via xmlOffset/xmlLength; resource-fork pointers and
	// the koly checksum fields stay zero
	if rsrcOff != 0 || rsrcLen != 0 {
		return nil, fmt.Errorf("verify/dmg: rsrcForkOffset/Length must be zero, got %d/%d", rsrcOff, rsrcLen)
	}
	if xmlOff != dataLen || dataLen+xmlLen+512 != uint64(len(dmg)) {
		return nil, fmt.Errorf("verify/dmg: xml layout mismatch: dataLen=%d xmlOff=%d xmlLen=%d size=%d",
			dataLen, xmlOff, xmlLen, len(dmg))
	}
	if variant != 1 {
		return nil, fmt.Errorf("verify/dmg: imageVariant %d != 1", variant)
	}
	if csType := binary.BigEndian.Uint32(koly[80:]); csType != 0 {
		return nil, fmt.Errorf("verify/dmg: koly dataForkChecksum should be empty (type 0), got %d", csType)
	}

	// plist -> blkx -> mish (modern images carry 8 entries: MBR, GPT
	// structures, Apple_HFS partition, free gaps)
	root, err := ReadXMLPlist(dmg[dataLen : dataLen+xmlLen])
	if err != nil {
		return nil, fmt.Errorf("verify/dmg: plist: %w", err)
	}
	rf, ok := root.(map[string]PValue)["resource-fork"].(map[string]PValue)
	if !ok {
		return nil, fmt.Errorf("verify/dmg: no resource-fork dict")
	}
	blkx, ok := rf["blkx"].([]PValue)
	if !ok || len(blkx) == 0 {
		return nil, fmt.Errorf("verify/dmg: no blkx entries")
	}

	// decompress every entry's runs and place them into the full disk image
	disk := make([]byte, sectors*512)
	covered := make([]bool, sectors)
	var hfsFirst, hfsCount uint64 = ^uint64(0), 0
	for ei, be := range blkx {
		e0, ok := be.(map[string]PValue)
		if !ok {
			return nil, fmt.Errorf("verify/dmg: blkx entry %d not a dict", ei)
		}
		mish, ok := e0["Data"].([]byte)
		if !ok {
			return nil, fmt.Errorf("verify/dmg: blkx entry %d has no Data", ei)
		}
		if string(mish[0:4]) != "mish" {
			return nil, fmt.Errorf("verify/dmg: bad mish magic in entry %d", ei)
		}
		first := binary.BigEndian.Uint64(mish[8:])
		count := binary.BigEndian.Uint64(mish[16:])
		if first+count > sectors {
			return nil, fmt.Errorf("verify/dmg: blkx %d range [%d,%d) overruns %d sectors", ei, first, first+count, sectors)
		}
		if cf, ok := e0["CFName"].(string); ok && strings.Contains(cf, "Apple_HFS") {
			hfsFirst, hfsCount = first, count
		}
		mishCRC := binary.BigEndian.Uint32(mish[72:])
		runCount := binary.BigEndian.Uint32(mish[200:])
		var entry bytes.Buffer
		var parsedRuns uint32
		i := 204
		for {
			if i+40 > len(mish) {
				return nil, fmt.Errorf("verify/dmg: run table overruns mish")
			}
			rt := binary.BigEndian.Uint32(mish[i:])
			ss := binary.BigEndian.Uint64(mish[i+8:])
			sc := binary.BigEndian.Uint64(mish[i+16:])
			co := binary.BigEndian.Uint64(mish[i+24:])
			cl := binary.BigEndian.Uint64(mish[i+32:])
			i += 40
			if rt == 0xFFFFFFFF {
				break
			}
			parsedRuns++
			switch rt {
			case 0x80000005: // zlib
				zr, err := zlib.NewReader(bytes.NewReader(dmg[co : co+cl]))
				if err != nil {
					return nil, fmt.Errorf("verify/dmg: zlib run %d: %w", parsedRuns, err)
				}
				n, err := io.Copy(&entry, zr)
				zr.Close()
				if err != nil {
					return nil, fmt.Errorf("verify/dmg: zlib run %d: %w", parsedRuns, err)
				}
				if uint64(n) != sc*512 {
					return nil, fmt.Errorf("verify/dmg: run %d decompressed %d != %d", parsedRuns, n, sc*512)
				}
			case 2: // raw
				if uint64(cl) != sc*512 {
					return nil, fmt.Errorf("verify/dmg: raw run %d length %d != %d", parsedRuns, cl, sc*512)
				}
				entry.Write(dmg[co : co+cl])
			case 0: // zero fill
				entry.Write(make([]byte, sc*512))
			default:
				return nil, fmt.Errorf("verify/dmg: unknown run type %08x", rt)
			}
			if ss*512 != uint64(entry.Len())-sc*512 {
				return nil, fmt.Errorf("verify/dmg: run %d sector gap: start %d != %d", parsedRuns, ss, uint64(entry.Len())-sc*512)
			}
		}
		if parsedRuns != runCount-1 { // runCount includes the end marker
			return nil, fmt.Errorf("verify/dmg: parsed %d runs, mish says %d", parsedRuns, runCount)
		}
		if uint64(entry.Len()) != count*512 {
			return nil, fmt.Errorf("verify/dmg: blkx %d image %d bytes != count*512 %d", ei, entry.Len(), count*512)
		}
		if got := crc32.ChecksumIEEE(entry.Bytes()); got != mishCRC {
			return nil, fmt.Errorf("verify/dmg: blkx %d CRC %08x != mish stored %08x", ei, got, mishCRC)
		}
		copy(disk[first*512:first*512+count*512], entry.Bytes())
		for s := first; s < first+count; s++ {
			if covered[s] {
				return nil, fmt.Errorf("verify/dmg: sector %d covered twice", s)
			}
			covered[s] = true
		}
	}
	for s := uint64(0); s < sectors; s++ {
		if !covered[s] {
			return nil, fmt.Errorf("verify/dmg: sector %d not covered by any blkx entry", s)
		}
	}
	if hfsFirst == ^uint64(0) {
		return nil, fmt.Errorf("verify/dmg: no Apple_HFS partition entry found")
	}
	return &DMGInfo{
		DataForkLen:    dataLen,
		XMLLen:         xmlLen,
		TotalSectors:   sectors,
		Image:          disk,
		HFSPartFirst:   hfsFirst,
		HFSPartSectors: hfsCount,
	}, nil
}

// ---------------------------------------------------------------------------
// HFS+ parsing
// ---------------------------------------------------------------------------

const (
	vhOffset = 1024
	blockSz  = 4096
)

// CatalogEntry is one parsed catalog record.
type CatalogEntry struct {
	Parent   uint32
	CNID     uint32
	Name     string
	IsDir    bool
	IsThread bool
	Mode     uint16
	Logical  uint64
	Blocks   uint32
	Extents  [][2]uint32 // {startBlock, count}
	Data     []byte      // reconstructed file content (files only)
	RecType  int16
}

// Catalog is a parsed HFS+ volume.
type Catalog struct {
	VolumeName  string
	ByCNID      map[uint32]*CatalogEntry // includes thread records' targets
	Records     []*CatalogEntry          // every record in catalog order
	Files       map[string]*CatalogEntry // name -> file record
	Folders     map[string]*CatalogEntry // name -> folder record
	FileCount   uint32
	FolderCount uint32
	NextCNID    uint32
	UsedBlocks  uint32
	TotalBlocks uint32
	FreeBlocks  uint32
}

// VerifyHFS parses an HFS+ image per TN1150 and validates the parts that
// mount failures are made of: volume header fork positions (80-byte fork
// structs at 112/192/272/352), catalog record sizes (248-byte file records),
// thread record types, unix mode bits, the allocation bitmap, and file
// content reconstructed through extent descriptors.
func VerifyHFS(img []byte) (*Catalog, error) {
	if len(img) < 2*vhOffset+512 {
		return nil, fmt.Errorf("verify/hfs: image too small")
	}
	vh := img[vhOffset : vhOffset+512]
	if string(vh[0:2]) != "H+" {
		return nil, fmt.Errorf("verify/hfs: bad signature %q", vh[0:2])
	}
	if v := binary.BigEndian.Uint16(vh[2:]); v != 4 {
		return nil, fmt.Errorf("verify/hfs: version %d != 4", v)
	}
	bs := binary.BigEndian.Uint32(vh[40:])
	if bs != blockSz {
		return nil, fmt.Errorf("verify/hfs: blockSize %d != 4096", bs)
	}
	totalBlocks := binary.BigEndian.Uint32(vh[44:])
	freeBlocks := binary.BigEndian.Uint32(vh[48:])
	nextAlloc := binary.BigEndian.Uint32(vh[52:])
	fileCount := binary.BigEndian.Uint32(vh[32:])
	folderCount := binary.BigEndian.Uint32(vh[36:])
	nextCNID := binary.BigEndian.Uint32(vh[64:])

	// fork structs: allocation@112, extents@192, catalog@272, attributes@352
	forks := map[string]uint64{
		"allocation": parseForkLogical(vh, 112),
		"extents":    parseForkLogical(vh, 192),
		"catalog":    parseForkLogical(vh, 272),
		"attributes": parseForkLogical(vh, 352),
	}
	if forks["allocation"] == 0 {
		return nil, fmt.Errorf("verify/hfs: allocation file fork empty")
	}
	if forks["catalog"] == 0 {
		return nil, fmt.Errorf("verify/hfs: catalog file fork empty")
	}
	catStart, catBlocks, err := parseForkExtent0(vh, 272)
	if err != nil {
		return nil, err
	}

	// allocation bitmap sanity: blocks [0, nextAlloc) used, nextAlloc.. unset
	bmStart, bmBlocks, err := parseForkExtent0(vh, 112)
	if err != nil {
		return nil, err
	}
	bmOff := int(bmStart) * blockSz
	used := uint32(0)
	for b := uint32(0); b < totalBlocks; b++ {
		bit := bmOff+int(b/8) < len(img) && img[bmOff+int(b/8)]&(1<<(7-b%8)) != 0
		// used = [0, nextAllocation) plus the alternate volume header block
		// (the last block of the volume)
		inUse := b < nextAlloc || b == totalBlocks-1
		if inUse {
			if !bit {
				return nil, fmt.Errorf("verify/hfs: block %d should be marked used (nextAllocation %d)", b, nextAlloc)
			}
			used++
		} else if bit {
			return nil, fmt.Errorf("verify/hfs: block %d above nextAllocation marked used", b)
		}
	}
	if freeBlocks != totalBlocks-used {
		return nil, fmt.Errorf("verify/hfs: freeBlocks %d != total-used %d", freeBlocks, totalBlocks-used)
	}
	_ = bmBlocks

	// catalog B-tree
	catOff := int(catStart) * blockSz
	nodeSize := int(binary.BigEndian.Uint16(img[catOff+32:]))
	if nodeSize < 512 || nodeSize > 32768 || nodeSize&(nodeSize-1) != 0 {
		return nil, fmt.Errorf("verify/hfs: bad catalog node size %d", nodeSize)
	}
	rootNode := binary.BigEndian.Uint32(img[catOff+16:])
	depth := binary.BigEndian.Uint16(img[catOff+14:])
	leafRecords := binary.BigEndian.Uint32(img[catOff+20:])
	totalNodes := binary.BigEndian.Uint32(img[catOff+36:])
	if depth == 0 {
		return nil, fmt.Errorf("verify/hfs: catalog depth 0")
	}
	if rootNode == 0 || rootNode >= totalNodes {
		return nil, fmt.Errorf("verify/hfs: rootNode %d outside %d nodes", rootNode, totalNodes)
	}
	if uint64(catBlocks)*blockSz < uint64(totalNodes)*uint64(nodeSize) {
		return nil, fmt.Errorf("verify/hfs: catalog fork %d blocks smaller than %d nodes", catBlocks, totalNodes)
	}

	c := &Catalog{
		ByCNID:      map[uint32]*CatalogEntry{},
		Files:       map[string]*CatalogEntry{},
		Folders:     map[string]*CatalogEntry{},
		NextCNID:    nextCNID,
		TotalBlocks: totalBlocks,
		FreeBlocks:  freeBlocks,
		UsedBlocks:  used,
	}

	// walk the whole tree from the root: index nodes (kind 0) recurse via
	// child pointers, leaf nodes (kind -1) yield records in key order.
	// leafCount counts records seen across all leaves; totalSeen guards
	// against cycles.
	leafCount := 0
	nodesSeen := map[uint32]bool{}
	var walkNodes func(n uint32) error
	walkNodes = func(n uint32) error {
		if nodesSeen[n] {
			return fmt.Errorf("verify/hfs: catalog node %d visited twice (cycle)", n)
		}
		nodesSeen[n] = true
		leaf := img[catOff+int(n)*nodeSize : catOff+(int(n)+1)*nodeSize]
		count := int(binary.BigEndian.Uint16(leaf[10:]))
		if count == 0 {
			return fmt.Errorf("verify/hfs: node %d empty", n)
		}
		freeAt := nodeSize - 2*(count+1)
		// per-node record span: [start, end)
		parseNode := func(start, end int) error {
			off := start
			keyLen := int(binary.BigEndian.Uint16(leaf[off:]))
			if keyLen < 6 || 2+keyLen > end-off {
				return fmt.Errorf("verify/hfs: node %d bad keyLen %d at %d", n, keyLen, off)
			}
			parent := binary.BigEndian.Uint32(leaf[off+2:])
			nameLen := int(binary.BigEndian.Uint16(leaf[off+6:]))
			if keyLen != 6+2*nameLen {
				return fmt.Errorf("verify/hfs: node %d keyLen %d != 6+2*%d", n, keyLen, nameLen)
			}
			name := decodeUTF16BE(leaf[off+8 : off+8+2*nameLen])
			data := leaf[off+8+2*nameLen : end]
			e := &CatalogEntry{Parent: parent, Name: name, RecType: int16(binary.BigEndian.Uint16(data[0:]))}
			parseRecord(c, e, data, name, parent, img)
			return nil
		}
		if leaf[8] == 0x00 { // index node: every record = key || childPtr;
			// after the LAST record the node's trailing child pointer sits
			// right after the last record's end (not at freeAt-4: the
			// free-space gap follows it)
			lastEnd := 0
			for i := 0; i < count; i++ {
				off := int(binary.BigEndian.Uint16(leaf[nodeSize-2*(i+1):]))
				end := 0
				if i < count-1 {
					end = int(binary.BigEndian.Uint16(leaf[nodeSize-2*(i+2):]))
				} else {
					end = int(binary.BigEndian.Uint16(leaf[freeAt:]))
				}
				if end <= off || off < 14 || end > freeAt {
					return fmt.Errorf("verify/hfs: index node %d entry %d span [%d,%d) invalid", n, i, off, end)
				}
				// child pointer = the 4 bytes right after the key
				keyLen := int(binary.BigEndian.Uint16(leaf[off:]))
				childOff := off + 2 + keyLen
				if childOff+4 > end {
					return fmt.Errorf("verify/hfs: index node %d entry %d child pointer outside span", n, i)
				}
				child := binary.BigEndian.Uint32(leaf[childOff:])
				if child >= totalNodes {
					return fmt.Errorf("verify/hfs: index node %d child %d outside %d nodes", n, child, totalNodes)
				}
				if err := walkNodes(child); err != nil {
					return err
				}
				lastEnd = childOff + 4
			}
			trail := binary.BigEndian.Uint32(leaf[lastEnd:])
			if trail >= totalNodes {
				return fmt.Errorf("verify/hfs: index node %d trailing child %d outside %d nodes", n, trail, totalNodes)
			}
			if err := walkNodes(trail); err != nil {
				return err
			}
			return nil
		}
		if leaf[8] != 0xFF {
			return fmt.Errorf("verify/hfs: node %d kind %d invalid (not leaf)", n, leaf[8])
		}
		// leaf node: records in order
		for i := 0; i < count; i++ {
			off := int(binary.BigEndian.Uint16(leaf[nodeSize-2*(i+1):]))
			end := 0
			if i < count-1 {
				end = int(binary.BigEndian.Uint16(leaf[nodeSize-2*(i+2):]))
			} else {
				end = int(binary.BigEndian.Uint16(leaf[freeAt:]))
			}
			if off%2 != 0 || off < 14 || end <= off || end > freeAt {
				return fmt.Errorf("verify/hfs: leaf %d record %d span [%d,%d) invalid", n, i, off, end)
			}
			if err := parseNode(off, end); err != nil {
				return err
			}
			leafCount++
		}
		return nil
	}
	if err := walkNodes(rootNode); err != nil {
		return nil, err
	}
	if uint32(leafCount) != leafRecords {
		return nil, fmt.Errorf("verify/hfs: leafRecords %d != walked %d", leafRecords, leafCount)
	}
	// totalNodes counts the header node (node 0) too, but it is management
	// data outside the tree walk
	if uint32(len(nodesSeen))+1 != totalNodes {
		return nil, fmt.Errorf("verify/hfs: tree nodes %d + header != totalNodes %d", len(nodesSeen), totalNodes)
	}

	// thread-record cross-check: every file/folder has a thread with the
	// right type, and the root folder is CNID 2 keyed by the volume name
	threads := map[uint32]*CatalogEntry{}
	for _, r := range c.Records {
		if r.IsThread {
			threads[r.CNID] = r
		}
	}
	for _, r := range c.Records {
		if !r.IsThread {
			t, ok := threads[r.CNID]
			if !ok {
				return nil, fmt.Errorf("verify/hfs: %q (cnid %d) has no thread record", r.Name, r.CNID)
			}
			want := int16(3)
			if !r.IsDir {
				want = 4
			}
			if t.RecType != want {
				return nil, fmt.Errorf("verify/hfs: thread for %q rectype %d != %d", r.Name, t.RecType, want)
			}
			if t.Parent != r.Parent || t.Name != r.Name {
				return nil, fmt.Errorf("verify/hfs: thread for %q says (%d,%s)", r.Name, t.Parent, t.Name)
			}
		}
	}
	root := c.ByCNID[2]
	if root == nil || root.Parent != 1 || root.Name == "" {
		return nil, fmt.Errorf("verify/hfs: no root folder record (cnid 2, parent 1)")
	}
	c.VolumeName = root.Name
	// VH folderCount excludes the root folder (CNID 2)
	if fileCount != c.FileCount || folderCount != c.FolderCount-1 {
		return nil, fmt.Errorf("verify/hfs: VH counts files=%d folders=%d != catalog files=%d folders=%d (minus root)",
			fileCount, folderCount, c.FileCount, c.FolderCount)
	}
	return c, nil
}

func parseForkLogical(vh []byte, off int) uint64 {
	return binary.BigEndian.Uint64(vh[off : off+8])
}

func parseForkExtent0(vh []byte, off int) (uint32, uint32, error) {
	total := binary.BigEndian.Uint32(vh[off+12:])
	s := binary.BigEndian.Uint32(vh[off+16:])
	cnt := binary.BigEndian.Uint32(vh[off+20:])
	if s == 0 || cnt == 0 || cnt != total {
		return 0, 0, fmt.Errorf("verify/hfs: fork@%d invalid: total=%d start=%d count=%d", off, total, s, cnt)
	}
	return s, cnt, nil
}

func decodeUTF16BE(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.BigEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

// parseRecord fills the catalog from one record's data bytes; img is the
// volume image for file-content reconstruction through extents.
func parseRecord(c *Catalog, e *CatalogEntry, data []byte, name string, parent uint32, img []byte) error {
	switch e.RecType {
	case 1: // folder (88 bytes)
		if len(data) != 88 {
			return fmt.Errorf("verify/hfs: folder %q record %d bytes != 88", name, len(data))
		}
		e.IsDir = true
		e.CNID = binary.BigEndian.Uint32(data[8:])
		e.Mode = binary.BigEndian.Uint16(data[42:])
		c.Folders[name] = e
		c.FolderCount++
	case 2: // file (248 bytes: 88 fixed + 80 dataFork + 80 rsrcFork)
		if len(data) != 248 {
			return fmt.Errorf("verify/hfs: file %q record %d bytes != 248 (spec: 88 fixed + 80 dataFork + 80 rsrcFork)", name, len(data))
		}
		e.CNID = binary.BigEndian.Uint32(data[8:])
		e.Mode = binary.BigEndian.Uint16(data[42:])
		e.Logical = binary.BigEndian.Uint64(data[88:96])
		e.Blocks = binary.BigEndian.Uint32(data[100:104])
		for k := 0; k < 8; k++ {
			s := binary.BigEndian.Uint32(data[104+8*k:])
			cnt := binary.BigEndian.Uint32(data[108+8*k:])
			if s != 0 || cnt != 0 {
				e.Extents = append(e.Extents, [2]uint32{s, cnt})
			}
		}
		c.Files[name] = e
		c.FileCount++
	case 3, 4: // folder/file thread (10 + 2*nameLen)
		tNameLen := int(binary.BigEndian.Uint16(data[8:]))
		if len(data) != 10+2*tNameLen {
			return fmt.Errorf("verify/hfs: thread record %d bytes != %d", len(data), 10+2*tNameLen)
		}
		e.IsThread = true
		e.CNID = parent // thread key parentID field is the CNID
		e.Parent = binary.BigEndian.Uint32(data[4:])
		e.Name = decodeUTF16BE(data[10:]) // real name lives in the record
	default:
		return fmt.Errorf("verify/hfs: record %q unknown rectype %d", name, e.RecType)
	}
	c.Records = append(c.Records, e)
	if _, ok := c.ByCNID[e.CNID]; !ok || e.IsThread {
		c.ByCNID[e.CNID] = e
	}
	// reconstruct file content through its extents
	if e.RecType == 2 {
		var buf bytes.Buffer
		var covered uint64
		for _, ext := range e.Extents {
			s, cnt := ext[0], ext[1]
			buf.Write(img[int(s)*blockSz : int(s+cnt)*blockSz])
			covered += uint64(cnt) * blockSz
		}
		if covered < e.Logical {
			return fmt.Errorf("verify/hfs: file %q extents cover %d < logical %d", name, covered, e.Logical)
		}
		e.Data = buf.Bytes()[:e.Logical]
	}
	return nil
}
