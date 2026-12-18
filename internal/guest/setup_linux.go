//go:build ignore

// This program is cross-compiled on demand and runs only in the Linux guest.
package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func number(s string) int {
	n, err := strconv.Atoi(s)
	check(err)
	return n
}

func copyTree(src, dst string, uid, gid int) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == src {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			err = os.Mkdir(target, info.Mode().Perm())
		} else if info.Mode().IsRegular() {
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
			if err != nil {
				return err
			}
			_, err = io.Copy(out, in)
			closeErr := out.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		} else {
			return fmt.Errorf("unsupported cache entry %q", p)
		}
		if err != nil {
			return err
		}
		if uid >= 0 {
			return os.Chown(target, uid, gid)
		}
		return nil
	})
}

func packet(dst io.Writer, src io.Reader) error {
	var n uint32
	if err := binary.Read(src, binary.BigEndian, &n); err != nil {
		return err
	}
	if n == 0 || n > 1<<20 {
		return fmt.Errorf("invalid agent frame")
	}
	if err := binary.Write(dst, binary.BigEndian, n); err != nil {
		return err
	}
	_, err := io.CopyN(dst, src, int64(n))
	return err
}

func main() {
	kind, target := os.Args[1], os.Args[2]
	uid, gid, mode := number(os.Args[3]), number(os.Args[4]), os.FileMode(number(os.Args[5]))
	size, backup := os.Args[6], os.Args[7]
	if kind == "sync" {
		entries, err := os.ReadDir(backup)
		check(err)
		for _, e := range entries {
			check(os.RemoveAll(filepath.Join(backup, e.Name())))
		}
		check(copyTree(target, backup, -1, -1))
		return
	}
	check(os.MkdirAll(filepath.Dir(target), 0755))
	var listener net.Listener
	switch kind {
	case "tmpfs", "cache":
		check(os.MkdirAll(target, 0755))
		options := "mode=1777"
		if size != "0" {
			options += ",size=" + size
		}
		check(syscall.Mount("tmpfs", target, "tmpfs", 0, options))
		if kind == "tmpfs" {
			return
		}
		check(copyTree(backup, target, uid, gid))
	case "ssh":
		l, err := net.Listen("unix", target)
		check(err)
		listener = l
	case "secret":
	default:
		check(fmt.Errorf("unknown operation"))
	}
	check(os.Chown(target, uid, gid))
	check(os.Chmod(target, mode))
	if listener != nil {
		_, err := os.Stdout.Write([]byte{1})
		check(err)
		for {
			conn, err := listener.Accept()
			check(err)
			for packet(os.Stdout, conn) == nil {
				if err := packet(conn, os.Stdin); err != nil {
					break
				}
			}
			conn.Close()
		}
	}
}
