package guest

import (
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	linux "github.com/goccy/go-linux"
)

type Setup struct {
	Kind, Path, Backup, Socket string
	UID, GID, Mode             uint64
	Size                       int64
}

const helperPath = "/.go-linux-mount-helper"

//go:embed setup_linux.go
var source []byte

// Compile only the bundled helper, never a file or command from the context.
var helper = cachedHelper(compileHelper)

// Serialize compilation, but let each waiting build honor its own deadline.
// Only a successful compilation can populate the process-wide cache.
func cachedHelper(compile func(context.Context) ([]byte, error)) func(context.Context) ([]byte, error) {
	gate := make(chan struct{}, 1)
	var binary []byte
	return func(ctx context.Context) ([]byte, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case gate <- struct{}{}:
		}
		defer func() { <-gate }()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if binary == nil {
			data, err := compile(ctx)
			if err != nil {
				return nil, err
			}
			binary = data
		}
		return binary, nil
	}
}

func compileHelper(ctx context.Context) ([]byte, error) {
	dir, err := os.MkdirTemp("", "go-linux-helper-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), source, 0600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", "helper", "main.go")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local", "GO111MODULE=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("compile guest mount helper: %w: %s", err, out)
	}
	return os.ReadFile(filepath.Join(dir, "helper"))
}

func (s Setup) command(vm *linux.Machine, kind string, stderr io.Writer) *linux.Cmd {
	cmd := vm.Command(helperPath, kind, s.Path, strconv.FormatUint(s.UID, 10), strconv.FormatUint(s.GID, 10), strconv.FormatUint(s.Mode, 10), strconv.FormatInt(s.Size, 10), s.Backup)
	cmd.User = "0"
	cmd.Dir = "/"
	cmd.Stderr = stderr
	return cmd
}

// Limit the forwarded agent to identity listing and signing. Changes to
// the host agent (adding/removing keys, locking, etc.) are refused.
func proxyAgent(socket net.Conn, in io.WriteCloser, out io.ReadCloser) {
	defer socket.Close()
	defer in.Close()
	defer out.Close()
	for {
		var n uint32
		if binary.Read(out, binary.BigEndian, &n) != nil || n == 0 || n > 1<<20 {
			return
		}
		msg := make([]byte, n)
		if _, err := io.ReadFull(out, msg); err != nil {
			return
		}
		if msg[0] != 11 && msg[0] != 13 {
			if _, err := in.Write([]byte{0, 0, 0, 1, 5}); err != nil {
				return
			}
			continue
		}
		if binary.Write(socket, binary.BigEndian, n) != nil {
			return
		}
		if _, err := socket.Write(msg); err != nil {
			return
		}
		if binary.Read(socket, binary.BigEndian, &n) != nil || n == 0 || n > 1<<20 {
			return
		}
		if binary.Write(in, binary.BigEndian, n) != nil {
			return
		}
		if _, err := io.CopyN(in, socket, int64(n)); err != nil {
			return
		}
	}
}

func (s Setup) start(ctx context.Context, vm *linux.Machine, stderr io.Writer) error {
	cmd := s.command(vm, s.Kind, stderr)
	if s.Kind != "ssh" {
		return cmd.Run(ctx)
	}
	socket, err := (&net.Dialer{}).DialContext(ctx, "unix", s.Socket)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { socket.Close() })
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(ctx); err != nil {
		return err
	}
	go cmd.Wait()
	var ready [1]byte
	if _, err = io.ReadFull(out, ready[:]); err != nil {
		return fmt.Errorf("start SSH relay: %w", err)
	}
	go proxyAgent(socket, in, out)
	return nil
}
