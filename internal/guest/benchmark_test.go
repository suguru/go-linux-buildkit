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
		linked      bool
	}{
		{"SmallFiles", 1000, 1024, false},
		{"HardLinks", 1000, 1024, true},
		{"LargeFiles", 2, 8 << 20, false},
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
				name := fmt.Sprintf("fixture/item-%d", i)
				if tc.linked && i%2 == 1 {
					if err := f.Link(fmt.Sprintf("fixture/item-%d", i-1), name); err != nil {
						b.Fatal(err)
					}
					continue
				}
				if err := f.WriteFile(name, data, 0644); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			bytes := int64(tc.count * tc.size)
			if tc.linked {
				bytes /= 2
			}
			b.SetBytes(bytes)
			if serialize {
				after, _, err := new(guestCapture).scan(b.Context(), f, excluded, nil)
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
				got, groups, err := new(guestCapture).scan(b.Context(), f, excluded, nil)
				if err != nil || len(got) != tc.count+1 {
					b.Fatal(len(got), err)
				}
				if err := resolveOverlayLinks(b.Context(), f, got, groups); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Measure small layer deltas over a large set of hard links.
func BenchmarkGuestDiffMetadata(b *testing.B) {
	for _, workload := range []string{"RemovedDirectory", "UnchangedLinks", "ChangedPair", "RenamedLink"} {
		b.Run(workload, func(b *testing.B) {
			before := tree{"lib": {kind: tar.TypeDir}}
			empty := sha256.Sum256(nil)
			for i := range 20000 {
				before[fmt.Sprintf("lib/item-%05d", i)] = entry{
					kind: tar.TypeReg, hash: empty, links: 2, inode: [2]uint64{1, uint64(i/2 + 1)},
				}
			}
			after := tree{}
			if workload != "RemovedDirectory" {
				after = maps.Clone(before)
			}
			files := fstest.MapFS{"lib/item-00000": &fstest.MapFile{}}
			switch workload {
			case "ChangedPair":
				e := after["lib/item-00000"]
				e.mode = 0644
				after["lib/item-00000"], after["lib/item-00001"] = e, e
			case "RenamedLink":
				after["lib/renamed"] = after["lib/item-00001"]
				delete(after, "lib/item-00001")
			}
			b.ReportAllocs()
			for b.Loop() {
				tw := tar.NewWriter(io.Discard)
				if err := new(guestCapture).diff(b.Context(), tw, files, before, after); err != nil {
					b.Fatal(err)
				}
				if err := tw.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
