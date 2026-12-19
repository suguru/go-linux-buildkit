package oci

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/opencontainers/go-digest"
)

// Resolve revalidates mutable references when pulling. Offline builds can
// explicitly opt into a previously verified local reference.
func (l *Layout) Resolve(ctx context.Context, ref, cache string, offline bool) error {
	if offline && cache == "" {
		return fmt.Errorf("offline resolution requires cache directory")
	}
	if cache == "" {
		return l.Pull(ctx, ref)
	}
	root := filepath.Join(cache, "registry")
	if offline {
		return l.loadReference(root, ref)
	}
	return l.pull(ctx, ref, remote.DefaultTransport, root)
}

func referencePath(ref string) (string, error) {
	n, err := name.ParseReference(ref)
	if err != nil {
		return "", err
	}
	return filepath.Join("refs", digest.FromString("linux/arm64:"+n.Name()).Encoded()), nil
}

func (l *Layout) loadReference(dir, ref string) error {
	key, err := referencePath(ref)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := l.importIndex(root, key); err != nil {
		return fmt.Errorf("cached image %s: %w", ref, err)
	}
	return nil
}

// Publish the reference last. Cached blobs are copied into private layouts
// and checked against descriptors before use, never linked to user output.
func (l *Layout) saveReference(dir, ref string, reused map[string]bool) error {
	key, err := referencePath(ref)
	if err != nil {
		return err
	}
	if _, err = l.Save(); err != nil {
		return err
	}
	for _, sub := range []string{"blobs/sha256", "refs"} {
		if err = os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(filepath.Join(l.Dir, "blobs/sha256"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if reused[e.Name()] {
			continue
		}
		n := filepath.Join("blobs/sha256", e.Name())
		if err := l.publishFile(n, filepath.Join(dir, n)); err != nil {
			return err
		}
	}
	return l.publishFile("index.json", filepath.Join(dir, key))
}

func (l *Layout) publishFile(src, dst string) error {
	from, err := os.Open(filepath.Join(l.Dir, src))
	if err != nil {
		return err
	}
	defer from.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), "pending-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(contextWriter{l.ctx, tmp}, from)
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), dst)
}
