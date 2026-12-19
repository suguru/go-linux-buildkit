//go:build buildkit

package builder

import (
	"archive/tar"
	"io"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/suguru/go-linux-buildkit/internal/oci"
)

// TestBuildKitComparison requires a separately configured buildctl daemon.
func TestBuildKitComparison(t *testing.T) {
	ctl := func(t *testing.T, args ...string) string {
		out, err := exec.CommandContext(t.Context(), "buildctl", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("buildctl %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Logf("%s; %s; linux/arm64; FROM scratch", ctl(t, "--version"), ctl(t, "debug", "info"))
	for _, fixture := range []string{"compat", "compat-onbuild", "compat-parallel"} {
		t.Run(fixture, func(t *testing.T) {
			dir, err := filepath.Abs(filepath.Join("../../testdata", fixture))
			if err != nil {
				t.Fatal(err)
			}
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
				if err = l.Import(dir); err != nil {
					t.Fatal(err)
				}
				return l
			}
			a, b := load(local), load(ref)
			if !reflect.DeepEqual(a.Image.Config, b.Image.Config) {
				t.Errorf("runtime config differs: %+v vs %+v", a.Image.Config, b.Image.Config)
			}
			if !reflect.DeepEqual(a.Paths, b.Paths) {
				t.Errorf("paths differ: %v vs %v", a.Paths, b.Paths)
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
		})
	}
}
