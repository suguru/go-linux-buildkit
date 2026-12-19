// Package guest executes one RUN in a fresh go-linux machine.
package guest

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	linux "github.com/goccy/go-linux"
	guestnet "github.com/goccy/go-linux/net"
	"github.com/goccy/go-linux/oci"
)

type Secret struct {
	Path string
	Data []byte
	Mode fs.FileMode
}
type Options struct {
	Args, Env []string
	Network   bool
	Mounts    []linux.Mount
	Secrets   []Secret
	Setup     []Setup
}

func Run(ctx context.Context, dir, cache string, opt Options, stdout, stderr io.Writer, tw *tar.Writer) error {
	img, err := oci.Load(dir, oci.Options{CacheDir: cache})
	if err != nil {
		return err
	}
	defer img.Close()
	config := linux.Config{Image: img, Mounts: opt.Mounts}
	if opt.Network {
		config.Network.Allow = []*guestnet.AllowPolicy{guestnet.AllowAll()}
	}
	vm, err := linux.New(config)
	if err != nil {
		return err
	}
	defer vm.Close()
	excluded := map[string]bool{}
	for _, m := range opt.Mounts {
		excluded[strings.TrimPrefix(m.Path, "/")] = true
	}
	if len(opt.Setup) > 0 {
		data, err := helper()
		if err != nil {
			return err
		}
		opt.Secrets = append(opt.Secrets, Secret{Path: helperPath, Data: data, Mode: 0700})
	}
	if len(opt.Secrets) > 0 {
		if err := installSecrets(ctx, vm, opt.Secrets, excluded); err != nil {
			return err
		}
	}
	setupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	for _, setup := range opt.Setup {
		excluded[strings.TrimPrefix(setup.Path, "/")] = true
		if err := setup.start(setupCtx, vm, stderr); err != nil {
			return fmt.Errorf("mount %s at %s: %w", setup.Kind, setup.Path, err)
		}
	}
	before, err := scan(ctx, vm, excluded)
	if err != nil {
		return err
	}
	cmd := vm.Command(opt.Args[0], opt.Args[1:]...)
	cmd.Env = opt.Env
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err = cmd.Run(ctx); err != nil {
		return err
	}
	if err = vm.KillImagePrograms(ctx); err != nil {
		return err
	}
	for _, setup := range opt.Setup {
		if setup.Kind == "cache" {
			if err := setup.command(vm, "sync", stderr).Run(ctx); err != nil {
				return err
			}
		}
	}
	after, err := scan(ctx, vm, excluded)
	if err != nil {
		return err
	}
	f, err := vm.FS(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	return diff(ctx, tw, f, before, after)
}

type entry struct {
	kind     byte
	mode     int64
	uid, gid int
	size     int64
	modified time.Time
	target   string
	hash     [32]byte
	links    uint64
	inode    [2]uint64
}
type tree map[string]entry

// Secrets exist only in this disposable guest. Refuse existing targets
// and symlink parents so their contents cannot enter unrelated files.
func installSecrets(ctx context.Context, vm *linux.Machine, secrets []Secret, excluded map[string]bool) error {
	f, err := vm.FS(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, secret := range secrets {
		name := strings.TrimPrefix(secret.Path, "/")
		dir := ""
		parts := strings.Split(name, "/")
		for _, part := range parts[:len(parts)-1] {
			dir = path.Join(dir, part)
			info, err := f.Lstat(dir)
			if errors.Is(err, fs.ErrNotExist) {
				if err = f.Mkdir(dir, 0755); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else if !info.IsDir() {
				return fmt.Errorf("invalid secret parent %s", dir)
			}
		}
		if _, err := f.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("secret target must be new: %s", name)
		}
		if err := f.WriteFile(name, secret.Data, secret.Mode); err != nil {
			return err
		}
		excluded[name] = true
	}
	return nil
}

func scan(ctx context.Context, vm *linux.Machine, excluded map[string]bool) (tree, error) {
	f, err := vm.FS(ctx)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	result := tree{}
	// Hash each inode once per scan, even if many names point at it.
	hashes := map[[2]uint64][32]byte{}
	buf := make([]byte, 32*1024)
	err = fs.WalkDir(f, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if excluded[name] {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		switch name {
		case ".", "etc/hosts", "etc/hostname", "etc/resolv.conf":
			return nil
		case "dev", "sys", "proc":
			return fs.SkipDir
		}
		info, err := f.Lstat(name)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*linux.FileStat)
		if !ok {
			return fmt.Errorf("missing guest metadata for %s", name)
		}
		e := entry{mode: int64(stat.Mode & 07777), uid: int(stat.Uid), gid: int(stat.Gid), modified: info.ModTime()}
		switch {
		case info.IsDir():
			e.kind = tar.TypeDir
		case info.Mode().IsRegular():
			e.kind = tar.TypeReg
			e.size = info.Size()
			e.links = stat.Nlink
			if e.links > 1 {
				e.inode = [2]uint64{stat.Dev, stat.Ino}
			}
			if sum, ok := hashes[e.inode]; ok && e.links > 1 {
				e.hash = sum
			} else {
				e.hash, err = copyFile(f, name, io.Discard, buf)
				if e.links > 1 {
					hashes[e.inode] = e.hash
				}
			}
		case info.Mode()&fs.ModeSymlink != 0:
			e.kind = tar.TypeSymlink
			e.target, err = f.ReadLink(name)
		default:
			return fmt.Errorf("unsupported guest file type at %s", name)
		}
		result[name] = e
		return err
	})
	return result, err
}
func copyFile(f fs.FS, name string, w io.Writer, buf []byte) ([32]byte, error) {
	var sum [32]byte
	r, err := f.Open(name)
	if err != nil {
		return sum, err
	}
	defer r.Close()
	h := sha256.New()
	_, err = io.CopyBuffer(io.MultiWriter(w, h), r, buf)
	copy(sum[:], h.Sum(nil))
	return sum, err
}

func diff(ctx context.Context, tw *tar.Writer, f fs.FS, before, after tree) error {
	removed := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if removed[path.Dir(name)] {
			removed[name] = true
			continue
		}
		if after[name].kind == before[name].kind {
			continue
		}
		removed[name] = true
		whiteout := path.Join(path.Dir(name), ".wh."+path.Base(name))
		if err := tw.WriteHeader(&tar.Header{Name: whiteout, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
	}
	hardlinks := map[[2]uint64]string{}
	buf := make([]byte, 32*1024)
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e := after[name]
		if before[name] == e {
			continue
		}
		if e.links > 1 {
			if prev, ok := hardlinks[e.inode]; ok {
				e.kind = tar.TypeLink
				e.target = prev
				e.size = 0
			} else {
				hardlinks[e.inode] = name
			}
		}
		if strings.HasPrefix(path.Base(name), ".wh.") {
			return fmt.Errorf("reserved name %s", name)
		}
		header := &tar.Header{Name: name, Typeflag: e.kind, Mode: e.mode, Uid: e.uid, Gid: e.gid, Size: e.size, ModTime: e.modified, Linkname: e.target, Format: tar.FormatPAX}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if e.kind == tar.TypeReg {
			sum, err := copyFile(f, name, tw, buf)
			if err != nil {
				return err
			}
			if sum != e.hash {
				return fmt.Errorf("file changed during capture: %s", name)
			}
		}
	}
	return nil
}
