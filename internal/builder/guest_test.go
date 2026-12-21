package builder

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type cancelOnOutput struct{ cancel context.CancelFunc }

func (w cancelOnOutput) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

func TestCanceledRunDoesNotPublishOrCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	opt := Options{Context: t.TempDir(), Output: filepath.Join(t.TempDir(), "out"), CacheDir: t.TempDir(), Stdout: cancelOnOutput{cancel}}
	write(t, opt.Context, "busybox", busybox(t))
	write(t, opt.Context, "Dockerfile", []byte(`FROM scratch
COPY busybox /bin/sh
RUN echo partial > /partial && echo ready && while :; do :; done`))
	if _, err := Build(ctx, opt); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation after guest output, got %v", err)
	}
	if _, err := os.Stat(opt.Output); !os.IsNotExist(err) {
		t.Fatalf("unexpected output: %v", err)
	}
	entries, err := filepath.Glob(filepath.Join(opt.CacheDir, "runs", "*"))
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestRunCapturesRenamedHardLink(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "busybox", busybox(t))
	out := build(t, opt, `FROM scratch
COPY busybox /bin/sh
COPY busybox /bin/ln
COPY busybox /bin/mv
WORKDIR /links
RUN echo hello >/a && /bin/ln /a /links/old
RUN test /a -ef /links/old
RUN /bin/mv /links/old /new
RUN test ! -e /links/old && test /a -ef /new && echo changed > /new && read value < /a && echo "$value" > /result
RUN test /a -ef /new && read value < /new && test "$value" = changed`)
	_, cfg := verify(t, out)
	if !cfg.History[5].EmptyLayer || !cfg.History[len(cfg.History)-1].EmptyLayer {
		t.Fatalf("read-only RUN emitted changes: %+v", cfg.History)
	}
	file(t, out, "result", "changed\n")
}

func TestRunStopsBackgroundWriterBeforeCapture(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	opt := Options{Context: t.TempDir(), Output: filepath.Join(t.TempDir(), "out")}
	write(t, opt.Context, "busybox", busybox(t))
	write(t, opt.Context, "Dockerfile", []byte(`FROM scratch
COPY busybox /bin/sh
RUN (while :; do echo writing >/work; done) >/dev/null 2>&1 & while [ ! -s /work ]; do :; done
RUN echo done > /work`))
	if _, err := Build(ctx, opt); err != nil {
		t.Fatal(err)
	}
	file(t, opt.Output, "work", "done\n")
}

func TestRunDetectsRewriteWithRestoredTimestamp(t *testing.T) {
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir()}
	write(t, opt.Context, "busybox", busybox(t))
	write(t, opt.Context, "original", []byte("old\n"))
	out := build(t, opt, `FROM scratch
COPY busybox /bin/sh
COPY busybox /bin/touch
COPY original /reference
COPY original /value
RUN echo new > /value && /bin/touch -r /reference /value
RUN read value < /value && echo "$value" > /observed`)
	original := file(t, out, "reference", "old\n")
	changed := file(t, out, "value", "new\n")
	if !original.ModTime.Equal(changed.ModTime) || original.Size != changed.Size {
		t.Fatal(original, changed)
	}
	file(t, out, "observed", "new\n")
}

func TestRunPreservesEmptyHardLinksAcrossLayers(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "busybox", busybox(t))
	out := build(t, opt, `FROM scratch
COPY busybox /bin/sh
COPY busybox /bin/ln
RUN : >/empty && : >/unrelated
RUN /bin/ln /empty /alias && /bin/ln /alias /third
RUN test /empty -ef /alias && test /alias -ef /third && echo filled >/third
RUN read value </empty && test "$value" = filled && test ! -s /unrelated`)
	for _, name := range []string{"empty", "alias", "third"} {
		file(t, out, name, "filled\n")
	}
	file(t, out, "unrelated", "")
}
