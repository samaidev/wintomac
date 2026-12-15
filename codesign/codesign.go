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
	// cdAdhoc marks the signature as ad-hoc (no CMS blob). Apple sets this on
	// `codesign -s -` output; without it the signature is not considered a
	// signature at all by codesign --verify.
	cdAdhoc = 0x2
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

	// Special-slot ladder: slot 1 = Info.plist, slot 2 = requirements blob,
	// slot 3 = CodeResources. Their digests live ONLY in the CodeDirectory
	// (as negative slots); the SuperBlob carries the requirements blob and,
	// for bundles, an empty CodeResources wrapper — exactly what Apple's
	// ad-hoc bundle signature looks like.
	var slotBlobs []blob
	if len(slots.Requirements) > 0 {
		slotBlobs = append(slotBlobs, blob{typ: 2, data: slots.Requirements})
		slotBlobs = append(slotBlobs, blob{typ: 0x10000, data: emptyBlob()})
	}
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

	// codeLimit is the end of the signed region = where the signature begins.
	// It therefore depends on the signature size, and the signature size
	// depends on the page count, which depends on codeLimit: iterate to the
	// fixed point (converges in one or two rounds).
	sigOff := len(base)
	if r := sigOff % 16; r != 0 {
		sigOff += 16 - r
	}
	codeLimit := uint32(sigOff)
	var sigSize uint32
	for i := 0; i < 8; i++ {
		pages := (int(codeLimit) + pageSize - 1) / pageSize
		zero := make([][]byte, pages)
		for j := range zero {
			zero[j] = make([]byte, sha256.Size)
		}
		provCD := buildCodeDirectoryLadder(identifier, codeLimit, log2Page, nSpecial,
			f.ExecSegLimit(), ladder, zero)
		raw := len(buildSuperBlob(append([]blob{{typ: 0, data: provCD}}, slotBlobs...)))
		sigSize = uint32((raw + 15) / 16 * 16) // 16-byte aligned, like Apple
		next := len(base)
		if r := next % 16; r != 0 {
			next += 16 - r
		}
		sigOff = next
		if uint32(sigOff) == codeLimit {
			break
		}
		codeLimit = uint32(sigOff)
	}

	out := make([]byte, sigOff+int(sigSize))
	copy(out, base)

	if err := patchHeader(out, uint32(le.FileOff), uint32(sigOff), sigSize, f); err != nil {
		return nil, err
	}

	pages := (int(codeLimit) + pageSize - 1) / pageSize
	hashes := make([][]byte, 0, pages)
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
	cd := buildCodeDirectoryLadder(identifier, codeLimit, log2Page, nSpecial, f.ExecSegLimit(), ladder, hashes)
	sb := buildSuperBlob(append([]blob{{typ: 0, data: cd}}, slotBlobs...))
	// Apple pads the signature area to a 16-byte boundary (LC_CODE_SIGNATURE
	// datasize is a multiple of 16); a ragged datasize makes codesign report
	// "code or signature have been modified" even when every page hash is right.
	if r := len(sb) % 16; r != 0 {
		sb = append(sb, make([]byte, 16-r)...)
	}
	if uint32(len(sb)) != sigSize {
		return nil, fmt.Errorf("codesign: size drift %d != %d", len(sb), sigSize)
	}
	copy(out[sigOff:], sb)
	return out, nil
}

// emptyBlob is a BlobWrapper header with no payload (Apple emits one for the
// bundle CodeResources slot in ad-hoc signatures).
func emptyBlob() []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b[0:4], 0xfade0b01)
	binary.BigEndian.PutUint32(b[4:8], 8)
	return b
}

type blob struct {
	typ  uint32
	data []byte
}

// buildCodeDirectory assembles a CodeDirectory v0x20400 with SHA-256 hashes.
func buildCodeDirectory(identifier string, codeLimit uint32, hashes [][]byte) []byte {
	return buildCodeDirectoryLadder(identifier, codeLimit, 12, 0, 0, nil, hashes)
}

// buildCodeDirectoryLadder assembles a CodeDirectory v0x20400 with SHA-256
// hashes and an optional special-slot hash ladder (slot 1 first, stored
// immediately BEFORE the code slots in the hash area).
func buildCodeDirectoryLadder(identifier string, codeLimit uint32, log2Page byte, nSpecial int,
	execSegLimit uint64, special, hashes [][]byte) []byte {
	// Layout per Apple's CodeDirectory (checker.c / cs_blobs.h), v0x20400:
	//  0 magic, 4 length, 8 version, 12 flags
	//  16 hashOffset, 20 identOffset
	//  24 nSpecialSlots, 28 nCodeSlots, 32 codeLimit
	//  36 hashSize, 37 hashType, 38 platform, 39 log2PageSize
	//  40 spare2, 44 scatterOffset, 48 teamOffset, 52 spare3
	//  56 codeLimit64 (u64)  -- 64-bit, not two u32
	//  64 execSegBase (u64), 72 execSegLimit (u64), 80 execSegFlags (u64)
	// header ends at 88; identifier string follows, then the special-slot
	// hashes, then the code slots. hashOffset addresses the FIRST CODE SLOT,
	// so it must skip nSpecial*32 bytes of ladder.
	const fixed = 88
	hashOff := uint32(fixed + len(identifier) + 1 + nSpecial*sha256.Size)
	total := hashOff + uint32(len(hashes)*sha256.Size)

	var b bytes.Buffer
	b.Grow(int(total))
	w32 := func(v uint32) { var t [4]byte; binary.BigEndian.PutUint32(t[:], v); b.Write(t[:]) }
	w64 := func(v uint64) { var t [8]byte; binary.BigEndian.PutUint64(t[:], v); b.Write(t[:]) }

	w32(magicCodeDirectory)
	w32(total)
	w32(cdVersion)
	w32(cdAdhoc) // flags: CS_ADHOC — required for signatures without CMS
	w32(hashOff)
	w32(fixed)            // identOffset
	w32(uint32(nSpecial)) // nSpecialSlots
	w32(uint32(len(hashes)))
	w32(codeLimit)
	b.WriteByte(byte(sha256.Size)) // hashSize
	b.WriteByte(2)                 // hashType SHA-256
	b.WriteByte(0)                 // platform
	b.WriteByte(log2Page)
	w32(0) // spare2
	w32(0) // scatterOffset
	w32(0) // teamOffset
	w32(0) // spare3
	w64(0) // codeLimit64 (0 => codeLimit is authoritative)
	w64(0) // execSegBase
	w64(execSegLimit)
	w64(1) // execSegFlags: CS_EXECSEG_MAIN_BINARY
	// identifier, NUL-terminated
	b.WriteString(identifier)
	b.WriteByte(0)
	// Special-slot ladder, then the code-slot hashes.
	//
	// [FIX 2026-12-15] The ladder is addressed from hashOffset DOWNWARDS:
	// slot -1 sits immediately before the first code slot, slot -2 before
	// that, and so on. Writing slot 1 first put every digest in the wrong
	// slot as soon as nSpecial > 1, and codesign then reported
	// "invalid signature (code or signature have been modified)" even
	// though every page hash was right.
	for i := len(special) - 1; i >= 0; i-- {
		b.Write(special[i])
	}
	for _, h := range hashes {
		b.Write(h)
	}
	out := b.Bytes()
	binary.BigEndian.PutUint32(out[4:8], uint32(len(out))) // length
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
