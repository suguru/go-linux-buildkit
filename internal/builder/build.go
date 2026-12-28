// Package builder builds a single linux/arm64 image without a daemon.
package builder

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/opencontainers/go-digest"
	"github.com/suguru/go-linux-buildkit/internal/cache"
	"github.com/suguru/go-linux-buildkit/internal/dockerfile"
	"github.com/suguru/go-linux-buildkit/internal/oci"
)

type Options struct {
	StageLog                func(int, string, []byte)
	Offline                 bool
	SourceDateEpoch         *time.Time
	Jobs                    int
	Progress                func(Event)
	phase                   func(string, time.Duration)
	Context, Output, Target string
	Bases, Contexts, SSH    map[string]string
	AllowRemote             bool
	BuildArgs               map[string]string
	Secrets                 map[string][]byte
	CacheDir                string
	Pull, Network, NoCache  bool
	AllowPrivateHosts       []string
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

// Reject addresses and patterns, which go-linux rules would also accept.
func validHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || strings.Trim(label, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") != "" {
			return false
		}
	}
	return true
}

func Build(ctx context.Context, opt Options) (digest.Digest, error) {
	if opt.SourceDateEpoch != nil {
		t := opt.SourceDateEpoch.UTC().Truncate(time.Second)
		if t.Unix() < 0 || t.Year() > 9999 {
			return "", fmt.Errorf("invalid source date epoch")
		}
		opt.SourceDateEpoch = &t
	}
	if opt.Offline && (opt.CacheDir == "" || opt.Pull || opt.Network || opt.AllowRemote) {
		return "", fmt.Errorf("offline requires a cache directory and disables pull, network and remote ADD")
	}
	if len(opt.AllowPrivateHosts) > 0 && !opt.Network {
		return "", fmt.Errorf("private hosts require network access")
	}
	for _, host := range opt.AllowPrivateHosts {
		if !validHost(host) {
			return "", fmt.Errorf("invalid private host %q: expected an exact hostname without a scheme, port or wildcard", host)
		}
	}
	if opt.Jobs < 0 {
		return "", fmt.Errorf("jobs must be positive")
	}
	if opt.Jobs == 0 {
		opt.Jobs = 1
	}
	opt.synchronize()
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
		lock, err := cache.Lock(opt.CacheDir, false)
		if err != nil {
			return "", err
		}
		defer lock.Close()
	}
	resolver := sources{local: sourceTree{root: root, ignore: ignore, index: new(contextIndex)}, stages: stages, external: map[string]sourceTree{}, images: map[string]*oci.Layout{}, opt: opt, temp: temp}
	defer resolver.close()
	for _, s := range steps {
		if s.Op == "RUN" || s.Op == "ONBUILD" {
			resolver.indexFiles = true
			break
		}
	}
	groups, deps, err := resolver.plan(ctx, steps)
	if err != nil {
		return "", err
	}
	active := make([]bool, len(groups))
	for i, g := range groups {
		active[i] = len(g) > 0
	}
	stageArgs := make([]dockerfile.Env, len(stages))
	target := len(groups) - 1
	var id digest.Digest
	var exportStart time.Time
	err = schedule(ctx, opt.Jobs, deps, active, func(worker context.Context, i int) error {
		if err := resolver.execute(worker, groups[i], stageArgs, globals); err != nil {
			return err
		}
		if i == target {
			exportStart = time.Now()
			digest, err := stages[i].Save()
			if err != nil {
				return err
			}
			id = digest
		}
		return nil
	}, func(i int) error {
		dir := stages[i].Dir
		stages[i] = nil
		stageArgs[i] = nil
		return os.RemoveAll(dir)
	})
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err = os.Rename(stages[target].Dir, output); err != nil {
		return "", err
	}
	if opt.Progress != nil {
		opt.Progress(Event{Stage: target, Op: "EXPORT", Phase: "step", Duration: time.Since(exportStart)})
	}
	return id, nil
}

func (resolver *sources) execute(ctx context.Context, steps []dockerfile.Step, stageArgs []dockerfile.Env, globals dockerfile.Env) error {
	opt, temp, stages := resolver.opt, resolver.temp, resolver.stages
	var layout *oci.Layout
	var err error
	cmdSet := false
	for _, s := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := time.Now()
		report := func(phase string, d time.Duration, cached bool) {
			if opt.Progress != nil {
				opt.Progress(Event{Stage: s.Stage, Line: s.Line, Op: s.Op, Phase: phase, Duration: d, Cached: cached})
			}
		}
		if s.Op == "FROM" {
			layout, err = oci.NewWithContext(ctx, filepath.Join(temp, fmt.Sprintf("stage-%d", s.Stage)))
			if err != nil {
				return s.Error(err)
			}
			resolver.configureIndex(layout)
			layout.Epoch = opt.SourceDateEpoch
			stages[s.Stage] = layout
			cmdSet = false
			stageArgs[s.Stage] = dockerfile.Env{}
			if s.Source >= 0 {
				stageArgs[s.Stage] = maps.Clone(stageArgs[s.Source])
				err = layout.Inherit(stages[s.Source])
			} else if s.Args[0] != "scratch" {
				resolver.mu.Lock()
				base := resolver.images[s.Args[0]]
				resolver.mu.Unlock()
				err = layout.Inherit(base)
			}
			if err != nil {
				return s.Error(err)
			}
			report("step", time.Since(start), false)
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
				return s.Error(err)
			}
		} else if err := s.Resolve(env, layout.Shell); err != nil {
			return s.Error(err)
		}
		cacheEntry := ""
		var write func(oci.LayerWriter) error
		switch s.Op {
		case "ARG":
		case "WORKDIR":
			cfg.WorkingDir = absolute(cfg.WorkingDir, s.Args[0])
			write = func(tw oci.LayerWriter) error { return layout.Parents(tw, strings.TrimPrefix(cfg.WorkingDir, "/")) }
		case "COPY", "ADD":
			src, err := resolver.get(ctx, s.Source, s.External)
			if err != nil {
				return s.Error(err)
			}
			if s.Op == "ADD" {
				src, err = resolver.addSource(ctx, &s)
				if err != nil {
					return s.Error(err)
				}
			}
			inputs, err := selectInputs(ctx, src, s)
			if err != nil {
				return s.Error(err)
			}
			if opt.CacheDir != "" && !opt.NoCache {
				cacheEntry, err = inputs.cachePath(ctx, opt.CacheDir, s, src, layout)
				if err != nil {
					return s.Error(err)
				}
			}
			write = func(tw oci.LayerWriter) error { return inputs.write(ctx, s, src, layout, tw) }
		case "RUN":
			// Mounted inputs and network responses are mutable. Never reuse
			// results from these commands, or persist secret-dependent layers.
			runOpt := opt
			if opt.StageLog != nil {
				runOpt.Stdout = stageWriter{opt.StageLog, s.Stage, "stdout"}
				runOpt.Stderr = stageWriter{opt.StageLog, s.Stage, "stderr"}
			}
			runOpt.phase = func(name string, d time.Duration) { report(name, d, false) }
			if s.Network == "none" {
				runOpt.Network = false
			}
			if opt.CacheDir != "" && !opt.NoCache && len(s.Mounts) == 0 && !runOpt.Network {
				key, err := json.Marshal([]any{"linux/arm64-v6", runtimeVersion, layout.Image.RootFS, cfg.User, cfg.WorkingDir, cfg.Env, s.Args, s.Script, env})
				if err != nil {
					return s.Error(err)
				}
				cacheEntry = filepath.Join(opt.CacheDir, "runs", digest.FromBytes(key).Encoded())
			}
			write = func(tw oci.LayerWriter) error {
				startSave := time.Now()
				if _, err := layout.Save(); err != nil {
					return err
				}
				report("materialize", time.Since(startSave), false)
				return run(ctx, runOpt, s, env, resolver, temp, layout, tw)
			}
		default:
			if err := metadata(layout, s, &cmdSet); err != nil {
				return s.Error(err)
			}
		}
		if cacheEntry != "" && opt.SourceDateEpoch != nil {
			key := fmt.Sprintf("epoch:%d:%s", opt.SourceDateEpoch.Unix(), filepath.Base(cacheEntry))
			cacheEntry = filepath.Join(filepath.Dir(cacheEntry), digest.FromString(key).Encoded())
		}
		cached := cacheEntry != ""
		if cached {
			build := write
			write = func(tw oci.LayerWriter) error { cached = false; return build(tw) }
		}
		// Never persist supplemental indexes for uncached commands with
		// mutable inputs (including secret and network mounts).
		snapshots := layout.SnapshotDir
		if s.Op == "RUN" && cacheEntry == "" {
			layout.SnapshotDir = ""
		}
		err = layout.CachedLayer(s.Text, cacheEntry, write)
		layout.SnapshotDir = snapshots
		if err != nil {
			return s.Error(err)
		}
		report("step", time.Since(start), cached)
	}
	return nil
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
