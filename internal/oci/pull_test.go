package oci

import (
	"archive/tar"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	"testing"

	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

type registryTransport struct{ http.Handler }

func (t registryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	t.ServeHTTP(w, req)
	response := w.Result()
	response.Request = req
	return response, nil
}

func TestPullFromLocalRegistry(t *testing.T) {
	base, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := base.Layer("marker", func(tw *tar.Writer) error {
		return tw.WriteHeader(&tar.Header{Name: "marker", Typeflag: tar.TypeReg, Mode: 0644})
	}); err != nil {
		t.Fatal(err)
	}
	id, err := base.Save()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(base.Dir, blob(id)))
	if err != nil {
		t.Fatal(err)
	}
	var manifest v1.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	layers := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			io.WriteString(w, "{}")
		case "/v2/example/manifests/test":
			w.Header().Set("Content-Type", v1.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", id.String())
			w.Write(raw)
		case "/v2/example/blobs/" + manifest.Config.Digest.String():
			http.ServeFile(w, r, filepath.Join(base.Dir, blob(manifest.Config.Digest)))
		case "/v2/example/blobs/" + manifest.Layers[0].Digest.String():
			layers++
			http.ServeFile(w, r, filepath.Join(base.Dir, blob(manifest.Layers[0].Digest)))
		default:
			http.NotFound(w, r)
		}
	})
	got, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	if err := got.pull(t.Context(), "registry.test/example:test", registryTransport{handler}, cache); err != nil {
		t.Fatal(err)
	}
	if got.Paths["marker"] != tar.TypeReg || got.Layers[0].Digest != base.Layers[0].Digest {
		t.Fatal("lost registry layer")
	}
	const ref = "registry.test/example:test"
	fresh := func() *Layout {
		l, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	if err := fresh().pull(t.Context(), ref, registryTransport{handler}, cache); err != nil || layers != 1 {
		t.Fatal(layers, err)
	}
	offline := fresh()
	if err := offline.loadReference(cache, ref); err != nil || offline.Paths["marker"] != tar.TypeReg {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, blob(base.Layers[0].Digest)), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if fresh().loadReference(cache, ref) == nil {
		t.Fatal("accepted corrupt cached layer")
	}
	if err := fresh().pull(t.Context(), ref, registryTransport{handler}, cache); err != nil || layers != 2 {
		t.Fatal(layers, err)
	}
}
