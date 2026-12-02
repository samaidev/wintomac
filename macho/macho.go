// Package macho parses the minimum Mach-O 64-bit header needed to place a
// code signature: load commands, segments, and __TEXT layout for page hashes.
package macho

import (
	"encoding/binary"
	"fmt"
)

const (
	Magic64 = 0xfeedfacf
	// Magic64LE little-endian form on disk for x86_64/arm64.
	CmdSegment64     = 0x19
	CmdCodeSignature = 0x1d
)

// Segment is one SEGMENT_64 command.
type Segment struct {
	Name     string
	VMAddr   uint64
	VMSize   uint64
	FileOff  uint64
	FileSize uint64
}

// File is a parsed Mach-O 64-bit image (little-endian).
type File struct {
	Ncmds                   uint32
	Sizeofcmds              uint32
	Segments                []Segment
	CodeSigOff, CodeSigSize uint32 // LC_CODE_SIGNATURE values if present
	CmdsEnd                 uint32 // offset where load commands end (start of __TEXT data)
}

// Parse reads the header and load commands from a full Mach-O image.
func Parse(data []byte) (*File, error) {
	if len(data) < 32 {
		return nil, fmt.Errorf("macho: short file")
	}
	if binary.LittleEndian.Uint32(data) != Magic64 {
		return nil, fmt.Errorf("macho: not a 64-bit Mach-O (magic %x)",
			binary.LittleEndian.Uint32(data))
	}
	f := &File{
		Ncmds:      binary.LittleEndian.Uint32(data[16:20]),
		Sizeofcmds: binary.LittleEndian.Uint32(data[20:24]),
	}
	off := uint32(32)
	for i := uint32(0); i < f.Ncmds; i++ {
		if uint64(off)+8 > uint64(len(data)) {
			return nil, fmt.Errorf("macho: load command %d out of bounds", i)
		}
		cmd := binary.LittleEndian.Uint32(data[off : off+4])
		size := binary.LittleEndian.Uint32(data[off+4 : off+8])
		if size < 8 || uint64(off)+uint64(size) > uint64(len(data)) {
			return nil, fmt.Errorf("macho: bad load command size %d at %d", size, off)
		}
		switch cmd {
		case CmdSegment64:
			name := string(bytes0(data[off+8 : off+24]))
			s := Segment{
				Name:     name,
				VMAddr:   binary.LittleEndian.Uint64(data[off+24 : off+32]),
				VMSize:   binary.LittleEndian.Uint64(data[off+32 : off+40]),
				FileOff:  binary.LittleEndian.Uint64(data[off+40 : off+48]),
				FileSize: binary.LittleEndian.Uint64(data[off+48 : off+56]),
			}
			f.Segments = append(f.Segments, s)
		case CmdCodeSignature:
			f.CodeSigOff = binary.LittleEndian.Uint32(data[off+8 : off+12])
			f.CodeSigSize = binary.LittleEndian.Uint32(data[off+12 : off+16])
		}
		off += size
	}
	f.CmdsEnd = off
	return f, nil
}

func bytes0(b []byte) []byte {
	for i, c := range b {
		if c == 0 {
			return b[:i]
		}
	}
	return b
}
