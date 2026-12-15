package main

import (
	"archive/zip"
	"bytes"
	"github.com/samaidev/wintomac/appbundle"
)

func zipBytes(files []zipEntry) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		name := f.name
		if f.dir {
			name += "/"
		}
		// Preserve the unix mode in the archive's external attributes. Without
		// it a zip built on Windows unpacks 0644 everywhere and the bundle's
		// main executable cannot be started on macOS ("Permission denied").
		mode := f.mode
		if mode == 0 {
			if f.dir {
				mode = 0o040755
			} else {
				mode = 0o100755
			}
		}
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:           name,
			Method:         zip.Deflate,
			CreatorVersion: 3<<8 | 20, // made on unix, zip spec 2.0
			ExternalAttrs:  mode << 16,
		})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// zipEntry is one file to place in the zip archive.
type zipEntry struct {
	name string
	data []byte
	dir  bool
	mode uint32
}

// zipTree writes a zip archive of the whole tree.
func zipTree(t *appbundle.Tree) ([]byte, error) {
	var files []zipEntry
	var walkFn func(prefix string, n *appbundle.Tree)
	walkFn = func(prefix string, n *appbundle.Tree) {
		p := prefix + n.Name
		files = append(files, zipEntry{p, n.Data, n.IsDir, n.UnixMode})
		for i := range n.Children {
			walkFn(p+"/", &n.Children[i])
		}
	}
	walkFn("", t)
	return zipBytes(files)
}
