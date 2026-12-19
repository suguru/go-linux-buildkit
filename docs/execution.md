# Dockerfile planning and guest execution

[Design overview](README.md) · [Layer format](oci.md)

## Frontend

Use the Go [BuildKit Dockerfile parser](https://pkg.go.dev/github.com/moby/buildkit/frontend/dockerfile/parser) and typed instruction package as libraries. The module pins the BuildKit version. Parsing an instruction does not imply that the builder can execute it.

Read the default Dockerfile from the context root. Resolve global arguments and stage dependencies before booting a machine. Expand stage-local instructions using the inherited configuration at execution time. Reject unsupported instructions and flags with their source locations.

| Instruction | Effect |
| --- | --- |
| `FROM scratch` or `FROM base` | Start a new stage from scratch, a bound image or an earlier named stage. Use `AS name` to name the result. |
| `WORKDIR path` | Resolve relative to the current directory, initially the base working directory or `/`. Create missing directories and persist the absolute path. |
| `COPY file /absolute/path` | Copy selected files or directory contents, respecting ignore rules and ownership and mode overrides. Resolve relative destinations from WORKDIR. |
| `ENV KEY=value` | Replace an expanded value by key for subsequent commands and the exported image. |
| `RUN command` | Execute via the image shell, defaulting to `/bin/sh -c`. Let the guest shell expand variables. |
| `RUN ["program","arg"]` | Pass arguments directly. Never invoke the host shell. |
| `CMD` and `ENTRYPOINT` | Accept shell commands and JSON arrays. Persist defaults without executing them. Setting ENTRYPOINT clears an inherited CMD unless the stage supplied its own CMD. |

Apply Docker ignore rules to context COPY, ADD and bind inputs. Use a rooted filesystem handle and reject traversal, absolute sources and symlink escapes. Check destination parents against the image tree. Reject unsupported symlink traversal. Never mount the entire host context into a guest.

## Step transaction

Stage state consists of a verified base, ordered committed layers, a path index, runtime configuration and history. Keep command output separate from image data.

1. Derive a candidate state from the last committed state. For COPY and WORKDIR, create changes directly against the path index. This also works on scratch without a shell.
2. For RUN, check the offline result cache before writing image metadata. On a miss, materialize a private [OCI layout](oci.md) for the committed state. Open it with `oci.Load`, then call `linux.New` with the image and networking disabled by default. Use a fresh machine per RUN so processes and temporary mounts cannot carry over.
3. Capture a baseline after machine initialization. For unmounted commands without interpreter scripts, reuse file hashes indexed by verified layer DiffID and tar entry order. Always read the final contents. Recreate visible hard-link groups in the writable overlay and restore parent directory timestamps before starting the command. This keeps writes through one link visible through the other names. Use `vm.Command` with the effective environment, directory and user. Connect stdout and stderr to build logs and call `Run(ctx)`. Do not run the base entrypoint. A missing executable fails the step.
4. On success, ensure child processes have stopped before capturing changes. Reuse the guest filesystem handle for the second scan and layer capture. Hash each linked file once per scan. Emit the entire hard-link group when a member changes, including when one name moves. Fail the step if a file changes between the scan and serialization. Commit the delta and history together. Close guest filesystem handles, machine and image in that order on every path.
5. On cancellation, nonzero exit or capture failure, discard candidate state and temporary output. Include the instruction location and exit code when available. Publish only after the final step succeeds.

Fresh boots cost time but force each RUN to depend only on persisted image state. Benchmark boot, scan and serialization separately before reusing machines.

## Runtime integration checks

Use the [go-linux API](https://pkg.go.dev/github.com/goccy/go-linux@v0.2.0) behind a small adapter. Before promising metadata fidelity, verify that the guest filesystem exposes ownership, hard-link identity and timestamps, and test process cleanup with a background writer. Treat gaps as release blockers for affected cases.

Test with no Docker installation, no socket, no external network and an isolated temporary image cache. Include a failing RUN after a successful COPY, a canceled command, and a second RUN that reads a previous result. Assert that failures leave no published image. Limit the initial implementation to trusted build inputs pending isolation and resource-limit testing.

## Multi-stage builds

Resolve stage references to earlier immutable results. Walk the plan backwards from the target to mark dependencies, then execute ready stages with a bounded worker count. Track consumers and release an intermediate stage after its final user completes. Each stage has a private OCI layout. Publish only the selected layout. FROM a prior stage inherits its filesystem and configuration. `COPY --from=name` or `COPY --from=0` reads files and directories from the source stage root. The path index tracks the layer and original entry supplying each visible file, so a hard link can retain its data after the original path is removed. Named directories and external images are resolved separately from the stage graph. Test that build tools, environment variables and unrelated layers stay out of a final scratch stage.


## Layer reuse

With a configured cache directory, hash resolved copy instructions, parent filesystem DiffIDs, workdir and selected input metadata and contents. For stage sources use the source DiffIDs. For a linked copy without an ownership override, omit the parent DiffIDs because the destination starts empty. For an offline RUN without mounts, hash a versioned platform key, parent manifest digest, resolved command and effective environment. Skip RUN result caching for network or mount access. Store a digest and tar together by atomic rename. Verify the digest on reuse and apply the cached layer through the same path index as a new layer.
