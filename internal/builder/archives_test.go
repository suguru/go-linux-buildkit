package builder

import (
	"archive/tar"
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	"github.com/ulikunitz/xz"
)

type archiveHTTP []byte

func (data archiveHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{Request: req, StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func TestRemoteAddAndCompression(t *testing.T) {
	opt := Options{Context: t.TempDir(), AllowRemote: true}
	var raw, x, z bytes.Buffer
	tw := tar.NewWriter(&raw)
	if err := tw.WriteHeader(&tar.Header{Name: "hello", Mode: 0644, Size: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("yes")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	xw, err := xz.NewWriter(&x)
	if err != nil {
		t.Fatal(err)
	}
	zw, err := zstd.NewWriter(&z)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []io.WriteCloser{xw, zw} {
		if _, err := w.Write(raw.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	write(t, opt.Context, "archive.xz", x.Bytes())
	write(t, opt.Context, "archive.zst", z.Bytes())
	old := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: archiveHTTP(x.Bytes())}
	defer func() { http.DefaultClient = old }()
	recipe := "FROM scratch\nADD archive.zst /z\nADD archive.xz /x\nADD --unpack=false archive.xz /packed\nADD --checksum=" + digest.FromBytes(x.Bytes()).String() + " --unpack=true https://example.test/archive /remote\n"
	out := build(t, opt, recipe)
	for _, name := range []string{"remote", "x", "z"} {
		file(t, out, name+"/hello", "yes")
	}
	file(t, out, "packed", x.String())
	write(t, opt.Context, "Dockerfile", []byte(strings.Replace(recipe, digest.FromBytes(x.Bytes()).String(), digest.FromString("bad").String(), 1)))
	opt.Output = filepath.Join(t.TempDir(), "out")
	if _, err := Build(t.Context(), opt); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatal(err)
	}
	if _, err := os.Stat(opt.Output); !os.IsNotExist(err) {
		t.Fatal("published invalid digest")
	}
}
