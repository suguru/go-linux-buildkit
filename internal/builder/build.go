// Package builder builds a single linux/arm64 image without a daemon.
package builder

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/opencontainers/go-digest"
	"github.com/suguru/go-linux-buildkit/internal/dockerfile"
	"github.com/suguru/go-linux-buildkit/internal/oci"
)

type Options struct {
	Context, Output, Target string
	Bases, Contexts, SSH    map[string]string
	AllowRemote             bool
	BuildArgs               map[string]string
	Secrets                 map[string][]byte
	CacheDir                string
	Pull, Network           bool
	Stdout, Stderr          io.Writer
}

// Resolve symlinks in the existing prefix before creating cache directories.
func canonical(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	prefix := abs
	for {
		resolved, err := filepath.EvalSymlinks(prefix)
		if err == nil {
			suffix, err := filepath.Rel(prefix, abs)
			return filepath.Join(resolved, suffix), err
		}
		if !os.IsNotExist(err) || prefix == filepath.Dir(prefix) {
			return "", err
		}
		if _, statErr := os.Lstat(prefix); statErr == nil {
			return "", err
		}
		prefix = filepath.Dir(prefix)
	}
}

func checkDirectories(opt Options, output string) error {
	roots := []string{opt.Context}
	for _, dir := range opt.Contexts {
		roots = append(roots, dir)
	}
	for _, dir := range roots {
		src, err := canonical(dir)
		if err != nil {
			return err
		}
		root, err := os.Stat(src)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for kind, dest := range map[string]string{"output": output, "cache": opt.CacheDir} {
			if dest == "" {
				continue
			}
			rel, err := filepath.Rel(src, dest)
			if err != nil {
				return err
			}
			if filepath.IsLocal(rel) {
				return fmt.Errorf("%s must be outside context %s", kind, dir)
			}
			// On case-insensitive volumes a different spelling can name the same directory.
			if root != nil {
				for parent := dest; ; parent = filepath.Dir(parent) {
					if info, err := os.Stat(parent); err == nil && os.SameFile(info, root) {
						return fmt.Errorf("%s must be outside context %s", kind, dir)
					}
					if parent == filepath.Dir(parent) {
						break
					}
				}
			}
		}
	}
	return nil
}

var runtimeVersion = func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/goccy/go-linux" {
				if dep.Replace != nil {
					dep = dep.Replace
				}
				return dep.Path + "@" + dep.Version + " " + dep.Sum
			}
		}
	}
	return "unknown"
}()

func Build(ctx context.Context, opt Options) (digest.Digest, error) {
	if opt.Output == "" || opt.Context == "" {
		return "", fmt.Errorf("context and output required")
	}
	src, err := filepath.EvalSymlinks(opt.Context)
	if err != nil {
		return "", err
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return "", err
	}
	output, err := filepath.Abs(opt.Output)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(output))
	if err != nil {
		return "", err
	}
	output = filepath.Join(parent, filepath.Base(output))
	if opt.CacheDir != "" {
		opt.CacheDir, err = canonical(opt.CacheDir)
		if err != nil {
			return "", err
		}
	}
	if err := checkDirectories(opt, output); err != nil {
		return "", err
	}
	if _, err = os.Lstat(output); !os.IsNotExist(err) {
		return "", fmt.Errorf("output must be a new path: %s", output)
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return "", err
	}
	defer root.Close()
	data, err := root.ReadFile("Dockerfile")
	if err != nil {
		return "", err
	}
	globals := dockerfile.Env{}
	steps, err := dockerfile.Plan(data, dockerfile.Options{Overrides: opt.BuildArgs, Globals: globals, External: opt.external, Warnings: opt.Stderr})
	if err != nil {
		return "", err
	}
	ignore, err := ignoredPaths(root)
	if err != nil {
		return "", err
	}
	temp, err := os.MkdirTemp(parent, ".go-linux-buildkit-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	stages := make([]*oci.Layout, steps[len(steps)-1].Stage+1)
	if opt.CacheDir != "" {
		if err := os.MkdirAll(opt.CacheDir, 0700); err != nil {
			return "", err
		}
	}
	resolver := sources{local: sourceTree{root: root, ignore: ignore, index: new(map[string]byte)}, stages: stages, external: map[string]sourceTree{}, images: map[string]*oci.Layout{}, opt: opt, temp: temp}
	defer resolver.close()
	steps, release, err := resolver.plan(ctx, steps)
	if err != nil {
		return "", err
	}
	stageArgs := make([]dockerfile.Env, len(stages))
	var layout *oci.Layout
	cmdSet := false
	for pos, s := range steps {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if s.Op == "FROM" {
			if pos > 0 {
				for _, idx := range release[steps[pos-1].Stage] {
					if err := os.RemoveAll(stages[idx].Dir); err != nil {
						return "", err
					}
					stages[idx] = nil
					stageArgs[idx] = nil
				}
			}
			layout, err = oci.NewWithContext(ctx, filepath.Join(temp, fmt.Sprintf("stage-%d", s.Stage)))
			if err != nil {
				return "", s.Error(err)
			}
			stages[s.Stage] = layout
			cmdSet = false
			stageArgs[s.Stage] = dockerfile.Env{}
			if s.Source >= 0 {
				stageArgs[s.Stage] = maps.Clone(stageArgs[s.Source])
				err = layout.Inherit(stages[s.Source])
			} else if s.Args[0] != "scratch" {
				err = layout.Inherit(resolver.images[s.Args[0]])
			}
			if err != nil {
				return "", s.Error(err)
			}
			continue
		}
		cfg := &layout.Image.Config
		args := stageArgs[s.Stage]
		env := maps.Clone(args)
		for _, pair := range cfg.Env {
			k, v, _ := strings.Cut(pair, "=")
			env[k] = v
		}
		if s.Op == "ARG" {
			if err := s.Declare(args, opt.BuildArgs, globals, env); err != nil {
				return "", s.Error(err)
			}
		} else if err := s.Resolve(env, layout.Shell); err != nil {
			return "", s.Error(err)
		}
		cacheEntry := ""
		var write func(*tar.Writer) error
		switch s.Op {
		case "ARG":
		case "WORKDIR":
			cfg.WorkingDir = absolute(cfg.WorkingDir, s.Args[0])
			write = func(tw *tar.Writer) error { return layout.Parents(tw, strings.TrimPrefix(cfg.WorkingDir, "/")) }
		case "COPY", "ADD":
			src, err := resolver.get(ctx, s.Source, s.External)
			if err != nil {
				return "", s.Error(err)
			}
			if s.Op == "ADD" {
				src, err = resolver.addSource(ctx, &s)
				if err != nil {
					return "", s.Error(err)
				}
			}
			inputs, err := selectInputs(ctx, src, s)
			if err != nil {
				return "", s.Error(err)
			}
			if opt.CacheDir != "" {
				cacheEntry, err = inputs.cachePath(ctx, opt.CacheDir, s, src, layout)
				if err != nil {
					return "", s.Error(err)
				}
			}
			write = func(tw *tar.Writer) error { return inputs.write(ctx, s, src, layout, tw) }
		case "RUN":
			id, err := layout.Save()
			if err != nil {
				return "", s.Error(err)
			}
			// Mounted inputs and network responses are mutable. Never reuse
			// results from these commands, or persist secret-dependent layers.
			runOpt := opt
			if s.Network == "none" {
				runOpt.Network = false
			}
			if opt.CacheDir != "" && len(s.Mounts) == 0 && !runOpt.Network {
				key, err := json.Marshal([]any{"linux/arm64-v4", runtimeVersion, id, s.Args, s.Script, env})
				if err != nil {
					return "", s.Error(err)
				}
				cacheEntry = filepath.Join(opt.CacheDir, "runs", digest.FromBytes(key).Encoded())
			}
			write = func(tw *tar.Writer) error {
				return run(ctx, runOpt, s, env, &resolver, temp, layout.Dir, tw)
			}
		default:
			if err := metadata(layout, s, &cmdSet); err != nil {
				return "", s.Error(err)
			}
		}
		if err = layout.CachedLayer(s.Text, cacheEntry, write); err != nil {
			return "", s.Error(err)
		}
	}
	id, err := layout.Save()
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err = os.Rename(layout.Dir, output); err != nil {
		return "", err
	}
	return id, nil
}

func ignoredPaths(root *os.Root) (*patternmatcher.PatternMatcher, error) {
	for _, name := range []string{"Dockerfile.dockerignore", ".dockerignore"} {
		f, err := root.Open(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		defer f.Close()
		rules, err := ignorefile.ReadAll(f)
		if err != nil {
			return nil, err
		}
		return patternmatcher.New(rules)
	}
	return patternmatcher.New(nil)
}
