package builder

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suguru/go-linux-buildkit/internal/oci"
)

func TestAdvancedMounts(t *testing.T) {
	opt := Options{Context: t.TempDir(), Secrets: map[string][]byte{"key": []byte("value")}}
	write(t, opt.Context, "busybox", busybox(t))
	out := build(t, opt, `FROM scratch AS source
COPY <<EOF1 /dir/message
hello
EOF1
FROM scratch
COPY busybox /bin/sh
COPY busybox /bin/stat
RUN --mount=from=source,source=/dir,target=/mnt --mount=type=tmpfs,target=/scratch,size=8m read msg < /mnt/message && echo "$msg" > /scratch/tmp && echo "$msg" > /result
RUN --mount=type=cache,sharing=locked,target=/data,uid=123,gid=456 --mount=type=secret,id=key,uid=123,gid=456 test "$(/bin/stat -c %u /data)" = 123 && test "$(/bin/stat -c %g /run/secrets/key)" = 456 && echo yes >/data/file
RUN --mount=type=cache,target=/data test -s /data/file
`)
	file(t, out, "result", "hello\n")
}

func TestExtendedConfigAndTriggers(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	base := build(t, opt, `# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM scratch
MAINTAINER Alex
HEALTHCHECK --interval=1m --timeout=5s --retries=2 CMD ["/probe"]
ONBUILD ARG TARGETARCH
ONBUILD ENV ARCH=$TARGETARCH
ONBUILD COPY child /child`)
	l, err := oci.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Import(base); err != nil {
		t.Fatal(err)
	}
	if len(l.OnBuild) != 3 || l.Health == nil || l.Health.Retries != 2 || l.Image.Author != "Alex" {
		t.Fatal(l)
	}
	opt.Bases = map[string]string{"parent": base}
	write(t, opt.Context, "child", []byte("ok"))
	out := build(t, opt, "FROM parent AS child\nFROM child\nHEALTHCHECK NONE\n")
	file(t, out, "child", "ok")
	l, err = oci.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Import(out); err != nil {
		t.Fatal(err)
	}
	if len(l.OnBuild) != 0 || l.Health.Test[0] != "NONE" || l.Image.Config.Env[0] != "ARCH=arm64" || len(l.Layers) != 1 {
		t.Fatal(l)
	}
}

func TestCopyFlagsAndLinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src/bin"), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "src/bin/tool", []byte("ok"))
	write(t, dir, "src/bin/skip", []byte("ignored"))
	if err := os.Symlink("tool", filepath.Join(dir, "src/bin/sym")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "src/bin/tool"), filepath.Join(dir, "src/bin/zlink")); err != nil {
		t.Fatal(err)
	}
	opt := Options{Context: t.TempDir(), Contexts: map[string]string{"tools": dir}}
	base := build(t, opt, `FROM scratch
COPY --from=tools --link --parents --exclude=skip --chmod=u+x /src/./bin /opt/`)
	opt.Bases = map[string]string{"external": base}
	out := build(t, opt, "FROM scratch\nCOPY --from=external /opt /result\n")
	l, err := oci.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Import(out); err != nil {
		t.Fatal(err)
	}
	if l.Paths["result/bin/skip"] != 0 || l.Links["result/bin/sym"].Linkname != "tool" || l.Paths["result/bin/zlink"] != tar.TypeLink {
		t.Fatal(l.Paths, l.Links)
	}
	file(t, out, "result/bin/zlink", "ok")
}

func TestInterpreterAndRunFlags(t *testing.T) {
	var output bytes.Buffer
	opt := Options{Context: t.TempDir(), Network: true, Stdout: &output}
	write(t, opt.Context, "busybox", busybox(t))
	build(t, opt, `FROM scratch
COPY busybox /bin/sh
SHELL ["/missing","-c"]
RUN --security=sandbox --device=optional --network=none <<EOF1
#!/bin/sh
echo /sys/class/net/*
EOF1`)
	if strings.Contains(output.String(), "eth0") || !strings.Contains(output.String(), "lo") {
		t.Fatal(output.String())
	}
}

func TestRunHardLinkSurvivesReplacement(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "busybox", busybox(t))
	write(t, opt.Context, "new", []byte("new"))
	out := build(t, opt, `FROM scratch AS source
COPY busybox /bin/sh
COPY busybox /bin/ln
RUN echo old > /a && /bin/ln /a /b
COPY new /a
FROM scratch
COPY --from=source /a /b /
`)
	file(t, out, "a", "new")
	file(t, out, "b", "old\n")
}
