package oci

import (
	"archive/tar"
	"io"
	"maps"
	"time"
)

// LayerWriter lets instruction handlers stream entries while Layout owns
// timestamp policy, finalization and hashing of the complete tar stream.
type LayerWriter interface {
	io.Writer
	WriteHeader(*tar.Header) error
}

type epochWriter struct {
	*tar.Writer
	epoch time.Time
}

func (w epochWriter) WriteHeader(h *tar.Header) error {
	// Preserve the caller's metadata, including any shared source PAX records.
	header := *h
	header.ModTime = w.epoch
	header.AccessTime = time.Time{}
	header.ChangeTime = time.Time{}
	if len(h.PAXRecords) > 0 {
		header.PAXRecords = maps.Clone(h.PAXRecords)
		for _, key := range []string{"mtime", "atime", "ctime"} {
			delete(header.PAXRecords, key)
		}
	}
	return w.Writer.WriteHeader(&header)
}
