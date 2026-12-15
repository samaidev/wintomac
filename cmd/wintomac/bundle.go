package main

// "wintomac bundle" -- sign and package an already-assembled .app directory.
//
// The classic pipeline (-exe ...) builds the bundle from a single Mach-O in
// memory. That is enough for Go products, but a frozen Python app carries a
// whole relocatable interpreter plus a site-packages tree (hundreds of files,
// dozens of nested Mach-Os), and those have to be assembled on disk first
// (see _shared/mac_python.py).
//
// This subcommand closes the loop for any "directory -> signed .app + .dmg":
//
//	wintomac bundle -in dist/SamIDE.app -id cc.samai.samide -version 1.5.0 \
//	                -dmg dist/SamIDE-1.5.0.dmg
//
// What it does, in Apple's required order:
//
//  1. every nested Mach-O (python3.13, libpython, *.so, helper executables)
//     gets its own ad-hoc signature -- macOS 15 SIGKILLs unsigned arm64 code;
//  2. Contents/_CodeSignature/CodeResources is computed over everything under
//     Contents/ except the main executable, Info.plist and _CodeSignature
//     (keys relative to Contents/, digests as <data>: that is what
//     SecStaticCode insists on);
//  3. the main executable is signed last with slots 1/2/3 filled;
//  4. the tree is written back to disk and optionally packed into a dmg.
//
// Nothing here needs macOS: signatures are written by the pure-Go codesign
// package, and the dmg by the pure-Go HFS+/UDIF writers.

import (
	"crypto/sha1"
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/samaidev/wintomac/appbundle"
	"github.com/samaidev/wintomac/codesign"
	"github.com/samaidev/wintomac/dmg"
	"github.com/samaidev/wintomac/hfs"
	"github.com/samaidev/wintomac/macho"
	"github.com/samaidev/wintomac/plist"
)

func bundleUsage() {
	fmt.Fprint(os.Stderr, `usage: wintomac bundle -in <App.app> -id <identifier> -version <v> [flags]

Signs and packages an already assembled .app directory: nested Mach-Os are
ad-hoc signed, Contents/_CodeSignature/CodeResources is generated, the main
executable is signed with the bundle slots, and the bundle can be packed into
a dmg. No macOS required.

flags:
`)
	flag.PrintDefaults()
}

func runBundle(args []string) int {
	fs := flag.NewFlagSet("wintomac bundle", flag.ExitOnError)
	var (
		inDir   = fs.String("in", "", "the .app directory to sign (required)")
		ident   = fs.String("id", "", "bundle identifier, e.g. cc.samai.samide (required)")
		version = fs.String("version", "", "CFBundleVersion / ShortVersionString (optional)")
		exeName = fs.String("exe", "", "CFBundleExecutable (default: .app name without suffix)")
		volName = fs.String("volume", "", "DMG volume name (default: app name)")
		dmgOut  = fs.String("dmg", "", "write a .dmg to this path")
		zipOut  = fs.String("zip", "", "write a zip of the signed .app to this path")
		volMB   = fs.Int64("volsize", 0, "DMG volume size in MB (0 = auto)")
		noSign  = fs.Bool("nosign", false, "skip signing entirely (debug only)")
		skipSub = fs.Bool("skipnested", false, "only sign the main executable (debug only)")
		quiet   = fs.Bool("q", false, "less output")
	)
	fs.Usage = bundleUsage
	_ = fs.Parse(args)
	if *inDir == "" || *ident == "" {
		fmt.Fprintln(os.Stderr, "wintomac bundle: -in and -id are required")
		bundleUsage()
		return 2
	}
	info, err := os.Stat(*inDir)
	if err != nil || !info.IsDir() {
		fmt.Fprintf(os.Stderr, "wintomac bundle: %s is not a directory\n", *inDir)
		return 2
	}
	say := func(format string, a ...any) {
		if !*quiet {
			fmt.Printf(format+"\n", a...)
		}
	}

	name := strings.TrimSuffix(filepath.Base(*inDir), ".app")
	if *exeName == "" {
		*exeName = name
	}
	if *volName == "" {
		*volName = name
	}

	root, err := readTree(*inDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wintomac bundle: read tree: %v\n", err)
		return 1
	}
	// Windows has no unix permission bits: FileMode.Perm() reports 0666/0777
	// for every entry, so a bundle read straight off disk would ship a
	// launcher without the execute bit and macOS would refuse to start it
	// ("Permission denied" out of execv). Rebuild the modes from what the
	// files actually are, the way a real .app is laid out.
	normalizeModes(root)

	contents := childNamed(root, "Contents")
	if contents == nil {
		fmt.Fprintln(os.Stderr, "wintomac bundle: no Contents/ in bundle")
		return 1
	}
	mainRel := "MacOS/" + *exeName
	mainNode := findRel(contents, mainRel)
	if mainNode == nil {
		fmt.Fprintf(os.Stderr, "wintomac bundle: missing Contents/%s\n", mainRel)
		return 1
	}
	if !isMachO(mainNode.Data) {
		fmt.Fprintf(os.Stderr, "wintomac bundle: Contents/%s is not a Mach-O\n", mainRel)
		return 1
	}

	// -version is a sanity check only: the Info.plist is written by the
	// caller (mac_python.py), and a bundle that claims another version makes
	// the product's updater offer a pointless reinstall.
	if *version != "" {
		ip := childNamed(contents, "Info.plist")
		if ip == nil || !strings.Contains(string(ip.Data), ">"+*version+"<") {
			fmt.Fprintf(os.Stderr, "wintomac bundle: Contents/Info.plist does not declare version %s\n", *version)
			return 1
		}
	}

	signed := 0
	if !*noSign {
		// 1. nested Mach-Os first: signing them changes their bytes, and
		//    CodeResources has to seal the final content.
		if !*skipSub {
			var errs []string
			walkFiles(contents, "", func(rel string, n *appbundle.Tree) {
				if rel == mainRel || !isMachO(n.Data) {
					return
				}
				out, err := codesign.Sign(n.Data, subIdentifier(*ident, rel))
				if err != nil {
					errs = append(errs, rel+": "+err.Error())
					return
				}
				n.Data = out
				signed++
			})
			if len(errs) > 0 {
				fmt.Fprintf(os.Stderr, "wintomac bundle: %d nested signatures failed, e.g. %s\n",
					len(errs), errs[0])
				return 1
			}
		}
		say("[1/4] signed %d nested Mach-O(s)", signed)

		// 2. CodeResources over the final nested bytes
		cr, err := codeResources(contents, mainRel)
		if err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: CodeResources: %v\n", err)
			return 1
		}
		// 3. main executable, with the bundle slots
		infoBytes := []byte(nil)
		if p := childNamed(contents, "Info.plist"); p != nil {
			infoBytes = p.Data
		}
		signedMain, err := codesign.SignSlots(mainNode.Data, *ident, codesign.SpecialSlots{
			InfoPlist:     infoBytes,
			Requirements:  appbundle.Requirements(),
			CodeResources: cr,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: sign main executable: %v\n", err)
			return 1
		}
		mainNode.Data = signedMain
		say("[2/4] main executable signed (%d -> %d bytes)", len(mainNode.Data), len(signedMain))

		// 4. _CodeSignature (replacing any previous one)
		if old := childNamed(contents, "_CodeSignature"); old != nil {
			var kept []appbundle.Tree
			for _, c := range contents.Children {
				if c.Name != "_CodeSignature" {
					kept = append(kept, c)
				}
			}
			contents.Children = kept
		}
		contents.Children = append(contents.Children,
			appbundle.Dir("_CodeSignature", appbundle.File("CodeResources", cr)))
		say("[3/4] CodeResources: %d bytes sealed", len(cr))
	} else {
		say("[1/4] signing skipped (-nosign)")
	}

	if err := writeTree(root, *inDir); err != nil {
		fmt.Fprintf(os.Stderr, "wintomac bundle: write back: %v\n", err)
		return 1
	}
	say("[4/4] bundle rewritten on disk: %s", *inDir)

	if *zipOut != "" {
		z, err := zipTree(root)
		if err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: zip: %v\n", err)
			return 1
		}
		if err := os.MkdirAll(filepath.Dir(*zipOut), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: %v\n", err)
			return 1
		}
		if err := os.WriteFile(*zipOut, z, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: %v\n", err)
			return 1
		}
		say("zip: %s (%d bytes)", *zipOut, len(z))
	}

	if *dmgOut != "" {
		vol := appbundle.Dir(*volName, *root)
		sizeMB := *volMB
		if sizeMB == 0 {
			sizeMB = autoSizeMB(&vol)
		}
		img, err := hfs.Build(*volName, &vol, sizeMB*1024*1024)
		if err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: hfs: %v\n", err)
			return 1
		}
		out, err := dmg.Wrap(img, dmg.Options{VolumeName: *volName})
		if err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: dmg: %v\n", err)
			return 1
		}
		if err := os.MkdirAll(filepath.Dir(*dmgOut), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: %v\n", err)
			return 1
		}
		if err := os.WriteFile(*dmgOut, out, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "wintomac bundle: %v\n", err)
			return 1
		}
		say("dmg: %s (%d bytes, volume %d MB)", *dmgOut, len(out), sizeMB)
	}
	return 0
}

// subIdentifier derives a unique signing identifier for a nested Mach-O, the
// way codesign does for helper binaries ("cc.samai.samide.Resources.python.
// bin.python3.13").
func subIdentifier(base, rel string) string {
	return base + "." + strings.ReplaceAll(rel, "/", ".")
}

// codeResources builds Contents/_CodeSignature/CodeResources.
//
// Apple's rules, learned the hard way (see the two seal bugs fixed in #10):
//   - keys are relative to Contents/, not to Resources/;
//   - the main executable, Info.plist and _CodeSignature are NOT listed;
//   - files carries SHA-1 as <data>, files2 carries SHA-256 as <data>.
func codeResources(contents *appbundle.Tree, mainRel string) ([]byte, error) {
	type digest struct{ sha1, sha256 []byte }
	files := map[string]digest{}

	walkFiles(contents, "", func(rel string, n *appbundle.Tree) {
		if rel == mainRel || rel == "Info.plist" || strings.HasPrefix(rel, "_CodeSignature/") {
			return
		}
		d1 := sha1.Sum(n.Data)
		d2 := sha256.Sum256(n.Data)
		files[rel] = digest{sha1: d1[:], sha256: d2[:]}
	})

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	flat := plist.Dict{}
	nested := plist.Dict{}
	for _, k := range keys {
		flat[k] = plist.Data(files[k].sha1)
		nested[k] = plist.Dict{"hash2": plist.Data(files[k].sha256)}
	}

	doc := plist.Dict{
		"files":  flat,
		"files2": nested,
		"rules":  crRules(),
		"rules2": crRules2(),
	}
	return plist.MarshalXML(doc)
}

// crRules and crRules2 reproduce the resource rule tables macOS itself
// writes (dumped from a codesign --force --sign - CodeResources on macOS 15).
// The old 10.9-era table fails validation with "resource envelope is
// obsolete (custom omit rules)": the modern table routes by Content-relative
// path (^Resources/, ^Info.plist$) and marks only code dirs nested.
func crRules() plist.Dict {
	return plist.Dict{
		"^Resources/":                             true,
		"^Resources/.*\\.lproj/":                  plist.Dict{"optional": true, "weight": int64(1000)},
		"^Resources/.*\\.lproj/locversion.plist$": plist.Dict{"omit": true, "weight": int64(1100)},
		"^Resources/Base\\.lproj/":                plist.Dict{"weight": int64(1010)},
		"^version.plist$":                         true,
	}
}

func crRules2() plist.Dict {
	return plist.Dict{
		".*\\.dSYM($|/)":      plist.Dict{"weight": int64(11)},
		"^(.*/)?\\.DS_Store$": plist.Dict{"omit": true, "weight": int64(2000)},
		"^(Frameworks|SharedFrameworks|PlugIns|Plug-ins|XPCServices|Helpers|MacOS|Library/(Automator|Spotlight|LoginItems))/": plist.Dict{"nested": true, "weight": int64(10)},
		"^.*":                    true,
		"^Info\\.plist$":         plist.Dict{"omit": true, "weight": int64(20)},
		"^PkgInfo$":              plist.Dict{"omit": true, "weight": int64(20)},
		"^Resources/":            plist.Dict{"weight": int64(20)},
		"^Resources/.*\\.lproj/": plist.Dict{"optional": true, "weight": int64(1000)},
		"^Resources/.*\\.lproj/locversion.plist$": plist.Dict{"omit": true, "weight": int64(1100)},
		"^Resources/Base\\.lproj/":                plist.Dict{"weight": int64(1010)},
		"^[^/]+$":                                 plist.Dict{"nested": true, "weight": int64(10)},
		"^embedded\\.provisionprofile$":           plist.Dict{"weight": int64(20)},
		"^version\\.plist$":                       plist.Dict{"weight": int64(20)},
	}
}

// ---------------------------------------------------------------- tree io

func readTree(dir string) (*appbundle.Tree, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	return readNode(dir, filepath.Base(dir), fi)
}

func readNode(p, name string, fi os.FileInfo) (*appbundle.Tree, error) {
	t := &appbundle.Tree{Name: name, ModTime: fi.ModTime()}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(p)
		if err != nil {
			return nil, err
		}
		t.IsSymlink = true
		t.Data = []byte(target)
		t.UnixMode = 0120777
		return t, nil
	case fi.IsDir():
		t.IsDir = true
		t.UnixMode = 040000 | uint32(fi.Mode().Perm())
		ents, err := os.ReadDir(p)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, n := range names {
			cfi, err := os.Lstat(filepath.Join(p, n))
			if err != nil {
				return nil, err
			}
			child, err := readNode(filepath.Join(p, n), n, cfi)
			if err != nil {
				return nil, err
			}
			t.Children = append(t.Children, *child)
		}
		return t, nil
	default:
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		t.Data = data
		t.UnixMode = 0100000 | uint32(fi.Mode().Perm())
		return t, nil
	}
}

// writeTree materialises the tree back onto disk (signing changes file sizes,
// and tar.gz is produced from the on-disk tree afterwards).
func writeTree(t *appbundle.Tree, dest string) error {
	if t.IsSymlink {
		_ = os.Remove(dest)
		os.MkdirAll(filepath.Dir(dest), 0o755)
		return os.Symlink(string(t.Data), dest)
	}
	if t.IsDir {
		if err := os.MkdirAll(dest, os.FileMode(t.UnixMode)&os.ModePerm); err != nil {
			return err
		}
		for i := range t.Children {
			if err := writeTree(&t.Children[i], filepath.Join(dest, t.Children[i].Name)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dest, t.Data, os.FileMode(t.UnixMode)&os.ModePerm); err != nil {
		return err
	}
	return os.Chmod(dest, os.FileMode(t.UnixMode)&os.ModePerm)
}

func childNamed(t *appbundle.Tree, name string) *appbundle.Tree {
	for i := range t.Children {
		if t.Children[i].Name == name {
			return &t.Children[i]
		}
	}
	return nil
}

func findRel(t *appbundle.Tree, rel string) *appbundle.Tree {
	cur := t
	for _, part := range strings.Split(rel, "/") {
		cur = childNamed(cur, part)
		if cur == nil {
			return nil
		}
	}
	return cur
}

// walkFiles visits every non-directory node under t, with rel relative to t.
func walkFiles(t *appbundle.Tree, prefix string, fn func(rel string, n *appbundle.Tree)) {
	for i := range t.Children {
		c := &t.Children[i]
		rel := path.Join(prefix, c.Name)
		if c.IsDir {
			walkFiles(c, rel, fn)
			continue
		}
		fn(rel, c)
	}
}

// normalizeModes replaces the meaningless 0666/0777 modes Windows reports
// with the layout macOS expects: directories 0755, Mach-O images and shell
// entry points 0755, everything else 0644, symlinks 0777.
func normalizeModes(t *appbundle.Tree) {
	switch {
	case t.IsSymlink:
		t.UnixMode = 0120777
	case t.IsDir:
		t.UnixMode = 040755
	default:
		mode := uint32(0644)
		if isMachO(t.Data) || strings.HasSuffix(t.Name, ".sh") ||
			strings.HasSuffix(t.Name, ".command") {
			mode = 0755
		}
		t.UnixMode = 0100000 | mode
	}
	for i := range t.Children {
		normalizeModes(&t.Children[i])
	}
}

// isMachO reports whether b looks like a thin or universal Mach-O.
// Split (which falls back to Parse) understands the 0xcafebabe fat container;
// Parse alone rejects every universal binary.
func isMachO(b []byte) bool {
	_, err := macho.Split(b)
	return err == nil
}
