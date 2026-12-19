package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestGzipImport(t *testing.T) {
	base, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	if err := tw.WriteHeader(&tar.Header{Name: "marker", Size: 5, Uid: 42, Mode: 0644, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := base.store(v1.MediaTypeImageLayerGzip, func(w io.Writer) error {
		gz := gzip.NewWriter(w)
		if _, err := gz.Write(raw.Bytes()); err != nil {
			return err
		}
		return gz.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	base.Layers = []v1.Descriptor{d}
	base.Image.RootFS.DiffIDs = []digest.Digest{digest.FromBytes(raw.Bytes())}
	if _, err = base.Save(); err != nil {
		t.Fatal(err)
	}
	fresh := func() *Layout {
		l, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	image := fresh()
	if err = image.Import(base.Dir); err != nil {
		t.Fatal(err)
	}
	if image.Paths["marker"] != tar.TypeReg || image.Layers[0].Digest != d.Digest {
		t.Fatal("lost original layer")
	}
	var copied bytes.Buffer
	dest := tar.NewWriter(&copied)
	if err := image.ReadFile("marker", func(h *tar.Header, r io.Reader) error {
		h.Name = "artifact"
		if err := dest.WriteHeader(h); err != nil {
			return err
		}
		_, err := io.Copy(dest, r)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := dest.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&copied)
	header, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(tr)
	if err != nil || string(content) != "hello" || header.Name != "artifact" || header.Uid != 42 || header.Mode != 0644 {
		t.Fatalf("copied %v %q: %v", header, content, err)
	}
	base.Image.RootFS.DiffIDs[0] = d.Digest
	if _, err = base.Save(); err != nil {
		t.Fatal(err)
	}
	if err = fresh().Import(base.Dir); err == nil {
		t.Fatal("accepted incorrect DiffID")
	}
	base.Image.RootFS.DiffIDs[0] = digest.FromBytes(raw.Bytes())
	if _, err = base.Save(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(base.Dir, blob(d.Digest)), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = fresh().Import(base.Dir); err == nil {
		t.Fatal("accepted corrupt blob")
	}
}

func TestBatchReadStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l, err := NewWithContext(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Layer("files", func(tw LayerWriter) error {
		for _, name := range []string{"a", "b"} {
			if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err = l.ReadFiles([]string{"b", "a"}, func(h *tar.Header, r io.Reader) error {
		calls++
		cancel()
		return nil
	})
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("read %d files: %v", calls, err)
	}
}
