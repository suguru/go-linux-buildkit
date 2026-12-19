// Package cache coordinates build readers with explicit result-cache pruning.
package cache

import (
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Lock uses a shared directory lock for builds and an exclusive one for pruning.
func Lock(dir string, prune bool) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if prune {
		mode = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock cache %s: %w", dir, err)
	}
	return f, nil
}

type Usage struct {
	Kind         string
	Files, Bytes int64
}

// Inspect only considers content-addressed result files. Mounts are mutable
// user data, so even an explicit prune leaves them and their locks alone.
func Inspect(dir string, prune bool) ([]Usage, error) {
	lock, err := Lock(dir, prune)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var usage []Usage
	for _, sub := range []string{"copies", "runs", "snapshots", "registry/refs", "registry/blobs/sha256"} {
		// Refuse aliases into another cache category, including mounts.
		for prefix := sub; prefix != "."; prefix = filepath.Dir(prefix) {
			info, err := root.Lstat(prefix)
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("invalid cache directory %s", prefix)
			}
		}
		u := Usage{Kind: sub}
		entries, err := fs.ReadDir(root.FS(), sub)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if len(name) != 64 || !entry.Type().IsRegular() {
				continue
			}
			if _, err := hex.DecodeString(name); err != nil {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			if prune {
				if err := root.Remove(filepath.Join(sub, name)); err != nil {
					return nil, err
				}
			}
			u.Files++
			u.Bytes += info.Size()
		}
		usage = append(usage, u)
	}
	return usage, nil
}
