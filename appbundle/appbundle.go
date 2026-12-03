// Package appbundle assembles a macOS .app bundle structure in memory:
//
//	MyTool.app/
//	  Contents/
//	    Info.plist
//	    MacOS/<executable>
//	    Resources/<name>.icns
//
// No files are written to disk; the returned Tree feeds directly into the
// hfs package (and can be zipped separately).
package appbundle

import (
	"fmt"
	"time"

	"github.com/samaidev/wintomac/codesign"
	"github.com/samaidev/wintomac/plist"
)

// Spec describes the bundle to assemble.
type Spec struct {
	Name            string // e.g. "MyTool" (also the executable file name)
	Identifier      string // e.g. "com.example.mytool"
	Version         string // e.g. "1.2.3" (CFBundleVersion + ShortVersionString)
	ExecutableBytes []byte // the darwin Mach-O executable (e.g. codesign-signed)
	IconICNS        []byte // optional .icns bytes (see the icns package)
	MinSystem       string // e.g. "11.0" (LSMinimumSystemVersion)
	LSUIElement     bool   // true = agent app (menu bar/tray): no Dock icon
}

// Tree is one node of an in-memory file tree.
type Tree struct {
	Name     string
	IsDir    bool
	Children []Tree
	Data     []byte
	ModTime  time.Time
	// IsSymlink marks a symlink whose Data holds the target path.
	IsSymlink bool
	// UnixMode overrides the on-disk unix mode (full type+perm bits, e.g.
	// 0100644). Zero means the default (040755 dir / 0100755 file / 0120777
	// symlink).
	UnixMode uint32
}

// Symlink returns a symlink node pointing to target.
func Symlink(name, target string) Tree {
	return Tree{Name: name, Data: []byte(target), IsSymlink: true}
}

// File returns a regular-file node.
func File(name string, data []byte) Tree {
	return Tree{Name: name, Data: data}
}

// Dir returns a directory node.
func Dir(name string, children ...Tree) Tree {
	return Tree{Name: name, IsDir: true, Children: children}
}

// Build returns the root .app tree.
func Build(s Spec) (*Tree, error) {
	if s.Name == "" || s.Identifier == "" || s.Version == "" {
		return nil, fmt.Errorf("appbundle: name/identifier/version required")
	}
	if len(s.ExecutableBytes) == 0 {
		return nil, fmt.Errorf("appbundle: executable required")
	}
	if s.MinSystem == "" {
		s.MinSystem = "10.13"
	}
	info := plist.Dict{
		"CFBundleName":                  s.Name,
		"CFBundleDisplayName":           s.Name,
		"CFBundleIdentifier":            s.Identifier,
		"CFBundleVersion":               s.Version,
		"CFBundleShortVersionString":    s.Version,
		"CFBundlePackageType":           "APPL",
		"CFBundleExecutable":            s.Name,
		"CFBundleInfoDictionaryVersion": "6.0",
		"LSMinimumSystemVersion":        s.MinSystem,
		"NSHighResolutionCapable":       true,
	}
	if s.LSUIElement {
		// agent app (menu bar / tray): hidden from Dock and cmd-Tab
		info["LSUIElement"] = true
	}
	if len(s.IconICNS) > 0 {
		info["CFBundleIconFile"] = s.Name
	}
	infoBytes, err := plist.MarshalXML(info)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	macos := Dir("MacOS", File(s.Name, s.ExecutableBytes))
	res := Dir("Resources")
	if len(s.IconICNS) > 0 {
		res.Children = append(res.Children, File(s.Name+".icns", s.IconICNS))
	}
	contents := Dir("Contents",
		File("Info.plist", infoBytes),
		macos, res)
	root := Dir(s.Name+".app", contents)
	root.ModTime = now
	return &root, nil
}

// BuildSigned assembles the bundle AND signs it as a proper bundle: the
// executable gets the ad-hoc signature with the CodeDirectory special
// slots filled (slot 1 = this Info.plist, slot 2 = empty requirements,
// slot 3 = generated CodeResources), and the tree gains
// Contents/_CodeSignature/CodeResources. The executable must be the
// unsigned (or placeholder-signed) darwin Mach-O.
func BuildSigned(s Spec, sign func(executable []byte, slots codesign.SpecialSlots) ([]byte, error)) (*Tree, error) {
	// stage 1: assemble with the raw executable to get Info.plist bytes
	tree, err := Build(s)
	if err != nil {
		return nil, err
	}
	var infoPlist []byte
	var res *Tree
	contents := &tree.Children[0]
	for i := range contents.Children {
		n := &contents.Children[i]
		if n.Name == "Info.plist" {
			infoPlist = n.Data
		}
		if n.Name == "Resources" {
			res = n
		}
	}
	// stage 2: CodeResources over Contents/Resources
	cr, err := CodeResources(res)
	if err != nil {
		return nil, err
	}
	// stage 3: sign the executable with the bundle slots
	signed, err := sign(s.ExecutableBytes, codesign.SpecialSlots{
		InfoPlist:     infoPlist,
		Requirements:  Requirements(),
		CodeResources: cr,
	})
	if err != nil {
		return nil, err
	}
	// stage 4: rebuild the tree with the signed executable + _CodeSignature
	s.ExecutableBytes = signed
	tree, err = Build(s)
	if err != nil {
		return nil, err
	}
	contents = &tree.Children[0]
	for i := range contents.Children {
		n := &contents.Children[i]
		if n.Name == "MacOS" {
			n.Children[0].Data = signed
		}
		if n.Name == "Resources" && res != nil && len(res.Children) > 0 {
			n.Children = res.Children
		}
	}
	// insert _CodeSignature AFTER Resources (Apple's bundle layout order:
	// Info.plist, MacOS, Resources, _CodeSignature)
	contents.Children = append(contents.Children, Dir("_CodeSignature", File("CodeResources", cr)))
	return tree, nil
}
