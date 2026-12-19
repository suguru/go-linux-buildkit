package guest

import (
	"archive/tar"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"testing"
	"testing/fstest"
)

// Model a command that changes one file and removes one directory in a large image.
func BenchmarkSparseDiff(b *testing.B) {
	before := make(tree, 20002)
	for i := range 20000 {
		before[fmt.Sprintf("usr/lib/file-%05d", i)] = entry{kind: tar.TypeReg, mode: 0644, size: 8}
	}
	after := maps.Clone(before)
	before["old"] = entry{kind: tar.TypeDir}
	before["old/file"] = entry{kind: tar.TypeReg}
	data := []byte("updated")
	after["result"] = entry{kind: tar.TypeReg, mode: 0644, size: int64(len(data)), hash: sha256.Sum256(data)}
	f := fstest.MapFS{"result": &fstest.MapFile{Data: data}}
	b.ReportAllocs()
	for b.Loop() {
		tw := tar.NewWriter(io.Discard)
		if err := diff(b.Context(), tw, f, before, after); err != nil {
			b.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
