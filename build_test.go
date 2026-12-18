package buildkit_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	buildkit "github.com/suguru/go-linux-buildkit"
)

func TestBuildResult(t *testing.T) {
	opts := buildkit.Options{ContextDir: t.TempDir(), OutputDir: filepath.Join(t.TempDir(), "out")}
	for name, data := range map[string]string{"Dockerfile": "FROM scratch\nCOPY input /message\n", "input": "hello"} {
		if err := os.WriteFile(filepath.Join(opts.ContextDir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	result, err := buildkit.Build(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(result.OutputDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index v1.Index
	if err = json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.Manifests) != 1 {
		t.Fatalf("expected one manifest, got %d", len(index.Manifests))
	}
	m := index.Manifests[0]
	if result.OutputDir != opts.OutputDir || result.ManifestDigest != m.Digest || m.Platform == nil || result.Platform != m.Platform.OS+"/"+m.Platform.Architecture {
		t.Fatalf("result %+v does not match published image %+v", result, m)
	}
}

func TestCanceledBuild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := buildkit.Build(ctx, buildkit.Options{ContextDir: t.TempDir(), OutputDir: filepath.Join(t.TempDir(), "out")})
	if !errors.Is(err, context.Canceled) || result != (buildkit.Result{}) {
		t.Fatalf("got %+v, %v", result, err)
	}
}
