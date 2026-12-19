package builder

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkBuild(b *testing.B) {
	for _, kind := range []string{"StageCopy", "Context", "WarmCache", "RepeatedRun", "WarmRun", "LargeRun", "Parallel"} {
		b.Run(kind, func(b *testing.B) {
			opt := Options{Context: b.TempDir(), Output: filepath.Join(b.TempDir(), "out")}
			recipe := "FROM scratch\nCOPY f000 /one\nCOPY f001 /two\nCOPY f002 /three\n"
			count := 1000
			switch kind {
			case "StageCopy":
				count = 200
				recipe = "FROM scratch AS src\nCOPY . /src/\nFROM scratch\nCOPY --from=src /src /out/"
			case "WarmCache":
				opt.CacheDir = b.TempDir()
			case "Parallel":
				count = 0
				opt.Jobs = 2
				recipe = "FROM scratch AS base\nCOPY busybox /bin/sh\nFROM base AS a\nRUN echo a >/a\nFROM base AS b\nRUN echo b >/b\nFROM scratch\nCOPY --from=a /a /a\nCOPY --from=b /b /b"
				write(b, opt.Context, "busybox", busybox(b))
			case "LargeRun":
				recipe = "FROM scratch\nCOPY busybox /bin/sh\nCOPY f* /data/\nRUN :"
				write(b, opt.Context, "busybox", busybox(b))
			case "RepeatedRun", "WarmRun":
				if kind == "WarmRun" {
					opt.CacheDir = b.TempDir()
				}
				count = 0
				recipe = "FROM scratch\nCOPY busybox /bin/sh\nRUN echo one >/one\nRUN echo two >/two"
				write(b, opt.Context, "busybox", busybox(b))
			}
			for i := 0; i < count; i++ {
				write(b, opt.Context, fmt.Sprintf("f%03d", i), make([]byte, 1024))
			}
			write(b, opt.Context, "Dockerfile", []byte(recipe))
			run := func() {
				if _, err := Build(b.Context(), opt); err != nil {
					b.Fatal(err)
				}
				if err := os.RemoveAll(opt.Output); err != nil {
					b.Fatal(err)
				}
			}
			if opt.CacheDir != "" {
				run()
			}
			for b.Loop() {
				run()
			}
		})
	}
}

func BenchmarkReproducibleCopy(b *testing.B) {
	epoch := time.Unix(1234, 0)
	opt := Options{Context: b.TempDir(), Output: filepath.Join(b.TempDir(), "out"), SourceDateEpoch: &epoch}
	write(b, opt.Context, "Dockerfile", []byte("FROM scratch\nCOPY data /data\n"))
	const size = 16 << 20
	write(b, opt.Context, "data", make([]byte, size))
	b.SetBytes(size)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Build(b.Context(), opt); err != nil {
			b.Fatal(err)
		}
		if err := os.RemoveAll(opt.Output); err != nil {
			b.Fatal(err)
		}
	}
}
