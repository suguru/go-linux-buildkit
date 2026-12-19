package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/google/go-containerregistry/pkg/name"
	registry "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// Pull imports a public registry image. Preserve the compressed bytes and
// verify both the manifest descriptors and the uncompressed DiffIDs.
func (l *Layout) Pull(ctx context.Context, ref string) error {
	return l.pull(ctx, ref, remote.DefaultTransport, "")
}

func (l *Layout) pull(ctx context.Context, ref string, transport http.RoundTripper, cache string) error {
	n, err := name.ParseReference(ref)
	if err != nil {
		return err
	}
	img, err := remote.Image(n, remote.WithTransport(transport), remote.WithContext(ctx), remote.WithPlatform(registry.Platform{OS: "linux", Architecture: "arm64"}))
	if err != nil {
		return err
	}
	m, err := img.Manifest()
	if err != nil {
		return err
	}
	data, err := img.RawConfigFile()
	if err != nil {
		return err
	}
	if int64(len(data)) != m.Config.Size || digest.FromBytes(data).String() != m.Config.Digest.String() {
		return fmt.Errorf("invalid registry configuration")
	}
	var config imageConfig
	if err = json.Unmarshal(data, &config); err != nil {
		return err
	}
	if err = l.configure(config, len(m.Layers)); err != nil {
		return err
	}
	reused := map[string]bool{}
	for i, d := range m.Layers {
		kind := string(d.MediaType)
		switch d.MediaType {
		case types.DockerLayer:
			kind = v1.MediaTypeImageLayerGzip
		case types.DockerUncompressedLayer:
			kind = v1.MediaTypeImageLayer
		}
		var stored v1.Descriptor
		expected := digest.Digest(d.Digest.String())
		if err := check(v1.Descriptor{Digest: expected, Size: d.Size}); err != nil {
			return err
		}
		if cache != "" {
			stored, err = l.store(kind, func(w io.Writer) error {
				f, err := os.Open(filepath.Join(cache, blob(expected)))
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = io.Copy(w, f)
				return err
			})
			if err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if stored.Digest != expected || stored.Size != d.Size {
			layer, err := img.LayerByDigest(d.Digest)
			if err != nil {
				return err
			}
			stored, err = l.store(kind, func(w io.Writer) error {
				r, err := layer.Compressed()
				if err != nil {
					return err
				}
				defer r.Close()
				_, err = io.Copy(w, r)
				return err
			})
			if err != nil {
				return err
			}
		} else {
			reused[expected.Encoded()] = true
		}
		if stored.Size != d.Size || stored.Digest.String() != d.Digest.String() {
			return fmt.Errorf("invalid registry layer %s", d.Digest)
		}
		if err = l.apply(stored, l.Image.RootFS.DiffIDs[i]); err != nil {
			return err
		}
		l.Layers = append(l.Layers, stored)
	}
	if len(l.Image.History) == 0 {
		l.Image.History = make([]v1.History, len(m.Layers))
	}
	if cache != "" {
		return l.saveReference(cache, ref, reused)
	}
	return nil
}
