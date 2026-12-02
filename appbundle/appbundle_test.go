package appbundle

import (
	"bytes"
	"testing"

	"github.com/samaidev/wintomac/internal/verify"
)

func TestBuildStructure(t *testing.T) {
	tree, err := Build(Spec{
		Name:            "MyTool",
		Identifier:      "com.example.mytool",
		Version:         "1.2.3",
		ExecutableBytes: []byte("fake-macho"),
		IconICNS:        []byte("icns-bytes"),
		MinSystem:       "11.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if tree.Name != "MyTool.app" || !tree.IsDir {
		t.Fatalf("root = %v", tree.Name)
	}
	contents := tree.Children[0]
	var infoNode, macos, res *Tree
	for i := range contents.Children {
		n := &contents.Children[i]
		switch n.Name {
		case "Info.plist":
			infoNode = n
		case "MacOS":
			macos = n
		case "Resources":
			res = n
		}
	}
	if infoNode == nil || macos == nil || res == nil {
		t.Fatalf("Contents layout wrong: %v", contents.Children)
	}
	if len(macos.Children) != 1 || macos.Children[0].Name != "MyTool" {
		t.Error("executable missing in MacOS/")
	}
	if !bytes.Equal(macos.Children[0].Data, []byte("fake-macho")) {
		t.Error("executable bytes wrong")
	}
	if len(res.Children) != 1 || res.Children[0].Name != "MyTool.icns" {
		t.Error("icon missing in Resources/")
	}
	// Info.plist content (parsed independently)
	v, err := verify.ReadXMLPlist(infoNode.Data)
	if err != nil {
		t.Fatalf("Info.plist not parseable: %v", err)
	}
	d := v.(map[string]verify.PValue)
	if d["CFBundleExecutable"] != "MyTool" {
		t.Errorf("CFBundleExecutable = %v", d["CFBundleExecutable"])
	}
	if d["CFBundleIdentifier"] != "com.example.mytool" {
		t.Errorf("CFBundleIdentifier = %v", d["CFBundleIdentifier"])
	}
	if d["CFBundleVersion"] != "1.2.3" {
		t.Errorf("CFBundleVersion = %v", d["CFBundleVersion"])
	}
	if d["CFBundleIconFile"] != "MyTool" {
		t.Errorf("CFBundleIconFile = %v", d["CFBundleIconFile"])
	}
	if v, ok := d["LSUIElement"]; ok && v == true {
		t.Error("LSUIElement should be absent by default")
	}
}

func TestBuildLSUIElement(t *testing.T) {
	tree, err := Build(Spec{
		Name: "Tray", Identifier: "com.example.tray", Version: "1.0",
		ExecutableBytes: []byte("x"), LSUIElement: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	info := tree.Children[0].Children[0]
	v, err := verify.ReadXMLPlist(info.Data)
	if err != nil {
		t.Fatal(err)
	}
	if v.(map[string]verify.PValue)["LSUIElement"] != true {
		t.Error("LSUIElement not set")
	}
}

func TestBuildValidation(t *testing.T) {
	for _, s := range []Spec{
		{Name: "", Identifier: "x", Version: "1", ExecutableBytes: []byte("e")},
		{Name: "n", Identifier: "", Version: "1", ExecutableBytes: []byte("e")},
		{Name: "n", Identifier: "x", Version: "", ExecutableBytes: []byte("e")},
		{Name: "n", Identifier: "x", Version: "1", ExecutableBytes: nil},
	} {
		if _, err := Build(s); err == nil {
			t.Errorf("expected error for %+v", s)
		}
	}
}
