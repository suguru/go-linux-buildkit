# go-linux-buildkit

Build layered Linux arm64 images from a Dockerfile without Docker. The CLI parses instructions using BuildKit libraries, executes each `RUN` in a fresh [go-linux](https://github.com/goccy/go-linux) machine and writes a self-contained OCI image layout.

## Try it locally

Use Go 1.27.4 or newer. From the repository root, cross-compile the example for the guest and build an image with no external base.

```sh
work=$(mktemp -d)
mkdir "$work/context"
cp examples/hello/Dockerfile "$work/context"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o "$work/context/hello" ./examples/hello
go run ./cmd/go-linux-buildkit build --output "$work/out" "$work/context"
```

The [Dockerfile](examples/hello/Dockerfile) copies a static binary into scratch. Its first RUN writes a file. The next RUN reads it in a new guest and prints `hello from go-linux`. The CLI then prints the manifest digest. The directory `$work/out` contains `oci-layout`, `index.json` and `blobs/sha256/`.

For a Dockerfile starting with `FROM base`, supply an existing OCI layout with one Linux arm64 manifest. The output must be a new path with an existing parent. Keep the output and cache outside the main context and all named build contexts. The builder checks these paths after resolving symlinks.

```sh
go run ./cmd/go-linux-buildkit build --base base=./base-oci --output ./out ./context
```

## Multi-stage builds

Name a stage with `AS` and use it as a base to inherit its files and image configuration. To export just an artifact, start a fresh stage and copy the file from the earlier stage.

```dockerfile
FROM base AS build
RUN echo hello > /message

FROM scratch
COPY --from=build /message /message
```

Here `base` must supply `/bin/sh` through a local `--base base=./base-oci` binding. The final image contains only `/message`. You can also write `COPY --from=0 /message /message`. Stage numbers start at zero. Source paths resolve from the stage root regardless of its `WORKDIR`.

The last stage is the default output. Use `build --target build` or set `Options.Target` to `"build"` to export the intermediate stage. The builder validates the entire Dockerfile and runs only the selected stage and its dependencies.

## Use from another Go module

Import the module root as `buildkit`. To use a local checkout before a release, run these commands in the consuming module, adjusting the checkout path.

```sh
go mod edit -replace=github.com/suguru/go-linux-buildkit=../go-linux-buildkit
go get github.com/suguru/go-linux-buildkit@v0.0.0
```

This program builds the same example context as the CLI. Save it as `main.go` and run `go run . "$work/context" "$work/library-out"` with a new output path.

```go
package main

import (
    "context"
    "fmt"
    "log"
    "os"

    buildkit "github.com/suguru/go-linux-buildkit"
)

func main() {
    if len(os.Args) != 3 {
        log.Fatal("usage: example CONTEXT OUTPUT")
    }
    result, err := buildkit.Build(context.Background(), buildkit.Options{
        ContextDir: os.Args[1],
        OutputDir:  os.Args[2],
        Stdout:     os.Stdout,
        Stderr:     os.Stderr,
    })
    if err != nil {
        log.Fatal(err)
    }
    fmt.Println(result.OutputDir, result.Platform, result.ManifestDigest)
}
```

For `FROM base`, add `Bases: map[string]string{"base": "./base-oci"}` to the options. Omit either writer to discard that stream. Pass a cancelable context to interrupt guest execution. The caller owns the output directory after a successful build.

## Build options

The default build uses local inputs and keeps guest networking off. The CLI and library expose the same controls.

| CLI | Go option | Effect |
| --- | --- | --- |
| `--base name=path` | `Bases` | Bind a base to a local OCI layout. Local bindings take precedence over pulls. |
| `--jobs N` | `Jobs` | Limit parallel stages (default 1). |
| `--offline` | `Offline` | Use cached registry references with network options disabled. |
| `--no-cache` | `NoCache` | Bypass step result caching. |
| `--progress quiet\|plain\|json`, `--profile` | `Progress`, `StageLog` | Report timing, cache hits and stage output. |
| `--source-date-epoch seconds` | `SourceDateEpoch` | Set modification times for new layer entries. |
| `--target name` | `Target` | Export a named stage. |
| `--build-arg NAME=value` | `BuildArgs` | Override a declared build argument. |
| `--pull` | `Pull` | Allow anonymous registry pulls for unbound bases and copy or mount sources, selecting Linux arm64. |
| `--network` | `Network` | Allow guest commands to reach public network destinations through go-linux. |
| `--allow-private-host github.com` | `AllowPrivateHosts` | Let guest commands reach an exact hostname at a private address, on any port. Requires `--network`. Repeat for each host, including redirect targets. |
| `--cache-dir path` | `CacheDir` | Persist layer results and cache mounts in a trusted directory outside the context. |
| `--build-context name=path` | `Contexts` | Bind a local directory for `COPY --from` or mount inputs. |
| `--allow-remote` | `AllowRemote` | Allow the host to fetch HTTP(S) and Git sources for `ADD`. |
| `--ssh id=socket` | `SSH` | Provide a Unix SSH agent socket for an explicit SSH mount. |
| `--secret id=NAME,src=FILE` | `Secrets` | Supply file contents by ID. The Go API accepts `map[string][]byte`. |

For example, place this Dockerfile beside a directory named `public` in `./context`.

```dockerfile
ARG BASE=alpine:3.22
FROM ${BASE} AS build
ARG VERSION=dev
WORKDIR /site
COPY public/ ./
RUN echo "$VERSION" > version.txt

FROM scratch
COPY --from=build /site /www
```

```sh
go run ./cmd/go-linux-buildkit build --pull --build-arg VERSION=1.0 \
  --cache-dir ./cache --output ./out ./context
```

The host downloads the base image. The guest can run this example offline. A second build can reuse the cached layers with a new output path.

## Supported Dockerfile syntax

- Declare global `ARG` values before `FROM` for base selection. Redeclare them inside a stage to use them there. Derived stages inherit declared arguments. `ENV` takes precedence and persists in the image. Shell-form commands expand variables in the guest. JSON command arguments remain literal.
- `# syntax=docker/dockerfile:1` and versioned 1.x variants use the pinned local parser. `# check` accepts BuildKit skip and error options for parser checks and shell-form CMD and ENTRYPOINT warnings. External frontends and the full BuildKit lint suite are outside this subset.
- `FROM --platform=$BUILDPLATFORM` and `$TARGETPLATFORM` resolve to `linux/arm64`. The matching OS, architecture, OS version and variant arguments are available globally. Redeclare them with `ARG` inside a stage. Other architectures cannot execute in this guest.
- `COPY` accepts multiple sources, recursive globs, directory contents, heredocs, symbolic links and hard links. Use `--from` with an earlier stage, named directory, bound OCI image or public image. Relative destinations resolve against `WORKDIR`. A trailing slash indicates a directory.
- `COPY --parents` retains source paths after an optional `/./` pivot. `COPY` and `ADD` support `--exclude`, independent layers with `--link`, octal or symbolic `--chmod`, and `--chown` with numeric IDs or names from the destination image. Copies never follow host symlinks. Direct context links to ignored or outside paths are rejected.
- `ADD` extracts local tar archives, including gzip, bzip2, XZ and Zstandard. Use `--unpack=false` to keep the archive. Remote HTTP downloads default to keeping the file. Use `--unpack=true` to extract or `--checksum=sha256:…` to verify the download.
- Git `ADD` accepts a single public HTTP(S) URL ending in `.git` or a `git://` URL, with optional `#ref:subdir`, commit checksum and `--keep-git-dir=true`. The host needs Git for this operation. Submodules and authenticated Git fetches are unsupported.
- `RUN`, `CMD` and `ENTRYPOINT` accept shell and JSON forms. `SHELL` replaces the default `["/bin/sh","-c"]`. A standalone RUN heredoc can start with a shebang to select an image interpreter.
- `USER` applies to subsequent commands and the exported configuration. `LABEL`, `EXPOSE`, `VOLUME` and `STOPSIGNAL` set image metadata. Volume declarations do not create build-time mounts.
- `MAINTAINER` sets the image author. `HEALTHCHECK` stores runtime probe settings, including `NONE`. `ONBUILD` registers instructions for the next consuming stage or build. Imported triggers execute once, before that stage's own instructions. Triggered copies and bind mounts can reference earlier stages in the consuming Dockerfile. Health checks, triggers and custom shells use Docker configuration extensions in the OCI config.

### Guest isolation

`RUN --network=none` disables guest networking for the step even with `--network`. The default mode follows the build setting. The guest supports `--security=sandbox`. Host network namespaces, privileged `--security=insecure` and required CDI devices are unavailable and produce errors. Optional device requests proceed without a device.

### Temporary RUN inputs

```dockerfile
RUN --mount=type=bind,source=src,target=/src cat /src/message > /message
RUN --mount=type=cache,id=packages,target=/cache echo ready > /cache/status
RUN --mount=type=secret,id=token,required test -s /run/secrets/token
```

Bind mounts expose a filtered directory from the context or a `from=` source, read-only by default. Writes to writable binds are discarded. Cache mounts can be seeded from a directory. Shared and locked caches persist with `--cache-dir`. Locked caches serialize users of the same ID. Private caches are scoped to one build.

```dockerfile
RUN --mount=type=tmpfs,target=/scratch,size=64m test -d /scratch
RUN --mount=type=bind,from=build,source=/dist,target=/in ls /in
RUN --mount=type=ssh,required test -S "$SSH_AUTH_SOCK"
```

The host Go toolchain compiles a bundled Linux arm64 helper on demand for tmpfs, SSH and custom mount ownership. The guest uses this helper to set up mounts before filesystem capture. Custom cache ownership uses a writable tmpfs copy and supports regular files and directories. Each such mount takes an exclusive lock. The helper copies changes into a separate directory and the host exchanges it with the previous directory after successful guest capture. This requires a filesystem supporting atomic directory exchange on Linux or macOS. Each mount commits independently. Ordinary writable cache mounts remain live during the command. Secret files use new paths in the disposable guest, or `env=NAME` to supply an environment variable. Mount contents are excluded from exported layers.

Supply `--ssh default="$SSH_AUTH_SOCK"` only to trusted builds. The forwarded agent can list identities and sign data for guest processes. It cannot add or remove keys.

Use trusted Dockerfiles, bases and caches. Keep secret source files outside the context. A command can still print a secret or write it to another file. Avoid passing secrets through build arguments.

### Caching and OCI export

Use a dedicated, trusted cache directory outside every build context. The first build below refreshes the registry reference. The second resolves the last cached reference locally. Both commands require a new output path.

```sh
go run ./cmd/go-linux-buildkit build --pull --jobs 2 --progress plain \
  --cache-dir ./cache --output ./first ./context
go run ./cmd/go-linux-buildkit build --offline --profile --progress json \
  --cache-dir ./cache --output ./second ./context 2>events.jsonl
go run ./cmd/go-linux-buildkit du --cache-dir ./cache
```

- **Registry images.** With `--pull`, the builder checks the registry for each distinct reference once per build. It shares verified layer blobs across references and downloads missing or damaged layers. Local bindings take precedence. With `--offline`, a missing or corrupt cached image fails the build. Tags may be stale until refreshed. Offline mode requires `--cache-dir` and rejects `--pull`, `--allow-remote` and `--network`.
- **Step results.** COPY, ADD and offline RUN instructions without mounts can reuse layers. The RUN key covers filesystem DiffIDs, user, working directory, environment, resolved command, script, platform and go-linux version. Changing a label alone preserves a hit. Hits skip intermediate OCI serialization, guest execution and command output. The builder rebuilds truncated or damaged result entries. Use `--no-cache` to bypass step results and file hash indexes while retaining cache mounts and registry policy.
- **Guest capture.** Fresh guests reuse file hashes from verified image layers during the initial scan of ordinary RUN commands. Mounted commands and interpreter scripts use a full baseline scan. All commands still scan the filesystem and check file contents after execution. Runtime mounts and guest network files are excluded. Special files and extended attributes remain outside the supported subset.
- **Cache management.** `du` reports file counts and logical bytes for step results, file hash indexes and registry data. `go run ./cmd/go-linux-buildkit prune --cache-dir ./cache` deletes these entries, including offline registry images. Both commands exclude mutable cache mounts. Pruning fails while another build holds the cache lock. There is no automatic eviction.
- **Reproducibility.** Set `--source-date-epoch 1700000000` or export `SOURCE_DATE_EPOCH` for the CLI to fix timestamps in newly generated layers. The flag takes precedence. The Go API accepts a `*time.Time` in `SourceDateEpoch`. The builder sets timestamps while streaming new tar entries. With a fixed epoch, changing only a local input file’s modification time preserves its COPY cache hit. Imported layers retain their original bytes. Pin base images and control other sources of variability, such as timestamps written into file contents by guest commands.

### Progress and parallelism

`--jobs` limits concurrent stages and defaults to one. Stages wait for their base, copy and mount dependencies, including inherited ONBUILD triggers. A stage failure cancels its siblings. The builder publishes only the selected output after all required stages succeed. Independent stages can finish in any order. Use locked mounts for shared mutable data that needs serialization.

`--progress plain` prints stage numbers, Dockerfile lines, durations and cache hits on stderr. With parallel plain output, command logs include stage and stream labels. `--progress json` writes newline-delimited JSON on stderr and keeps stdout for the manifest digest. Log records contain command output, which may include sensitive values. `--profile` adds wall times for intermediate serialization, guest startup, setup, baseline capture, command execution, cache sync, final scan and diff serialization. Phase timings are included in step totals. Stage numbers start at zero.

The Go API provides serialized `Progress` and `StageLog` callbacks. `Progress` receives all phases. `StageLog` replaces the standard RUN output writers when set. Copy log bytes before retaining them.

## Verify

`go test ./...` runs offline once Go dependencies are cached. The integration test sources BusyBox from go-linux, imports a local base, builds and reloads the image in a fresh machine, and checks both command output and file deletion. Run `go vet ./...` for static checks.

Run `go test ./internal/builder -run '^$' -bench 'Benchmark(Build|ReproducibleCopy)' -benchmem` to measure multi-stage copies, large contexts, warm cache hits, large guest filesystems, repeated guest commands, parallel execution, and a 16 MiB reproducible COPY.

Run `go test ./internal/guest -run '^$' -bench 'BenchmarkGuest(Scan|Diff)' -benchmem` to measure the final filesystem scan and tar serialization separately with 1,000 small files, 500 hard-link pairs or two 8 MiB files. Guest startup, fixture setup and layer export are outside the timed loop. The metadata benchmarks also cover removing a directory with 20,000 files and changing, renaming or retaining links among 10,000 hard-link pairs.

See the [design docs](docs/README.md) for package boundaries and planned work.

### Optional integration checks

- `go test -tags integration ./internal/builder -run 'Test(SSHForwarding|GitAdd)'` runs local agent and Git fixtures using a Unix socket and loopback networking.
- `go test -tags buildkit ./internal/builder -run TestBuildKitComparison -v` uses a separately configured `buildctl` and BuildKit daemon. It records the versions and platform and compares file contents, permissions, ownership and runtime configuration for the scratch, ONBUILD and parallel stage fixtures.
- `go test -tags buildkit ./internal/builder -run TestBuildKitRunComparison -v` also requires a BuildKit worker capable of executing Linux arm64 binaries. It supplies the same BusyBox fixture to both builders and checks deletions, symbolic links, hard-link groups, contents and image configuration.

## License

[MIT](LICENSE) © 2026 Suguru Namura
