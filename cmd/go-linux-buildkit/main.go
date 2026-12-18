package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"

	buildkit "github.com/suguru/go-linux-buildkit"
)

func main() {
	opt := buildkit.Options{Bases: map[string]string{}, Stdout: os.Stdout, Stderr: os.Stderr}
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
	opt.ContextDir = flag.Arg(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	result, err := buildkit.Build(ctx, opt)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(result.ManifestDigest)
}
