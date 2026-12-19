package oci

import (
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"

	"github.com/opencontainers/go-digest"
)

// FileHash identifies the original regular entry, including through a hard
// link whose original name has since been replaced or removed.
func (l *Layout) FileHash(name string, size int64) ([32]byte, bool) {
	ref, ok := l.files[name]
	return ref.hash, ok && ref.size == size && ref.hash != [32]byte{}
}

// A snapshot is a sequence of SHA-256 hashes in regular tar entry order.
// The verified DiffID binds the order and content. The leading checksum
// covers both that identity and the payload so damaged indexes are misses.
type snapshot struct {
	path   string
	key    digest.Digest
	cached []byte
	data   []byte
	buf    []byte
}

func (l *Layout) snapshot(id digest.Digest) *snapshot {
	s := &snapshot{key: id}
	if l.SnapshotDir == "" || id.Validate() != nil {
		return s
	}
	s.path = filepath.Join(l.SnapshotDir, digest.FromString("file-hashes-v1:"+id.String()).Encoded())
	data, err := os.ReadFile(s.path)
	if err == nil && len(data) >= 32 && len(data)%32 == 0 && bytes.Equal(data[:32], s.checksum(data[32:])) {
		s.cached = data[32:]
	}
	return s
}

func (s *snapshot) checksum(data []byte) []byte {
	h := sha256.New()
	h.Write([]byte(s.key))
	h.Write(data)
	return h.Sum(nil)
}

func (s *snapshot) read(r io.Reader) ([32]byte, error) {
	var sum [32]byte
	if len(s.cached) >= len(s.data)+32 {
		copy(sum[:], s.cached[len(s.data):])
	} else {
		if s.buf == nil {
			s.buf = make([]byte, 32*1024)
		}
		h := sha256.New()
		if _, err := io.CopyBuffer(h, r, s.buf); err != nil {
			return sum, err
		}
		h.Sum(sum[:0])
	}
	s.data = append(s.data, sum[:]...)
	return sum, nil
}

// This optional index can always be regenerated from the layer.
func (s *snapshot) save() {
	if s.path == "" || len(s.data) == len(s.cached) {
		return
	}
	dir := filepath.Dir(s.path)
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	f, err := os.CreateTemp(dir, "pending-")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(s.checksum(s.data)); err == nil {
		_, err = f.Write(s.data)
	}
	if closeErr := f.Close(); err == nil && closeErr == nil {
		_ = os.Rename(f.Name(), s.path)
	}
}
