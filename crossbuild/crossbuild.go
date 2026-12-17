// Package crossbuild builds darwin CGO binaries on a non-darwin host by
// driving LLVM's clang + ld64.lld against a macOS SDK stub (.tbd) tree.
//
// Why this works: since LLVM 15, ld64.lld can link Mach-O on any host, so a
// Windows machine can produce a real arm64 / x86_64 Mach-O without osxcross,
// without a Mac, and without GitHub's macOS runners.
//
// Three traps, each verified the hard way (2026-12-14, Windows 11 + LLVM 19.1.7
// + MacOSX26.1.sdk, Go 1.26.4 cross-building a fyne.io/systray tray app):
//
//  1. -fuse-ld=lld cannot go into CC: Go compiles cgo with -Werror and rejects
//     unused arguments ("argument unused during compilation"). It cannot go
//     into CGO_LDFLAGS either: Go's cgo directive whitelist rejects
//     "invalid flag in go:cgo_ldflag". It only works through
//     -ldflags=-extldflags=-fuse-ld=lld.
//
//  2. CGO_LDFLAGS must name the frameworks the ObjC code needs (-framework
//     Cocoa -framework Foundation for a status-bar app), otherwise ld64.lld
//     reports "undefined symbol: OBJC_CLASS_$_NSStatusBar".
//
//  3. -B none is mandatory. Go's linker rewrites LC_UUID on darwin by writing
//     <out>~ and then renaming over <out> while still holding <out> open.
//     That is fine on Unix and always fails on Windows with
//     "rename a.out~ a.out: Access is denied". -B none empties the build ID,
//     which skips the rewrite entirely. Cost: the binary carries no LC_UUID
//     (no dSYM symbolication for crash reports), runtime is unaffected.
//
// Also: never pass -s. It enables the dsymutil/strip finishing step, and
// neither tool exists on Windows. -w (drop DWARF) is the right flag.
package crossbuild

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// availabilityShim compensates for the darwin compiler-rt builtins that the
// LLVM Windows distribution does not ship.
//
//go:embed assets/availability_shim.c
var availabilityShim []byte

// DefaultFrameworks are linked when the caller does not specify any. They cover
// status-bar / menu-bar apps (fyne.io/systray, getlantern/systray).
var DefaultFrameworks = []string{"Cocoa", "Foundation"}

// Toolchain locates the pieces needed to emit Mach-O on this host.
type Toolchain struct {
	LLVMBin string // directory holding clang/lld; empty = look on PATH
	SDK     string // path to MacOSX*.sdk
	Min     string // -mmacosx-version-min equivalent, e.g. "11.0"
}

// Clang returns the clang executable path.
func (t Toolchain) Clang() string { return t.tool("clang.exe") }

// LLD returns the ld64.lld executable path.
func (t Toolchain) LLD() string { return t.tool("ld64.lld.exe") }

// Lipo returns the llvm-lipo executable path (used for arch verification).
func (t Toolchain) Lipo() string { return t.tool("llvm-lipo.exe") }

func (t Toolchain) tool(name string) string {
	base := name
	if strings.HasSuffix(name, ".exe") {
		base = strings.TrimSuffix(name, ".exe")
	}
	if t.LLVMBin != "" {
		for _, n := range []string{name, base} {
			if p := filepath.Join(t.LLVMBin, n); fileExists(p) {
				return p
			}
		}
		return filepath.Join(t.LLVMBin, name)
	}
	if p, err := exec.LookPath(base); err == nil {
		return p
	}
	return name
}

// DefaultToolchain resolves a toolchain from WINTOMAC_LLVM_BIN / WINTOMAC_SDK,
// falling back to whatever clang is on PATH. Min defaults to 11.0.
func DefaultToolchain() (Toolchain, error) {
	t := Toolchain{
		LLVMBin: os.Getenv("WINTOMAC_LLVM_BIN"),
		SDK:     os.Getenv("WINTOMAC_SDK"),
		Min:     "11.0",
	}
	if t.LLVMBin == "" {
		if p, err := exec.LookPath("clang"); err == nil {
			t.LLVMBin = filepath.Dir(p)
		}
	}
	if err := t.Validate(); err != nil {
		return t, err
	}
	return t, nil
}

// Validate reports what is missing from the toolchain.
func (t Toolchain) Validate() error {
	var missing []string
	if !fileExists(t.Clang()) {
		missing = append(missing, fmt.Sprintf("clang (%s)", t.Clang()))
	}
	if !fileExists(t.LLD()) {
		missing = append(missing, fmt.Sprintf("ld64.lld (%s)", t.LLD()))
	}
	if t.SDK == "" {
		missing = append(missing, "macOS SDK (set WINTOMAC_SDK or -sdk)")
	} else if !fileExists(filepath.Join(t.SDK, "SDKSettings.json")) {
		missing = append(missing, fmt.Sprintf("macOS SDK at %s (no SDKSettings.json)", t.SDK))
	}
	if len(missing) > 0 {
		return fmt.Errorf("incomplete toolchain: %s", strings.Join(missing, "; "))
	}
	return nil
}

// Triple maps a Go arch to its Mach-O target triple string.
func (t Toolchain) Triple(goarch string) string {
	cpu := map[string]string{
		"arm64":   "arm64",
		"amd64":   "x86_64",
		"386":     "i386",
		"universal": "",
	}[goarch]
	if cpu == "" && goarch != "universal" {
		cpu = goarch
	}
	return fmt.Sprintf("%s-apple-macos%s", cpu, t.Min)
}

// MachOArch is the architecture llvm-lipo reports for goarch.
func MachOArch(goarch string) string {
	if goarch == "amd64" {
		return "x86_64"
	}
	return goarch
}

// Options is one build request.
type Options struct {
	Toolchain
	Repo         string   // module directory (working dir for go build)
	Pkg          string   // package pattern inside Repo, default "."
	Out          string   // output file
	Arch         string   // arm64 | amd64
	Tags         string   // -tags value
	Frameworks   []string // extra/override frameworks
	ExtraLDFlags string   // appended inside -ldflags
	NoShim       bool     // skip the availability shim (pure-Go-free C only)
	Verbose      bool
	Timeout      time.Duration
}

func (o *Options) pkg() string {
	if o.Pkg == "" {
		return "."
	}
	return o.Pkg
}

// LDFlags is the darwin external-link flag set. Exposed so callers can log it.
func (o *Options) LDFlags() string {
	parts := []string{"-w", "-B none", "-extldflags=-fuse-ld=lld"}
	if o.ExtraLDFlags != "" {
		parts = append(parts, o.ExtraLDFlags)
	}
	return strings.Join(parts, " ")
}

// shimObject compiles availability_shim.c for the target arch into the user
// cache directory and returns its path. The object defines
// __isPlatformVersionAtLeast as a weak symbol, so it is safe to appear more
// than once on the link line (Go repeats CGO_LDFLAGS per cgo package).
func (o *Options) shimObject() (string, error) {
	if o.NoShim {
		return "", nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	dir := filepath.Join(cache, "wintomac", "shim")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	obj := filepath.Join(dir, "availability_shim_"+o.Arch+".o")

	cmd := exec.Command(o.Clang(),
		"--target="+o.Triple(o.Arch),
		"-isysroot", o.SDK,
		"-O2", "-c", "-x", "c", "-", "-o", obj)
	cmd.Stdin = strings.NewReader(string(availabilityShim))
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building availability shim: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return obj, nil
}

// Env returns the environment (KEY=VALUE slice) for the go build invocation.
func (o *Options) Env() ([]string, error) {
	if o.Arch == "" {
		o.Arch = "arm64"
	}
	if o.Min == "" {
		o.Min = "11.0"
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}
	fw := o.Frameworks
	if len(fw) == 0 {
		fw = DefaultFrameworks
	}
	flags := make([]string, 0, len(fw)*2+1)
	for _, f := range fw {
		flags = append(flags, "-framework", f)
	}
	if obj, err := o.shimObject(); err != nil {
		return nil, err
	} else if obj != "" {
		flags = append(flags, obj)
	}

	cc := fmt.Sprintf("%s --target=%s -isysroot %s", o.Clang(), o.Triple(o.Arch), o.SDK)
	ld := fmt.Sprintf("-isysroot %s %s", o.SDK, strings.Join(flags, " "))

	env := []string{
		"GOOS=darwin",
		"GOARCH=" + o.Arch,
		"CGO_ENABLED=1",
		"CC=" + cc,
		"CGO_CFLAGS=-isysroot " + o.SDK,
		"CGO_LDFLAGS=" + ld,
	}
	if cxx := o.tool("clang++.exe"); fileExists(cxx) {
		env = append(env, "CXX="+fmt.Sprintf("%s --target=%s -isysroot %s", cxx, o.Triple(o.Arch), o.SDK))
	}
	if o.LLVMBin != "" {
		env = append(env, "PATH="+o.LLVMBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	return env, nil
}

// Build runs go build and then verifies the Mach-O architecture.
func (o *Options) Build() error {
	if o.Out == "" {
		return fmt.Errorf("out path is required")
	}
	env, err := o.Env()
	if err != nil {
		return err
	}
	if o.Timeout == 0 {
		o.Timeout = 30 * time.Minute
	}
	if err := os.MkdirAll(filepath.Dir(absOrSelf(o.Out)), 0o755); err != nil {
		return err
	}

	args := []string{"build"}
	if o.Tags != "" {
		args = append(args, "-tags", o.Tags)
	}
	args = append(args, "-ldflags="+o.LDFlags(), "-o", o.Out, o.pkg())

	cmd := exec.Command("go", args...)
	cmd.Dir = o.Repo
	cmd.Env = append(os.Environ(), env...)
	if o.Verbose {
		fmt.Printf("go %s\n", strings.Join(args, " "))
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go build failed: %v\n%s", err, strings.TrimSpace(string(out)))
	}
	return Verify(o.Out, o.Arch, o.Lipo())
}

// Verify checks that path is a Mach-O of the expected architecture.
func Verify(path, goarch, lipo string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Size() < 1<<20 {
		return fmt.Errorf("%s is only %d bytes, build looks broken", path, st.Size())
	}
	if lipo == "" || !fileExists(lipo) {
		return nil // no lipo: size check only
	}
	out, err := exec.Command(lipo, "-info", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("llvm-lipo -info %s: %v: %s", path, err, strings.TrimSpace(string(out)))
	}
	want := MachOArch(goarch)
	if !strings.Contains(string(out), "architecture: "+want) {
		return fmt.Errorf("%s: expected architecture %s, llvm-lipo says: %s",
			path, want, strings.TrimSpace(string(out)))
	}
	return nil
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func absOrSelf(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}
