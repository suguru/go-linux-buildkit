package builder

import "golang.org/x/sys/unix"

func exchangeCache(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }
