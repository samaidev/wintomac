package dmg

import (
	"bytes"
	"testing"

	"github.com/samaidev/wintomac/appbundle"
	"github.com/samaidev/wintomac/hfs"
	"github.com/samaidev/wintomac/internal/verify"
)

func TestWrapAndVerify(t *testing.T) {
	tree := appbundle.Dir("volume",
		appbundle.Dir("MyTool.app",
			appbundle.Dir("Contents",
				appbundle.Dir("MacOS", appbundle.File("MyTool", bytes.Repeat([]byte{0x01, 0x02, 0x03, 0x04}, 8192))), // 32 KiB
			),
		),
		appbundle.File("LICENSE", []byte("MIT")),
	)
	img, err := hfs.Build("MyTool", &tree, 8*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Wrap(img, Options{VolumeName: "MyTool"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := verify.VerifyDMG(out)
	if err != nil {
		t.Fatalf("dmg spec verification failed: %v", err)
	}
	// the wrapped disk is GPT-partitioned: slice the Apple_HFS partition
	// and compare against the input volume
	first := info.HFSPartFirst * 512
	size := info.HFSPartSectors * 512
	if !bytes.Equal(info.Image[first:first+size], img) {
		t.Fatalf("Apple_HFS partition (%d sectors at %d) differs from input volume", info.HFSPartSectors, info.HFSPartFirst)
	}
	if info.TotalSectors*512 != uint64(len(img))+74*512 {
		t.Errorf("total disk %d sectors, want volume+74", info.TotalSectors)
	}
	// GPT pieces in place
	if !bytes.HasPrefix(info.Image[512:], []byte("EFI PART")) {
		t.Error("primary GPT header missing")
	}
	if !bytes.HasPrefix(info.Image[(info.TotalSectors-1)*512:], []byte("EFI PART")) {
		t.Error("backup GPT header missing")
	}
	if info.Image[510] != 0x55 || info.Image[511] != 0xAA {
		t.Error("MBR boot signature missing")
	}
}

func TestWrapLargeImage(t *testing.T) {
	// > 1 MB forces multiple runs, exercising run chaining and the raw-run
	// fallback path
	img := make([]byte, 3*1024*1024)
	for i := range img {
		img[i] = byte(i * 7) // poorly compressible
	}
	out, err := Wrap(img, Options{VolumeName: "big"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := verify.VerifyDMG(out)
	if err != nil {
		t.Fatal(err)
	}
	first := info.HFSPartFirst * 512
	size := info.HFSPartSectors * 512
	if !bytes.Equal(info.Image[first:first+size], img) {
		t.Fatal("large image roundtrip mismatch")
	}
}
