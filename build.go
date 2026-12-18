// Package buildkit builds linux/arm64 OCI images from trusted local Dockerfiles.
// RUN instructions execute in go-linux guests without Docker or a daemon.
package buildkit

import (
	"context"
	"io"

	"github.com/opencontainers/go-digest"
	"github.com/suguru/go-linux-buildkit/internal/builder"
)

// Options specifies an image build. Relative paths resolve against
// the calling process's working directory.
type Options struct {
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
		Context: opts.ContextDir, Target: opts.Target, Output: opts.OutputDir, Bases: opts.Bases,
		Contexts: opts.Contexts, AllowRemote: opts.AllowRemote, SSH: opts.SSH,
		BuildArgs: opts.BuildArgs, Secrets: opts.Secrets, CacheDir: opts.CacheDir, Pull: opts.Pull, Network: opts.Network,
		Stdout: opts.Stdout, Stderr: opts.Stderr,
	})
	if err != nil {
		return Result{}, err
	}
	return Result{OutputDir: opts.OutputDir, Platform: "linux/arm64", ManifestDigest: id}, nil
}
