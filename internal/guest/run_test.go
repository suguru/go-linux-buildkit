package guest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"strings"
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
	f, err := vm.FS(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := scan(t.Context(), f, excluded, nil)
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

// Renaming one of two links leaves the other path's metadata and link count unchanged.
func TestDiffRetainsLinkToUnchangedSibling(t *testing.T) {
	data := []byte("same")
	reg := entry{kind: tar.TypeReg, mode: 0644, size: 4, links: 2, inode: [2]uint64{1, 2}, hash: sha256.Sum256(data)}
	before := tree{"a": reg, "old": reg}
	after := tree{"a": reg, "new": reg}
	f := fstest.MapFS{"a": &fstest.MapFile{Data: data}, "new": &fstest.MapFile{Data: data}}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := diff(t.Context(), tw, f, before, after); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	for _, name := range []string{".wh.old", "a", "new"} {
		h, err := tr.Next()
		if err != nil || h.Name != name {
			t.Fatalf("want %s, got %v: %v", name, h, err)
		}
		if name == "new" && (h.Typeflag != tar.TypeLink || h.Linkname != "a") {
			t.Fatal(h)
		}
	}
}

func TestCanceledDiffDoesNotWriteWhiteouts(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	err := diff(ctx, tar.NewWriter(&out), fstest.MapFS{}, tree{"gone": {kind: tar.TypeReg}}, tree{})
	if !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Fatalf("wrote %d bytes, got %v", out.Len(), err)
	}
}

func TestDiffRejectsChangedContentDuringCapture(t *testing.T) {
	f := fstest.MapFS{"file": &fstest.MapFile{Data: []byte("new")}}
	after := tree{"file": {kind: tar.TypeReg, size: 3, hash: sha256.Sum256([]byte("old"))}}
	err := diff(t.Context(), tar.NewWriter(io.Discard), f, tree{}, after)
	if err == nil || !strings.Contains(err.Error(), "file changed during capture") {
		t.Fatalf("got %v", err)
	}
}

type cancelAfterChunk struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelAfterChunk) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	w.cancel()
	return n, err
}

func TestCaptureStopsBetweenChunks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := fstest.MapFS{"file": &fstest.MapFile{Data: []byte("abcdefgh")}}
	dst := &cancelAfterChunk{cancel: cancel}
	_, err := copyFile(ctx, f, "file", dst, make([]byte, 4))
	if !errors.Is(err, context.Canceled) || dst.String() != "abcd" {
		t.Fatalf("copied %q: %v", dst.String(), err)
	}
}

func TestDiffDetectsSameSizeRewriteWithUnchangedTimestamp(t *testing.T) {
	old := entry{kind: tar.TypeReg, size: 3, hash: sha256.Sum256([]byte("old"))}
	next := old
	next.hash = sha256.Sum256([]byte("new"))
	f := fstest.MapFS{"file": &fstest.MapFile{Data: []byte("new")}}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := diff(t.Context(), tw, f, tree{"file": old}, tree{"file": next}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	h, err := tr.Next()
	if err != nil || h.Name != "file" {
		t.Fatal(h, err)
	}
	got, err := io.ReadAll(tr)
	if err != nil || string(got) != "new" {
		t.Fatal(string(got), err)
	}
}

func TestSparseDiffOrdersOnlyChangedPaths(t *testing.T) {
	dir := entry{kind: tar.TypeDir, mode: 0755}
	link := entry{kind: tar.TypeReg, links: 2, inode: [2]uint64{1, 2}}
	before := tree{"old": dir, "old/sub": dir, "old/sub/leaf": dir, "gone": dir, "a": link, "b": link, "keep": dir}
	after := tree{"z": dir, "c": dir, "a": link, "b": link, "keep": dir}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := diff(t.Context(), tw, fstest.MapFS{}, before, after); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	for _, want := range []string{".wh.gone", ".wh.old", "c", "z"} {
		h, err := tr.Next()
		if err != nil || h.Name != want {
			t.Fatalf("want %q, got %v: %v", want, h, err)
		}
	}
	if h, err := tr.Next(); err != io.EOF {
		t.Fatalf("unexpected entry %v: %v", h, err)
	}
}
