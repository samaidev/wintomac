package appbundle

import (
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"sort"

	"github.com/samaidev/wintomac/plist"
)

// CodeResources renders _CodeSignature/CodeResources for the bundle's
// Contents tree, matching Apple's ad-hoc format:
//
//	files  : path -> SHA-1  digest (legacy)
//	files2 : path -> dict with hash2 = SHA-256 digest
//
// Digests cover files under Contents/Resources (plus Info.plist handled
// separately via CodeDirectory slot 1). The rules dict matches Apple's
// default resource seal exactly.
func CodeResources(res *Tree) ([]byte, error) {
	type finfo struct {
		sha1   []byte
		sha256 []byte
	}
	files := map[string]finfo{}
	var walk func(prefix string, n *Tree)
	walk = func(prefix string, n *Tree) {
		p := prefix + n.Name
		if !n.IsDir {
			d1 := sha1.Sum(n.Data)
			d2 := sha256.Sum256(n.Data)
			files[p] = finfo{sha1: d1[:], sha256: d2[:]}
		}
		for i := range n.Children {
			walk(p+"/", &n.Children[i])
		}
	}
	if res != nil {
		// Keys are relative to Contents/, not to Contents/Resources: Apple's
		// seal writes `Resources/App.icns`, and codesign --verify matches that
		// path literally. Emitting a bare basename makes every bundle fail with
		// "a sealed resource is missing or invalid"
		// (file added: Resources/App.icns / file missing: App.icns).
		for i := range res.Children {
			walk("Resources/", &res.Children[i])
		}
	}

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	filesDict := plist.Dict{}
	files2Dict := plist.Dict{}
	for _, k := range keys {
		f := files[k]
		// Apple writes these digests as <data> (NSData). A <string> holding the
		// same base64 parses as CFString, and SecStaticCode then rejects the
		// whole bundle with "the sealed resource directory is invalid" even
		// though the digest bytes are right.
		filesDict[k] = plist.Data(f.sha1)
		files2Dict[k] = plist.Dict{"hash2": plist.Data(f.sha256)}
	}
	if len(keys) == 0 {
		// Apple omits empty dicts' keys entirely
		filesDict = nil
		files2Dict = nil
	}

	doc := plist.Dict{
		"files":  filesDict,
		"files2": files2Dict,
		"rules":  defaultRules(),
		"rules2": defaultRules2(),
	}
	b, err := plist.MarshalXML(doc)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// Requirements returns the empty requirements set blob Apple writes for
// ad-hoc signatures (slot 2): a 12-byte CSMAGIC_REQUIREMENTS set whose
// single entry is the 8-byte empty BlobWrapper.
func Requirements() []byte {
	// An empty requirement set is exactly 12 bytes: magic
	// kSecRequirementType (0xfade0c01), length 12, then the entry count 0.
	// Writing a BlobWrapper header in the payload makes SecStaticCode read a
	// bogus entry count and every code object then fails verification with
	// "invalid signature (code or signature have been modified)".
	return []byte{
		0xFA, 0xDE, 0x0C, 0x01, 0x00, 0x00, 0x00, 0x0C, // requirements set, len 12
		0x00, 0x00, 0x00, 0x00, // entry count = 0
	}
}

var _ = fmt.Sprintf

// defaultRules / defaultRules2 are Apple's stock resource-seal rules,
// transcribed from `_CodeSignature/CodeResources` written by the system
// codesign on macOS 15. Using anything else makes codesign --strict complain
// "resource envelope is obsolete (custom omit rules)".
func defaultRules() plist.Dict {
	return plist.Dict{
		"^Resources/":                            true,
		"^Resources/.*\\.lproj/":                 plist.Dict{"optional": true, "weight": float64(1000)},
		"^Resources/.*\\.lproj/locversion.plist$": plist.Dict{"omit": true, "weight": float64(1100)},
		"^Resources/Base\\.lproj/":               plist.Dict{"weight": float64(1010)},
		"^version.plist$":                        true,
	}
}

func defaultRules2() plist.Dict {
	return plist.Dict{
		".*\\.dSYM($|/)":                                   plist.Dict{"weight": float64(11)},
		"^(.*/)?\\.DS_Store$":                              plist.Dict{"omit": true, "weight": float64(2000)},
		"^(Frameworks|SharedFrameworks|PlugIns|Plug-ins|XPCServices|Helpers|MacOS|Library/(Automator|Spotlight|LoginItems))/": plist.Dict{"nested": true, "weight": float64(10)},
		"^.*":                                                true,
		"^Info\\.plist$":                                    plist.Dict{"omit": true, "weight": float64(20)},
		"^PkgInfo$":                                          plist.Dict{"omit": true, "weight": float64(20)},
		"^Resources/":                                        plist.Dict{"weight": float64(20)},
		"^Resources/.*\\.lproj/":                            plist.Dict{"optional": true, "weight": float64(1000)},
		"^Resources/.*\\.lproj/locversion.plist$":           plist.Dict{"omit": true, "weight": float64(1100)},
		"^Resources/Base\\.lproj/":                          plist.Dict{"weight": float64(1010)},
		"^[^/]+$":                                            plist.Dict{"nested": true, "weight": float64(10)},
		"^embedded\\.provisionprofile$":                     plist.Dict{"weight": float64(20)},
		"^version\\.plist$":                                 plist.Dict{"weight": float64(20)},
	}
}
