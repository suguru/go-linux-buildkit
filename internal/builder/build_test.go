package builder

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/oci"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func write(t testing.TB, dir, name string, b []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), b, 0755); err != nil {
		t.Fatal(err)
	}
}

func build(t *testing.T, opt Options, recipe string) string {
	t.Helper()
	write(t, opt.Context, "Dockerfile", []byte(recipe))
	opt.Output = filepath.Join(t.TempDir(), "image")
	opt.Stderr = os.Stderr
	if _, err := Build(t.Context(), opt); err != nil {
		t.Fatal(err)
	}
	return opt.Output
}

// Borrow the guest's static BusyBox at test time. No registry or host tools.
func busybox(t testing.TB) []byte {
	vm, err := linux.New(linux.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	f, err := vm.FS(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := f.ReadFile("bin/busybox")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOfflineBuild(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "busybox", busybox(t))
	base := build(t, opt, `FROM scratch
COPY busybox /bin/sh
COPY busybox /bin/cat
COPY busybox /bin/rm
ENV PREFIX=guest
`)
	opt.Bases = map[string]string{"base": base}
	write(t, opt.Context, "message", []byte("hello"))
	out := build(t, opt, `FROM base
WORKDIR /app
COPY message /app/message
RUN echo "$PREFIX: $(/bin/cat message)" > /result
RUN ["/bin/rm","/app/message"]
CMD ["/bin/cat","/result"]
`)
	if err := os.Rename(base, base+".unused"); err != nil {
		t.Fatal(err)
	}
	m, c := verify(t, out)
	if len(m.Layers) != 7 || c.Config.WorkingDir != "/app" || !c.History[len(c.History)-1].EmptyLayer {
		t.Fatalf("unexpected config %+v", c)
	}
	img, err := oci.Load(out, oci.Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	vm, err := linux.New(linux.Config{Image: img})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	var buf bytes.Buffer
	cmd := vm.Entrypoint()
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	if err = cmd.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "guest: hello\n" {
		t.Fatalf("got %q", buf.String())
	}
	f, err := vm.FS(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.Stat("app/message"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected deletion, got %v", err)
	}
}

func verify(t *testing.T, dir string) (v1.Manifest, v1.Image) {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	blob := func(d v1.Descriptor) []byte {
		b := read("blobs/sha256/" + d.Digest.Encoded())
		if int64(len(b)) != d.Size || digest.FromBytes(b) != d.Digest {
			t.Fatalf("bad descriptor %v", d)
		}
		return b
	}
	var index v1.Index
	var m v1.Manifest
	var c v1.Image
	if err := json.Unmarshal(read("index.json"), &index); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(blob(index.Manifests[0]), &m); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(blob(m.Config), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.RootFS.DiffIDs) != len(m.Layers) {
		t.Fatal("wrong DiffID count")
	}
	for i, d := range m.Layers {
		if digest.FromBytes(blob(d)) != c.RootFS.DiffIDs[i] {
			t.Fatal("bad uncompressed layer")
		}
	}
	return m, c
}

func TestCopyPreservesMode(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "script", []byte("hello"))
	out := build(t, opt, "FROM scratch\nCOPY script /script\nENV KEY=value\n")
	m, c := verify(t, out)
	if len(m.Layers) != 1 || c.Config.Env[0] != "KEY=value" {
		t.Fatal("unexpected config")
	}
	b, err := os.ReadFile(filepath.Join(out, "blobs/sha256", m.Layers[0].Digest.Encoded()))
	if err != nil {
		t.Fatal(err)
	}
	r := tar.NewReader(bytes.NewReader(b))
	h, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err != nil || string(data) != "hello" || h.Mode != 0755 || h.Name != "script" {
		t.Fatalf("%v %q %v", h, data, err)
	}
}

func TestFailedBuildDoesNotPublish(t *testing.T) {
	opt := Options{Context: t.TempDir(), Output: filepath.Join(t.TempDir(), "out")}
	write(t, opt.Context, "secret", []byte("secret"))
	write(t, opt.Context, ".dockerignore", []byte("secret"))
	write(t, opt.Context, "busybox", busybox(t))
	if err := os.Symlink("secret", filepath.Join(opt.Context, "link")); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"COPY secret /secret", "COPY link /link", "COPY busybox /bin/sh\nRUN exit 7"} {
		write(t, opt.Context, "Dockerfile", []byte("FROM scratch\n"+step))
		if _, err := Build(t.Context(), opt); err == nil || !strings.Contains(err.Error(), "Dockerfile:") {
			t.Fatalf("%s: %v", step, err)
		}
		if _, err := os.Stat(opt.Output); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("published failed build")
		}
	}
}

func TestMultiStageScratchExportsOnlyArtifact(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "busybox", busybox(t))
	write(t, opt.Context, ".dockerignore", []byte("message\n"))
	recipe, err := os.ReadFile("../../testdata/multistage/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	out := build(t, opt, string(recipe))
	m, c := verify(t, out)
	if len(m.Layers) != 1 || len(c.History) != 1 || len(c.Config.Env) != 0 || c.Config.WorkingDir != "" || len(c.Config.Cmd) != 0 {
		t.Fatalf("leaked build stage: %+v", c)
	}
	blobs, err := os.ReadDir(filepath.Join(out, "blobs", "sha256"))
	if err != nil || len(blobs) != 3 {
		t.Fatalf("unexpected blobs %v: %v", blobs, err)
	}
	img, err := oci.Load(out, oci.Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	vm, err := linux.New(linux.Config{Image: img})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	f, err := vm.FS(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, err := f.ReadFile("message")
	if err != nil || string(data) != "hello\n" {
		t.Fatalf("message %q: %v", data, err)
	}
	if _, err := f.Stat("bin/sh"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected shell: %v", err)
	}
}

func TestTargetInheritsAndCopiesFromImmutableStages(t *testing.T) {
	opt := Options{Context: t.TempDir(), Target: "release"}
	write(t, opt.Context, "old", []byte("original"))
	write(t, opt.Context, "new", []byte("replacement"))
	out := build(t, opt, `FROM scratch AS Base
COPY old /file
ENV KEY=value
CMD ["/file"]
FROM base AS edit
COPY new /file
FROM missing AS unused
FROM BASE AS release
COPY --from=1 file /edited
COPY --from=0 /file /original
ENTRYPOINT ["/original"]
FROM missing
`)
	m, c := verify(t, out)
	if len(m.Layers) != 3 || len(c.Config.Cmd) != 0 || len(c.Config.Env) != 1 || c.Config.Env[0] != "KEY=value" || c.Config.Entrypoint[0] != "/original" {
		t.Fatalf("unexpected config %+v", c)
	}
	for i, want := range []string{"original", "replacement", "original"} {
		b, err := os.ReadFile(filepath.Join(out, "blobs/sha256", m.Layers[i].Digest.Encoded()))
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(bytes.NewReader(b))
		h, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(tr)
		if err != nil || string(got) != want || h.Mode != 0755 {
			t.Fatalf("layer %d: %v %q %v", i, h, got, err)
		}
	}
}

func TestStageErrorsDoNotPublish(t *testing.T) {
	opt := Options{Context: t.TempDir(), Output: filepath.Join(t.TempDir(), "out")}
	write(t, opt.Context, "busybox", busybox(t))
	write(t, opt.Context, "Dockerfile", []byte(`FROM scratch AS build
COPY busybox /bin/rm
COPY busybox /artifact
RUN ["/bin/rm","/artifact"]
FROM scratch
COPY --from=build /artifact /file`))
	for target, want := range map[string]string{"": "Dockerfile:6: COPY", "absent": "unknown target"} {
		opt.Target = target
		if _, err := Build(t.Context(), opt); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("target %q: %v", target, err)
		}
		if _, err := os.Stat(opt.Output); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("published failed build")
		}
	}
}
