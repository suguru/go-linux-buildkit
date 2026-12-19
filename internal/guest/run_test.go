package guest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"io"
	"testing"
	"testing/fstest"

	linux "github.com/goccy/go-linux"
)

func TestDiffReplacesDirectoryAndPreservesLinks(t *testing.T) {
	data := []byte("hello")
	f := fstest.MapFS{"a": &fstest.MapFile{Data: data}, "b": &fstest.MapFile{Data: data}}
	reg := entry{kind: tar.TypeReg, mode: 0640, uid: 123, gid: 456, size: int64(len(data)), links: 2, inode: [2]uint64{1, 2}, hash: sha256.Sum256(data)}
	before := tree{"a": {kind: tar.TypeDir}, "a/old": {kind: tar.TypeReg}, "deleted": {kind: tar.TypeReg}}
	after := tree{"a": reg, "b": reg}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := diff(t.Context(), tw, f, before, after); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	for _, name := range []string{".wh.a", ".wh.deleted", "a", "b"} {
		h, err := tr.Next()
		if err != nil || h.Name != name {
			t.Fatal(name, h, err)
		}
		switch name {
		case "a":
			got, err := io.ReadAll(tr)
			if err != nil || !bytes.Equal(got, data) || h.Mode != 0640 || h.Uid != 123 || h.Gid != 456 {
				t.Fatal(h, got, err)
			}
		case "b":
			if h.Typeflag != tar.TypeLink || h.Linkname != "a" || h.Size != 0 {
				t.Fatal(h)
			}
		default:
			if h.Typeflag != tar.TypeReg || h.Size != 0 {
				t.Fatal(h)
			}
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatal("unexpected trailing entry", err)
	}
}

func TestScanExcludesMountTreesAndSecrets(t *testing.T) {
	vm, err := linux.New(linux.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	excluded := map[string]bool{"mounted": true}
	if err = installSecrets(t.Context(), vm, []Secret{{Path: "/mounted/input", Data: []byte("hidden"), Mode: 0400}, {Path: "/token", Data: []byte("secret"), Mode: 0400}}, excluded); err != nil {
		t.Fatal(err)
	}
	delete(excluded, "mounted/input")
	got, err := scan(t.Context(), vm, excluded)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mounted", "mounted/input", "token", "proc", "sys", "dev"} {
		if _, ok := got[name]; ok {
			t.Errorf("included %s", name)
		}
	}
	if _, ok := got["bin/busybox"]; !ok {
		t.Fatal("missing regular file")
	}
}
