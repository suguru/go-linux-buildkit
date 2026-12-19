package builder

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkBuild(b *testing.B) {
	for _, kind := range []string{"StageCopy", "Context", "WarmCache", "RepeatedRun"} {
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
			case "RepeatedRun":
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
			if kind == "WarmCache" {
				run()
			}
			for b.Loop() {
				run()
			}
		})
	}
}
