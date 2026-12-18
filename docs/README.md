# Docker-free image builder design

**Status** — The builder supports multi-stage Dockerfiles. See the [quickstart and supported subset](../README.md) for current behavior. This design also covers planned extensions.

Build a Linux image from a Dockerfile and a local context, then hand the resulting OCI directory directly to a consumer such as go-compose. **Use go-linux for every RUN.** The normal build and test paths require no Docker executable, daemon, socket, BuildKit service, or host shell for executing Dockerfile commands.

## First working build

Supply a local OCI layout containing a Linux arm64 image with `/bin/sh` and `cat`. The context contains a file named `message` with the text `hello` and this Dockerfile.

```dockerfile
FROM base
WORKDIR /app
COPY message /app/message
ENV PREFIX=guest
RUN echo "$PREFIX: $(cat message)" > /result
CMD ["/bin/cat", "/result"]
```

With the CLI installed, run this from the directory containing the context and base layout.

```sh
go-linux-buildkit build --base base=./alpine-oci --output ./out ./context
```

Here `--base` binds a Dockerfile name to a local image. An unbound name fails unless `--pull` is enabled. The output must be a new directory outside the context. Load it in a new go-linux machine, run its entrypoint, and expect `guest: hello`. The base remains usable and unchanged.

## Architecture

| Component | Responsibility | Output |
| --- | --- | --- |
| Module root (`buildkit`) | Expose `Build(ctx, Options)` to Go callers | `Result` with output directory, platform and manifest digest |
| `cmd/go-linux-buildkit` | Validate paths, bind bases, stream progress, handle cancellation | Build request and exit status |
| `internal/dockerfile` | Parse and validate the whole recipe | Ordered operations with source ranges |
| `internal/builder` | Maintain stage state and commit successful operations | Image config and ordered layer references |
| `internal/guest` | Boot go-linux, run a command, observe filesystem changes | Exit status and filesystem delta |
| `internal/oci` | Verify inputs, store blobs, assemble and publish images | Self-contained OCI layout |

Keep the builder callable from Go. Pass a context, input paths, base bindings, output path and log writers. Return the published path, platform and manifest digest. The CLI owns flag parsing and process exit.

## Compatibility boundary

Target the supported subset of [Dockerfile semantics](https://docs.docker.com/reference/dockerfile/). BuildKit is an optional comparison tool. The first release does not expose its daemon API, accept arbitrary frontends or implement its cache protocol.

Target `linux/arm64`, matching [go-linux v0.2.0](https://github.com/goccy/go-linux/tree/v0.2.0). Keep registry access separate from guest networking. With `--pull`, the registry client selects the platform manifest and streams its original layers through the OCI verifier.

## Delivery order

1. **Prove the image round trip.** Implement [layer and OCI handling](oci.md). Build from scratch with COPY and CMD, validate with an independent reader, and load a fixture containing a static arm64 executable.
2. **Prove guest execution.** Implement [the execution model](execution.md). Run the example above offline, followed by a second RUN that removes a file. Confirm the first layer still contains it and the final filesystem does not.
3. **Extend compatibility.** Compare the [supported instructions](../README.md#supported-dockerfile-syntax) with BuildKit. Keep registry pulls, guest network access and persistent caching independently configurable.

For each supported feature, compare the final filesystem and runtime configuration against an optional BuildKit reference build. Record the reference version, platform and base digest. Different tar ordering or timestamps can produce different image digests.
