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
	"slices"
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

// Every dependency precedes its consumer, so a reverse pass finds the
// complete set of stages needed to produce the requested image.
func requiredStages(steps []dockerfile.Step, target string) ([]bool, error) {
	last := steps[len(steps)-1].Stage
	selected := last
	if target != "" {
		selected = -1
		for _, s := range steps {
			if s.Op == "FROM" && strings.EqualFold(s.Name, target) {
				selected = s.Stage
				break
			}
		}
		if selected < 0 {
			return nil, fmt.Errorf("unknown target stage %q", target)
		}
	}
	needed := make([]bool, last+1)
	needed[selected] = true
	for i := len(steps) - 1; i >= 0; i-- {
		s := steps[i]
		if !needed[s.Stage] {
			continue
		}
		for _, index := range s.Depends {
			if index >= 0 {
				needed[index] = true
			}
		}
		if s.Source >= 0 {
			needed[s.Source] = true
		}
	}
	return needed, nil
}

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
	if rel, err := filepath.Rel(src, output); err != nil || filepath.IsLocal(rel) {
		return "", fmt.Errorf("output must be outside context")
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
	needed, err := requiredStages(steps, opt.Target)
	if err != nil {
		return "", err
	}
	stages := make([]*oci.Layout, len(needed))
	if opt.CacheDir != "" {
		if err := os.MkdirAll(opt.CacheDir, 0700); err != nil {
			return "", err
		}
		cache, err := filepath.Abs(opt.CacheDir)
		if err != nil {
			return "", err
		}
		cache, err = filepath.EvalSymlinks(cache)
		if err != nil {
			return "", err
		}
		if rel, err := filepath.Rel(src, cache); err != nil || filepath.IsLocal(rel) {
			return "", fmt.Errorf("cache must be outside context")
		}
		opt.CacheDir = cache
	}
	resolver := sources{local: sourceTree{root: root, ignore: ignore}, stages: stages, external: map[string]sourceTree{}, opt: opt, temp: temp}
	defer resolver.close()
	stageArgs := make([]dockerfile.Env, len(needed))
	var layout *oci.Layout
	cmdSet := false
	for pos := 0; pos < len(steps); pos++ {
		s := steps[pos]
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !needed[s.Stage] {
			continue
		}
		if s.Op == "FROM" {
			if layout != nil {
				if _, err = layout.Save(); err != nil {
					return "", err
				}
			}
			layout, err = oci.New(filepath.Join(temp, fmt.Sprintf("stage-%d", s.Stage)))
			if err != nil {
				return "", s.Error(err)
			}
			stages[s.Stage] = layout
			cmdSet = false
			stageArgs[s.Stage] = dockerfile.Env{}
			if s.Source >= 0 {
				stageArgs[s.Stage] = maps.Clone(stageArgs[s.Source])
				err = layout.Import(stages[s.Source].Dir)
			} else if s.Args[0] != "scratch" {
				base, ok := opt.Bases[s.Args[0]]
				if ok {
					err = layout.Import(base)
				} else if opt.Pull {
					err = layout.Pull(ctx, s.Args[0])
				} else {
					return "", s.Error(fmt.Errorf("unbound base %q (use --base or --pull)", s.Args[0]))
				}
			}
			if err != nil {
				return "", s.Error(err)
			}
			if len(layout.OnBuild) > 0 {
				triggers, err := opt.triggers(s, layout.OnBuild)
				if err != nil {
					return "", s.Error(err)
				}
				layout.OnBuild = nil
				steps = slices.Insert(steps, pos+1, triggers...)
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
				key, err := json.Marshal([]any{"linux/arm64-v2", id, s.Args, s.Script, env})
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
