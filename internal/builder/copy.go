package builder

import (
	"archive/tar"
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/klauspost/compress/zstd"
	"github.com/tonistiigi/dchapes-mode"
	"github.com/ulikunitz/xz"

	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
	"github.com/suguru/go-linux-buildkit/internal/dockerfile"
	"github.com/suguru/go-linux-buildkit/internal/oci"
)

type contextIndex struct {
	sync.Mutex
	entries map[string]byte
}
type sourceTree struct {
	root   *os.Root
	ignore *patternmatcher.PatternMatcher
	stage  *oci.Layout
	index  *contextIndex
}

func (src sourceTree) entries(ctx context.Context, patterns []string) (map[string]byte, error) {
	if src.index != nil {
		src.index.Lock()
		defer src.index.Unlock()
	}
	entries := map[string]byte{".": tar.TypeDir}
	if src.stage != nil {
		maps.Copy(entries, src.stage.Paths)
		return entries, nil
	}
	if len(patterns) == 0 {
		return entries, nil
	}
	// Literal files need no directory walk. Fall back for links and
	// directories so traversal and ignore semantics stay identical.
	if len(src.ignore.Patterns()) == 0 && len(patterns) == 1 && patterns[0] != "." && !strings.ContainsAny(patterns[0], "*?[{\\") {
		name := patterns[0]
		direct := true
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			info, err := src.root.Lstat(parent)
			if err != nil || !info.IsDir() {
				direct = false
				break
			}
		}
		if direct {
			if info, err := src.root.Lstat(name); err == nil && info.Mode().IsRegular() {
				skip, err := src.ignore.MatchesOrParentMatches(name)
				if !skip {
					entries[name] = tar.TypeReg
				}
				return entries, err
			}
		}
	}
	// Reuse the directory listing within this build. Exclusions are
	// instruction-specific, so only hand out mutable copies.
	if src.index != nil && src.index.entries != nil {
		return maps.Clone(src.index.entries), nil
	}
	err := fs.WalkDir(src.root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if name == "." {
			return nil
		}
		skip, err := src.ignore.MatchesOrParentMatches(name)
		if err != nil || skip {
			return err
		}
		switch {
		case d.IsDir():
			entries[name] = tar.TypeDir
		case d.Type().IsRegular():
			entries[name] = tar.TypeReg
		case d.Type()&fs.ModeSymlink != 0:
			entries[name] = tar.TypeSymlink
		default:
			entries[name] = tar.TypeFifo
		}
		return nil
	})
	if err == nil && src.index != nil {
		src.index.entries = maps.Clone(entries)
	}
	return entries, err
}

func (src sourceTree) read(ctx context.Context, name string, kind byte, fn func(*tar.Header, io.Reader) error) error {
	if kind == tar.TypeSymlink {
		if src.stage != nil {
			h := src.stage.Links[name]
			return fn(&h, nil)
		}
		target, err := src.root.Readlink(name)
		if err != nil {
			return err
		}
		return fn(&tar.Header{Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: target}, nil)
	}
	if kind != tar.TypeDir && kind != tar.TypeReg && kind != tar.TypeLink {
		return fmt.Errorf("unsupported link or special file %q", name)
	}
	if src.stage != nil {
		if kind == tar.TypeReg || kind == tar.TypeLink {
			return src.stage.ReadFile(name, fn)
		}
		h, ok := src.stage.Directories[name]
		if !ok {
			h = tar.Header{Typeflag: tar.TypeDir, Mode: 0755}
		}
		return fn(&h, nil)
	}
	info, err := src.root.Lstat(name)
	if err != nil {
		return err
	}
	h := &tar.Header{Typeflag: kind, Mode: int64(info.Mode().Perm()), ModTime: info.ModTime()}
	if info.IsDir() {
		return fn(h, nil)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", name)
	}
	f, err := src.root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	h.Size = info.Size()
	return fn(h, cancelReader{ctx, f})
}

func absolute(wd, p string) string {
	if path.IsAbs(p) {
		return path.Clean(p)
	}
	return path.Join("/", wd, p)
}

type copier struct {
	tw        oci.LayerWriter
	paths     map[string]byte
	written   map[string]bool
	mode      int64
	symbolic  *mode.Set
	hardlinks map[string]string
	pending   map[string]string
	aliases   []tar.Header
	uid, gid  int
}

func (c *copier) put(dst string, h *tar.Header, r io.Reader) error {
	if dst == "." || dst == "" {
		if h.Typeflag == tar.TypeDir {
			return nil
		}
		return fmt.Errorf("expected file destination")
	}
	if !fs.ValidPath(dst) || strings.HasPrefix(path.Base(dst), ".wh.") {
		return fmt.Errorf("invalid image path %q", dst)
	}
	parent := path.Dir(dst)
	if parent != "." {
		if c.paths[parent] == 0 {
			// Synthetic parents need search permission even for --chmod=0644.
			parents := *c
			parents.mode = -1
			parents.symbolic = nil
			if err := parents.put(parent, &tar.Header{Typeflag: tar.TypeDir, Mode: 0755}, nil); err != nil {
				return err
			}
		} else if c.paths[parent] != tar.TypeDir {
			return fmt.Errorf("not a directory: %s", parent)
		}
	}
	for p := parent; p != "."; p = path.Dir(p) {
		if c.paths[p] != tar.TypeDir || strings.HasPrefix(path.Base(p), ".wh.") {
			return fmt.Errorf("invalid parent %q", p)
		}
	}
	if kind := c.paths[dst]; kind != 0 && kind != h.Typeflag {
		return fmt.Errorf("incompatible destination %q", dst)
	}
	if c.written[dst] {
		if h.Typeflag == tar.TypeDir {
			return nil
		}
		return fmt.Errorf("duplicate destination %q", dst)
	}
	c.written[dst] = true
	c.paths[dst] = h.Typeflag
	out := tar.Header{Name: dst, Typeflag: h.Typeflag, Size: h.Size, ModTime: h.ModTime, Mode: h.Mode, Uid: h.Uid, Gid: h.Gid, Linkname: h.Linkname}
	if c.mode >= 0 {
		out.Mode = c.mode
	}
	if c.symbolic != nil {
		perm := h.FileInfo().Mode()
		result := c.symbolic.Apply(perm)
		out.Mode = int64(result.Perm())
		if result&fs.ModeSetuid != 0 {
			out.Mode |= 04000
		}
		if result&fs.ModeSetgid != 0 {
			out.Mode |= 02000
		}
		if result&fs.ModeSticky != 0 {
			out.Mode |= 01000
		}
	}
	if c.uid >= 0 {
		out.Uid, out.Gid = c.uid, c.gid
	}
	if err := c.tw.WriteHeader(&out); err != nil {
		return err
	}
	if r != nil {
		_, err := io.CopyN(c.tw, r, h.Size)
		return err
	}
	return nil
}

func lookupID(l *oci.Layout, value, file string) (int, int, error) {
	if n, err := strconv.ParseUint(value, 10, 32); err == nil {
		return int(n), int(n), nil
	}
	var uid, gid int
	err := l.ReadFile(file, func(_ *tar.Header, r io.Reader) error {
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			fields := strings.Split(scanner.Text(), ":")
			if len(fields) < 4 || fields[0] != value {
				continue
			}
			id, err := strconv.ParseUint(fields[2], 10, 32)
			if err != nil {
				return err
			}
			uid = int(id)
			if file == "etc/passwd" {
				group, err := strconv.ParseUint(fields[3], 10, 32)
				if err != nil {
					return err
				}
				gid = int(group)
			}
			return nil
		}
		if scanner.Err() != nil {
			return scanner.Err()
		}
		return fmt.Errorf("unknown owner %q", value)
	})
	return uid, gid, err
}

type copyInputs struct {
	entries        map[string]byte
	names, matches []string
	pivots         map[string]string
}

func selectInputs(ctx context.Context, src sourceTree, s dockerfile.Step) (copyInputs, error) {
	patterns := s.Args[:len(s.Args)-1]
	pivots := map[string]string{}
	var inputs copyInputs
	entries, err := src.entries(ctx, patterns)
	if err != nil {
		return inputs, err
	}
	names := slices.Sorted(maps.Keys(entries))
	var matches []string
	for idx, pattern := range patterns {
		start := len(matches)
		for _, name := range names {
			if name == "." && pattern != "." {
				continue
			}
			ok, err := doublestar.Match(pattern, name)
			if err != nil {
				return inputs, err
			}
			if ok {
				if s.Parents {
					pivots[name] = s.Pivots[idx]
				}
				matches = append(matches, name)
			}
		}
		if len(matches) == start {
			return inputs, fmt.Errorf("source %q missing or excluded", pattern)
		}
	}

	if len(s.Exclude) > 0 {
		exclude, err := patternmatcher.New(s.Exclude)
		if err != nil {
			return inputs, err
		}
		for _, name := range names {
			for _, match := range matches {
				if name != "." && (match == "." || strings.HasPrefix(name, match+"/") || match == name) {
					skip, err := exclude.MatchesOrParentMatches(strings.TrimPrefix(name, match+"/"))
					if err != nil {
						return inputs, err
					}
					if skip {
						delete(entries, name)
					}
				}
			}
		}
		names = slices.DeleteFunc(names, func(n string) bool { return entries[n] == 0 })
		matches = slices.DeleteFunc(matches, func(n string) bool { return entries[n] == 0 })
	}
	return copyInputs{entries, names, matches, pivots}, nil
}

// Hash only selected context files. Stage layers are already content addressed.
// Include the parent filesystem for destination checks and named ownership.
func (in copyInputs) cachePath(ctx context.Context, cache string, s dockerfile.Step, src sourceTree, l *oci.Layout) (string, error) {
	h := digest.SHA256.Digester()
	enc := json.NewEncoder(h.Hash())
	// Linked copies can reuse their independent layer across base changes.
	// Named owners still require the destination passwd/group databases.
	parent := l.Image.RootFS
	if s.Link && s.Chown == "" {
		parent.DiffIDs = nil
	}
	if err := enc.Encode([]any{"copy-v4", s.Exclude, s.Parents, s.Pivots, s.Link, s.Unpack, s.Op, s.Args, s.Chmod, s.Chown, s.Inline, parent, l.Image.Config.WorkingDir, in.matches}); err != nil {
		return "", err
	}
	if src.stage != nil {
		if err := enc.Encode(src.stage.Image.RootFS); err != nil {
			return "", err
		}
	} else {
		selected := map[string]bool{}
		for _, match := range in.matches {
			selected[match] = true
		}
		for _, name := range in.names {
			if !selected[name] {
				included := false
				for p := path.Dir(name); ; p = path.Dir(p) {
					if selected[p] {
						included = true
						break
					}
					if p == "." {
						break
					}
				}
				if !included {
					continue
				}
			}
			selected[name] = true
			if err := ctx.Err(); err != nil {
				return "", err
			}
			err := src.read(ctx, name, in.entries[name], func(header *tar.Header, r io.Reader) error {
				mtime := header.ModTime.UnixNano()
				// The outer cache key already includes the requested epoch.
				if l.Epoch != nil {
					mtime = 0
				}
				if err := enc.Encode([]any{name, header.Typeflag, header.Linkname, src.identity(name), header.Mode, header.Size, mtime}); err != nil {
					return err
				}
				if r != nil {
					_, err := io.CopyN(h.Hash(), r, header.Size)
					return err
				}
				return nil
			})
			if err != nil {
				return "", err
			}
		}
	}
	return filepath.Join(cache, "copies", h.Digest().Encoded()), nil
}

func (in copyInputs) write(ctx context.Context, s dockerfile.Step, src sourceTree, l *oci.Layout, tw oci.LayerWriter) error {
	c := copier{tw: tw, paths: maps.Clone(l.Paths), written: map[string]bool{}, mode: -1, uid: -1, hardlinks: map[string]string{}, pending: map[string]string{}}
	if s.Link {
		c.paths = map[string]byte{}
	}
	var err error
	if s.Chmod != "" {
		c.mode, err = strconv.ParseInt(s.Chmod, 8, 32)
		if err != nil || c.mode < 0 || c.mode > 07777 {
			set, err := mode.ParseWithUmask(s.Chmod, 0)
			if err != nil {
				return fmt.Errorf("invalid mode %q: %w", s.Chmod, err)
			}
			c.mode = -1
			c.symbolic = &set
		}
	}
	if s.Chown != "" {
		user, group, hasGroup := strings.Cut(s.Chown, ":")
		c.uid, c.gid, err = lookupID(l, user, "etc/passwd")
		if err != nil {
			return err
		}
		if hasGroup {
			c.gid, _, err = lookupID(l, group, "etc/group")
			if err != nil {
				return err
			}
		}
	}
	raw := s.Args[len(s.Args)-1]
	dst := strings.TrimPrefix(absolute(l.Image.Config.WorkingDir, raw), "/")
	directory := dst == "" || strings.HasSuffix(raw, "/") || path.Base(raw) == "." || c.paths[dst] == tar.TypeDir || s.Parents
	entries, names, matches := in.entries, in.names, in.matches
	if len(matches)+len(s.Inline) > 1 && !directory {
		return fmt.Errorf("multiple sources require a directory destination")
	}
	for _, file := range s.Inline {
		target := dst
		if directory {
			target = path.Join(dst, path.Base(file.Path))
		}
		if err := c.put(target, &tar.Header{Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(file.Data))}, strings.NewReader(file.Data)); err != nil {
			return err
		}
	}
	for _, match := range matches {
		base := dst
		if s.Parents {
			base = path.Join(dst, strings.TrimPrefix(match, in.pivots[match]))
		}
		if entries[match] == tar.TypeDir {
			if base != "" && c.paths[base] == 0 {
				if err := src.read(ctx, match, tar.TypeDir, func(h *tar.Header, r io.Reader) error { return c.put(base, h, r) }); err != nil {
					return err
				}
			} else if base != "" && c.paths[base] != tar.TypeDir {
				return fmt.Errorf("not a directory: %s", base)
			}
			for _, name := range names {
				if name == match || match != "." && !strings.HasPrefix(name, match+"/") {
					continue
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				target := path.Join(base, strings.TrimPrefix(name, match+"/"))
				if err := c.copy(ctx, src, name, entries[name], target); err != nil {
					return err
				}
			}
			continue
		}
		if s.Op == "ADD" && (s.Unpack == nil || *s.Unpack) && entries[match] == tar.TypeReg {
			extracted, err := c.extract(ctx, src.root, match, dst)
			if err != nil {
				return err
			}
			if extracted {
				continue
			}
		}
		target := base
		if directory && !s.Parents {
			target = path.Join(dst, path.Base(match))
		}
		if entries[match] == tar.TypeSymlink && src.stage == nil {
			link, err := src.root.Readlink(match)
			if err != nil {
				return err
			}
			resolved := path.Join(path.Dir(match), link)
			if path.IsAbs(link) || !fs.ValidPath(resolved) || entries[resolved] == 0 {
				return fmt.Errorf("invalid or excluded link target %q", link)
			}
		}
		if err := c.copy(ctx, src, match, entries[match], target); err != nil {
			return err
		}
	}
	if len(c.pending) > 0 {
		err := src.stage.ReadFiles(slices.Collect(maps.Keys(c.pending)), func(h *tar.Header, r io.Reader) error {
			return c.put(c.pending[h.Name], h, r)
		})
		if err != nil {
			return err
		}
		for _, alias := range c.aliases {
			if err := c.put(alias.Name, &alias, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// Probe ADD inputs by content and stream tar entries into the layer without
// creating files or resolving archive links on the host.
func (c *copier) extract(ctx context.Context, root *os.Root, name, dst string) (bool, error) {
	f, err := root.Open(name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	buf := bufio.NewReader(cancelReader{ctx, f})
	prefix, _ := buf.Peek(6)
	var r io.Reader = buf
	if strings.HasPrefix(string(prefix), "\x1f\x8b\x08") {
		gz, err := gzip.NewReader(buf)
		if err != nil {
			return false, err
		}
		defer gz.Close()
		r = gz
	} else if string(prefix) == "\xfd7zXZ\x00" {
		r, err = xz.NewReader(buf)
		if err != nil {
			return false, err
		}
	} else if strings.HasPrefix(string(prefix), "\x28\xb5\x2f\xfd") {
		z, err := zstd.NewReader(buf)
		if err != nil {
			return false, err
		}
		defer z.Close()
		r = z
	} else if strings.HasPrefix(string(prefix), "BZh") {
		r = bzip2.NewReader(buf)
	}
	r = cancelReader{ctx, r}
	tr := tar.NewReader(r)
	found := false
	for {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		h, err := tr.Next()
		if err == io.EOF || !found && (err == tar.ErrHeader || err == io.ErrUnexpectedEOF) {
			if found {
				_, err = io.Copy(io.Discard, r)
				return true, err
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		found = true
		p := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if p == "" && h.Typeflag == tar.TypeDir && h.Name == "./" {
			continue
		}
		if !fs.ValidPath(p) || h.Typeflag != tar.TypeDir && h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeSymlink && h.Typeflag != tar.TypeLink {
			return false, fmt.Errorf("unsafe archive entry %q", h.Name)
		}
		if h.Typeflag == tar.TypeLink {
			link := strings.TrimPrefix(h.Linkname, "./")
			if !fs.ValidPath(link) || !c.written[path.Join(dst, link)] {
				return false, fmt.Errorf("invalid archive hard link %q", link)
			}
			h.Linkname = path.Join(dst, link)
		}
		if err := c.put(path.Join(dst, p), h, tr); err != nil {
			return false, err
		}
	}
}

func (src sourceTree) identity(name string) string {
	if src.stage != nil {
		return src.stage.FileIdentity(name)
	}
	if info, err := src.root.Lstat(name); err == nil && info.Mode().IsRegular() {
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
			return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
		}
	}
	return ""
}

func (c *copier) copy(ctx context.Context, src sourceTree, name string, kind byte, target string) error {
	if kind == tar.TypeReg || kind == tar.TypeLink {
		if key := src.identity(name); key != "" {
			if prev, ok := c.hardlinks[key]; ok {
				h := tar.Header{Name: target, Typeflag: tar.TypeLink, Linkname: prev}
				if src.stage != nil {
					c.aliases = append(c.aliases, h)
					return nil
				}
				return c.put(target, &h, nil)
			}
			c.hardlinks[key] = target
			if src.stage != nil {
				c.pending[name] = target
				return nil
			}
		}
	}
	return src.read(ctx, name, kind, func(h *tar.Header, r io.Reader) error { return c.put(target, h, r) })
}

type cancelReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
