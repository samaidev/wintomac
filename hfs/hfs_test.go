package hfs

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/samaidev/wintomac/appbundle"
	"github.com/samaidev/wintomac/internal/verify"
)

func sampleTree() *appbundle.Tree {
	t := appbundle.Dir("volume-root",
		appbundle.Dir("MyTool.app",
			appbundle.Dir("Contents",
				appbundle.File("Info.plist", []byte("<?xml plist fake/>")),
				appbundle.Dir("MacOS", appbundle.File("MyTool", bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 4096))), // 16 KiB
				appbundle.Dir("Resources", appbundle.File("MyTool.icns", []byte("icnsdata"))),
			),
		),
		appbundle.File("README.md", []byte("# sample")),
		appbundle.Symlink("Applications", "/Applications"),
	)
	return &t
}

func TestBuildAndVerify(t *testing.T) {
	img, err := Build("MyTool", sampleTree(), 16*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := verify.VerifyHFS(img)
	if err != nil {
		t.Fatalf("spec verification failed: %v", err)
	}
	if cat.VolumeName != "MyTool" {
		t.Errorf("volume name %q != MyTool", cat.VolumeName)
	}
	// files present with correct content
	exe := cat.Files["MyTool"]
	if exe == nil {
		t.Fatal("MyTool missing from catalog")
	}
	want := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 4096)
	if !bytes.Equal(exe.Data, want) {
		t.Errorf("MyTool content mismatch: got %d bytes", len(exe.Data))
	}
	if exe.Mode != 0o100755 {
		t.Errorf("file mode %o != 100755", exe.Mode)
	}
	if cat.Files["MyTool.icns"] == nil || string(cat.Files["MyTool.icns"].Data) != "icnsdata" {
		t.Error("icns content mismatch")
	}
	// symlink: file record with S_IFLNK mode and target as data
	link := cat.Files["Applications"]
	if link == nil {
		t.Fatal("Applications symlink missing")
	}
	if link.Mode != 0o120777 {
		t.Errorf("symlink mode %o != 120777", link.Mode)
	}
	if string(link.Data) != "/Applications" {
		t.Errorf("symlink target %q", link.Data)
	}
	// directory modes
	app := cat.Folders["MyTool.app"]
	if app == nil {
		t.Fatal("MyTool.app folder missing")
	}
	if app.Mode != 0o40755 {
		t.Errorf("dir mode %o != 40755", app.Mode)
	}
	// root folder: cnid 2, parent 1, named after the volume
	root := cat.ByCNID[2]
	if root == nil || root.Parent != 1 || root.Name != "MyTool" {
		t.Fatalf("root folder record wrong: %+v", root)
	}
	if cat.NextCNID < 16 {
		t.Errorf("nextCNID %d below first user CNID", cat.NextCNID)
	}
}

func TestBuildBadSize(t *testing.T) {
	empty := appbundle.Dir("r")
	if _, err := Build("x", &empty, 4095); err == nil {
		t.Fatal("expected error for unaligned size")
	}
	if _, err := Build("", &empty, 4096); err == nil {
		t.Fatal("expected error for empty volume name")
	}
}

func TestMultiLeafCatalog(t *testing.T) {
	// one leaf node holds roughly 100 entries; 300 files now span multiple
	// leaves plus index nodes — the tree must walk correctly end to end
	kids := []appbundle.Tree{}
	for i := 0; i < 300; i++ {
		kids = append(kids, appbundle.File("f"+string(rune('a'+i/26))+string(rune('a'+i%26)), []byte("x")))
	}
	big := appbundle.Dir("big", kids...)
	img, err := Build("big", &big, 64*1024*1024)
	if err != nil {
		t.Fatalf("multi-leaf build failed: %v", err)
	}
	cat, err := verify.VerifyHFS(img)
	if err != nil {
		t.Fatalf("multi-leaf verification failed: %v", err)
	}
	if cat.FileCount != 300 {
		t.Errorf("fileCount %d != 300", cat.FileCount)
	}
	// every file must resolve with its content through the tree
	for i := 0; i < 300; i++ {
		name := "f" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		f := cat.Files[name]
		if f == nil || string(f.Data) != "x" {
			t.Fatalf("file %s missing or wrong content in multi-leaf tree", name)
		}
	}
}

func TestVolumeHeaderLayout(t *testing.T) {
	// fork structs sit at 112/192/272/352 (80 bytes each); a writer bug that
	// treats them as 88 bytes would move catalog to 288 and break macOS.
	layout := appbundle.Dir("layout", appbundle.File("a", []byte("aa")))
	img, err := Build("layout", &layout, 8*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	vh := img[1024:1536]
	if binary.BigEndian.Uint16(vh[0:]) != 0x482B {
		t.Fatal("bad H+ signature")
	}
	if got := binary.BigEndian.Uint32(vh[4:]); got != 0x80000100 {
		t.Errorf("VH attributes %x != 80000100 (hdiutil clean-unmount)", got)
	}
	if got := binary.BigEndian.Uint32(vh[52:]); got == 0 {
		t.Error("nextAllocation not set")
	}
	// catalog fork at 272 must have a sane extent
	start := binary.BigEndian.Uint32(vh[272+16:])
	count := binary.BigEndian.Uint32(vh[272+20:])
	if start == 0 || count == 0 {
		t.Fatalf("catalog fork extent at 272 empty: start=%d count=%d", start, count)
	}
	// the catalog header node really is there
	if img[int(start)*4096+8] != 1 {
		t.Error("catalog header node kind != 1")
	}
	// extents fork at 192, attributes at 352
	if binary.BigEndian.Uint32(vh[192+16:]) == 0 {
		t.Error("extents fork extent empty")
	}
	if binary.BigEndian.Uint32(vh[352+16:]) == 0 {
		t.Error("attributes fork extent empty")
	}
	// alternate volume header: second-to-last 512-byte sector
	alt := img[len(img)-1024 : len(img)-512]
	if binary.BigEndian.Uint16(alt[0:]) != 0x482B {
		t.Error("alternate VH signature missing")
	}
}
