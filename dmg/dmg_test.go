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
	if !bytes.Equal(info.Image, img) {
		t.Fatalf("reconstructed image differs from input (%d vs %d bytes)", len(info.Image), len(img))
	}
	if info.TotalSectors != uint64(len(img)/512) {
		t.Errorf("sectorCount %d", info.TotalSectors)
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
	if !bytes.Equal(info.Image, img) {
		t.Fatal("large image roundtrip mismatch")
	}
}
