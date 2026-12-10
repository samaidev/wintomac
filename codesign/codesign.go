// Package codesign implements ad-hoc code signing of Mach-O 64-bit
// executables entirely in Go: it appends a SuperBlob
// (CSMAGIC_EMBEDDED_SIGNATURE 0xfade0cc0) containing a CodeDirectory
// v0x20400 with SHA-256 page hashes, extends __LINKEDIT and patches/creates
// LC_CODE_SIGNATURE.
//
// Field references: opensource.apple.com Libc/checker.c "CodeDirectory".
//
//	magic u32 = 0xfade0c02
//	length/vers/flags u32 ...
//	hashOffset u32, identOffset u32, nSpecialSlots u32, nCodeSlots u32,
//	codeLimit u32, hashSize u8, hashType u8, platform u8, log2PageSize u8,
//	spares u32 ...
//	v0x20100 adds: execSegBase u64, execSegLimit u64, execSegFlags u64
//	v0x20200 adds: runtime u32 (zerod here), preEncryptOffset u32
//	v0x20300 adds: (unused spare2)
//	v0x20400 allows >64MB payloads
package codesign

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"github.com/samaidev/wintomac/macho"
)

const (
	magicEmbeddedSig   = 0xfade0cc0
	magicCodeDirectory = 0xfade0c02

	// blob magic none for requirements in ad-hoc signing; we emit zero
	// special slots.

	cdVersion = 0x20400
)

// SpecialSlots carries the blobs for the CodeDirectory's negative special
// slots of a bundle signature. Ad-hoc bundle signing needs:
//
//	slot 1: Info.plist bytes (hashed as-is)
//	slot 2: Requirements (empty set blob for ad-hoc)
//	slot 3: _CodeSignature/CodeResources bytes (hashed as-is)
//
// A bare (non-bundle) executable leaves them nil.
type SpecialSlots struct {
	InfoPlist     []byte
	Requirements  []byte
	CodeResources []byte
}

// Sign rewrites image with an ad-hoc signature. identifier is the signing
// identifier (e.g. "com.example.myapp"); arbitrary string.
func Sign(image []byte, identifier string) ([]byte, error) {
	return SignSlots(image, identifier, SpecialSlots{})
}

// SignSlots signs with the bundle special slots filled. Universal images are
// decoded into their slices, each slice is signed with the page size its CPU
// type requires, and the container is rebuilt around the signed slices.
func SignSlots(image []byte, identifier string, slots SpecialSlots) ([]byte, error) {
	slices, err := macho.Split(image)
	if err != nil {
		return nil, err
	}
	if len(slices) == 1 {
		return signThin(slices[0].Data, identifier, slots)
	}
	signed := make([]macho.Slice, 0, len(slices))
	for _, sl := range slices {
		one, err := signThin(sl.Data, identifier, slots)
		if err != nil {
			return nil, fmt.Errorf("codesign: %s slice: %w", macho.ArchName(sl.CpuType), err)
		}
		signed = append(signed, macho.Slice{
			Data: one, CpuType: sl.CpuType, CpuSubtype: sl.CpuSubtype, Align: sl.Align,
		})
	}
	return macho.BuildFat(signed)
}

// signThin signs one thin Mach-O image in place (signature appended).
func signThin(image []byte, identifier string, slots SpecialSlots) ([]byte, error) {
	f, err := macho.Parse(image)
	if err != nil {
		return nil, err
	}
	var le *macho.Segment
	for i := range f.Segments {
		if f.Segments[i].Name == "__LINKEDIT" {
			le = &f.Segments[i]
		}
	}
	if le == nil {
		return nil, fmt.Errorf("codesign: no __LINKEDIT")
	}

	// Page size and its log2 must match the CPU type: arm64 hashes 16 KiB
	// pages, x86_64 4 KiB. AMFI on Apple Silicon rejects the wrong one.
	pageSize := f.PageSize()
	log2Page := f.Log2PageSize()

	// base = binary without previous signature
	base := image
	if f.CodeSigSize > 0 && int(f.CodeSigOff+f.CodeSigSize) == len(image) {
		base = image[:f.CodeSigOff]
	}

	// codeLimit = end of executable region. Page hashes must cover the FINAL
	// mach header (patched LC_CODE_SIGNATURE), so we size the signature,
	// patch the header FIRST, then hash the patched file and fill the blob.
	codeLimit := uint32(le.FileOff)

	pages := (int(codeLimit) + pageSize - 1) / pageSize

	// special-slot blobs in slot order 1..3 (absent slots are skipped;
	// nSpecialSlots = the highest slot present, missing middle slots hash
	// the empty blob)
	// SuperBlob entries: only the requirements blob (slot 2) appears in
	// the SuperBlob — observed Apple ad-hoc bundle signatures carry exactly
	// {CodeDirectory, requirements, (BlobWrapper)}. Info.plist and
	// CodeResources never get blob entries; their digests live only in the
	// CodeDirectory's special-hash ladder.
	var slotBlobs []blob
	if len(slots.Requirements) > 0 {
		slotBlobs = append(slotBlobs, blob{typ: 2, data: slots.Requirements})
	}
	// hash ladder: slot 1 = Info.plist, slot 2 = requirements blob,
	// slot 3 = CodeResources; nSpecial = highest slot with data
	nSpecial := 0
	slotData := map[int][]byte{}
	if len(slots.InfoPlist) > 0 {
		slotData[1] = slots.InfoPlist
	}
	if len(slots.Requirements) > 0 {
		slotData[2] = slots.Requirements
	}
	if len(slots.CodeResources) > 0 {
		slotData[3] = slots.CodeResources
	}
	for s := range slotData {
		if s > nSpecial {
			nSpecial = s
		}
	}
	ladder := make([][]byte, nSpecial)
	for i := range ladder {
		h := sha256.Sum256(nil)
		ladder[i] = h[:]
	}
	for s, data := range slotData {
		h := sha256.Sum256(data)
		ladder[s-1] = h[:]
	}

	// provisional CD: same page count and ladder size (zero hashes; size
	// math identical since hashSize is fixed 32 bytes/slot)
	prov := make([][]byte, pages)
	for i := range prov {
		prov[i] = make([]byte, sha256.Size)
	}
	provLadder := make([][]byte, len(ladder))
	for i := range provLadder {
		provLadder[i] = make([]byte, sha256.Size)
	}
	provCD := buildCodeDirectoryLadder(identifier, codeLimit, log2Page, provLadder, prov)
	sigSize := uint32(len(buildSuperBlob(append([]blob{{typ: 0, data: provCD}}, slotBlobs...))))

	pad := 0
	if r := len(base) % 16; r != 0 {
		pad = 16 - r
	}
	sigOff := len(base) + pad

	out := make([]byte, sigOff+int(sigSize))
	copy(out, base)

	if err := patchHeader(out, uint32(le.FileOff), uint32(sigOff), sigSize, f); err != nil {
		return nil, err
	}

	// real page hashes over the FINAL image
	var hashes [][]byte
	for off := 0; off < int(codeLimit); off += pageSize {
		end := off + pageSize
		if end > int(codeLimit) {
			end = int(codeLimit)
		}
		h := sha256.Sum256(out[off:end])
		hashes = append(hashes, h[:])
	}
	if len(hashes) != pages {
		return nil, fmt.Errorf("codesign: page count drift")
	}
	cd := buildCodeDirectoryLadder(identifier, codeLimit, log2Page, ladder, hashes)
	sb := buildSuperBlob(append([]blob{{typ: 0, data: cd}}, slotBlobs...))
	if uint32(len(sb)) != sigSize {
		return nil, fmt.Errorf("codesign: size drift %d != %d", len(sb), sigSize)
	}
	copy(out[sigOff:], sb)
	return out, nil
}

type blob struct {
	typ  uint32
	data []byte
}

// buildCodeDirectory assembles a CodeDirectory v0x20400 with SHA-256 hashes.
func buildCodeDirectory(identifier string, codeLimit uint32, hashes [][]byte) []byte {
	return buildCodeDirectoryLadder(identifier, codeLimit, 12, nil, hashes)
}

// buildCodeDirectoryLadder assembles a CodeDirectory v0x20400 with SHA-256
// hashes and an optional special-slot hash ladder (slot 1 first, stored
// immediately BEFORE the code slots in the hash area).
func buildCodeDirectoryLadder(identifier string, codeLimit uint32, log2Page byte, special, hashes [][]byte) []byte {
	// fixed part:
	//   magic(4) length(4) version(4) flags(4) hashOff(4) identOff(4)
	//   nSpecial(4) nCode(4) codeLimit(4) hashSize(1) hashType(1)
	//   platform(1) log2page(1) spare2(4) scatter/au16 + spare3a/b (4)
	//   teamOff(4) x[3] u32 + spare4 u8 + execBase(8) execLimit(8)
	//   execFlags(8) runtime(4) preEncrypt(4) — v0x20200 fields
	// then identifier string, then special-slot hashes (none), then code
	// slot hashes.
	identOff := uint32(88 + 8) // fixed header is 88 bytes; identifier right after
	// header sizes (see checker.c):
	//  0:magic 4:length 8:version 12:flags 16:hashOffset 20:identOffset
	//  24:nSpecialSlots 28:nCodeSlots 32:codeLimit 36:hashSize 37:hashType
	//  38:platform 39:log2pageSize 40:spare2(u32) 44:scatterOffset(u32)
	//  48:teamOffset(u32) 52:spare3(u32) 56:codeLimit64 60:spare4(u8) 61-63 pad
	//  64:execSegBase(u64) 72:execSegLimit(u64) 80:execSegFlags(u64)
	//  88:runtime(u32) 92:preEncryptOffset(u32) 96:... end of v0x20200 hdr
	// v0x20400 header is same size (only semantic: >64MB allowed)
	fixed := 96
	hashOff := uint32(fixed + len(identifier) + 1)
	total := hashOff + uint32((len(special)+len(hashes))*sha256.Size)

	var b bytes.Buffer
	w32 := func(v uint32) { var t [4]byte; binary.BigEndian.PutUint32(t[:], v); b.Write(t[:]) }
	w64 := func(v uint64) { var t [8]byte; binary.BigEndian.PutUint64(t[:], v); b.Write(t[:]) }

	w32(magicCodeDirectory)
	w32(total)
	w32(cdVersion)
	w32(0) // flags
	w32(hashOff)
	w32(identOff)
	w32(uint32(len(special))) // nSpecialSlots
	w32(uint32(len(hashes)))
	w32(codeLimit)
	b.WriteByte(byte(sha256.Size)) // hashSize 32
	b.WriteByte(2)                 // hashType SHA-256
	b.WriteByte(0)                 // platform
	b.WriteByte(log2Page)
	w32(0)                   // spare2
	w32(0)                   // scatterOffset
	w32(0)                   // teamOffset
	w32(0)                   // spare3
	w32(0)                   // codeLimit64 (zero => use codeLimit)
	b.WriteByte(0)           // spare4
	b.Write([]byte{0, 0, 0}) // pad
	w64(0)                   // execSegBase
	w64(uint64(codeLimit))   // execSegLimit
	w64(0)                   // execSegFlags
	w32(0)                   // runtime
	w32(0)                   // preEncryptOffset
	// identifier NUL-terminated
	b.WriteString(identifier)
	b.WriteByte(0)
	// hash area: special-slot hashes (slot 1 .. slot nSpecial) then code slots
	for _, h := range special {
		b.Write(h)
	}
	for _, h := range hashes {
		b.Write(h)
	}
	out := b.Bytes()
	// patch length
	binary.BigEndian.PutUint32(out[4:8], uint32(len(out)))
	return out
}

func buildSuperBlob(blobs []blob) []byte {
	// Layout: magic, length, count, then per-blob {type u32, offset u32}
	// index, then each blob. Every blob is self-describing — it already
	// starts with its own {magic, length} header (buildCodeDirectory emits
	// them), so payloads are written verbatim.
	total := 12 + 8*len(blobs)
	for _, bl := range blobs {
		total += len(bl.data)
	}
	var out bytes.Buffer
	w32 := func(v uint32) { var t [4]byte; binary.BigEndian.PutUint32(t[:], v); out.Write(t[:]) }
	w32(magicEmbeddedSig)
	w32(uint32(total))
	w32(uint32(len(blobs)))
	cur := uint32(12 + 8*len(blobs))
	for _, bl := range blobs {
		w32(bl.typ)
		w32(cur)
		cur += uint32(len(bl.data))
	}
	for _, bl := range blobs {
		out.Write(bl.data)
	}
	return out.Bytes()
}

// patchHeader fixes __LINKEDIT sizes and LC_CODE_SIGNATURE in the final image.
func patchHeader(out []byte, linkEditFileOff, sigOff, sigSize uint32, f *macho.File) error {
	off := 32
	haveCS := false
	for i := uint32(0); i < f.Ncmds; i++ {
		cmd := binary.LittleEndian.Uint32(out[off : off+4])
		size := binary.LittleEndian.Uint32(out[off+4 : off+8])
		if cmd == macho.CmdSegment64 {
			name := string(bytes0(out[off+8 : off+24]))
			if name == "__LINKEDIT" {
				filesize := uint32(len(out)) - linkEditFileOff
				binary.LittleEndian.PutUint64(out[off+32:off+40], uint64(filesize)) // vmsize
				binary.LittleEndian.PutUint64(out[off+40:off+48], uint64(linkEditFileOff))
				binary.LittleEndian.PutUint64(out[off+48:off+56], uint64(filesize))
			}
		}
		if cmd == macho.CmdCodeSignature {
			binary.LittleEndian.PutUint32(out[off+8:off+12], sigOff)
			binary.LittleEndian.PutUint32(out[off+12:off+16], sigSize)
			haveCS = true
		}
		off += int(size)
	}
	if !haveCS {
		// Append LC_CODE_SIGNATURE into slack after the existing load
		// commands (Go binaries have page slack; nothing after cmds moves).
		// The header region ends where the first segment with fileoff != 0
		// begins — that is the only guaranteed free space, and it is not
		// necessarily 4 KiB aligned (arm64 images align to 16 KiB).
		if need := int(f.CmdsEnd) + 16; need > int(f.DataStart) {
			return fmt.Errorf("codesign: no slack for LC_CODE_SIGNATURE (need 16, have %d)",
				int(f.DataStart)-int(f.CmdsEnd))
		}
		pos := int(f.CmdsEnd)
		binary.LittleEndian.PutUint32(out[pos:pos+4], macho.CmdCodeSignature)
		binary.LittleEndian.PutUint32(out[pos+4:pos+8], 16)
		binary.LittleEndian.PutUint32(out[pos+8:pos+12], sigOff)
		binary.LittleEndian.PutUint32(out[pos+12:pos+16], sigSize)
		binary.LittleEndian.PutUint32(out[16:20], f.Ncmds+1)
		binary.LittleEndian.PutUint32(out[20:24], f.Sizeofcmds+16)
	}
	return nil
}

func bytes0(b []byte) []byte {
	for i, c := range b {
		if c == 0 {
			return b[:i]
		}
	}
	return b
}
