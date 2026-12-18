package oci

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func check(d v1.Descriptor) error {
	if d.Digest.Validate() != nil || d.Digest.Algorithm() != digest.SHA256 || d.Size < 0 {
		return fmt.Errorf("invalid descriptor %q", d.Digest)
	}
	return nil
}
func readJSON(root *os.Root, d v1.Descriptor, v any) error {
	if err := check(d); err != nil {
		return err
	}
	b, err := root.ReadFile(blob(d.Digest))
	if err != nil {
		return err
	}
	if int64(len(b)) != d.Size || digest.FromBytes(b) != d.Digest {
		return fmt.Errorf("invalid blob %s", d.Digest)
	}
	return json.Unmarshal(b, v)
}

func (l *Layout) Import(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	raw, err := root.ReadFile("oci-layout")
	if err != nil {
		return err
	}
	var layout v1.ImageLayout
	if json.Unmarshal(raw, &layout) != nil || layout.Version != "1.0.0" {
		return fmt.Errorf("unsupported OCI layout")
	}
	raw, err = root.ReadFile("index.json")
	if err != nil {
		return err
	}
	var idx v1.Index
	if json.Unmarshal(raw, &idx) != nil || idx.SchemaVersion != 2 || len(idx.Manifests) != 1 || idx.Manifests[0].MediaType != v1.MediaTypeImageManifest {
		return fmt.Errorf("expected one OCI image manifest")
	}
	var m v1.Manifest
	if err = readJSON(root, idx.Manifests[0], &m); err != nil {
		return err
	}
	if m.SchemaVersion != 2 || m.Config.MediaType != v1.MediaTypeImageConfig {
		return fmt.Errorf("invalid image manifest")
	}
	var image imageConfig
	if err = readJSON(root, m.Config, &image); err != nil {
		return err
	}
	if err := l.configure(image, len(m.Layers)); err != nil {
		return err
	}
	for i, d := range m.Layers {
		if err = check(d); err != nil {
			return err
		}
		stored, err := l.store(d.MediaType, func(w io.Writer) error {
			f, err := root.Open(blob(d.Digest))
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
			return fmt.Errorf("invalid layer %s", d.Digest)
		}
		if err = l.apply(d, l.Image.RootFS.DiffIDs[i]); err != nil {
			return err
		}
		l.Layers = append(l.Layers, d)
	}
	if len(l.Image.History) == 0 {
		l.Image.History = make([]v1.History, len(m.Layers))
	}
	return nil
}

func (l *Layout) readLayer(d v1.Descriptor, read func(io.Reader) error) error {
	f, err := os.Open(filepath.Join(l.Dir, blob(d.Digest)))
	if err != nil {
		return err
	}
	defer f.Close()
	var src io.Reader = f
	switch d.MediaType {
	case v1.MediaTypeImageLayerGzip:
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		src = gz
	case v1.MediaTypeImageLayerZstd:
		z, err := zstd.NewReader(f)
		if err != nil {
			return err
		}
		defer z.Close()
		src = z
	case v1.MediaTypeImageLayer:
	default:
		return fmt.Errorf("unsupported layer %s", d.MediaType)
	}
	return read(src)
}

func layerPath(name string) string {
	return strings.TrimPrefix(strings.TrimSuffix(name, "/"), "./")
}

// ReadFile streams the current version of a file without unpacking the layer.
func (l *Layout) ReadFile(src string, read func(*tar.Header, io.Reader) error) error {
	ref, ok := l.files[src]
	if !ok {
		return fmt.Errorf("expected a regular stage file at /%s", src)
	}
	for parent := path.Dir(src); parent != "."; parent = path.Dir(parent) {
		if l.Paths[parent] != tar.TypeDir {
			return fmt.Errorf("not a directory: %s", parent)
		}
	}
	return l.readLayer(l.Layers[ref.layer], func(r io.Reader) error {
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if err != nil {
				return err
			}
			if layerPath(h.Name) != ref.name || h.Typeflag != tar.TypeReg {
				continue
			}
			h.Name = src
			return read(h, tr)
		}
	})
}

func (l *Layout) apply(d v1.Descriptor, want digest.Digest) error {
	return l.readLayer(d, func(src io.Reader) error {
		h := digest.SHA256.Digester()
		stream := io.TeeReader(src, h.Hash())
		tr := tar.NewReader(stream)
		// Whiteouts affect lower layers only, regardless of tar entry ordering.
		additions := map[string]byte{}
		dirs := map[string]tar.Header{}
		for {
			entry, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			name := layerPath(entry.Name)
			if !fs.ValidPath(name) {
				return fmt.Errorf("invalid layer path %q", name)
			}
			if name == "." {
				continue
			}
			base := path.Base(name)
			if strings.HasPrefix(base, ".wh.") {
				target := path.Join(path.Dir(name), strings.TrimPrefix(base, ".wh."))
				opaque := base == ".wh..wh..opq"
				if opaque {
					target = path.Dir(name)
				}
				for p := range l.Paths {
					if target == "." || strings.HasPrefix(p, target+"/") || (!opaque && p == target) {
						delete(l.Paths, p)
						delete(l.files, p)
						delete(l.Links, p)
						delete(l.Directories, p)
					}
				}
			} else {
				additions[name] = entry.Typeflag
				if entry.Typeflag == tar.TypeDir || entry.Typeflag == tar.TypeSymlink || entry.Typeflag == tar.TypeLink {
					dirs[name] = *entry
				}
			}
		}
		if _, err := io.Copy(io.Discard, stream); err != nil {
			return err
		}
		if h.Digest() != want {
			return fmt.Errorf("layer DiffID mismatch for %s", d.Digest)
		}
		for p, kind := range additions {
			l.Paths[p] = kind
			if kind == tar.TypeSymlink || kind == tar.TypeLink {
				l.Links[p] = dirs[p]
			} else {
				delete(l.Links, p)
			}
			if kind == tar.TypeDir {
				l.Directories[p] = dirs[p]
			} else {
				delete(l.Directories, p)
			}
			if kind == tar.TypeReg {
				l.files[p] = fileRef{len(l.Layers), p}
			} else {
				delete(l.files, p)
			}
			for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
				if _, ok := l.Paths[parent]; !ok {
					l.Paths[parent] = tar.TypeDir
				}
			}
		}
		for p, kind := range additions {
			if kind != tar.TypeLink {
				continue
			}
			target := p
			for depth := 0; l.Paths[target] == tar.TypeLink; depth++ {
				if _, ok := l.files[target]; ok {
					break
				}
				if depth >= 64 {
					return fmt.Errorf("hard link cycle at %s", p)
				}
				target = layerPath(l.Links[target].Linkname)
			}
			if ref, ok := l.files[target]; ok {
				l.files[p] = ref
			} else {
				return fmt.Errorf("missing hard link target %q", target)
			}
		}
		return nil
	})
}

type imageConfig struct {
	v1.Image
	Config struct {
		v1.ImageConfig
		Healthcheck *dockerspec.HealthcheckConfig `json:"Healthcheck,omitempty"`
		OnBuild     []string                      `json:"OnBuild,omitempty"`
		Shell       []string                      `json:"Shell,omitempty"`
	} `json:"config"`
}

func (l *Layout) configure(image imageConfig, count int) error {
	l.OnBuild = image.Config.OnBuild
	l.Health = image.Config.Healthcheck
	l.Shell = image.Config.Shell
	l.Image = image.Image
	l.Image.Config = image.Config.ImageConfig
	if l.Image.OS != "linux" || l.Image.Architecture != "arm64" || l.Image.RootFS.Type != "layers" || len(l.Image.RootFS.DiffIDs) != count {
		return fmt.Errorf("expected linux/arm64 image with matching DiffIDs")
	}
	return nil
}
