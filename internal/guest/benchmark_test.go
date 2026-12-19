package guest

import (
	"archive/tar"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"testing"
	"testing/fstest"

	linux "github.com/goccy/go-linux"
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
		if err := new(guestCapture).diff(b.Context(), tw, f, before, after); err != nil {
			b.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// Measure post-command capture independently of boot, setup and image export.
func BenchmarkGuestScan(b *testing.B) { benchmarkGuestCapture(b, false) }

func BenchmarkGuestDiff(b *testing.B) { benchmarkGuestCapture(b, true) }

func benchmarkGuestCapture(b *testing.B, serialize bool) {
	for _, tc := range []struct {
		name        string
		count, size int
	}{
		{"SmallFiles", 1000, 1024},
		{"LargeFiles", 2, 8 << 20},
	} {
		b.Run(tc.name, func(b *testing.B) {
			vm, err := linux.New(linux.Config{})
			if err != nil {
				b.Fatal(err)
			}
			defer vm.Close()
			f, err := vm.FS(b.Context())
			if err != nil {
				b.Fatal(err)
			}
			defer f.Close()
			// Limit the walk to the fixture and avoid measuring the built-in root.
			entries, err := f.ReadDir(".")
			if err != nil {
				b.Fatal(err)
			}
			excluded := map[string]bool{}
			for _, d := range entries {
				excluded[d.Name()] = true
			}
			if err := f.Mkdir("fixture", 0755); err != nil {
				b.Fatal(err)
			}
			data := make([]byte, tc.size)
			for i := range tc.count {
				if err := f.WriteFile(fmt.Sprintf("fixture/item-%d", i), data, 0644); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.SetBytes(int64(tc.count * tc.size))
			if serialize {
				after, err := new(guestCapture).scan(b.Context(), f, excluded, nil)
				if err != nil {
					b.Fatal(err)
				}
				for b.Loop() {
					tw := tar.NewWriter(io.Discard)
					if err := new(guestCapture).diff(b.Context(), tw, f, nil, after); err != nil {
						b.Fatal(err)
					}
					if err := tw.Close(); err != nil {
						b.Fatal(err)
					}
				}
				return
			}
			for b.Loop() {
				got, err := new(guestCapture).scan(b.Context(), f, excluded, nil)
				if err != nil || len(got) != tc.count+1 {
					b.Fatal(len(got), err)
				}
			}
		})
	}
}

// Both workloads emit at most one header despite the number of paths.
func BenchmarkGuestDiffMetadata(b *testing.B) {
	for _, workload := range []string{"RemovedDirectory", "UnchangedLinks"} {
		b.Run(workload, func(b *testing.B) {
			before := tree{"lib": {kind: tar.TypeDir}}
			for i := range 20000 {
				before[fmt.Sprintf("lib/item-%05d", i)] = entry{
					kind: tar.TypeReg, links: 2, inode: [2]uint64{1, uint64(i/2 + 1)},
				}
			}
			after := tree{}
			if workload == "UnchangedLinks" {
				after = maps.Clone(before)
			}
			b.ReportAllocs()
			for b.Loop() {
				tw := tar.NewWriter(io.Discard)
				if err := new(guestCapture).diff(b.Context(), tw, fstest.MapFS{}, before, after); err != nil {
					b.Fatal(err)
				}
				if err := tw.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
