package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	buildkit "github.com/suguru/go-linux-buildkit"
	"github.com/suguru/go-linux-buildkit/internal/cache"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "du" || os.Args[1] == "prune") {
		fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
		dir := fs.String("cache-dir", "", "trusted cache directory")
		fs.Parse(os.Args[2:])
		if *dir == "" || fs.NArg() != 0 {
			fs.Usage()
			os.Exit(2)
		}
		usage, err := cache.Inspect(*dir, os.Args[1] == "prune")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, u := range usage {
			fmt.Printf("%s\t%d files\t%d bytes\n", u.Kind, u.Files, u.Bytes)
		}
		return
	}
	opt := buildkit.Options{Bases: map[string]string{}, Stdout: os.Stdout, Stderr: os.Stderr}
	flag.IntVar(&opt.Jobs, "jobs", 1, "maximum concurrent stages")
	flag.BoolVar(&opt.Offline, "offline", false, "use cached registry images without network access")
	flag.BoolVar(&opt.NoCache, "no-cache", false, "bypass step result caches")
	progress := flag.String("progress", "quiet", "quiet, plain or json")
	profile := flag.Bool("profile", false, "report per-phase guest timings")
	epoch := flag.String("source-date-epoch", os.Getenv("SOURCE_DATE_EPOCH"), "timestamp for new layer entries (Unix seconds)")
	opt.Contexts = map[string]string{}
	opt.SSH = map[string]string{}
	flag.BoolVar(&opt.AllowRemote, "allow-remote", false, "allow remote ADD sources")
	binding := func(dest map[string]string) func(string) error {
		return func(v string) error {
			key, path, ok := strings.Cut(v, "=")
			if !ok || key == "" || path == "" {
				return fmt.Errorf("expected name=path")
			}
			dest[key] = path
			return nil
		}
	}
	flag.Func("build-context", "name=directory for COPY or RUN mounts", binding(opt.Contexts))
	flag.Func("ssh", "id=path to an SSH agent socket", binding(opt.SSH))
	opt.BuildArgs = map[string]string{}
	opt.Secrets = map[string][]byte{}
	flag.BoolVar(&opt.Pull, "pull", false, "pull unbound bases from public registries")
	flag.BoolVar(&opt.Network, "network", false, "allow RUN to reach public network destinations")
	flag.Func("allow-private-host", "exact hostname RUN may reach at private addresses (repeatable, requires --network)", func(v string) error {
		opt.AllowPrivateHosts = append(opt.AllowPrivateHosts, v)
		return nil
	})
	flag.StringVar(&opt.CacheDir, "cache-dir", "", "persistent build cache outside context")
	flag.Func("build-arg", "NAME=value (repeatable)", func(v string) error {
		k, value, ok := strings.Cut(v, "=")
		if k == "" || !ok {
			return fmt.Errorf("expected NAME=value")
		}
		opt.BuildArgs[k] = value
		return nil
	})
	flag.Func("secret", "id=NAME,src=FILE (repeatable)", func(v string) error {
		name, file, ok := strings.Cut(v, ",src=")
		id, hasID := strings.CutPrefix(name, "id=")
		if !ok || !hasID || id == "" || file == "" {
			return fmt.Errorf("expected id=NAME,src=FILE")
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		opt.Secrets[id] = data
		return nil
	})
	flag.StringVar(&opt.Target, "target", "", "named stage to export (default last stage)")
	flag.StringVar(&opt.OutputDir, "output", "", "new OCI layout directory outside the context")
	flag.Func("base", "name=path to a local linux/arm64 OCI layout", func(v string) error {
		name, dir, ok := strings.Cut(v, "=")
		if !ok || name == "" || dir == "" || name == "scratch" {
			return fmt.Errorf("expected name=path")
		}
		opt.Bases[name] = dir
		return nil
	})
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: go-linux-buildkit build [options] --output path context")
		fmt.Fprintln(os.Stderr, "       go-linux-buildkit du|prune --cache-dir path")
		flag.PrintDefaults()
	}
	if len(os.Args) < 2 || os.Args[1] != "build" {
		flag.Usage()
		if len(os.Args) == 2 && (os.Args[1] == "--help" || os.Args[1] == "-h") {
			return
		}
		os.Exit(2)
	}
	flag.CommandLine.Parse(os.Args[2:])
	if flag.NArg() != 1 || opt.OutputDir == "" {
		flag.Usage()
		os.Exit(2)
	}
	if opt.Jobs < 1 || (*progress != "quiet" && *progress != "plain" && *progress != "json") {
		fmt.Fprintln(os.Stderr, "expected positive --jobs and --progress=quiet|plain|json")
		os.Exit(2)
	}
	if *epoch != "" {
		seconds, err := strconv.ParseInt(*epoch, 10, 64)
		if err != nil || seconds < 0 {
			fmt.Fprintln(os.Stderr, "invalid source date epoch")
			os.Exit(2)
		}
		t := time.Unix(seconds, 0).UTC()
		opt.SourceDateEpoch = &t
	}
	if *profile || *progress != "quiet" {
		enc := json.NewEncoder(os.Stderr)
		if *progress == "json" {
			opt.Stderr = jsonLog{enc}
			opt.StageLog = func(stage int, stream string, p []byte) {
				_ = enc.Encode(map[string]any{"stage": stage, "stream": stream, "log": string(p)})
			}
		} else if opt.Jobs > 1 {
			opt.StageLog = func(stage int, stream string, p []byte) { fmt.Fprintf(os.Stderr, "[stage %d %s] %s", stage, stream, p) }
		}
		opt.Progress = func(e buildkit.Event) {
			if e.Phase != "step" && !*profile {
				return
			}
			if *progress == "json" {
				_ = enc.Encode(e)
				return
			}
			status := ""
			if e.Cached {
				status = " CACHED"
			}
			fmt.Fprintf(os.Stderr, "[stage %d line %d] %s %s%s %s\n", e.Stage, e.Line, e.Op, e.Phase, status, e.Duration.Round(time.Microsecond))
		}
	}
	opt.ContextDir = flag.Arg(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	result, err := buildkit.Build(ctx, opt)
	stop()
	if err != nil {
		fmt.Fprintln(opt.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(result.ManifestDigest)
}

type jsonLog struct{ enc *json.Encoder }

func (w jsonLog) Write(p []byte) (int, error) {
	if err := w.enc.Encode(map[string]string{"log": string(p)}); err != nil {
		return 0, err
	}
	return len(p), nil
}
