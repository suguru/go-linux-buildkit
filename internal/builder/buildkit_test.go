//go:build buildkit

package builder

import (
	"archive/tar"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/suguru/go-linux-buildkit/internal/oci"
)

// TestBuildKitComparison requires a separately configured buildctl daemon.
func TestBuildKitComparison(t *testing.T) {
	for _, fixture := range []string{"compat", "compat-onbuild", "compat-parallel"} {
		t.Run(fixture, func(t *testing.T) {
			dir, err := filepath.Abs(filepath.Join("../../testdata", fixture))
			if err != nil {
				t.Fatal(err)
			}
			compareWithBuildKit(t, dir)
		})
	}
}

// The reference worker must be able to execute Linux arm64 binaries.
func TestBuildKitRunComparison(t *testing.T) {
	compareWithBuildKit(t, runComparisonContext(t))
}

func compareWithBuildKit(t *testing.T, dir string) {
	ctl := func(t *testing.T, args ...string) string {
		out, err := exec.CommandContext(t.Context(), "buildctl", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("buildctl %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Logf("%s; %s; linux/arm64; FROM scratch", ctl(t, "--version"), ctl(t, "debug", "info"))
	local, ref := filepath.Join(t.TempDir(), "image"), filepath.Join(t.TempDir(), "reference")
	if _, err := Build(t.Context(), Options{Context: dir, Output: local, Jobs: 2}); err != nil {
		t.Fatal(err)
	}
	ctl(t, "build", "--frontend", "dockerfile.v0", "--local", "context="+dir, "--local", "dockerfile="+dir, "--opt", "platform=linux/arm64", "--output", "type=oci,tar=false,dest="+ref)
	load := func(dir string) *oci.Layout {
		l, err := oci.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Import(dir); err != nil {
			t.Fatal(err)
		}
		return l
	}
	a, b := load(local), load(ref)
	if !reflect.DeepEqual(a.Image.Config, b.Image.Config) {
		t.Errorf("runtime config differs: %+v vs %+v", a.Image.Config, b.Image.Config)
	}
	// Tar writers may choose different names for the data-bearing
	// entry. Compare the visible hard-link groups by their first path.
	topology := func(l *oci.Layout) map[string]string {
		result := map[string]string{}
		first := map[string]string{}
		for _, name := range slices.Sorted(maps.Keys(l.Paths)) {
			switch kind := l.Paths[name]; kind {
			case tar.TypeReg, tar.TypeLink:
				id := l.FileIdentity(name)
				if _, ok := first[id]; !ok {
					first[id] = name
				}
				result[name] = "file:" + first[id]
			case tar.TypeSymlink:
				result[name] = "symlink:" + l.Links[name].Linkname
			default:
				result[name] = string(kind)
			}
		}
		return result
	}
	if got, want := topology(a), topology(b); !maps.Equal(got, want) {
		t.Errorf("paths or links differ: %v vs %v", got, want)
	}
	type file struct {
		mode     int64
		uid, gid int
		content  string
	}
	read := func(l *oci.Layout, name string) file {
		var f file
		if err := l.ReadFile(name, func(h *tar.Header, r io.Reader) error {
			data, err := io.ReadAll(r)
			f = file{h.Mode, h.Uid, h.Gid, string(data)}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return f
	}
	for name, kind := range b.Paths {
		if kind != tar.TypeReg && kind != tar.TypeLink {
			continue
		}
		if got, want := read(a, name), read(b, name); got != want {
			t.Errorf("%s differs: %+v vs %+v", name, got, want)
		}
	}
}
