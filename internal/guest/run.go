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
	"path"
	"slices"
	"strings"
	"time"

	linux "github.com/goccy/go-linux"
	guestnet "github.com/goccy/go-linux/net"
	"github.com/goccy/go-linux/oci"
	layers "github.com/suguru/go-linux-buildkit/internal/oci"
)

type Secret struct {
	Path string
	Data []byte
	Mode fs.FileMode
}
type Options struct {
	Baseline  func(string, int64) ([32]byte, bool)
	Phase     func(string, time.Duration)
	Args, Env []string
	Network   bool
	// AllowPrivateHosts applies only with Network.
	AllowPrivateHosts []string
	Mounts            []linux.Mount
	Secrets           []Secret
	Setup             []Setup
}

func Run(ctx context.Context, dir, cache string, opt Options, stdout, stderr io.Writer, tw layers.LayerWriter) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(opt.Setup) > 0 {
		data, err := helper(ctx)
		if err != nil {
			return err
		}
		opt.Secrets = append(opt.Secrets, Secret{Path: helperPath, Data: data, Mode: 0700})
	}
	start := time.Now()
	mark := func(name string) {
		if opt.Phase != nil {
			opt.Phase(name, time.Since(start))
		}
		start = time.Now()
	}
	img, err := oci.Load(dir, oci.Options{CacheDir: cache})
	if err != nil {
		return err
	}
	defer img.Close()
	config := linux.Config{Image: img, Mounts: opt.Mounts}
	if opt.Network {
		config.Network.Allow = []*guestnet.AllowPolicy{guestnet.AllowAll()}
		for _, host := range opt.AllowPrivateHosts {
			config.Network.Allow = append(config.Network.Allow, guestnet.Allow(host).AllowPrivateIP())
		}
	}
	vm, err := linux.New(config)
	if err != nil {
		return err
	}
	defer vm.Close()
	mark("boot")
	excluded := map[string]bool{}
	for _, m := range opt.Mounts {
		excluded[strings.TrimPrefix(m.Path, "/")] = true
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
	// The guest filesystem handle survives KillImagePrograms. Use one
	// handle for both snapshots and the final layer capture.
	f, err := vm.FS(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	mark("setup")
	var capture guestCapture
	before, groups, err := capture.scan(ctx, f, excluded, opt.Baseline)
	if err != nil {
		return err
	}
	if err := prepareLinks(ctx, f, before, groups); err != nil {
		return fmt.Errorf("prepare guest hard links: %w", err)
	}
	mark("baseline")
	cmd := vm.Command(opt.Args[0], opt.Args[1:]...)
	cmd.Env = opt.Env
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err = cmd.Run(ctx); err != nil {
		return err
	}
	if err = vm.KillImagePrograms(ctx); err != nil {
		return err
	}
	mark("command")
	for _, setup := range opt.Setup {
		if setup.Kind == "cache" {
			if err := setup.command(vm, "sync", stderr).Run(ctx); err != nil {
				return err
			}
		}
	}
	mark("sync")
	after, groups, err := capture.scan(ctx, f, excluded, nil)
	if err != nil {
		return err
	}
	if err := resolveOverlayLinks(ctx, f, after, groups); err != nil {
		return fmt.Errorf("resolve guest hard links: %w", err)
	}
	mark("scan")
	err = capture.diff(ctx, tw, f, before, after)
	mark("serialize")
	return err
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

// The guest overlay copies up individual lower paths on first write.
// Link aliases in the writable layer before RUN so writes through any name
// remain visible through all its siblings. Only touch paths in the scan,
// which excludes runtime mounts, secrets and guest-managed files.
func prepareLinks(ctx context.Context, f *linux.FS, before tree, groups linkGroups) error {
	parents := map[string]*linux.FileStat{}
	for _, names := range groups {
		if len(names) < 2 {
			continue
		}
		slices.Sort(names)
		for _, name := range names {
			dir := path.Dir(name)
			if parents[dir] == nil {
				info, err := f.Lstat(dir)
				if err != nil {
					return err
				}
				stat, ok := info.Sys().(*linux.FileStat)
				if !ok {
					return fmt.Errorf("missing guest metadata for %s", dir)
				}
				parents[dir] = stat
			}
		}
		for _, name := range names[1:] {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := f.Remove(name); err != nil {
				return err
			}
			if err := f.Link(names[0], name); err != nil {
				return err
			}
		}
		info, err := f.Lstat(names[0])
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*linux.FileStat)
		if !ok {
			return fmt.Errorf("missing guest metadata for %s", names[0])
		}
		for _, name := range names {
			e := before[name]
			e.inode = [2]uint64{stat.Dev, stat.Ino}
			e.links = stat.Nlink
			before[name] = e
		}
	}
	// Relinking must not appear as a directory change in the command's delta.
	for dir, stat := range parents {
		if err := f.Chtimes(dir, stat.Atime, stat.Mtime); err != nil {
			return err
		}
	}
	return nil
}

func (s *guestCapture) scan(ctx context.Context, f *linux.FS, excluded map[string]bool, baseline func(string, int64) ([32]byte, bool)) (tree, linkGroups, error) {
	result := tree{}
	groups := linkGroups{}
	err := fs.WalkDir(f, ".", func(name string, d fs.DirEntry, err error) error {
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
			// Record only visible names and reuse the first one's digest.
			// Empty files also participate in link preparation and resolution.
			var siblings []string
			if e.links > 1 {
				e.inode = [2]uint64{stat.Dev, stat.Ino}
				siblings = groups[e.inode]
				if siblings == nil {
					siblings = make([]string, 0, 2)
				}
				groups[e.inode] = append(siblings, name)
			}
			if len(siblings) > 0 {
				e.hash = result[siblings[0]].hash
			} else if e.size == 0 {
				e.hash = sha256.Sum256(nil)
			} else {
				known := false
				if baseline != nil {
					e.hash, known = baseline(name, e.size)
				}
				if !known {
					e.hash, err = s.hashFile(ctx, f, name, e.size)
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
	return result, groups, err
}

// BenchmarkGuestScan and BenchmarkGuestDiff exercise the go-linux transport.
// A 63 KiB chunk keeps total allocation low for both reads and serialization.
const captureBufferSize = 63 << 10

// A RUN shares scratch space across its two scans and layer serialization.
type guestCapture struct{ buf []byte }

func (s *guestCapture) buffer() []byte {
	if s.buf == nil {
		s.buf = make([]byte, captureBufferSize)
	}
	return s.buf
}

// The scan runs before the command or after its processes have stopped.
// Read exactly the stat size, avoiding a round trip for EOF. Serialization
// still reads to EOF and verifies the digest of every emitted file.
func (s *guestCapture) hashFile(ctx context.Context, f fs.FS, name string, size int64) ([32]byte, error) {
	var sum [32]byte
	if size < 0 {
		return sum, fmt.Errorf("invalid size for %s", name)
	}
	if err := ctx.Err(); err != nil {
		return sum, err
	}
	file, err := f.Open(name)
	if err != nil {
		return sum, err
	}
	defer file.Close()
	buf := s.buffer()
	r := captureReader{ctx, file}
	if size <= captureBufferSize {
		data := buf[:size]
		if _, err := io.ReadFull(r, data); err != nil {
			return sum, fmt.Errorf("scan %s: %w", name, err)
		}
		return sha256.Sum256(data), nil
	}
	h := sha256.New()
	for size > 0 {
		chunk := buf[:min(captureBufferSize, size)]
		if _, err := io.ReadFull(r, chunk); err != nil {
			return sum, fmt.Errorf("scan %s: %w", name, err)
		}
		h.Write(chunk)
		size -= int64(len(chunk))
	}
	h.Sum(sum[:0])
	return sum, nil
}

// Check cancellation between chunks, including when the destination is a hash.
type captureReader struct {
	ctx context.Context
	io.Reader
}

func (r captureReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func copyFile(ctx context.Context, f fs.FS, name string, w io.Writer, buf []byte) ([32]byte, error) {
	var sum [32]byte
	r, err := f.Open(name)
	if err != nil {
		return sum, err
	}
	defer r.Close()
	h := sha256.New()
	_, err = io.CopyBuffer(io.MultiWriter(w, h), captureReader{ctx, r}, buf)
	h.Sum(sum[:0])
	return sum, err
}

func (s *guestCapture) diff(ctx context.Context, tw layers.LayerWriter, f fs.FS, before, after tree) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Emit a whole link group if any member changed. A rename can leave
	// the surviving names and link count unchanged. Re-emitting the group
	// ensures each tar link points to data already present in this layer.
	hardlinks := map[[2]uint64]string{}
	var changed []string
	var missingLinks uint64
	retained := 0
	for name, e := range after {
		if err := ctx.Err(); err != nil {
			return err
		}
		old := before[name]
		if old.kind == e.kind {
			retained++
		}
		if old == e {
			continue
		}
		changed = append(changed, name)
		if e.links > 1 {
			// Count each affected inode once, then account for each
			// name already scheduled for serialization.
			if _, ok := hardlinks[e.inode]; !ok {
				hardlinks[e.inode] = ""
				missingLinks += e.links
			}
			missingLinks--
		}
	}
	// Counting matching paths also catches replacements and renames
	// that leave the two trees the same size.
	if retained < len(before) {
		if err := writeWhiteouts(ctx, tw, before, after); err != nil {
			return err
		}
	}
	// Links outside the captured tree can leave a nonzero count
	// even after every visible sibling has been found.
	if missingLinks > 0 {
		for name, e := range after {
			if err := ctx.Err(); err != nil {
				return err
			}
			if e.links <= 1 {
				continue
			}
			if _, ok := hardlinks[e.inode]; ok && before[name] == e {
				changed = append(changed, name)
				missingLinks--
				if missingLinks == 0 {
					break
				}
			}
		}
	}
	slices.Sort(changed)
	for _, name := range changed {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := after[name]
		if e.links > 1 {
			if prev := hardlinks[e.inode]; prev != "" {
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
			sum, err := copyFile(ctx, f, name, tw, s.buffer())
			if err != nil {
				return err
			}
			if sum != e.hash {
				return fmt.Errorf("file changed during capture: %s", name)
			}
		}
	}
	return ctx.Err()
}

func writeWhiteouts(ctx context.Context, tw layers.LayerWriter, before, after tree) error {
	// Sort only the delta. Most guest paths survive a RUN unchanged.
	var removed []string
	for name, old := range before {
		if err := ctx.Err(); err != nil {
			return err
		}
		if after[name].kind == old.kind {
			continue
		}
		// A whiteout for a removed or replaced directory covers its
		// entire subtree. Skip descendants before collecting and sorting.
		parent := path.Dir(name)
		if before[parent].kind == tar.TypeDir && after[parent].kind != tar.TypeDir {
			continue
		}
		removed = append(removed, name)
	}
	slices.Sort(removed)
	for _, name := range removed {
		if err := ctx.Err(); err != nil {
			return err
		}
		whiteout := path.Join(path.Dir(name), ".wh."+path.Base(name))
		if err := tw.WriteHeader(&tar.Header{Name: whiteout, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
	}
	return nil
}
