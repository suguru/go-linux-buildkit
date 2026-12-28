package builder

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/opencontainers/go-digest"
	"github.com/suguru/go-linux-buildkit/internal/dockerfile"
	"github.com/suguru/go-linux-buildkit/internal/guest"
	"github.com/suguru/go-linux-buildkit/internal/oci"
)

// Stage bind inputs in a private directory so ignored files and host
// symlinks can never be reached via the guest mount.
func bind(ctx context.Context, src sourceTree, source, temp string) (string, error) {
	source = strings.TrimPrefix(source, "/")
	if source == "" {
		source = "."
	}
	if !fs.ValidPath(source) {
		return "", fmt.Errorf("invalid bind source %q", source)
	}
	entries, err := src.entries(ctx, []string{source})
	if err != nil {
		return "", err
	}
	if entries[source] != tar.TypeDir {
		return "", fmt.Errorf("expected context directory %q", source)
	}
	dir, err := os.MkdirTemp(temp, "bind-")
	if err != nil {
		return "", err
	}
	writeFile := func(dst string, h *tar.Header, r io.Reader) error {
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fs.FileMode(h.Mode))
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(f, r)
		return err
	}
	files := map[string]string{}
	first := map[string]string{}
	var names []string
	for name, kind := range entries {
		if name == source || source != "." && !strings.HasPrefix(name, source+"/") {
			continue
		}
		dst := filepath.Join(dir, strings.TrimPrefix(name, source+"/"))
		if kind == tar.TypeDir {
			if err := os.MkdirAll(dst, 0755); err != nil {
				return "", err
			}
			continue
		}
		if kind != tar.TypeReg && kind != tar.TypeLink {
			return "", fmt.Errorf("unsupported bind input %q", name)
		}
		if src.stage != nil {
			key := src.identity(name)
			if prev, ok := first[key]; ok {
				files[name] = files[prev]
				continue
			}
			first[key] = name
			names = append(names, name)
			files[name] = dst
			continue
		}
		if err := src.read(ctx, name, kind, func(h *tar.Header, r io.Reader) error { return writeFile(dst, h, r) }); err != nil {
			return "", err
		}
	}
	if len(names) > 0 {
		if err := src.stage.ReadFiles(names, func(h *tar.Header, r io.Reader) error { return writeFile(files[h.Name], h, r) }); err != nil {
			return "", err
		}
		for name, original := range files {
			dst := filepath.Join(dir, strings.TrimPrefix(name, source+"/"))
			if dst != original {
				if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					return "", err
				}
				if err := os.Link(original, dst); err != nil {
					return "", err
				}
			}
		}
	}
	return dir, nil
}

func run(ctx context.Context, opt Options, s dockerfile.Step, env dockerfile.Env, resolver *sources, temp string, layout *oci.Layout, tw oci.LayerWriter) error {
	cfg := guest.Options{Phase: opt.phase, Args: s.Args, Network: opt.Network, AllowPrivateHosts: opt.AllowPrivateHosts}
	if s.Script != "" {
		cfg.Secrets = append(cfg.Secrets, guest.Secret{Path: s.Args[0], Data: []byte(s.Script), Mode: 0555})
	}
	cache := opt.CacheDir
	if cache == "" {
		cache = temp
	}
	targets := []string{}
	// Acquire every locked cache in the same order across concurrent builds.
	type update struct{ host, staged string }
	var updates []update
	var locks []string
	exclusive := map[string]bool{}
	for _, m := range s.Mounts {
		if m.Type == "cache" {
			id := m.CacheID
			if id == "" {
				id = m.Target
			}
			root := cache
			if m.CacheSharing == "private" {
				root = filepath.Join(temp, "private")
			}
			name := filepath.Join(root, "mounts", digest.FromString(id).Encoded()+".lock")
			locks = append(locks, name)
			if m.CacheSharing == "locked" || m.UID != nil || m.GID != nil || m.Mode != nil {
				exclusive[name] = true
			}
		}
	}
	slices.Sort(locks)
	for _, name := range slices.Compact(locks) {
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		lock, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer lock.Close()
		mode := syscall.LOCK_SH
		if exclusive[name] {
			mode = syscall.LOCK_EX
		}
		for {
			err = syscall.Flock(int(lock.Fd()), mode|syscall.LOCK_NB)
			if err == nil {
				break
			}
			if err != syscall.EWOULDBLOCK {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	for i, m := range s.Mounts {
		src := resolver.local
		if m.From != "" {
			idx, ok := s.Depends[m.From]
			if !ok {
				return fmt.Errorf("unresolved mount source %q", m.From)
			}
			var err error
			src, err = resolver.get(ctx, idx, m.From)
			if err != nil {
				return err
			}
		}
		target := m.Target
		id := m.CacheID
		if m.Type == "ssh" {
			if id == "" {
				id = "default"
			}
			if target == "" {
				target = fmt.Sprintf("/run/buildkit/ssh_agent.%d", i)
			}
		}
		if m.Type == "secret" {
			if m.Source != "" {
				id = m.Source
			}
			if id == "" {
				id = path.Base(target)
			}
			if target == "" {
				target = "/run/secrets/" + id
			}
		}
		if !path.IsAbs(target) || path.Clean(target) != target || target == "/" {
			return fmt.Errorf("invalid mount target %q", target)
		}
		for _, other := range targets {
			if strings.HasPrefix(target+"/", other+"/") || strings.HasPrefix(other+"/", target+"/") {
				return fmt.Errorf("overlapping mounts at %s", target)
			}
		}
		targets = append(targets, target)
		var host string
		readOnly := m.ReadOnly
		attr := guest.Setup{Path: target, Kind: string(m.Type), Size: m.SizeLimit}
		if m.UID != nil {
			attr.UID = *m.UID
		}
		if m.GID != nil {
			attr.GID = *m.GID
		}
		if m.Mode != nil {
			attr.Mode = *m.Mode
		}
		switch m.Type {
		case "tmpfs":
			if m.ReadOnly {
				return fmt.Errorf("readonly tmpfs unsupported")
			}
			cfg.Setup = append(cfg.Setup, attr)
			continue
		case "ssh":
			socket, ok := opt.SSH[id]
			if !ok {
				if m.Required {
					return fmt.Errorf("missing SSH agent %q", id)
				}
				continue
			}
			if m.Mode == nil {
				attr.Mode = 0600
			}
			attr.Socket = socket
			cfg.Setup = append(cfg.Setup, attr)
			if _, ok := env["SSH_AUTH_SOCK"]; !ok {
				env["SSH_AUTH_SOCK"] = target
			}
			continue
		case "secret":
			data, ok := opt.Secrets[id]
			if !ok {
				if m.Required {
					return fmt.Errorf("missing required secret %q", id)
				}
				continue
			}
			if m.Env != nil {
				env[*m.Env] = string(data)
				if m.Target == "" {
					continue
				}
			}
			mode := fs.FileMode(0400)
			if m.Mode != nil {
				mode = fs.FileMode(*m.Mode)
			}
			if m.UID != nil || m.GID != nil {
				attr.Mode = uint64(mode)
				cfg.Setup = append(cfg.Setup, attr)
			}
			cfg.Secrets = append(cfg.Secrets, guest.Secret{Path: target, Data: data, Mode: mode})
			continue
		case "cache":
			if id == "" {
				id = target
			}
			mountCache := cache
			if m.CacheSharing == "private" {
				mountCache = filepath.Join(temp, "private")
			}
			host = filepath.Join(mountCache, "mounts", digest.FromString(id).Encoded())
			if err := os.MkdirAll(filepath.Dir(host), 0700); err != nil {
				return err
			}
			if _, err := os.Stat(host); os.IsNotExist(err) && (m.From != "" || m.Source != "") {
				seed, err := bind(ctx, src, m.Source, filepath.Dir(host))
				if err != nil {
					return err
				}
				defer os.RemoveAll(seed)
				if err = os.Rename(seed, host); err != nil && !os.IsExist(err) {
					return err
				}
			}
			if m.Mode == nil {
				attr.Mode = 0755
			}
			if err := os.MkdirAll(host, fs.FileMode(attr.Mode)); err != nil {
				return err
			}
			if m.UID != nil || m.GID != nil || m.Mode != nil {
				if m.ReadOnly {
					return fmt.Errorf("custom cache ownership requires a writable mount")
				}
				attr.Backup = fmt.Sprintf("/.go-linux-cache-%d", i)
				cfg.Setup = append(cfg.Setup, attr)
				target = attr.Backup
				readOnly = true
				staged, err := os.MkdirTemp(filepath.Dir(host), "pending-")
				if err != nil {
					return err
				}
				defer os.RemoveAll(staged)
				share, err := linux.OpenHostDir(staged)
				if err != nil {
					return err
				}
				defer share.Close()
				cfg.Mounts = append(cfg.Mounts, linux.Mount{Path: target + "-next", FS: share})
				updates = append(updates, update{host, staged})
			}
		case "bind":
			var err error
			host, err = bind(ctx, src, m.Source, temp)
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported mount type %q", m.Type)
		}
		share, err := linux.OpenHostDir(host)
		if err != nil {
			return err
		}
		defer share.Close()
		cfg.Mounts = append(cfg.Mounts, linux.Mount{Path: target, FS: share, ReadOnly: readOnly})
	}
	cfg.Env = env.List()
	if len(s.Mounts) == 0 && s.Script == "" {
		cfg.Baseline = layout.FileHash
	}
	if err := guest.Run(ctx, layout.Dir, filepath.Join(temp, fmt.Sprintf("images-%d", s.Stage)), cfg, opt.Stdout, opt.Stderr, tw); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, u := range updates {
		if err := exchangeCache(u.host, u.staged); err != nil {
			return fmt.Errorf("publish cache mount: %w", err)
		}
	}
	return nil
}
