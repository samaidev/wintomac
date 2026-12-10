package codesign

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"
)

// buildMacho makes a minimal 2-segment Mach-O executable: __TEXT (4 KiB of
// pseudo-code) and an empty __LINKEDIT.
func buildMacho(code []byte) []byte {
	var b bytes.Buffer
	w32 := func(v uint32) { var t [4]byte; binary.LittleEndian.PutUint32(t[:], v); b.Write(t[:]) }
	w64 := func(v uint64) { var t [8]byte; binary.LittleEndian.PutUint64(t[:], v); b.Write(t[:]) }
	ncmds := uint32(2)
	sizeofcmds := uint32(2 * 72)
	w32(0xfeedfacf) // magic
	w32(0x01000007) // cputype x86_64
	w32(3)          // cpusubtype
	w32(2)          // filetype MH_EXECUTE
	w32(ncmds)
	w32(sizeofcmds)
	w32(0) // flags
	w32(0) // reserved
	seg := func(name string, fileoff, filesize uint64) {
		w32(0x19) // LC_SEGMENT_64
		w32(72)
		var nm [16]byte
		copy(nm[:], name)
		b.Write(nm[:])
		w64(0x100000000) // vmaddr
		w64(0x10000)     // vmsize
		w64(fileoff)
		w64(filesize)
		w32(7) // maxprot
		w32(5) // initprot
		w32(0) // nsects
		w32(0) // flags
	}
	seg("__TEXT", 0, uint64(len(code)))
	seg("__LINKEDIT", uint64(len(code)), 0)
	b.Write(code)
	return b.Bytes()
}

func TestSignStructural(t *testing.T) {
	code := bytes.Repeat([]byte{0x90, 0xC3}, 2048) // 4 KiB
	img := buildMacho(code)
	signed, err := Sign(img, "com.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if len(signed) <= len(img) {
		t.Fatalf("signature not appended: %d -> %d", len(img), len(signed))
	}

	// locate LC_CODE_SIGNATURE in the patched load commands
	cmds := binary.LittleEndian.Uint32(signed[16:20])
	if cmds != 3 {
		t.Fatalf("ncmds %d != 3 (2 segments + LC_CODE_SIGNATURE)", cmds)
	}
	off := 32
	var sigOff, sigSize uint32
	for i := uint32(0); i < cmds; i++ {
		cmd := binary.LittleEndian.Uint32(signed[off:])
		size := binary.LittleEndian.Uint32(signed[off+4:])
		if cmd == 0x1d {
			sigOff = binary.LittleEndian.Uint32(signed[off+8:])
			sigSize = binary.LittleEndian.Uint32(signed[off+12:])
		}
		off += int(size)
	}
	if sigOff == 0 || sigSize == 0 {
		t.Fatal("LC_CODE_SIGNATURE missing")
	}
	if sigOff+sigSize != uint32(len(signed)) {
		t.Fatalf("signature not at end: %d+%d != %d", sigOff, sigSize, len(signed))
	}
	// SuperBlob
	if got := binary.BigEndian.Uint32(signed[sigOff:]); got != 0xfade0cc0 {
		t.Fatalf("superblob magic %08x", got)
	}
	count := binary.BigEndian.Uint32(signed[sigOff+8:])
	if count != 1 {
		t.Fatalf("blob count %d != 1", count)
	}
	// index entry: {type u32, offset u32}
	if got := binary.BigEndian.Uint32(signed[sigOff+12:]); got != 0 {
		t.Fatalf("blob type %d != 0 (CodeDirectory)", got)
	}
	cdOff := binary.BigEndian.Uint32(signed[sigOff+16:])
	cd := signed[sigOff+cdOff:]
	if got := binary.BigEndian.Uint32(cd); got != 0xfade0c02 {
		t.Fatalf("CodeDirectory magic %08x", got)
	}
	if got := binary.BigEndian.Uint32(cd[8:]); got != 0x20400 {
		t.Fatalf("CodeDirectory version %x", got)
	}
	if cd[36] != 32 || cd[37] != 2 || cd[39] != 12 {
		t.Fatalf("hashSize/hashType/log2page = %d/%d/%d", cd[36], cd[37], cd[39])
	}
	nCode := binary.BigEndian.Uint32(cd[28:])
	codeLimit := binary.BigEndian.Uint32(cd[32:])
	// codeLimit is the end of the signed region, i.e. where the signature
	// starts — that is how Apple counts it (the last __LINKEDIT pages count).
	if codeLimit != sigOff {
		t.Fatalf("codeLimit %d != signature offset %d", codeLimit, sigOff)
	}
	if nCode != (codeLimit+4095)/4096 {
		t.Fatalf("nCodeSlots %d wrong for limit %d", nCode, codeLimit)
	}
	// identifier present, NUL-terminated
	identOff := int(binary.BigEndian.Uint32(cd[20:]))
	idEnd := bytes.IndexByte(cd[identOff:], 0)
	if idEnd < 0 || string(cd[identOff:identOff+idEnd]) != "com.example.test" {
		t.Errorf("identifier %q", cd[identOff:identOff+20])
	}
	// every page hash must match a fresh SHA-256 of the FINAL image
	hashOff := binary.BigEndian.Uint32(cd[16:])
	for p := uint32(0); p < nCode; p++ {
		start := p * 4096
		end := start + 4096
		if end > codeLimit {
			end = codeLimit
		}
		h := sha256.Sum256(signed[start:end])
		stored := cd[hashOff+32*p : hashOff+32*(p+1)]
		if !bytes.Equal(h[:], stored) {
			t.Fatalf("page %d hash mismatch", p)
		}
	}
	// __LINKEDIT filesize must cover the signature (second segment cmd at
	// offset 104; filesize field at cmd+48)
	leFileOff := uint64(len(code))
	leFilesize := binary.LittleEndian.Uint64(signed[104+48 : 104+56])
	if leFilesize != uint64(len(signed))-leFileOff {
		t.Fatalf("__LINKEDIT filesize %d, want %d", leFilesize, len(signed)-int(leFileOff))
	}
}

func TestSignResignIdempotent(t *testing.T) {
	// signing an already-signed image (signature stripped) must work
	img := buildMacho(bytes.Repeat([]byte{0x01}, 4096))
	signed1, err := Sign(img, "com.example.a")
	if err != nil {
		t.Fatal(err)
	}
	signed2, err := Sign(signed1, "com.example.a")
	if err != nil {
		t.Fatalf("re-sign failed: %v", err)
	}
	if !bytes.Equal(signed1, signed2) {
		t.Fatal("re-sign output differs")
	}
}

func TestSignRejectsNonMacho(t *testing.T) {
	if _, err := Sign([]byte("not a macho"), "x"); err == nil {
		t.Fatal("expected error for non-Mach-O input")
	}
}
