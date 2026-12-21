package guest

import (
	"context"
	"fmt"
	"time"

	linux "github.com/goccy/go-linux"
)

type linkGroups map[[2]uint64][]string

// Overlayfs can report the lower inode for an existing file and the upper
// inode for a new hard link to it. Check incomplete link groups only after
// image processes stop, in the disposable guest, before emitting the diff.
func resolveOverlayLinks(ctx context.Context, f *linux.FS, after tree, groups linkGroups) error {
	type inode = [2]uint64
	if len(groups) < 2 {
		return nil
	}
	// Equal metadata is only a candidate filter. Two different files can
	// have identical bytes, modes, timestamps and link counts.
	candidates := map[entry]map[inode]string{}
	for id, paths := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := paths[0]
		e := after[name]
		if uint64(len(paths)) >= e.links {
			continue
		}
		e.inode = inode{}
		if candidates[e] == nil {
			candidates[e] = map[inode]string{}
		}
		candidates[e][id] = name
	}
	for meta, names := range candidates {
		if len(names) < 2 {
			continue
		}
		// Give each apparent inode a distinct temporary mtime. Real aliases
		// observe the same final value. Read every value before restoring times.
		stamps := map[int64]inode{}
		saved := map[string]time.Time{}
		for id, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			info, err := f.Lstat(name)
			if err != nil {
				return err
			}
			stat, ok := info.Sys().(*linux.FileStat)
			if !ok {
				return fmt.Errorf("missing metadata for %s", name)
			}
			saved[name] = stat.Atime
			stamp := int64(len(stamps) + 1)
			stamps[stamp] = id
			if err := f.Chtimes(name, stat.Atime, time.Unix(stamp, 0)); err != nil {
				return err
			}
		}
		for id, name := range names {
			info, err := f.Lstat(name)
			if err != nil {
				return err
			}
			shared, ok := stamps[info.ModTime().Unix()]
			if !ok {
				return fmt.Errorf("unstable timestamp for %s", name)
			}
			for _, path := range groups[id] {
				e := after[path]
				e.inode = shared
				after[path] = e
			}
		}
		for name, atime := range saved {
			if err := f.Chtimes(name, atime, meta.modified); err != nil {
				return err
			}
		}
	}
	return nil
}
