// Package buildkit builds linux/arm64 OCI images from trusted local Dockerfiles.
// RUN instructions execute in go-linux guests without Docker or a daemon.
package buildkit

import (
	"context"
	"io"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/suguru/go-linux-buildkit/internal/builder"
)

// Event describes a completed step or guest phase. Durations are wall time.
type Event = builder.Event

// Options specifies an image build. Relative paths resolve against
// the calling process's working directory.
type Options struct {
	// Jobs bounds independent stages. Zero defaults to one.
	Jobs int
	// Progress receives serialized events without command text or build arguments.
	Progress func(Event)
	// StageLog optionally receives RUN output instead of Stdout and Stderr.
	// Calls are serialized. Copy the byte slice to retain it after return.
	StageLog func(stage int, stream string, data []byte)
	// SourceDateEpoch fixes modification times in newly generated layers.
	SourceDateEpoch *time.Time
	// NoCache bypasses COPY, ADD and RUN result caches.
	NoCache bool
	// Offline resolves unbound images from CacheDir and forbids network options.
	Offline bool
	// ContextDir contains Dockerfile and the files available to COPY.
	ContextDir string
	// Target selects a named stage. An empty target builds the last stage.
	Target string
	// OutputDir must be a new path outside ContextDir with an existing parent.
	OutputDir string
	// Bases maps FROM names to local OCI layout directories.
	// FROM scratch needs no mapping.
	Bases map[string]string
	// Contexts binds names to local directories for COPY and RUN mounts.
	Contexts map[string]string
	// AllowRemote permits HTTP and Git ADD inputs.
	AllowRemote bool
	// SSH binds agent IDs to explicitly supplied Unix sockets.
	SSH map[string]string
	// BuildArgs overrides declared ARG defaults.
	BuildArgs map[string]string
	// Secrets provides values by ID for RUN secret mounts.
	Secrets map[string][]byte
	// CacheDir enables persistent COPY, ADD and RUN results and cache mounts outside ContextDir.
	CacheDir string
	// Pull permits anonymous registry pulls for unbound base images.
	Pull bool
	// Network permits RUN to access public network destinations.
	Network bool
	// AllowPrivateHosts lists exact hostnames that RUN may reach even when they
	// resolve to private addresses, as names behind a VPN can. Requires Network.
	AllowPrivateHosts []string
	// Stdout and Stderr receive RUN output. Nil discards the respective stream.
	Stdout, Stderr io.Writer
}

// Result identifies the published OCI image.
type Result struct {
	// OutputDir is the layout directory as supplied in Options.
	OutputDir string
	// Platform is the target OS and architecture, currently "linux/arm64".
	Platform string
	// ManifestDigest identifies the manifest referenced by index.json.
	ManifestDigest digest.Digest
}

// Build reads ContextDir/Dockerfile and publishes a self-contained OCI layout
// in OutputDir on success. It returns a zero Result on failure.
// Cancel ctx to interrupt a running guest or stop between instructions.
func Build(ctx context.Context, opts Options) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	id, err := builder.Build(ctx, builder.Options{
		StageLog: opts.StageLog, Jobs: opts.Jobs, Progress: opts.Progress, SourceDateEpoch: opts.SourceDateEpoch, NoCache: opts.NoCache, Offline: opts.Offline,
		Context: opts.ContextDir, Target: opts.Target, Output: opts.OutputDir, Bases: opts.Bases,
		Contexts: opts.Contexts, AllowRemote: opts.AllowRemote, SSH: opts.SSH,
		BuildArgs: opts.BuildArgs, Secrets: opts.Secrets, CacheDir: opts.CacheDir, Pull: opts.Pull, Network: opts.Network,
		AllowPrivateHosts: opts.AllowPrivateHosts,
		Stdout:            opts.Stdout, Stderr: opts.Stderr,
	})
	if err != nil {
		return Result{}, err
	}
	return Result{OutputDir: opts.OutputDir, Platform: "linux/arm64", ManifestDigest: id}, nil
}
