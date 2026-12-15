// wintomac builds a macOS .app bundle + .dmg installer entirely on Windows,
// Linux or macOS, with zero macOS tools: ad-hoc code signing, .icns icon
// generation (alpha-preserving PNG embedding), HFS+ volume writing and UDIF
// DMG assembly are all implemented in pure Go.
//
// Typical use (after cross-compiling your Go program):
//
//	GOOS=darwin GOARCH=arm64 go build -o mytool-darwin-arm64 ./cmd/mytool
//	wintomac -exe mytool-darwin-arm64 -id com.example.mytool -icon icon.png -out dist
//
// Universal build (one bundle for Intel and Apple Silicon):
//
//	GOOS=darwin GOARCH=amd64 go build -o mytool-x86_64 ./cmd/mytool
//	wintomac -exe mytool-x86_64,mytool-darwin-arm64 -id com.example.mytool -out dist
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"strconv"
	"strings"

	"github.com/samaidev/wintomac/appbundle"
	"github.com/samaidev/wintomac/codesign"
	"github.com/samaidev/wintomac/dmg"
	"github.com/samaidev/wintomac/dsstore"
	"github.com/samaidev/wintomac/hfs"
	"github.com/samaidev/wintomac/icns"
	"github.com/samaidev/wintomac/macho"
)

func main() {
	// "wintomac cross" builds the darwin binary first; everything else is the
	// packaging pipeline below.
	if len(os.Args) > 1 && os.Args[1] == "cross" {
		os.Exit(runCross(os.Args[2:]))
	}
	// "wintomac sign" ad-hoc signs a bare Mach-O (and, since this wiring was
	// missing, actually works: #9 added runSign but never dispatched to it).
	if len(os.Args) > 1 && os.Args[1] == "sign" {
		os.Exit(runSign(os.Args[2:]))
	}
	// "wintomac bundle" signs/packages an already assembled .app directory
	// (frozen Python apps, or anything built outside this tool).
	if len(os.Args) > 1 && os.Args[1] == "bundle" {
		os.Exit(runBundle(os.Args[2:]))
	}

	var (
		exePath    = flag.String("exe", "", "darwin Mach-O executable (required); comma-separate two architectures to emit a universal binary")
		name       = flag.String("name", "", "app name (default: derived from the -exe file name)")
		ident      = flag.String("id", "", "bundle identifier, e.g. com.example.mytool (required)")
		version    = flag.String("version", "1.0.0", "CFBundleVersion / ShortVersionString")
		pngIcon    = flag.String("icon", "", "path to a master PNG icon (generates .icns with alpha preserved)")
		volName    = flag.String("volume", "", "DMG volume name (default: app name)")
		volMB      = flag.Int64("volsize", 0, "DMG volume size in MB (0 = auto)")
		minSys     = flag.String("minsys", "11.0", "LSMinimumSystemVersion")
		uiElement  = flag.Bool("lsuiElement", false, "mark as agent app (menu bar/tray): no Dock icon")
		extra      = flag.String("extra", "", "comma-separated extra files/directories to place at the DMG root (e.g. README.md,LICENSE)")
		appsLink   = flag.Bool("appslink", false, "add an /Applications symlink so users can drag-install")
		appOut     = flag.String("appout", "", "also write a zip of the .app bundle to this path")
		outDir     = flag.String("out", ".", "output directory for the .dmg")
		bundleSig  = flag.Bool("bundlesig", true, "sign as a bundle: fill CodeDirectory special slots + write _CodeSignature/CodeResources")
		background = flag.String("background", "", "PNG background picture to copy into the DMG and show behind the icons")
		bgSize     = flag.String("bgsize", "600x450", "DMG window size for -background (WxH)")
		iconPos    = flag.String("iconpos", "", "icon positions for -background: 'App.app:180,180;Applications:420,180'")
	)
	flag.Parse()

	if *exePath == "" {
		fmt.Fprintln(os.Stderr, "wintomac: -exe is required")
		usage()
	}
	if *ident == "" {
		fmt.Fprintln(os.Stderr, "wintomac: -id is required (e.g. com.example.mytool)")
		usage()
	}
	if *name == "" {
		*name = deriveName(*exePath)
	}
	if *volName == "" {
		*volName = *name
	}

	exe, err := loadExecutable(*exePath)
	must(err)

	// 1+3. ad-hoc code signature (required: unsigned binaries are SIGKILLed
	// on Apple Silicon; Go's darwin/arm64 builds carry a placeholder that
	// gets replaced, so the delta may be zero or negative). With -bundlesig
	// the CodeDirectory special slots are filled and the bundle gains
	// _CodeSignature/CodeResources (codesign --verify passes).

	// 2. icon: PNG -> .icns (PNG data embedded as-is, alpha channel intact)
	var icnsBytes []byte
	if *pngIcon != "" {
		png, err := os.ReadFile(*pngIcon)
		must(err)
		icnsBytes, err = icns.BuildFromPNG(png)
		must(err)
		fmt.Printf("[2/6] icns: %d bytes (PNG-embedded, alpha preserved)\n", len(icnsBytes))
	} else {
		fmt.Println("[2/6] icns: none (no -icon given)")
	}

	// .app bundle tree (stage 1/2 done inside for bundle signing)
	spec := appbundle.Spec{
		Name:            *name,
		Identifier:      *ident,
		Version:         *version,
		ExecutableBytes: exe,
		IconICNS:        icnsBytes,
		MinSystem:       *minSys,
		LSUIElement:     *uiElement,
	}
	var appTree *appbundle.Tree
	if *bundleSig {
		appTree, err = appbundle.BuildSigned(spec, func(executable []byte, slots codesign.SpecialSlots) ([]byte, error) {
			signed, err := codesign.SignSlots(executable, *ident, slots)
			if err != nil {
				return nil, err
			}
			fmt.Printf("[1/6] codesign: %d -> %d bytes (ad-hoc bundle signature with CodeResources)\n", len(executable), len(signed))
			return signed, nil
		})
		must(err)
	} else {
		signed, err := codesign.Sign(exe, *ident)
		must(err)
		fmt.Printf("[1/6] codesign: %d -> %d bytes (ad-hoc)\n", len(exe), len(signed))
		spec.ExecutableBytes = signed
		appTree, err = appbundle.Build(spec)
		must(err)
	}
	fmt.Printf("[3/6] app bundle: %s\n", appTree.Name)

	// 4. DMG root contents: the .app plus extras plus optional /Applications link
	rootKids := []appbundle.Tree{*appTree}
	for _, p := range splitList(*extra) {
		k, err := loadExtra(p)
		must(err)
		rootKids = append(rootKids, k)
	}
	if *appsLink {
		rootKids = append(rootKids, appbundle.Symlink("Applications", "/Applications"))
	}
	if *background != "" {
		bg, err := os.ReadFile(*background)
		must(err)
		rootKids = append(rootKids, appbundle.File(filepath.Base(*background), bg))
		// .DS_Store dressing: window position, background alias, icon spots
		w, h, err := parseSize(*bgSize)
		must(err)
		alias := dsstore.Alias(*volName, filepath.Base(*background))
		icvp, err := dsstore.ViewOptions(128, alias, 1.0, 1.0, 1.0)
		must(err)
		entries := []dsstore.Entry{
			dsstore.WindowPosition(100, 100, w, h),
			icvp,
			dsstore.VersionStamp(),
		}
		for _, kv := range splitSemi(*iconPos) {
			nx := strings.Index(kv, ":")
			cx := strings.LastIndex(kv, ",")
			if nx <= 0 || cx <= nx {
				continue
			}
			x, err := strconv.Atoi(kv[nx+1 : cx])
			must(err)
			y, err := strconv.Atoi(kv[cx+1:])
			must(err)
			entries = append(entries, dsstore.Iloc(kv[:nx], uint32(x), uint32(y)))
		}
		ds, err := dsstore.Build(entries)
		must(err)
		rootKids = append(rootKids, appbundle.File(".DS_Store", ds))
		fmt.Printf("[4/7] dsstore: background + %d icon positions (%d bytes)\n", len(entries)-3, len(ds))
	}
	root := appbundle.Dir(*volName, rootKids...)
	fmt.Printf("[4/6] dmg root: %d item(s)\n", len(root.Children))

	// 5. HFS+ volume
	sizeMB := *volMB
	if sizeMB == 0 {
		sizeMB = autoSizeMB(&root)
	}
	img, err := hfs.Build(*volName, &root, sizeMB*1024*1024)
	must(err)
	fmt.Printf("[5/6] HFS+ volume: %d MB (%d bytes)\n", sizeMB, len(img))

	// 6. UDIF DMG
	out, err := dmg.Wrap(img, dmg.Options{VolumeName: *volName})
	must(err)
	must(os.MkdirAll(*outDir, 0o755))
	dmgPath := filepath.Join(*outDir, *name+".dmg")
	must(os.WriteFile(dmgPath, out, 0o644))
	sum := sha256.Sum256(out)
	fmt.Printf("[6/6] dmg: %s (%d bytes)\n      sha256 %s\n",
		dmgPath, len(out), hex.EncodeToString(sum[:]))

	if *appOut != "" {
		z, err := zipTree(appTree)
		must(err)
		must(os.MkdirAll(filepath.Dir(*appOut), 0o755))
		must(os.WriteFile(*appOut, z, 0o644))
		fmt.Printf("app zip: %s (%d bytes)\n", *appOut, len(z))
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `
build a macOS .dmg installer without a Mac:
  wintomac -exe mytool-darwin-arm64 -id com.example.mytool [flags]

flags:`)
	flag.PrintDefaults()
	os.Exit(2)
}

// deriveName guesses the app name from the executable file name: strip the
// directory, the extension and the common "-darwin-*" cross-compile suffix.
func deriveName(exePath string) string {
	base := filepath.Base(exePath)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	for _, suf := range []string{"-darwin-amd64", "-darwin-arm64", "_darwin-amd64", "_darwin-arm64"} {
		if strings.HasSuffix(base, suf) {
			base = strings.TrimSuffix(base, suf)
		}
	}
	return base
}

// parseSize parses "WxH" into pixel ints.
func parseSize(s string) (int, int, error) {
	x := strings.Index(s, "x")
	if x <= 0 {
		return 0, 0, fmt.Errorf("bad size %q (want WxH)", s)
	}
	w, err := strconv.Atoi(s[:x])
	if err != nil {
		return 0, 0, err
	}
	h, err := strconv.Atoi(s[x+1:])
	if err != nil {
		return 0, 0, err
	}
	return w, h, nil
}

// splitSemi splits a semicolon-separated list.
func splitSemi(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ";") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// loadExtra reads a file or directory into a tree node; directories are
// walked recursively (relative names preserved).
func loadExtra(p string) (appbundle.Tree, error) {
	info, err := os.Stat(p)
	if err != nil {
		return appbundle.Tree{}, err
	}
	if !info.IsDir() {
		data, err := os.ReadFile(p)
		if err != nil {
			return appbundle.Tree{}, err
		}
		return appbundle.File(filepath.Base(p), data), nil
	}
	var files []string
	err = filepath.WalkDir(p, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && strings.EqualFold(d.Name(), ".ds_store") {
			return nil
		}
		if !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return appbundle.Tree{}, err
	}
	sort.Strings(files)
	root := appbundle.Dir(filepath.Base(p))
	// group by relative path: intermediate directories are mirrored into
	// child nodes keyed by their slash path
	dirNodes := map[string]*appbundle.Tree{"": &root}
	for _, f := range files {
		rel, err := filepath.Rel(p, f)
		if err != nil {
			return appbundle.Tree{}, err
		}
		rel = filepath.ToSlash(rel)
		parts := strings.Split(rel, "/")
		node := dirNodes[""]
		for i := 0; i < len(parts)-1; i++ {
			key := strings.Join(parts[:i+1], "/")
			if _, ok := dirNodes[key]; !ok {
				child := appbundle.Dir(parts[i])
				node.Children = append(node.Children, child)
				dirNodes[key] = &node.Children[len(node.Children)-1]
			}
			node = dirNodes[key]
		}
		data, err := os.ReadFile(f)
		if err != nil {
			return appbundle.Tree{}, err
		}
		node.Children = append(node.Children, appbundle.File(parts[len(parts)-1], data))
	}
	return root, nil
}

// autoSizeMB computes the needed volume size: 8 MB floor + ~1 MB per 700 KB
// of data (HFS+ catalog/bitmap overhead is far smaller; the rest is slack).
func autoSizeMB(t *appbundle.Tree) int64 {
	var total int64
	walk(t, func(n *appbundle.Tree) {
		total += int64(len(n.Data))
		total += 512 // catalog + node overhead per entry
	})
	mb := total / (700 * 1024)
	if mb < 8 {
		mb = 8
	}
	return mb
}

func walk(t *appbundle.Tree, f func(*appbundle.Tree)) {
	f(t)
	for i := range t.Children {
		walk(&t.Children[i], f)
	}
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "wintomac:", err)
		os.Exit(1)
	}
}

// loadExecutable reads one thin Mach-O, or merges a comma-separated list of
// per-architecture slices into a universal container. Passing
// "tool-darwin-amd64,tool-darwin-arm64" therefore yields a native binary on
// both Intel and Apple Silicon without needing a macOS builder for either.
func loadExecutable(spec string) ([]byte, error) {
	paths := splitList(spec)
	if len(paths) == 0 {
		return nil, fmt.Errorf("no -exe given")
	}
	if len(paths) == 1 {
		return os.ReadFile(paths[0])
	}
	slices := make([]macho.Slice, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		f, err := macho.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		slices = append(slices, macho.Slice{
			Data: data, CpuType: f.CpuType, CpuSubtype: f.CpuSubtype,
		})
		fmt.Printf("[exe] %s: %s (%d bytes)\n", p, f.ArchName(), len(data))
	}
	out, err := macho.BuildFat(slices)
	if err != nil {
		return nil, err
	}
	fmt.Printf("[exe] universal: %d slices, %d bytes\n", len(slices), len(out))
	return out, nil
}
