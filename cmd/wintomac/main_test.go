package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/samaidev/wintomac/appbundle"
	"github.com/samaidev/wintomac/codesign"
	"github.com/samaidev/wintomac/dmg"
	"github.com/samaidev/wintomac/hfs"
	"github.com/samaidev/wintomac/internal/verify"
)

// repoRoot returns the module root (two levels above this test file).
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// crossCompileHello builds testdata/hello with GOOS=darwin using the local
// Go toolchain; skipped when Go is unavailable.
func crossCompileHello(t *testing.T, dir string) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not in PATH; skipping cross-compile e2e test")
	}
	out := filepath.Join(dir, "hello-darwin-amd64")
	cmd := exec.Command(goBin, "build", "-o", out, "./testdata/hello")
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), "GOOS=darwin", "GOARCH=amd64", "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cross-compile failed: %v\n%s", err, b)
	}
	return out
}

func TestPipelineE2E(t *testing.T) {
	dir := t.TempDir()
	exePath := crossCompileHello(t, dir)
	exe, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(exe) < 1000 {
		t.Fatalf("hello binary suspiciously small: %d bytes", len(exe))
	}

	signed, err := codesign.Sign(exe, "com.example.hello")
	if err != nil {
		t.Fatalf("codesign: %v", err)
	}
	tree, err := appbundle.Build(appbundle.Spec{
		Name: "hello", Identifier: "com.example.hello", Version: "0.1.0",
		ExecutableBytes: signed, MinSystem: "11.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	root := appbundle.Dir("hello", *tree,
		appbundle.File("README.md", []byte("# hello sample dmg\n")),
		appbundle.Symlink("Applications", "/Applications"),
	)
	img, err := hfs.Build("hello", &root, 16*1024*1024)
	if err != nil {
		t.Fatalf("hfs: %v", err)
	}
	out, err := dmg.Wrap(img, dmg.Options{VolumeName: "hello"})
	if err != nil {
		t.Fatalf("dmg: %v", err)
	}
	dmgPath := filepath.Join(dir, "hello.dmg")
	if err := os.WriteFile(dmgPath, out, 0o644); err != nil {
		t.Fatal(err)
	}

	// independent spec verification, all the way from the dmg bytes
	info, err := verify.VerifyDMG(out)
	if err != nil {
		t.Fatalf("dmg verification: %v", err)
	}
	hfsImage := info.Image[info.HFSPartFirst*512 : (info.HFSPartFirst+info.HFSPartSectors)*512]
	cat, err := verify.VerifyHFS(hfsImage)
	if err != nil {
		t.Fatalf("hfs verification: %v", err)
	}
	if cat.VolumeName != "hello" {
		t.Errorf("volume name %q", cat.VolumeName)
	}
	helloFile := cat.Files["hello"]
	if helloFile == nil {
		t.Fatal("hello executable missing from DMG")
	}
	if !bytes.Equal(helloFile.Data, signed) {
		t.Fatal("executable content in DMG != signed binary")
	}
	if cat.Files["README.md"] == nil || !bytes.Equal(cat.Files["README.md"].Data, []byte("# hello sample dmg\n")) {
		t.Error("extra file missing or wrong content")
	}
	if link := cat.Files["Applications"]; link == nil || string(link.Data) != "/Applications" {
		t.Error("Applications symlink missing")
	}
	// Info.plist inside the bundle
	plistRec := cat.Files["Info.plist"]
	if plistRec == nil {
		t.Fatal("Info.plist missing")
	}
	v, err := verify.ReadXMLPlist(plistRec.Data)
	if err != nil {
		t.Fatalf("Info.plist unparseable: %v", err)
	}
	d := v.(map[string]verify.PValue)
	if d["CFBundleIdentifier"] != "com.example.hello" {
		t.Errorf("CFBundleIdentifier = %v", d["CFBundleIdentifier"])
	}
	if d["CFBundleExecutable"] != "hello" {
		t.Errorf("CFBundleExecutable = %v", d["CFBundleExecutable"])
	}
}

func TestCLIEndToEnd(t *testing.T) {
	dir := t.TempDir()
	exePath := crossCompileHello(t, dir)
	readme := filepath.Join(dir, "README.md")
	if err := os.WriteFile(readme, []byte("cli readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not in PATH")
	}
	outDir := filepath.Join(dir, "dist")
	cmd := exec.Command(goBin, "run", ".",
		"-exe", exePath,
		"-id", "com.example.hello",
		"-name", "hello",
		"-version", "0.2.0",
		"-extra", readme,
		"-appslink",
		"-out", outDir,
	)
	cmd.Dir = filepath.Join(repoRoot(t), "cmd", "wintomac")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wintomac CLI failed: %v\n%s", err, b)
	}
	dmgBytes, err := os.ReadFile(filepath.Join(outDir, "hello.dmg"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := verify.VerifyDMG(dmgBytes)
	if err != nil {
		t.Fatalf("CLI dmg verification: %v", err)
	}
	hfsImage := info.Image[info.HFSPartFirst*512 : (info.HFSPartFirst+info.HFSPartSectors)*512]
	cat, err := verify.VerifyHFS(hfsImage)
	if err != nil {
		t.Fatalf("CLI hfs verification: %v", err)
	}
	if cat.Files["README.md"] == nil {
		t.Error("-extra file not in DMG")
	}
	if cat.Files["Applications"] == nil {
		t.Error("-appslink symlink not in DMG")
	}
}
