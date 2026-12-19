// Package oci assembles a private OCI layout one immutable layer at a time.
package oci

import (
	"archive/tar"
	"context"
	_ "crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// A hard link keeps the original data even when a later layer replaces
// or deletes the path that supplied it.
type fileRef struct {
	hash  [32]byte
	size  int64
	layer int
	name  string
}

func (l *Layout) FileIdentity(name string) string {
	ref, ok := l.files[name]
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%s", ref.layer, ref.name)
}

type Layout struct {
	IndexFiles  bool
	SnapshotDir string
	Epoch       *time.Time
	ctx         context.Context
	Dir         string
	Image       v1.Image
	Shell       []string
	Health      *dockerspec.HealthcheckConfig
	OnBuild     []string
	Links       map[string]tar.Header
	Directories map[string]tar.Header
	Layers      []v1.Descriptor
	Paths       map[string]byte
	files       map[string]fileRef
}

func New(dir string) (*Layout, error) {
	return NewWithContext(context.Background(), dir)
}

func NewWithContext(ctx context.Context, dir string) (*Layout, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0755); err != nil {
		return nil, err
	}
	return &Layout{ctx: ctx, Dir: dir, Paths: map[string]byte{}, Links: map[string]tar.Header{}, Directories: map[string]tar.Header{}, files: map[string]fileRef{}, Layers: []v1.Descriptor{}, Image: v1.Image{
		Platform: v1.Platform{Architecture: "arm64", OS: "linux"}, RootFS: v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{}},
	}}, nil
}

// Inherit shares verified, immutable blobs inside the private build directory.
// Config and path indexes remain independently mutable in each stage.
func (l *Layout) Inherit(base *Layout) error {
	data, err := json.Marshal(base.config())
	if err != nil {
		return err
	}
	var cfg imageConfig
	if err = json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	if err = l.configure(cfg, len(base.Layers)); err != nil {
		return err
	}
	l.OnBuild = nil
	l.Paths = maps.Clone(base.Paths)
	l.files = maps.Clone(base.files)
	l.Links = maps.Clone(base.Links)
	l.Directories = maps.Clone(base.Directories)
	linked := map[digest.Digest]bool{}
	for _, d := range base.Layers {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		if !linked[d.Digest] {
			name := blob(d.Digest)
			src := filepath.Join(base.Dir, name)
			if err := os.Link(src, filepath.Join(l.Dir, name)); err != nil {
				stored, err := l.store(d.MediaType, func(w io.Writer) error {
					f, err := os.Open(src)
					if err != nil {
						return err
					}
					defer f.Close()
					_, err = io.Copy(w, f)
					return err
				})
				if err != nil {
					return err
				}
				if stored.Digest != d.Digest || stored.Size != d.Size {
					return fmt.Errorf("invalid inherited layer %s", d.Digest)
				}
			}
			linked[d.Digest] = true
		}
		l.Layers = append(l.Layers, d)
	}
	return nil
}

type contextWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w contextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.w.Write(p)
}

func blob(d digest.Digest) string { return "blobs/sha256/" + d.Encoded() }

func (l *Layout) store(kind string, write func(io.Writer) error) (v1.Descriptor, error) {
	f, err := os.CreateTemp(l.Dir, "blob-")
	if err != nil {
		return v1.Descriptor{}, err
	}
	defer os.Remove(f.Name())
	hash := digest.SHA256.Digester()
	err = write(contextWriter{l.ctx, io.MultiWriter(f, hash.Hash())})
	closeErr := f.Close()
	if err != nil {
		return v1.Descriptor{}, err
	}
	if closeErr != nil {
		return v1.Descriptor{}, closeErr
	}
	info, err := os.Stat(f.Name())
	if err != nil {
		return v1.Descriptor{}, err
	}
	d := v1.Descriptor{MediaType: kind, Digest: hash.Digest(), Size: info.Size()}
	return d, os.Rename(f.Name(), filepath.Join(l.Dir, blob(d.Digest)))
}

// Layer streams a changeset. Empty changesets only affect image history.
func (l *Layout) Layer(text string, write func(*tar.Writer) error) error {
	return l.CachedLayer(text, "", write)
}

var errCorruptCache = errors.New("invalid cached layer digest")

func (l *Layout) CachedLayer(text, cache string, write func(*tar.Writer) error) error {
	history := v1.History{CreatedBy: text, EmptyLayer: true}
	if write != nil {
		var d v1.Descriptor
		var err error
		hit := false
		if cache != "" {
			d, err = l.store(v1.MediaTypeImageLayer, func(w io.Writer) error {
				f, err := os.Open(cache)
				if err != nil {
					return err
				}
				defer f.Close()
				expected := make([]byte, 64)
				if _, err := io.ReadFull(f, expected); err != nil {
					if err == io.EOF || err == io.ErrUnexpectedEOF {
						return errCorruptCache
					}
					return err
				}
				hash := digest.SHA256.Digester()
				if _, err := io.Copy(io.MultiWriter(w, hash.Hash()), f); err != nil {
					return err
				}
				if hash.Digest().Encoded() != string(expected) {
					return errCorruptCache
				}
				return nil
			})
			if err != nil && !os.IsNotExist(err) && !errors.Is(err, errCorruptCache) {
				return err
			}
			hit = err == nil
		}
		if !hit {
			d, err = l.store(v1.MediaTypeImageLayer, func(w io.Writer) error {
				tw := tar.NewWriter(w)
				if err := write(tw); err != nil {
					return err
				}
				return tw.Close()
			})
		}
		if err != nil {
			return err
		}
		// An empty tar consists of two 512-byte end blocks.
		if d.Size > 1024 {
			if !hit && l.Epoch != nil {
				d, err = l.normalize(d)
				if err != nil {
					return err
				}
			}
			if err := l.apply(d, d.Digest); err != nil {
				return err
			}
			l.Layers = append(l.Layers, d)
			l.Image.RootFS.DiffIDs = append(l.Image.RootFS.DiffIDs, d.Digest)
			history.EmptyLayer = false
		}
		if cache != "" && !hit {
			if err := l.cacheLayer(cache, d); err != nil {
				return err
			}
		}
	}
	l.Image.History = append(l.Image.History, history)
	return nil
}

func (l *Layout) putJSON(kind string, v any) (v1.Descriptor, error) {
	return l.store(kind, func(w io.Writer) error { return json.NewEncoder(w).Encode(v) })
}

func (l *Layout) config() imageConfig {
	image := imageConfig{Image: l.Image}
	image.Config.ImageConfig = l.Image.Config
	image.Config.Shell = l.Shell
	image.Config.Healthcheck = l.Health
	image.Config.OnBuild = l.OnBuild
	return image
}

// Save replaces the private image index. Drop any intermediate manifests,
// configs and empty tar blobs left over from previous RUN steps.
func (l *Layout) Save() (digest.Digest, error) {
	config, err := l.putJSON(v1.MediaTypeImageConfig, l.config())
	if err != nil {
		return "", err
	}
	version := specs.Versioned{SchemaVersion: 2}
	manifest, err := l.putJSON(v1.MediaTypeImageManifest, v1.Manifest{Versioned: version, MediaType: v1.MediaTypeImageManifest, Config: config, Layers: l.Layers})
	if err != nil {
		return "", err
	}
	manifest.Platform = &l.Image.Platform
	index, err := json.Marshal(v1.Index{Versioned: version, MediaType: v1.MediaTypeImageIndex, Manifests: []v1.Descriptor{manifest}})
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(l.Dir, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0644); err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(l.Dir, "index.json"), index, 0644); err != nil {
		return "", err
	}
	keep := map[string]bool{manifest.Digest.Encoded(): true, config.Digest.Encoded(): true}
	for _, d := range l.Layers {
		keep[d.Digest.Encoded()] = true
	}
	dir := filepath.Join(l.Dir, "blobs", "sha256")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, f := range entries {
		if !keep[f.Name()] {
			if err := os.Remove(filepath.Join(dir, f.Name())); err != nil {
				return "", err
			}
		}
	}
	return manifest.Digest, nil
}

// Parents creates missing directories, refusing to traverse image symlinks.
func (l *Layout) Parents(tw *tar.Writer, dir string) error {
	if dir == "." || dir == "" {
		return nil
	}
	if err := l.Parents(tw, path.Dir(dir)); err != nil {
		return err
	}
	if strings.HasPrefix(path.Base(dir), ".wh.") {
		return fmt.Errorf("reserved name %q", dir)
	}
	if kind, ok := l.Paths[dir]; ok {
		if kind != tar.TypeDir {
			return fmt.Errorf("%s is not a directory", dir)
		}
		return nil
	}
	return tw.WriteHeader(&tar.Header{Name: dir, Mode: 0755, Typeflag: tar.TypeDir})
}

// Write the digest and layer in one atomic cache entry, including empty tars.
func (l *Layout) cacheLayer(name string, d v1.Descriptor) error {
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	src, err := os.Open(filepath.Join(l.Dir, blob(d.Digest)))
	if err != nil {
		return err
	}
	defer src.Close()
	f, err := os.CreateTemp(dir, "layer-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(contextWriter{l.ctx, f}, io.MultiReader(strings.NewReader(d.Digest.Encoded()), src))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), name)
}
