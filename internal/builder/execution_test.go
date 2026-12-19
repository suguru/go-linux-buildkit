package builder

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suguru/go-linux-buildkit/internal/oci"
)

func TestFailedCacheSyncPreservesPreviousContents(t *testing.T) {
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir()}
	write(t, opt.Context, "bb", busybox(t))
	const head = "FROM scratch\nCOPY bb /bin/sh\nCOPY bb /bin/ln\nRUN --mount=type=cache,sharing=locked,uid=123,target=/cache "
	build(t, opt, head+"echo original >/cache/keep")
	opt.Output = filepath.Join(t.TempDir(), "out")
	write(t, opt.Context, "Dockerfile", []byte(head+"/bin/ln -s keep /cache/aaa"))
	if _, err := Build(t.Context(), opt); err == nil {
		t.Fatal("expected unsupported cache entry")
	}
	file(t, build(t, opt, head+"read v </cache/keep && echo $v >/result"), "result", "original\n")
}

func TestRunCacheIgnoresLabelsButRespectsExecutionState(t *testing.T) {
	var log bytes.Buffer
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir(), Stdout: &log}
	write(t, opt.Context, "bb", busybox(t))
	const head = "FROM scratch\nCOPY bb /bin/sh\n"
	for i, label := range []string{"a", "b", "b", "b"} {
		opt.NoCache = i == 3
		recipe := head + "LABEL version=" + label + "\n"
		if i >= 2 {
			recipe += "ENV KEY=new\n"
		}
		out := build(t, opt, recipe+"RUN echo ran")
		_, cfg := verify(t, out)
		if cfg.Config.Labels["version"] != label {
			t.Fatal(cfg.Config)
		}
	}
	if log.String() != "ran\nran\nran\n" {
		t.Fatal(log.String())
	}
}

func TestParallelStagesAndCachedProgress(t *testing.T) {
	var log bytes.Buffer
	var events []Event
	epoch := time.Unix(1234, 0)
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir(), Jobs: 2, SourceDateEpoch: &epoch, Progress: func(e Event) { events = append(events, e) }, Stdout: &log}
	write(t, opt.Context, "bb", busybox(t))
	write(t, opt.Context, "input", []byte("data"))
	stageLogs := map[int]string{}
	opt.StageLog = func(stage int, stream string, p []byte) {
		if stream != "stdout" {
			t.Errorf("unexpected %s: %s", stream, p)
		}
		stageLogs[stage] += string(p)
	}
	const recipe = `FROM scratch AS base
COPY bb /bin/sh
FROM base AS left
COPY input /input
RUN echo left && echo L > /left
FROM base AS right
COPY input /input
RUN echo right && echo R > /right
FROM scratch
COPY --from=left /left /
COPY --from=right /right /`
	var previous string
	for i := 0; i < 3; i++ {
		events = nil
		clear(stageLogs)
		log.Reset()
		opt.NoCache = i == 2
		out := build(t, opt, recipe)
		for name, want := range map[string]string{"left": "L\n", "right": "R\n"} {
			h := file(t, out, name, want)
			if !h.ModTime.Equal(epoch) {
				t.Fatal(h.ModTime)
			}
		}
		index, err := os.ReadFile(filepath.Join(out, "index.json"))
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 && previous != string(index) {
			t.Fatal("manifest changed across builds")
		}
		previous = string(index)
		cached, boots, materialized := 0, 0, 0
		for _, e := range events {
			if e.Op != "RUN" {
				continue
			}
			if e.Cached {
				cached++
			}
			if e.Phase == "boot" {
				boots++
			}
			if e.Phase == "materialize" {
				materialized++
			}
		}
		if i == 1 {
			if cached != 2 || boots != 0 || materialized != 0 || len(stageLogs) != 0 || log.Len() != 0 {
				t.Fatal(events, log.String())
			}
		} else if cached != 0 || boots != 2 || materialized != 2 || stageLogs[1] != "left\n" || stageLogs[2] != "right\n" || log.Len() != 0 {
			t.Fatal(events)
		}
	}
}

func TestSchedulerCancelsSiblingsAndSkipsDependent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	failure := errors.New("failed stage")
	err := schedule(ctx, 2, [][]int{nil, nil, {0, 1}}, []bool{true, true, true}, func(ctx context.Context, i int) error {
		switch i {
		case 0:
			select {
			case <-started:
				return failure
			case <-ctx.Done():
				return ctx.Err()
			}
		case 1:
			close(started)
			<-ctx.Done()
			return ctx.Err()
		default:
			t.Error("dependent ran")
			return nil
		}
	}, func(int) error { return nil })
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
}

func TestOfflineRejectsConflictingOptions(t *testing.T) {
	for _, o := range []Options{{}, {Pull: true, CacheDir: t.TempDir()}, {Network: true, CacheDir: t.TempDir()}, {AllowRemote: true, CacheDir: t.TempDir()}} {
		o.Offline = true
		o.Context = t.TempDir()
		o.Output = filepath.Join(t.TempDir(), "out")
		if _, err := Build(t.Context(), o); err == nil || !strings.Contains(err.Error(), "offline") {
			t.Fatal(err)
		}
	}
}

func TestReproducibleCopyCacheUsesEffectiveTimestamp(t *testing.T) {
	epoch := time.Unix(100, 0)
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir(), SourceDateEpoch: &epoch}
	var hit bool
	opt.Progress = func(e Event) {
		if e.Op == "COPY" {
			hit = e.Cached
		}
	}
	const recipe = "FROM scratch\nCOPY input /output"
	for _, tc := range []struct {
		mtime  int64
		data   string
		epoch  int64
		cached bool
	}{
		{101, "old", 100, false}, {202, "old", 100, true}, {202, "new", 100, false}, {202, "new", 200, false}, {203, "new", 200, true},
	} {
		epoch = time.Unix(tc.epoch, 0)
		write(t, opt.Context, "input", []byte(tc.data))
		mtime := time.Unix(tc.mtime, 0)
		if err := os.Chtimes(filepath.Join(opt.Context, "input"), mtime, mtime); err != nil {
			t.Fatal(err)
		}
		out := build(t, opt, recipe)
		if hit != tc.cached {
			t.Errorf("case %+v: cached %v", tc, hit)
		}
		if h := file(t, out, "output", tc.data); !h.ModTime.Equal(epoch) {
			t.Fatal(h.ModTime)
		}
	}
}

func runComparisonContext(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	recipe, err := os.ReadFile("../../testdata/compat-run/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "Dockerfile", recipe)
	write(t, dir, "busybox", busybox(t))
	return dir
}

func TestReproducibleRunExportsLinksAndDeletions(t *testing.T) {
	epoch := time.Unix(1735689600, 0)
	opt := Options{Context: runComparisonContext(t), Output: filepath.Join(t.TempDir(), "out"), SourceDateEpoch: &epoch}
	if _, err := Build(t.Context(), opt); err != nil {
		t.Fatal(err)
	}
	verify(t, opt.Output)
	l, err := oci.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Import(opt.Output); err != nil {
		t.Fatal(err)
	}
	if len(l.Paths) != 3 || l.Paths["discard"] != 0 || l.Links["current"].Linkname != "message" || l.FileIdentity("message") != l.FileIdentity("second") {
		t.Fatal(l.Paths, l.Links)
	}
	if !l.Links["current"].ModTime.Equal(epoch) {
		t.Fatal(l.Links["current"])
	}
	for _, name := range []string{"message", "second"} {
		if h := file(t, opt.Output, name, "hello\n"); !h.ModTime.Equal(epoch) {
			t.Fatal(h)
		}
	}
}

func TestEpochPreservesBaseAndNormalizesNewEntries(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "input", []byte("data"))
	base := build(t, opt, "FROM scratch\nCOPY input /original")
	previous, _ := verify(t, base)
	epoch := time.Unix(1234, 0)
	opt.SourceDateEpoch = &epoch
	opt.Bases = map[string]string{"base": base}
	out := build(t, opt, "FROM base\nWORKDIR /work\nCOPY input /work/new")
	m, _ := verify(t, out)
	if len(m.Layers) != 3 || m.Layers[0].Digest != previous.Layers[0].Digest {
		t.Fatal(m.Layers)
	}
	if h := file(t, out, "work/new", "data"); !h.ModTime.Equal(epoch) {
		t.Fatal(h)
	}
}

func TestOverlayLinksKeepIdenticalGroupsSeparate(t *testing.T) {
	epoch := time.Unix(1234, 0)
	opt := Options{Context: t.TempDir(), SourceDateEpoch: &epoch}
	write(t, opt.Context, "bb", busybox(t))
	out := build(t, opt, `FROM scratch
COPY bb /bin/sh
COPY bb /bin/ln
RUN echo same >/a && echo same >/b
RUN /bin/ln /a /aa && /bin/ln /a /aaa && /bin/ln /b /bb && /bin/ln /b /bbb
RUN echo changed >/aa && read a </aaa && read b </bbb && echo "$a $b" >/result`)
	file(t, out, "result", "changed same\n")
	for _, name := range []string{"a", "aa", "aaa"} {
		file(t, out, name, "changed\n")
	}
	for _, name := range []string{"b", "bb", "bbb"} {
		file(t, out, name, "same\n")
	}
}
