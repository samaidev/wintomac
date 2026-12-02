// Package dmg wraps a raw HFS+ volume image into UDIF (Apple DMG) format
// with zlib (UDZO) compression:
//
//	[data fork: zlib runs in 2048-sector blocks]
//	[XML plist: resource-fork {blkx: [mish blocks]}]
//	[koly trailer, 512 bytes]
//
// The volume is wrapped in the same partition layout modern hdiutil emits
// (verified against macOS 15 "hdiutil create -fs HFS+"): a protective MBR,
// primary GPT, the Apple_HFS partition, and the backup GPT — 74 sectors of
// overhead around the volume. diskimages rejects a bare single-run blkx
// with error -192 ("Bad file descriptor"), so the GPT structure is required.
package dmg

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"hash/fnv"

	"github.com/samaidev/wintomac/plist"
)

const (
	runTypeZlib uint32 = 0x80000005
	runTypeRaw  uint32 = 0x00000002
	runTypeEnd  uint32 = 0xFFFFFFFF
	sectorSize         = 512
	blkSectors         = 2048 // 1 MB of 512-sectors per run

	// partition map layout (sectors), matching hdiutil's HFS+ images:
	//   0        protective MBR            (blkx ID -1)
	//   1        primary GPT header        (blkx ID 0)
	//   2..33    primary GPT table         (blkx ID 1)
	//   34..39   Apple_Free gap            (blkx ID 2)
	//   40..     Apple_HFS partition       (blkx ID 3)
	//   ...      Apple_Free                (blkx ID 4)
	//   N-33..   backup GPT table          (blkx ID 5)
	//   N-1      backup GPT header         (blkx ID 6)
	firstUsableSectors = 40
	tailSectors        = 34 // 1 free + 32 backup table + 1 backup header

)

// appleHFSTypeGUID is the GPT partition type GUID for Apple_HFS
// (48465300-0000-11AA-AA11-00306543ECAC, mixed-endian on disk).
var appleHFSTypeGUID = [16]byte{
	// 48465300-0000-11AA-AA11-00306543ECAC; the first three fields are
	// little-endian on disk, so field 3 (0x11AA) is stored as AA 11
	0x00, 0x53, 0x46, 0x48, 0x00, 0x00, 0xAA, 0x11,
	0xAA, 0x11, 0x00, 0x30, 0x65, 0x43, 0xEC, 0xAC,
}

// partRange is one blkx entry: a sector range of the wrapped disk.
type partRange struct {
	id     string // blkx ID ("−1" for the MBR entry)
	cfName string
	first  uint64
	count  uint64
	data   []byte // uncompressed content of the range
}

// blkxRun is one mish run entry (40 bytes on disk).
type blkxRun struct {
	typ         uint32
	sectorStart uint64
	sectorCount uint64
	compOffset  uint64
	compLength  uint64
}

func (r blkxRun) encode() []byte {
	b := make([]byte, 40)
	binary.BigEndian.PutUint32(b[0:], r.typ)
	binary.BigEndian.PutUint64(b[8:], r.sectorStart)
	binary.BigEndian.PutUint64(b[16:], r.sectorCount)
	binary.BigEndian.PutUint64(b[24:], r.compOffset)
	binary.BigEndian.PutUint64(b[32:], r.compLength)
	return b
}

// Options for Wrap.
type Options struct {
	VolumeName string
}

// Wrap wraps img (the raw HFS+ volume image) into a UDIF dmg with the GPT
// partition structure macOS expects.
func Wrap(img []byte, opts Options) ([]byte, error) {
	if len(img)%sectorSize != 0 {
		return nil, fmt.Errorf("dmg: image not 512-aligned")
	}
	if len(img) == 0 {
		return nil, fmt.Errorf("dmg: empty image")
	}
	hfsSectors := uint64(len(img) / sectorSize)
	total := firstUsableSectors + hfsSectors + tailSectors

	// assemble the wrapped disk
	disk := make([]byte, total*sectorSize)
	copy(disk[firstUsableSectors*sectorSize:], img)
	copy(disk[0:512], protectiveMBR(total))
	tbl := gptTable(hfsSectors, opts.VolumeName)
	copy(disk[512:1024], gptHeaderAt(1, total-1, 2, total, tbl, opts.VolumeName))
	copy(disk[2*512:2*512+16384], tbl)
	copy(disk[(total-33)*512:(total-1)*512], tbl)
	copy(disk[(total-1)*512:], gptHeaderAt(total-1, 1, total-33, total, tbl, opts.VolumeName))

	partEnd := firstUsableSectors + hfsSectors
	parts := []partRange{
		{id: "-1", cfName: "Protective Master Boot Record (MBR : 0)", first: 0, count: 1},
		{id: "0", cfName: "GPT Header (Primary GPT Header : 1)", first: 1, count: 1},
		{id: "1", cfName: "GPT Partition Data (Primary GPT Table : 2)", first: 2, count: 32},
		{id: "2", cfName: " (Apple_Free : 3)", first: 34, count: firstUsableSectors - 34},
		{id: "3", cfName: "disk image (Apple_HFS : 4)", first: firstUsableSectors, count: hfsSectors},
		{id: "4", cfName: " (Apple_Free : 5)", first: partEnd, count: total - tailSectors - partEnd + 1},
		{id: "5", cfName: "GPT Partition Data (Backup GPT Table : 6)", first: total - 33, count: 32},
		{id: "6", cfName: "GPT Header (Backup GPT Header : 7)", first: total - 1, count: 1},
	}
	for i := range parts {
		p := &parts[i]
		p.data = disk[p.first*sectorSize : (p.first+p.count)*sectorSize]
	}

	// data fork: per-entry runs of <= blkSectors, zlib-compressed (raw
	// fallback when compression expands).
	var dataFork bytes.Buffer
	var mishBlocks [][]byte
	for i := range parts {
		p := &parts[i]
		var runs []blkxRun
		sectorsDone := uint64(0)
		for sectorsDone < p.count {
			n := p.count - sectorsDone
			if n > blkSectors {
				n = blkSectors
			}
			seg := p.data[sectorsDone*sectorSize : (sectorsDone+n)*sectorSize]
			payload, typ := compressRun(seg)
			runs = append(runs, blkxRun{
				typ:         typ,
				sectorStart: sectorsDone,
				sectorCount: n,
				compOffset:  uint64(dataFork.Len()),
				compLength:  uint64(len(payload)),
			})
			dataFork.Write(payload)
			sectorsDone += n
		}
		runs = append(runs, blkxRun{typ: runTypeEnd, sectorStart: p.count})
		mishBlocks = append(mishBlocks, buildMish(p, runs))
	}

	// plist with all blkx entries
	entries := make(plist.Array, 0, len(parts))
	for i := range parts {
		entries = append(entries, plist.Dict{
			"Attributes": "0x0050",
			"CFName":     parts[i].cfName,
			"ID":         parts[i].id,
			"Name":       "",
			"Data":       plist.Data(mishBlocks[i]),
		})
	}
	bxml, err := plist.MarshalXML(plist.Dict{
		"resource-fork": plist.Dict{"blkx": entries},
	})
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	out.Write(dataFork.Bytes())
	xmlOff := uint64(out.Len())
	out.Write(bxml)
	koly := buildKoly(uint64(dataFork.Len()), xmlOff, uint64(len(bxml)), total)
	out.Write(koly)
	return out.Bytes(), nil
}

func compressRun(seg []byte) (payload []byte, typ uint32) {
	var zbuf bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&zbuf, zlib.DefaultCompression)
	zw.Write(seg)
	zw.Close()
	if zbuf.Len() < len(seg) {
		return zbuf.Bytes(), runTypeZlib
	}
	return seg, runTypeRaw
}

// buildMish assembles one 204-byte mish header + runs.
func buildMish(p *partRange, runs []blkxRun) []byte {
	mish := make([]byte, 204)
	binary.BigEndian.PutUint32(mish[0:], 0x6D697368) // "mish"
	binary.BigEndian.PutUint32(mish[4:], 1)          // infoVersion
	binary.BigEndian.PutUint64(mish[8:], p.first)    // firstSectorNumber
	binary.BigEndian.PutUint64(mish[16:], p.count)   // sectorCount
	binary.BigEndian.PutUint64(mish[24:], 0)         // dataStart
	binary.BigEndian.PutUint32(mish[32:], 0x808)     // decompressBufferRequested: one 2048-sector run + slack (matches hdiutil)
	binary.BigEndian.PutUint32(mish[64:], 2)         // checksum type CRC32
	binary.BigEndian.PutUint32(mish[68:], 32)        // checksum size (bits)
	binary.BigEndian.PutUint32(mish[72:], crc32.ChecksumIEEE(p.data))
	var runBuf bytes.Buffer
	for _, r := range runs {
		runBuf.Write(r.encode())
	}
	mish = append(mish, runBuf.Bytes()...)
	binary.BigEndian.PutUint32(mish[200:], uint32(len(runs)))
	return mish
}

// buildKoly assembles the 512-byte UDIFResourceFile trailer ("koly").
// Field offsets per libdmg-hfsplus UDIFResourceFile:
//
//	0 magic, 4 version, 8 headerSize, 12 flags,
//	16 runningDataForkOffset u64, 24 dataForkOffset u64, 32 dataForkLength u64,
//	40 rsrcForkOffset u64, 48 rsrcForkLength u64,
//	56 segmentNumber u32, 60 segmentCount u32, 64 segmentID[16],
//	80 dataForkChecksum (type u32, size u32, data[128]) -> 216,
//	216 xmlOffset u64, 224 xmlLength u64, 232 reserved1[120],
//	352 masterChecksum (136 bytes, zeros = none),
//	488 imageVariant u32, 492 sectorCount u64, 500/504 reserved
//
// The layout matches what modern hdiutil emits (verified byte-for-byte
// against hdiutil-created UDZO images): the XML plist is referenced ONLY by
// xmlOffset/xmlLength at 216/224, while rsrcForkOffset/rsrcForkLength and
// the koly checksum fields stay zero.
func buildKoly(dataLen, xmlOff, xmlLen uint64, totalSectors uint64) []byte {
	koly := make([]byte, 512)
	binary.BigEndian.PutUint32(koly[0:], 0x6B6F6C79) // "koly"
	binary.BigEndian.PutUint32(koly[4:], 4)          // version
	binary.BigEndian.PutUint32(koly[8:], 512)        // header size
	binary.BigEndian.PutUint32(koly[12:], 1)         // flags: compressed
	binary.BigEndian.PutUint64(koly[32:], dataLen)   // dataForkLength
	binary.BigEndian.PutUint64(koly[216:], xmlOff)
	binary.BigEndian.PutUint64(koly[224:], xmlLen)
	binary.BigEndian.PutUint32(koly[488:], 1)            // imageVariant
	binary.BigEndian.PutUint64(koly[492:], totalSectors) // sectorCount
	return koly
}

// ---------------------------------------------------------------- GPT pieces

// protectiveMBR builds sector 0: a protective MBR with one 0xEE entry.
func protectiveMBR(total uint64) []byte {
	mbr := make([]byte, 512)
	e := mbr[446:510]
	e[4] = 0xEE // GPT protective
	count := total - 1
	if count > 0xFFFFFFFF {
		count = 0xFFFFFFFF
	}
	binary.LittleEndian.PutUint32(e[8:], 1)              // first LBA
	binary.LittleEndian.PutUint32(e[12:], uint32(count)) // LBA count
	mbr[510] = 0x55
	mbr[511] = 0xAA
	return mbr
}

// stableGUID derives a deterministic RFC-4122-shaped GUID from strings.
func stableGUID(parts ...string) [16]byte {
	h := fnv.New128a()
	for _, s := range parts {
		h.Write([]byte(s))
	}
	var g [16]byte
	copy(g[:], h.Sum(nil))
	g[6] = (g[6] & 0x0F) | 0x40 // version 4
	g[8] = (g[8] & 0x3F) | 0x80 // RFC variant
	return g
}

func utf16leName(s string) []byte {
	out := make([]byte, 72) // 36 UTF-16 chars
	i := 0
	for _, r := range s {
		if i+2 > len(out) {
			break
		}
		if r > 0xFFFF {
			r = '?' // volume names in GPT entries stay BMP
		}
		binary.LittleEndian.PutUint16(out[i:], uint16(r))
		i += 2
	}
	return out
}

// gptTable builds the 128-entry partition table with one Apple_HFS entry.
func gptTable(hfsSectors uint64, volName string) []byte {
	tbl := make([]byte, 16384)
	e := tbl[0:128]
	copy(e[0:16], appleHFSTypeGUID[:])
	g := stableGUID("partition", volName)
	copy(e[16:32], g[:])
	binary.LittleEndian.PutUint64(e[32:], firstUsableSectors)
	binary.LittleEndian.PutUint64(e[40:], firstUsableSectors+hfsSectors-1)
	copy(e[56:], utf16leName(volName))
	return tbl
}

// gptHeaderAt emits a GPT header with the given self/alternate LBA and
// partition-table start; CRC32 covers the first 92 bytes and the CRC of the
// partition table bytes.
func gptHeaderAt(selfLBA, altLBA, tableLBA, total uint64, tbl []byte, volName string) []byte {
	h := make([]byte, 512)
	copy(h[0:8], "EFI PART")
	// Per the UEFI spec every multi-byte header field is LITTLE-endian; a
	// big-endian header makes macOS fall back to the FDisk (MBR) partition
	// scheme and the volume never mounts.
	binary.LittleEndian.PutUint32(h[8:], 0x00010000) // revision 1.0
	binary.LittleEndian.PutUint32(h[12:], 92)        // header size
	binary.LittleEndian.PutUint64(h[24:], selfLBA)
	binary.LittleEndian.PutUint64(h[32:], altLBA)
	binary.LittleEndian.PutUint64(h[40:], firstUsableSectors)
	binary.LittleEndian.PutUint64(h[48:], total-tailSectors) // last usable
	g := stableGUID("disk", volName)
	copy(h[56:72], g[:])
	binary.LittleEndian.PutUint64(h[72:], tableLBA)
	binary.LittleEndian.PutUint32(h[80:], 128) // number of entries
	binary.LittleEndian.PutUint32(h[84:], 128) // entry size
	binary.LittleEndian.PutUint32(h[88:], crc32.ChecksumIEEE(tbl))
	crc := crc32.ChecksumIEEE(h[0:92])
	binary.LittleEndian.PutUint32(h[16:], crc)
	return h
}
