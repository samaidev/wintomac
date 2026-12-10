package codesign

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/samaidev/wintomac/macho"
)

// buildMachoCPU is buildMacho with an explicit cputype so we can cover
// x86_64 (4 KiB pages) and arm64 (16 KiB pages).
func buildMachoCPU(code []byte, cpu uint32) []byte {
	var b bytes.Buffer
	w32 := func(v uint32) { var t [4]byte; binary.LittleEndian.PutUint32(t[:], v); b.Write(t[:]) }
	w64 := func(v uint64) { var t [8]byte; binary.LittleEndian.PutUint64(t[:], v); b.Write(t[:]) }
	w32(0xfeedfacf)
	w32(cpu)
	w32(3)
	w32(2) // MH_EXECUTE
	w32(2) // ncmds
	w32(2 * 72)
	w32(0)
	w32(0)
	seg := func(name string, fileoff, filesize uint64) {
		w32(0x19)
		w32(72)
		var nm [16]byte
		copy(nm[:], name)
		b.Write(nm[:])
		w64(0x100000000)
		w64(0x10000)
		w64(fileoff)
		w64(filesize)
		w32(7)
		w32(5)
		w32(0)
		w32(0)
	}
	seg("__TEXT", 0, uint64(len(code)))
	seg("__LINKEDIT", uint64(len(code)), 0)
	b.Write(code)
	return b.Bytes()
}

// codeDirectory returns the raw CodeDirectory blob of a signed thin image.
func codeDirectory(t *testing.T, signed []byte) []byte {
	t.Helper()
	f, err := macho.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	if f.CodeSigSize == 0 {
		t.Fatal("no LC_CODE_SIGNATURE")
	}
	sig := signed[f.CodeSigOff : f.CodeSigOff+f.CodeSigSize]
	if binary.BigEndian.Uint32(sig[0:4]) != 0xfade0cc0 {
		t.Fatalf("superblob magic %x", binary.BigEndian.Uint32(sig[0:4]))
	}
	cdOff := binary.BigEndian.Uint32(sig[16:20])
	cdLen := binary.BigEndian.Uint32(sig[cdOff+4 : cdOff+8])
	return sig[cdOff : cdOff+cdLen]
}

func TestArm64Uses16KPages(t *testing.T) {
	code := bytes.Repeat([]byte{0x1f, 0x20, 0x03, 0xd5}, 5000) // 20000 bytes
	img := buildMachoCPU(code, macho.CPUTypeARM64)
	signed, err := Sign(img, "com.example.arm")
	if err != nil {
		t.Fatal(err)
	}
	cd := codeDirectory(t, signed)
	if got := cd[39]; got != 14 {
		t.Fatalf("arm64 log2PageSize = %d, want 14 (16 KiB)", got)
	}
	f, _ := macho.Parse(signed)
	codeLimit := binary.BigEndian.Uint32(cd[32:36])
	want := (int(codeLimit) + 16384 - 1) / 16384
	if got := binary.BigEndian.Uint32(cd[28:32]); int(got) != want {
		t.Fatalf("arm64 nCodeSlots = %d, want %d", got, want)
	}
	if int(codeLimit) != int(f.Segments[1].FileOff) {
		t.Fatalf("codeLimit %d != __LINKEDIT fileoff %d", codeLimit, f.Segments[1].FileOff)
	}
}

func TestX8664Keeps4KPages(t *testing.T) {
	img := buildMachoCPU(bytes.Repeat([]byte{0x90, 0xc3}, 2048), macho.CPUTypeX86_64)
	signed, err := Sign(img, "com.example.x64")
	if err != nil {
		t.Fatal(err)
	}
	if got := codeDirectory(t, signed)[39]; got != 12 {
		t.Fatalf("x86_64 log2PageSize = %d, want 12 (4 KiB)", got)
	}
}

func TestUniversalSignsEverySlice(t *testing.T) {
	x64 := buildMachoCPU(bytes.Repeat([]byte{0x90, 0xc3}, 3000), macho.CPUTypeX86_64)
	arm := buildMachoCPU(bytes.Repeat([]byte{0x1f, 0x20, 0x03, 0xd5}, 7000), macho.CPUTypeARM64)

	fat, err := macho.BuildFat([]macho.Slice{
		{Data: x64, CpuType: macho.CPUTypeX86_64, CpuSubtype: 3},
		{Data: arm, CpuType: macho.CPUTypeARM64, CpuSubtype: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint32(fat[0:4]) != macho.MagicFat {
		t.Fatalf("container magic %x", binary.BigEndian.Uint32(fat[0:4]))
	}

	signed, err := Sign(fat, "com.example.universal")
	if err != nil {
		t.Fatal(err)
	}
	slices, err := macho.Split(signed)
	if err != nil {
		t.Fatal(err)
	}
	if len(slices) != 2 {
		t.Fatalf("got %d slices, want 2", len(slices))
	}
	if slices[0].CpuType != macho.CPUTypeX86_64 || slices[1].CpuType != macho.CPUTypeARM64 {
		t.Fatalf("slice order/cputype wrong: %x %x", slices[0].CpuType, slices[1].CpuType)
	}

	wantLog2 := map[uint32]byte{macho.CPUTypeX86_64: 12, macho.CPUTypeARM64: 14}
	for _, sl := range slices {
		page := uint64(1) << macho.AlignFor(sl.CpuType, sl.Align)
		if sl.Offset%page != 0 {
			t.Fatalf("%s slice offset %d not %d-aligned",
				macho.ArchName(sl.CpuType), sl.Offset, page)
		}
		f, err := macho.Parse(sl.Data)
		if err != nil {
			t.Fatalf("%s slice does not parse: %v", macho.ArchName(sl.CpuType), err)
		}
		if f.CodeSigSize == 0 {
			t.Fatalf("%s slice unsigned", macho.ArchName(sl.CpuType))
		}
		if got := codeDirectory(t, sl.Data)[39]; got != wantLog2[sl.CpuType] {
			t.Fatalf("%s log2PageSize = %d, want %d",
				macho.ArchName(sl.CpuType), got, wantLog2[sl.CpuType])
		}
	}
}

func TestResignUniversalIsIdempotent(t *testing.T) {
	x64 := buildMachoCPU(bytes.Repeat([]byte{0x90, 0xc3}, 1000), macho.CPUTypeX86_64)
	arm := buildMachoCPU(bytes.Repeat([]byte{0x1f, 0x20, 0x03, 0xd5}, 1000), macho.CPUTypeARM64)
	fat, _ := macho.BuildFat([]macho.Slice{
		{Data: x64, CpuType: macho.CPUTypeX86_64, CpuSubtype: 3},
		{Data: arm, CpuType: macho.CPUTypeARM64},
	})
	once, err := Sign(fat, "com.example.resign")
	if err != nil {
		t.Fatal(err)
	}
	twice, err := Sign(once, "com.example.resign")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(once, twice) {
		t.Fatal("re-signing a universal image changed the bytes")
	}
}

func TestThinResignIsIdempotent(t *testing.T) {
	img := buildMachoCPU(bytes.Repeat([]byte{0x1f, 0x20, 0x03, 0xd5}, 4000), macho.CPUTypeARM64)
	once, err := Sign(img, "com.example.thin")
	if err != nil {
		t.Fatal(err)
	}
	twice, err := Sign(once, "com.example.thin")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(once, twice) {
		t.Fatal("re-signing a thin image changed the bytes")
	}
}
