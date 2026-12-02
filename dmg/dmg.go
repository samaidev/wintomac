// Package dmg wraps a raw disk image into UDIF (Apple DMG) format with zlib
// (UDZO) compression:
//
//	[data fork: zlib runs in 2048-sector blocks]
//	[XML plist: resource-fork {blkx: [mish blocks]}]
//	[koly trailer, 512 bytes]
//
// mish run types: 0x00000000 zero-fill, 0x00000001 ADC, 0x00000002 raw,
// 0x80000005 zlib (we emit raw for tiny heads and zlib for the rest,
// matching hdiutil behavior: small non-compressible runs stay raw).
package dmg

import (
	"bytes"
	"compress/zlib"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"hash/crc32"

	"github.com/samaidev/wintomac/plist"
)

const (
	runTypeZero uint32 = 0x00000000
	runTypeRaw  uint32 = 0x00000002
	runTypeZlib uint32 = 0x80000005
	runTypeEnd  uint32 = 0xFFFFFFFF
	sectorSize         = 512
	blkSectors         = 2048 // 1 MB of 512-sectors per run
)

// blkxRun is one mish run entry (40 bytes on disk).
type blkxRun struct {
	typ         uint32
	reserved    uint32
	sectorStart uint64
	sectorCount uint64
	compOffset  uint64
	compLength  uint64
}

func (r blkxRun) encode() []byte {
	b := make([]byte, 40)
	binary.BigEndian.PutUint32(b[0:], r.typ)
	binary.BigEndian.PutUint32(b[4:], r.reserved)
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

// Wrap compresses img (the HFS+ volume image) into a UDIF dmg.
func Wrap(img []byte, opts Options) ([]byte, error) {
	if len(img)%sectorSize != 0 {
		return nil, fmt.Errorf("dmg: image not 512-aligned")
	}
	totalSectors := uint64(len(img) / sectorSize)

	// data fork: runs of blkSectors, zlib-compressed (fall back to raw when
	// compression expands).
	var dataFork bytes.Buffer
	var runs []blkxRun
	for start := uint64(0); start < totalSectors; start += blkSectors {
		count := uint64(blkSectors)
		if start+count > totalSectors {
			count = totalSectors - start
		}
		seg := img[start*sectorSize : (start+count)*sectorSize]
		var zbuf bytes.Buffer
		zw, _ := zlib.NewWriterLevel(&zbuf, zlib.DefaultCompression)
		zw.Write(seg)
		zw.Close()
		runType := runTypeZlib
		payload := zbuf.Bytes()
		if len(payload) >= len(seg) {
			runType = runTypeRaw
			payload = seg
		}
		compOff := uint64(dataFork.Len())
		dataFork.Write(payload)
		runs = append(runs, blkxRun{
			typ:         runType,
			sectorStart: start,
			sectorCount: count,
			compOffset:  compOff,
			compLength:  uint64(len(payload)),
		})
	}
	// end marker
	runs = append(runs, blkxRun{
		typ:         runTypeEnd,
		sectorStart: totalSectors,
	})

	// mish block: 204-byte header + runs (layout per libdmg BLKXTable):
	//	[0:4] 'mish' [4:8] infoVersion [8:16] firstSectorNumber
	//	[16:24] sectorCount [24:32] dataStart [32:36] decompressBufferRequested
	//	[36:40] blocksDescriptor [40:64] reserved
	//	[64:68] checksum.type [68:72] checksum.size [72:200] checksum.data
	//	[200:204] blocksRunCount, then runs.
	mish := make([]byte, 204)
	binary.BigEndian.PutUint32(mish[0:], 0x6D697368)               // "mish"
	binary.BigEndian.PutUint32(mish[4:], 1)                        // infoVersion
	binary.BigEndian.PutUint64(mish[8:], 0)                        // firstSectorNumber
	binary.BigEndian.PutUint64(mish[16:], totalSectors)            // sectorCount
	binary.BigEndian.PutUint64(mish[24:], 0)                       // dataStart
	binary.BigEndian.PutUint32(mish[32:], 0x208)                   // decompressBufferRequested
	binary.BigEndian.PutUint32(mish[36:], 0xFFFFFFFE)              // blocksDescriptor: entire device
	binary.BigEndian.PutUint32(mish[64:], 2)                       // checksum type CRC32
	binary.BigEndian.PutUint32(mish[68:], 32)                      // checksum size (bits)
	binary.BigEndian.PutUint32(mish[72:], crc32.ChecksumIEEE(img)) // CRC of uncompressed image
	var runBuf bytes.Buffer
	for _, r := range runs {
		runBuf.Write(r.encode())
	}
	mish = append(mish, runBuf.Bytes()...)
	binary.BigEndian.PutUint32(mish[200:], uint32(len(runs)))

	// plist with the blkx entry
	bxml, err := plist.MarshalXML(plist.Dict{
		"resource-fork": plist.Dict{
			"blkx": plist.Array{
				plist.Dict{
					"Attributes": "0x0050",
					"ID":         "0",
					"Name":       "whole disk (Apple_HFS : 0)",
					"CFName":     "whole disk (Apple_HFS : 0)",
					"Data":       plist.Data(mish),
				},
			},
		},
	})
	if err != nil {
		return nil, err
	}

	// assemble: data fork + plist + koly trailer
	var out bytes.Buffer
	out.Write(dataFork.Bytes())
	xmlOff := uint64(out.Len())
	out.Write(bxml)
	koly := buildKoly(uint64(dataFork.Len()), xmlOff, uint64(len(bxml)), dataFork.Bytes(), totalSectors)
	out.Write(koly)
	return out.Bytes(), nil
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
func buildKoly(dataLen, xmlOff, xmlLen uint64, dataFork []byte, totalSectors uint64) []byte {
	koly := make([]byte, 512)
	binary.BigEndian.PutUint32(koly[0:], 0x6B6F6C79) // "koly"
	binary.BigEndian.PutUint32(koly[4:], 4)          // version
	binary.BigEndian.PutUint32(koly[8:], 512)        // header size
	binary.BigEndian.PutUint32(koly[12:], 1)         // flags: compressed
	binary.BigEndian.PutUint64(koly[32:], dataLen)
	binary.BigEndian.PutUint64(koly[40:], xmlOff)
	binary.BigEndian.PutUint64(koly[48:], xmlLen)
	binary.BigEndian.PutUint32(koly[56:], 1) // segment number
	binary.BigEndian.PutUint32(koly[60:], 1) // segment count
	copy(koly[64:], randomID())
	binary.BigEndian.PutUint32(koly[80:], 2) // dataForkChecksum type: CRC32
	binary.BigEndian.PutUint32(koly[84:], 32)
	binary.BigEndian.PutUint32(koly[88:], crc32.ChecksumIEEE(dataFork))
	binary.BigEndian.PutUint64(koly[216:], xmlOff)
	binary.BigEndian.PutUint64(koly[224:], xmlLen)
	binary.BigEndian.PutUint32(koly[488:], 1)            // imageVariant
	binary.BigEndian.PutUint64(koly[492:], totalSectors) // sectorCount
	return koly
}

func randomID() []byte {
	var id [16]byte
	rand.Read(id[:]) // best effort; segment ID is opaque
	id[6] = (id[6] & 0x0F) | 0x40
	id[8] = (id[8] & 0x3F) | 0x80
	return id[:]
}
