# Repository Guidelines

`go-linux-buildkit` uses `go-linux` to build layered Linux images from Dockerfiles and export them in OCI format. **Building and exporting images must work without Docker.** Do not require the Docker CLI, daemon, or socket. Use BuildKit as a reference for Dockerfile behavior.

## Project Structure

The proposed layout keeps `go.mod` at the root and separates three responsibilities.

- `internal/dockerfile/` parses instructions and reports errors with source locations.
- `internal/builder/` executes `RUN` instructions through `go-linux`, tracks filesystem changes across stages, and updates image configuration.
- `internal/oci/` writes layer blobs, image configuration, manifests, and the image index.

Keep CLI argument handling in `cmd/go-linux-buildkit/`. Place tests beside their packages and small Dockerfiles with matching build contexts under `testdata/`.

## Build and Development

Once the Go module and packages exist, run these commands from the root.

- `go build ./...` compiles all packages.
- `go test ./...` runs the test suite.
- `go vet ./...` checks for common Go mistakes.
- `go run ./cmd/go-linux-buildkit --help` shows available options once the CLI exists.

## Coding Style

Run `gofmt -w <file.go>` on changed Go files. Use tabs for indentation, lowercase package names, and mixed-case identifiers such as `writeManifest`.

## Testing and Compatibility

Use Go’s `testing` package in `*_test.go` files. Name tests after observable behavior, such as `TestCopyPreservesFileMode`. No coverage threshold is configured.

- Test valid and malformed Dockerfile instructions. Report unsupported instructions explicitly.
- Run an end-to-end build without Docker installed or a Docker socket mounted. Use a fixture with a shell and `RUN echo hello > /message`. Verify that the exported image contains `/message` with the expected contents.
- For OCI exports, verify descriptor sizes and digests, then apply layers in order and check the resulting filesystem.
- Keep BuildKit comparisons optional and separate from the default test suite. Compare files and image configuration for the same fixture and record the BuildKit version and target platform.

## Commits and Pull Requests

No Git history is available yet. Use short, imperative subjects such as `Preserve file modes in COPY layers`. Describe the behavior change, link related issues, list test results, and disclose known differences from BuildKit.
