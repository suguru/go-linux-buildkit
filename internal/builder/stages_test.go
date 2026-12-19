package builder

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suguru/go-linux-buildkit/internal/oci"
)

func TestNamedContextRejectsBuildDirectories(t *testing.T) {
	assets := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(assets, alias); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"output", "cache"} {
		t.Run(key, func(t *testing.T) {
			opt := Options{Context: t.TempDir(), Contexts: map[string]string{"assets": assets}, Output: filepath.Join(t.TempDir(), "out")}
			write(t, opt.Context, "Dockerfile", []byte("FROM scratch\nCOPY --from=assets / /assets/"))
			bad := filepath.Join(alias, key)
			if key == "output" {
				opt.Output = bad
			} else {
				opt.CacheDir = bad
			}
			if _, err := Build(t.Context(), opt); err == nil || !strings.Contains(err.Error(), "outside context") {
				t.Fatalf("expected context error, got %v", err)
			}
			if _, err := os.Stat(bad); !os.IsNotExist(err) {
				t.Fatalf("unexpected path %s: %v", bad, err)
			}
		})
	}
}

func TestLinkedReplacementDropsOldChildren(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "f", []byte("ok"))
	out := build(t, opt, `FROM scratch AS a
COPY f /d/old
COPY --link f /d
COPY --link f /d/new
FROM scratch
COPY --from=a /d /result`)
	file(t, out, "result/new", "ok")
	l, err := oci.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Import(out); err != nil {
		t.Fatal(err)
	}
	if l.Paths["result/old"] != 0 {
		t.Fatal("replaced directory retained old file")
	}
}

func TestOnBuildUsesConsumerStages(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "f", []byte("ok"))
	const parent = "FROM scratch AS base\nONBUILD COPY --from=producer /file /result\n"
	const child = "FROM scratch AS producer\nCOPY f /file\nFROM scratch AS unused\nCOPY missing /missing\nFROM base\n"
	file(t, build(t, opt, parent+child), "result", "ok")
	opt.Bases = map[string]string{"base": build(t, opt, parent)}
	file(t, build(t, opt, child), "result", "ok")
}

func TestCorruptCacheIsRebuilt(t *testing.T) {
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir()}
	write(t, opt.Context, "f", []byte("ok"))
	const recipe = "FROM scratch\nCOPY f /f"
	build(t, opt, recipe)
	entries, err := filepath.Glob(filepath.Join(opt.CacheDir, "copies", "*"))
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	for _, data := range [][]byte{[]byte("short"), bytes.Repeat([]byte("0"), 2048)} {
		if err = os.WriteFile(entries[0], data, 0600); err != nil {
			t.Fatal(err)
		}
		file(t, build(t, opt, recipe), "f", "ok")
		info, err := os.Stat(entries[0])
		if err != nil || info.Size() <= 2048 {
			t.Fatal(info, err)
		}
	}
}

func TestInheritedCopyFromMultipleFiles(t *testing.T) {
	opt := Options{Context: "../../testdata/compat-onbuild", Output: filepath.Join(t.TempDir(), "out")}
	if _, err := Build(t.Context(), opt); err != nil {
		t.Fatal(err)
	}
	if h := file(t, opt.Output, "message", "hello\n"); h.Mode != 0640 {
		t.Fatal(h)
	}
	if h := file(t, opt.Output, "second", "hello\n"); h.Uid != 123 || h.Gid != 456 {
		t.Fatal(h)
	}
}

func TestOnBuildMountUsesEarlierStage(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "busybox", busybox(t))
	write(t, opt.Context, "f", []byte("ok\n"))
	out := build(t, opt, `FROM scratch AS base
COPY busybox /bin/sh
ONBUILD RUN --mount=from=producer,source=/files,target=/input read value </input/f && echo "$value" >/result
FROM scratch AS producer
COPY f /files/f
FROM base`)
	file(t, out, "result", "ok\n")
}

func TestExternalImagePinnedAcrossSources(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	base := build(t, opt, "FROM scratch\nENV KEY=value")
	opt.Bases = map[string]string{"base": base}
	r := sources{temp: t.TempDir(), opt: opt, images: map[string]*oci.Layout{}, external: map[string]sourceTree{}}
	defer r.close()
	first, err := r.image(t.Context(), "base")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(base, base+".moved"); err != nil {
		t.Fatal(err)
	}
	src, err := r.get(t.Context(), -1, "base")
	if err != nil || src.stage != first {
		t.Fatal("base was resolved twice", err)
	}
}
