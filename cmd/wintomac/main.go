// wintomac builds a macOS .app bundle + .dmg installer entirely on Windows,
// Linux or macOS, with zero macOS tools: ad-hoc code signing, .icns icon
// generation (alpha-preserving PNG embedding), HFS+ volume writing and UDIF
// DMG assembly are all implemented in pure Go.
//
// Typical use (after cross-compiling your Go program):
//
//	GOOS=darwin GOARCH=arm64 go build -o mytool-darwin-arm64 ./cmd/mytool
//	wintomac -exe mytool-darwin-arm64 -id com.example.mytool -icon icon.png -out dist
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/samaidev/wintomac/appbundle"
	"github.com/samaidev/wintomac/codesign"
	"github.com/samaidev/wintomac/dmg"
	"github.com/samaidev/wintomac/hfs"
	"github.com/samaidev/wintomac/icns"
)

func main() {
	var (
		exePath   = flag.String("exe", "", "path to the darwin/amd64 (or arm64) Mach-O executable (required)")
		name      = flag.String("name", "", "app name (default: derived from the -exe file name)")
		ident     = flag.String("id", "", "bundle identifier, e.g. com.example.mytool (required)")
		version   = flag.String("version", "1.0.0", "CFBundleVersion / ShortVersionString")
		pngIcon   = flag.String("icon", "", "path to a master PNG icon (generates .icns with alpha preserved)")
		volName   = flag.String("volume", "", "DMG volume name (default: app name)")
		volMB     = flag.Int64("volsize", 0, "DMG volume size in MB (0 = auto)")
		minSys    = flag.String("minsys", "11.0", "LSMinimumSystemVersion")
		uiElement = flag.Bool("lsuiElement", false, "mark as agent app (menu bar/tray): no Dock icon")
		extra     = flag.String("extra", "", "comma-separated extra files/directories to place at the DMG root (e.g. README.md,LICENSE)")
		appsLink  = flag.Bool("appslink", false, "add an /Applications symlink so users can drag-install")
		appOut    = flag.String("appout", "", "also write a zip of the .app bundle to this path")
		outDir    = flag.String("out", ".", "output directory for the .dmg")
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

	exe, err := os.ReadFile(*exePath)
	must(err)

	// 1. ad-hoc code signature (required: unsigned binaries are SIGKILLed on
	// Apple Silicon). If the input already carries a signature placeholder
	// (Go's darwin/arm64 builds do), it is replaced, so the size delta may
	// be zero or negative.
	signed, err := codesign.Sign(exe, *ident)
	must(err)
	fmt.Printf("[1/6] codesign: %d -> %d bytes (ad-hoc)\n", len(exe), len(signed))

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

	// 3. .app bundle tree
	appTree, err := appbundle.Build(appbundle.Spec{
		Name:            *name,
		Identifier:      *ident,
		Version:         *version,
		ExecutableBytes: signed,
		IconICNS:        icnsBytes,
		MinSystem:       *minSys,
		LSUIElement:     *uiElement,
	})
	must(err)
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
