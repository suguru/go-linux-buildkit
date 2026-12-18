//go:build integration

package builder

import (
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise an isolated agent socket without consulting the developer's agent.
func TestSSHForwarding(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "agent-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "agent.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		c, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(20 * time.Second))
		var frame [5]byte
		_, err = io.ReadFull(c, frame[:])
		if err == nil && frame == [5]byte{0, 0, 0, 1, 11} {
			_, err = c.Write([]byte{0, 0, 0, 5, 12, 0, 0, 0, 0})
		}
		done <- err
	}()
	opt := Options{Context: t.TempDir(), SSH: map[string]string{"default": socket}}
	write(t, opt.Context, "main.go", []byte(`package main
import("net";"os";"io";"bytes")
func main(){
 c,err:=net.Dial("unix",os.Getenv("SSH_AUTH_SOCK"));if err!=nil{panic(err)}
 defer c.Close()
 c.Write([]byte{0,0,0,1,11})
 data:=make([]byte,9)
 if _,err=io.ReadFull(c,data);err!=nil||!bytes.Equal(data,[]byte{0,0,0,5,12,0,0,0,0}){panic("agent failed")}
}`))
	cmd := exec.Command("go", "build", "-o", "check", "main.go")
	cmd.Dir = opt.Context
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0", "GO111MODULE=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	build(t, opt, "FROM scratch\nCOPY check /check\nRUN --mount=type=ssh,required [\"/check\"]\n")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestGitAdd(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	write(t, repo, "hello", []byte("ok"))
	git("add", "hello")
	git("-c", "user.email=test@localhost", "-c", "user.name=test", "commit", "-qm", "fixture")
	rev := git("rev-parse", "HEAD")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var prefix [4]byte
				if _, err := io.ReadFull(conn, prefix[:]); err != nil {
					return
				}
				var size int
				for _, b := range prefix {
					size = size*16 + bytes.IndexByte([]byte("0123456789abcdef"), b)
				}
				if size < 4 || size > 4096 {
					return
				}
				if _, err := io.CopyN(io.Discard, conn, int64(size-4)); err != nil {
					return
				}
				cmd := exec.Command("git", "upload-pack", repo)
				cmd.Stdin = conn
				cmd.Stdout = conn
				cmd.Run()
			}()
		}
	}()
	opt := Options{Context: t.TempDir(), AllowRemote: true}
	out := build(t, opt, "FROM scratch\nADD --checksum="+rev+" git://"+listener.Addr().String()+"/repo.git /repo\n")
	file(t, out, "repo/hello", "ok")
}
