package guest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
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
	if err := new(guestCapture).diff(t.Context(), tw, f, before, after); err != nil {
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
	if err := f.WriteFile("empty", nil, 0644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alias", "mounted/hidden"} {
		if err := f.Link("empty", name); err != nil {
			t.Fatal(err)
		}
	}
	got, groups, err := new(guestCapture).scan(t.Context(), f, excluded, nil)
	if err != nil {
		t.Fatal(err)
	}
	empty := got["empty"]
	paths := groups[empty.inode]
	if empty.links != 3 || empty.hash != sha256.Sum256(nil) || got["alias"] != empty || len(paths) != 2 || paths[0] != "alias" || paths[1] != "empty" {
		t.Fatalf("empty file group: %v, paths %v", empty, paths)
	}
	for _, name := range []string{"mounted", "mounted/input", "mounted/hidden", "token", "proc", "sys", "dev"} {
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
	other := reg
	other.inode = [2]uint64{1, 3}
	before := tree{"a": reg, "old": reg, "b": other, "c": other}
	after := tree{"a": reg, "new": reg, "b": other, "c": other}
	f := fstest.MapFS{"a": &fstest.MapFile{Data: data}, "new": &fstest.MapFile{Data: data}}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := new(guestCapture).diff(t.Context(), tw, f, before, after); err != nil {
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
	err := new(guestCapture).diff(ctx, tar.NewWriter(&out), fstest.MapFS{}, tree{"gone": {kind: tar.TypeReg}}, tree{})
	if !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Fatalf("wrote %d bytes, got %v", out.Len(), err)
	}
}

func TestDiffRejectsChangedContentDuringCapture(t *testing.T) {
	f := fstest.MapFS{"file": &fstest.MapFile{Data: []byte("new")}}
	after := tree{"file": {kind: tar.TypeReg, size: 3, hash: sha256.Sum256([]byte("old"))}}
	err := new(guestCapture).diff(t.Context(), tar.NewWriter(io.Discard), f, tree{}, after)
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
	if err := new(guestCapture).diff(t.Context(), tw, f, tree{"file": old}, tree{"file": next}); err != nil {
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
	before := tree{
		"old": dir, "old/sub": dir, "old/sub/leaf": dir, "gone": dir,
		"a": link, "b": link, "keep": dir, "keep/drop": dir, "keep/drop/leaf": dir,
		"keep/file": {kind: tar.TypeReg},
	}
	after := tree{"z": dir, "c": dir, "a": link, "b": link, "keep": dir}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := new(guestCapture).diff(t.Context(), tw, fstest.MapFS{}, before, after); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	for _, want := range []string{".wh.gone", "keep/.wh.drop", "keep/.wh.file", ".wh.old", "c", "z"} {
		h, err := tr.Next()
		if err != nil || h.Name != want {
			t.Fatalf("want %q, got %v: %v", want, h, err)
		}
	}
	if h, err := tr.Next(); err != io.EOF {
		t.Fatalf("unexpected entry %v: %v", h, err)
	}
}

type countedFile struct {
	fs.File
	reads     int
	afterRead func()
}

func (f *countedFile) Read(p []byte) (int, error) {
	f.reads++
	n, err := f.File.Read(p)
	if f.afterRead != nil {
		f.afterRead()
	}
	return n, err
}
func (f *countedFile) Open(string) (fs.File, error) { return f, nil }

func TestScanReadsExactlyTheReportedSize(t *testing.T) {
	var hasher guestCapture
	for _, size := range []int{1, captureBufferSize, captureBufferSize + 1, 2 * captureBufferSize, 17} {
		data := bytes.Repeat([]byte{byte(size)}, size)
		files := fstest.MapFS{"input": &fstest.MapFile{Data: data}}
		file, err := files.Open("input")
		if err != nil {
			t.Fatal(err)
		}
		counted := &countedFile{File: file}
		got, err := hasher.hashFile(t.Context(), counted, "input", int64(size))
		if err != nil || got != sha256.Sum256(data) {
			t.Fatalf("size %d: %x, %v", size, got, err)
		}
		if want := (size + captureBufferSize - 1) / captureBufferSize; counted.reads != want {
			t.Fatalf("size %d: got %d reads, want %d", size, counted.reads, want)
		}
	}
}

func TestScanFailsOnTruncatedFileOrCancellation(t *testing.T) {
	var hasher guestCapture
	files := fstest.MapFS{"input": &fstest.MapFile{Data: []byte("abc")}}
	if _, err := hasher.hashFile(t.Context(), files, "input", 4); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short read: %v", err)
	}
	files["input"].Data = make([]byte, captureBufferSize+1)
	file, err := files.Open("input")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	counted := &countedFile{File: file, afterRead: cancel}
	if _, err := hasher.hashFile(ctx, counted, "input", captureBufferSize+1); !errors.Is(err, context.Canceled) || counted.reads != 1 {
		t.Fatalf("reads %d, err %v", counted.reads, err)
	}
}

func TestCapturePreservesMixedFileSizes(t *testing.T) {
	files := fstest.MapFS{
		"a-large": &fstest.MapFile{Data: bytes.Repeat([]byte("abcde"), captureBufferSize/2)},
		"b-small": &fstest.MapFile{Data: []byte("ok")},
		"c-empty": &fstest.MapFile{},
	}
	var capture guestCapture
	after := tree{}
	for name, file := range files {
		size := int64(len(file.Data))
		sum, err := capture.hashFile(t.Context(), files, name, size)
		if err != nil {
			t.Fatal(err)
		}
		after[name] = entry{kind: tar.TypeReg, size: size, hash: sum}
	}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := capture.diff(t.Context(), tw, files, nil, after); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	for _, name := range []string{"a-large", "b-small", "c-empty"} {
		h, err := tr.Next()
		if err != nil || h.Name != name {
			t.Fatalf("want %s, got %v: %v", name, h, err)
		}
		got, err := io.ReadAll(tr)
		if err != nil || !bytes.Equal(got, files[name].Data) {
			t.Fatalf("invalid contents for %s: %v", name, err)
		}
	}
}

func TestDiffEmitsAllAffectedLinkGroupsAndReplacedPaths(t *testing.T) {
	first := entry{kind: tar.TypeReg, links: 3, inode: [2]uint64{1, 1}, hash: sha256.Sum256(nil)}
	second := first
	second.inode[1] = 2
	// The third name of the second group is outside the captured tree.
	// Swap c and e between groups. Every name survives, but path changes
	// type and still needs a whiteout before the replacement symlink.
	before := tree{
		"a": first, "b": first, "e": first, "c": second, "d": second,
		"path": {kind: tar.TypeDir},
	}
	after := tree{
		"a": first, "b": first, "c": first, "d": second, "e": second,
		"path": {kind: tar.TypeSymlink, target: "a"},
	}
	files := fstest.MapFS{"a": &fstest.MapFile{}, "d": &fstest.MapFile{}}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := new(guestCapture).diff(t.Context(), tw, files, before, after); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	for _, want := range []struct {
		name   string
		kind   byte
		target string
	}{
		{".wh.path", tar.TypeReg, ""},
		{"a", tar.TypeReg, ""}, {"b", tar.TypeLink, "a"}, {"c", tar.TypeLink, "a"},
		{"d", tar.TypeReg, ""}, {"e", tar.TypeLink, "d"}, {"path", tar.TypeSymlink, "a"},
	} {
		h, err := tr.Next()
		if err != nil || h.Name != want.name || h.Typeflag != want.kind || h.Linkname != want.target {
			t.Fatalf("want %+v, got %v: %v", want, h, err)
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("unexpected trailing entry: %v", err)
	}
}
