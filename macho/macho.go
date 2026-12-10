// Package macho decodes Mach-O images by hand: thin 64-bit files in either
// byte order and FAT/universal containers, just deep enough to place a code
// signature correctly on every slice.
//
// The details a naive parser gets wrong, and which decide whether the binary
// survives AMFI on the target machine:
//
//   - arm64 / arm64e hash code pages of 16 KiB, x86_64 of 4 KiB. The
//     CodeDirectory records log2(pageSize); pick the wrong one and Apple
//     Silicon kills the process at exec.
//   - a universal file is a big-endian fat_arch table pointing at slices.
//     Each slice keeps its own page size and its own LC_CODE_SIGNATURE, and
//     each must sit on at least a page boundary.
//   - the header region ends where the first segment with fileoff != 0
//     starts, not at the next rounded 4 KiB boundary.
//
// Plain encoding/binary only: no cgo, no macOS, no llvm tools.
package macho

import (
	"encoding/binary"
	"fmt"
)

const (
	// Thin Mach-O magics as they appear on disk.
	Magic64   = 0xfeedfacf // MH_MAGIC_64, little-endian file
	Magic64BE = 0xcffaedfe // MH_CIGAM_64, big-endian file
	Magic32   = 0xfeedface // MH_MAGIC
	Magic32BE = 0xcefaedfe // MH_CIGAM

	// Universal (fat) magics, big-endian on disk.
	MagicFat       = 0xcafebabe
	MagicFat64     = 0xcafebabf
	MagicFatSwap   = 0xbebafeca
	MagicFat64Swap = 0xbfbafeca

	CmdSegment64     = 0x19
	CmdCodeSignature = 0x1d

	// CPU types.
	CPUArchABI64   = 0x01000000
	CPUTypeX86_64  = 0x01000007
	CPUTypeARM64   = 0x0100000c
	CPUSubtypeMask = 0x00ffffff

	// Code-signing page sizes. Apple Silicon runs 16 KiB pages, Intel 4 KiB.
	PageSizeX86 = 4096
	PageSizeARM = 16384
)

// Segment is one LC_SEGMENT_64 command.
type Segment struct {
	Name     string
	VMAddr   uint64
	VMSize   uint64
	FileOff  uint64
	FileSize uint64
}

// File is a parsed thin Mach-O image.
type File struct {
	Width                   int // always 64 for supported images
	BigEndian               bool
	Ncmds                   uint32
	Sizeofcmds              uint32
	CpuType, CpuSubtype     uint32
	FileType                uint32
	Segments                []Segment
	CodeSigOff, CodeSigSize uint32 // LC_CODE_SIGNATURE values if present
	CmdsEnd                 uint32 // offset where the load commands end
	DataStart               uint32 // first segment with fileoff > 0 (end of header region)
}

// IsARM reports whether the image targets arm64/arm64e (16 KiB hashing pages).
func (f *File) IsARM() bool {
	return f.CpuType == CPUTypeARM64
}

// PageSize returns the code-signing page size belonging to this CPU type.
func (f *File) PageSize() int {
	if f.IsARM() {
		return PageSizeARM
	}
	return PageSizeX86
}

// Log2PageSize is the CodeDirectory log2PageSize field for this image.
func (f *File) Log2PageSize() uint8 {
	if f.IsARM() {
		return 14 // 16384
	}
	return 12 // 4096
}

// ExecSegLimit is the execSegLimit Apple puts in the CodeDirectory: the end
// (file offset) of the main executable region, i.e. __TEXT.fileoff +
// __TEXT.filesize. It is NOT a vmsize: __PAGEZERO also has fileoff 0 and a huge
// vmsize, so picking the largest vmsize is wrong (AMFI rejects that).
func (f *File) ExecSegLimit() uint64 {
	for _, s := range f.Segments {
		if s.Name == "__TEXT" {
			return s.FileOff + s.FileSize
		}
	}
	return 0
}

// ExecSegBase is the file offset where the main executable region starts.
func (f *File) ExecSegBase() uint64 {
	for _, s := range f.Segments {
		if s.Name == "__TEXT" {
			return s.FileOff
		}
	}
	return 0
}

// ArchName is the lipo spelling of this image's cpu type.
func (f *File) ArchName() string { return ArchName(f.CpuType) }

// ArchName maps a raw cputype to the lipo spelling.
func ArchName(cpu uint32) string {
	switch cpu {
	case CPUTypeX86_64:
		return "x86_64"
	case 0x7:
		return "i386"
	case CPUTypeARM64:
		return "arm64"
	case 0x0c:
		return "arm"
	}
	return fmt.Sprintf("cpu-0x%x", cpu)
}

// Parse decodes a thin 64-bit Mach-O image in either byte order.
func Parse(data []byte) (*File, error) {
	if len(data) < 32 {
		return nil, fmt.Errorf("macho: short file")
	}
	f := &File{Width: 64}
	var bo binary.ByteOrder = binary.LittleEndian
	switch binary.LittleEndian.Uint32(data) {
	case Magic64:
	case Magic64BE:
		f.BigEndian, bo = true, binary.BigEndian
	case Magic32, Magic32BE:
		return nil, fmt.Errorf("macho: 32-bit images are not supported")
	default:
		return nil, fmt.Errorf("macho: not a 64-bit Mach-O (magic %x)",
			binary.LittleEndian.Uint32(data))
	}

	f.CpuType = bo.Uint32(data[4:8])
	f.CpuSubtype = bo.Uint32(data[8:12])
	f.FileType = bo.Uint32(data[12:16])
	f.Ncmds = bo.Uint32(data[16:20])
	f.Sizeofcmds = bo.Uint32(data[20:24])

	off := uint32(32)
	f.DataStart = uint32(len(data))
	for i := uint32(0); i < f.Ncmds; i++ {
		if uint64(off)+8 > uint64(len(data)) {
			return nil, fmt.Errorf("macho: load command %d out of bounds", i)
		}
		cmd := bo.Uint32(data[off : off+4])
		size := bo.Uint32(data[off+4 : off+8])
		if size < 8 || uint64(off)+uint64(size) > uint64(len(data)) {
			return nil, fmt.Errorf("macho: bad load command size %d at %d", size, off)
		}
		switch cmd {
		case CmdSegment64:
			if size < 72 {
				return nil, fmt.Errorf("macho: short LC_SEGMENT_64 at %d", off)
			}
			s := Segment{
				Name:     string(bytes0(data[off+8 : off+24])),
				VMAddr:   bo.Uint64(data[off+24 : off+32]),
				VMSize:   bo.Uint64(data[off+32 : off+40]),
				FileOff:  bo.Uint64(data[off+40 : off+48]),
				FileSize: bo.Uint64(data[off+48 : off+56]),
			}
			f.Segments = append(f.Segments, s)
			if s.FileOff > 0 && s.FileOff < uint64(f.DataStart) {
				f.DataStart = uint32(s.FileOff)
			}
		case CmdCodeSignature:
			if size >= 16 {
				f.CodeSigOff = bo.Uint32(data[off+8 : off+12])
				f.CodeSigSize = bo.Uint32(data[off+12 : off+16])
			}
		}
		off += size
	}
	f.CmdsEnd = off
	if f.DataStart < f.CmdsEnd {
		f.DataStart = f.CmdsEnd
	}
	return f, nil
}

// Slice is one architecture inside a container (a thin file yields one).
type Slice struct {
	Data         []byte
	CpuType      uint32
	CpuSubtype   uint32
	Align        uint32 // log2 byte alignment as recorded in the fat header
	Offset, Size uint64 // position inside the original container
}

// Split decodes a thin or universal file into slices, preserving file order.
func Split(data []byte) ([]Slice, error) {
	if len(data) < 8 {
		return nil, fmt.Errorf("macho: short container")
	}
	be := binary.BigEndian.Uint32(data)
	le := binary.LittleEndian.Uint32(data)
	switch {
	case be == MagicFat || be == MagicFat64:
		return splitFat(data, binary.BigEndian, be == MagicFat64)
	case le == MagicFat || le == MagicFat64:
		return splitFat(data, binary.LittleEndian, le == MagicFat64)
	}

	f, err := Parse(data)
	if err != nil {
		return nil, err
	}
	return []Slice{{
		Data: data, CpuType: f.CpuType, CpuSubtype: f.CpuSubtype,
		Offset: 0, Size: uint64(len(data)),
	}}, nil
}

func splitFat(data []byte, bo binary.ByteOrder, wide bool) ([]Slice, error) {
	if len(data) < 8 {
		return nil, fmt.Errorf("macho: short fat header")
	}
	n := bo.Uint32(data[4:8])
	if n == 0 || n > 16 {
		return nil, fmt.Errorf("macho: implausible fat slice count %d", n)
	}
	entSize := 20
	if wide {
		entSize = 32
	}
	if len(data) < 8+int(n)*entSize {
		return nil, fmt.Errorf("macho: truncated fat arch table")
	}

	out := make([]Slice, 0, n)
	for i := 0; i < int(n); i++ {
		p := data[8+i*entSize:]
		var off, size uint64
		align := uint32(0)
		cpu := bo.Uint32(p[0:4])
		sub := bo.Uint32(p[4:8])
		if wide {
			off = bo.Uint64(p[8:16])
			size = bo.Uint64(p[16:24])
			align = bo.Uint32(p[24:28])
		} else {
			off = uint64(bo.Uint32(p[8:12]))
			size = uint64(bo.Uint32(p[12:16]))
			align = bo.Uint32(p[16:20])
		}
		if size == 0 || off+size > uint64(len(data)) || align > 20 {
			return nil, fmt.Errorf("macho: fat slice %d out of bounds (off=%d size=%d)", i, off, size)
		}
		out = append(out, Slice{
			Data: data[off : off+size], CpuType: cpu, CpuSubtype: sub,
			Align: align, Offset: off, Size: size,
		})
	}
	return out, nil
}

// AlignFor is the log2 alignment a slice needs inside a universal file: at
// least the alignment it already had, at least one code-signing page.
func AlignFor(cpu uint32, current uint32) uint32 {
	page := uint64(PageSizeX86)
	if cpu == CPUTypeARM64 {
		page = PageSizeARM
	}
	need := uint32(0)
	for (uint64(1) << need) < page {
		need++
	}
	if current > need {
		return current
	}
	return need
}

// BuildFat lays slices into a universal container (fat_arch / fat_arch_64,
// widening automatically when a slice would not fit in 32 bits).
func BuildFat(slices []Slice) ([]byte, error) {
	if len(slices) == 0 {
		return nil, fmt.Errorf("macho: no slices")
	}
	if len(slices) == 1 {
		return slices[0].Data, nil
	}

	type layout struct {
		off, size uint64
		align     uint32
	}
	lay := make([]layout, len(slices))

	plan := func(entSize int) uint64 {
		pos := uint64(8 + len(slices)*entSize)
		for i, s := range slices {
			a := AlignFor(s.CpuType, s.Align)
			pos = roundUp(pos, uint64(1)<<a)
			lay[i] = layout{off: pos, size: uint64(len(s.Data)), align: a}
			pos += lay[i].size
		}
		return pos
	}

	end := plan(20)
	wide := false
	for _, l := range lay {
		if l.off > 0xffffffff || l.size > 0xffffffff {
			wide = true
			break
		}
	}
	if wide {
		end = plan(32)
	}

	entSize := 20
	if wide {
		entSize = 32
	}
	out := make([]byte, end)
	bo := binary.BigEndian
	if wide {
		bo.PutUint32(out[0:4], MagicFat64)
	} else {
		bo.PutUint32(out[0:4], MagicFat)
	}
	bo.PutUint32(out[4:8], uint32(len(slices)))
	for i, s := range slices {
		p := out[8+i*entSize:]
		bo.PutUint32(p[0:4], s.CpuType)
		bo.PutUint32(p[4:8], s.CpuSubtype)
		if wide {
			bo.PutUint64(p[8:16], lay[i].off)
			bo.PutUint64(p[16:24], lay[i].size)
			bo.PutUint32(p[24:28], lay[i].align)
			bo.PutUint32(p[28:32], 0)
		} else {
			bo.PutUint32(p[8:12], uint32(lay[i].off))
			bo.PutUint32(p[12:16], uint32(lay[i].size))
			bo.PutUint32(p[16:20], lay[i].align)
		}
		copy(out[lay[i].off:], s.Data)
	}
	return out, nil
}

func roundUp(v, align uint64) uint64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

func bytes0(b []byte) []byte {
	for i, c := range b {
		if c == 0 {
			return b[:i]
		}
	}
	return b
}
