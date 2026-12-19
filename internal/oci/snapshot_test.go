package oci

import (
	"archive/tar"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotFollowsHardLinksAndRecoversCorruption(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		l, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		l.IndexFiles = true
		l.SnapshotDir = dir
		if err = l.Layer("base", func(tw LayerWriter) error {
			for _, name := range []string{"a", "b"} {
				if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: 1}); err != nil {
					return err
				}
				if _, err := tw.Write([]byte(name)); err != nil {
					return err
				}
			}
			return tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeLink, Linkname: "a"})
		}); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"a": "a", "link": "a", "b": "b"} {
			if sum, ok := l.FileHash(name, 1); !ok || sum != sha256.Sum256([]byte(want)) {
				t.Fatal(name, sum)
			}
			if _, ok := l.FileHash(name, 9); ok {
				t.Fatal("size mismatch")
			}
		}
		if i == 1 {
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 {
				t.Fatal(files, err)
			}
			if err := os.WriteFile(filepath.Join(dir, files[0].Name()), make([]byte, 96), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
