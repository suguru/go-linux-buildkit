package oci

import (
	"archive/tar"
	"io"
	"time"

	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// Rewrite only layers created by this build. Imported descriptors stay intact.
func (l *Layout) normalize(d v1.Descriptor) (v1.Descriptor, error) {
	return l.store(d.MediaType, func(w io.Writer) error {
		tw := tar.NewWriter(w)
		return l.readLayer(d, func(r io.Reader) error {
			tr := tar.NewReader(r)
			for {
				h, err := tr.Next()
				if err == io.EOF {
					return tw.Close()
				}
				if err != nil {
					return err
				}
				h.ModTime = *l.Epoch
				h.AccessTime = time.Time{}
				h.ChangeTime = time.Time{}
				for _, key := range []string{"mtime", "atime", "ctime"} {
					delete(h.PAXRecords, key)
				}
				if err = tw.WriteHeader(h); err != nil {
					return err
				}
				if _, err = io.Copy(tw, tr); err != nil {
					return err
				}
			}
		})
	})
}
