package oci

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEpochWritesOneBlobWithoutMutatingSourceHeader(t *testing.T) {
	l, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	epoch := time.Unix(1234, 0).UTC()
	l.Epoch = &epoch
	old := time.Unix(5678, 123)
	h := tar.Header{Name: "data", Typeflag: tar.TypeReg, Size: 3, Mode: 0644, ModTime: old, ChangeTime: old, AccessTime: old, Format: tar.FormatPAX, PAXRecords: map[string]string{"mtime": "5678", "atime": "5678", "ctime": "5678", "example.note": "keep"}}
	if err := l.Layer("COPY", func(tw LayerWriter) error {
		if err := tw.WriteHeader(&h); err != nil {
			return err
		}
		_, err := io.WriteString(tw, "abc")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if h.ModTime != old || len(h.PAXRecords) != 4 {
		t.Fatalf("modified input: %+v", h)
	}
	blobs, err := os.ReadDir(filepath.Join(l.Dir, "blobs", "sha256"))
	if err != nil || len(blobs) != 1 {
		t.Fatal(blobs, err)
	}
	if err := l.ReadFile("data", func(got *tar.Header, r io.Reader) error {
		if !got.ModTime.Equal(epoch) || !got.AccessTime.IsZero() || !got.ChangeTime.IsZero() || got.PAXRecords["example.note"] != "keep" {
			t.Fatalf("header %+v", got)
		}
		data, err := io.ReadAll(r)
		if string(data) != "abc" {
			t.Fatalf("payload %q", data)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
