package builder

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
	"github.com/suguru/go-linux-buildkit/internal/dockerfile"
)

func (r *sources) addSource(ctx context.Context, s *dockerfile.Step) (sourceTree, error) {
	var empty sourceTree
	for _, arg := range s.Args[:len(s.Args)-1] {
		if !strings.Contains(arg, "://") {
			continue
		}
		if !r.opt.AllowRemote {
			return empty, fmt.Errorf("remote ADD requires --allow-remote")
		}
		if len(s.Args) != 2 || len(s.Inline) > 0 {
			return empty, fmt.Errorf("remote ADD requires one source")
		}
		u, err := url.Parse(arg)
		if err != nil || u.User != nil || u.Host == "" {
			return empty, fmt.Errorf("invalid remote URL")
		}
		dir, err := os.MkdirTemp(r.temp, "add-")
		if err != nil {
			return empty, err
		}
		var excludes []string
		if strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), ".git") || u.Scheme == "git" {
			ref, sub, _ := strings.Cut(u.Fragment, ":")
			u.Fragment = ""
			if s.Unpack != nil {
				return empty, fmt.Errorf("--unpack is not valid for Git")
			}
			if err := checkout(ctx, dir, u.String(), ref, s.Checksum); err != nil {
				return empty, err
			}
			if !s.KeepGit {
				excludes = []string{".git"}
			}
			if sub == "" {
				sub = "."
			}
			if !fs.ValidPath(sub) || strings.HasPrefix(sub, ".git/") {
				return empty, fmt.Errorf("invalid Git subdirectory")
			}
			s.Args[0] = sub
		} else {
			if s.KeepGit || u.Scheme != "https" && u.Scheme != "http" {
				return empty, fmt.Errorf("invalid HTTP ADD options")
			}
			name := path.Base(u.Path)
			if name == "." || name == "/" {
				name = "download"
			}
			if !fs.ValidPath(name) {
				return empty, fmt.Errorf("invalid download filename")
			}
			if err := download(ctx, arg, filepath.Join(dir, name), s.Checksum); err != nil {
				return empty, err
			}
			s.Args[0] = name
			if s.Unpack == nil {
				no := false
				s.Unpack = &no
			}
		}
		ignore, err := patternmatcher.New(excludes)
		if err != nil {
			return empty, err
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return empty, err
		}
		tree := sourceTree{root: root, ignore: ignore}
		r.mu.Lock()
		r.external["\x00"+dir] = tree
		r.mu.Unlock()
		return tree, nil
	}
	if s.Checksum != "" || s.KeepGit {
		return empty, fmt.Errorf("--checksum and --keep-git-dir require a remote source")
	}
	return r.local, nil
}

func download(ctx context.Context, raw, dst, checksum string) error {
	if checksum != "" {
		d, err := digest.Parse(checksum)
		if err != nil || d.Algorithm() != digest.SHA256 {
			return fmt.Errorf("expected sha256 checksum")
		}
	}
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP ADD: %s", resp.Status)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	h := digest.SHA256.Digester()
	_, err = io.Copy(io.MultiWriter(f, h.Hash()), resp.Body)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if checksum != "" && h.Digest().String() != checksum {
		return fmt.Errorf("ADD checksum mismatch")
	}
	if modified, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		return os.Chtimes(dst, modified, modified)
	}
	return nil
}

func checkout(ctx context.Context, dir, remote, ref, checksum string) error {
	if ref == "" {
		ref = "HEAD"
	}
	if strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, ": \t\n") {
		return fmt.Errorf("invalid Git reference")
	}
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_ALLOW_PROTOCOL=https:http:git", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := git("init", "-q"); err != nil {
		return err
	}
	if _, err := git("fetch", "--depth=1", "--", remote, ref); err != nil {
		return err
	}
	if _, err := git("checkout", "--detach", "FETCH_HEAD"); err != nil {
		return err
	}
	if checksum != "" {
		hash, err := git("rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if len(checksum) < 7 || !strings.HasPrefix(hash, checksum) {
			return fmt.Errorf("Git checksum mismatch")
		}
	}
	return nil
}
