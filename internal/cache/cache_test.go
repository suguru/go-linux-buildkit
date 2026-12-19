package cache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPruneRespectsBuildLocksAndPreservesMounts(t *testing.T) {
	root := t.TempDir()
	name := strings.Repeat("a", 64)
	for _, dir := range []string{"mounts", "runs"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{name, "keep"} {
			if err := os.WriteFile(filepath.Join(root, dir, file), []byte("data"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	lock, err := Lock(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(root, true); err == nil {
		t.Fatal("pruned active cache")
	}
	lock.Close()
	usage, err := Inspect(root, true)
	if err != nil || len(usage) != 1 || usage[0].Bytes != 4 {
		t.Fatal(usage, err)
	}
	if _, err := os.Stat(filepath.Join(root, "runs", name)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, path := range []string{"runs/keep", "mounts/" + name} {
		if _, err := os.Stat(filepath.Join(root, path)); err != nil {
			t.Fatal(err)
		}
	}
}
