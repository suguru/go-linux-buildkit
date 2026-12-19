# Layer capture and OCI export

[Design overview](README.md) · [Guest execution](execution.md)

## Preserve the base

Read the [OCI layout](https://specs.opencontainers.org/image-spec/image-layout/) directly. Accept one Linux arm64 image manifest with uncompressed, gzip or zstd OCI tar layers. Reject ambiguous selections, unsupported media types, invalid paths and mismatched sizes or digests. Check the config platform and verify each uncompressed layer against its DiffID.

Keep original layer blobs and descriptors in order. Apply them to a logical path index for planning. Preserve inherited configuration, including environment, user, working directory, entrypoint and command. Resolve inherited ONBUILD triggers in the consuming stage. Scratch starts with no layers and an empty configuration.

Keep the original blobs separately from the machine's boot image. A merged guest filesystem cannot reconstruct the original compressed bytes or layer boundaries.

## Capture only instruction changes

For RUN, walk the guest with `vm.FS(ctx)` before and after execution. Compare these two views to avoid recording boot-time changes. Use slash-separated relative names, inspect links without following them, and skip virtual mounts such as `proc`, `sys` and `dev`. Exclude runtime-injected hosts, hostname and resolver files from the delta. Preserve their underlying base entries. Document writes to those paths as unsupported.

Index type, mode, ownership, modification time, link target and content digest. Hash regular files and verify changed content again while streaming the layer. Overlayfs can report separate lower and upper inode numbers for two names of a newly linked file. After guest processes stop, check ambiguous link groups by temporarily assigning distinct modification times in the disposable guest. Names sharing an inode observe the same final value. Restore access and modification times before writing the layer. Fail on unsupported file types.

Convert changes into an [OCI changeset](https://specs.opencontainers.org/image-spec/layer/).

| Change | Tar entries |
| --- | --- |
| Add or modify `app/file` | Full replacement entry with metadata and content |
| Remove `app/file` | Empty regular file `app/.wh.file` |
| Remove directory `app` | One root-level `.wh.app`, omitting redundant child deletions |
| Replace directory `app` with a file | `.wh.app` followed by the new `app` file |

Apply whiteouts to lower layers only, including opaque directory markers in imported layers. Reject literal reserved whiteout names in new content. Emit parents before children and hard-link targets before references. Use stable ordering and omit host-specific tar fields. Never extract untrusted tar paths directly onto the host.

## Assemble and publish

1. Stream each nonempty changeset as an uncompressed tar blob. Compute SHA-256 over the complete stream, including tar padding. With a fixed source date epoch, rewrite the timestamps of new entries before the tar writer serializes them. The uncompressed layer digest and DiffID coincide. For a compressed base layer, the descriptor hashes stored bytes and the DiffID hashes uncompressed tar bytes.
2. Update [image configuration](https://specs.opencontainers.org/image-spec/config/) with the final runtime settings and ordered `rootfs.diff_ids`. Append history for each operation after FROM. Mark metadata-only or unchanged steps with `empty_layer: true` and add no layer. If base history is absent, omit history or synthesize an entry per base layer before appending.
3. Serialize config once. Hash and store those exact bytes. Build a [manifest](https://specs.opencontainers.org/image-spec/manifest/) with schema version 2, the config descriptor and all layer descriptors in application order. Store it by digest. Each descriptor carries media type, digest and byte size.
4. Write `oci-layout` with `imageLayoutVersion` set to `1.0.0`, `index.json` with the platform-qualified manifest descriptor, and all reachable blobs under `blobs/sha256/<hex>`. Stage in a sibling directory, verify the graph, then rename into a new destination without replacing existing output.

## Acceptance tests

- Recompute every digest and size with an independent reader. Corrupt one compressed blob and confirm import fails before guest startup.
- Reapply layers from scratch and compare contents, permissions, ownership, links and deletions. Verify an ENV-only change preserves the layer list.
- Remove access to the base layout and load the output with `oci.Load` using an empty cache. Boot a fresh machine and run the [example](README.md#first-working-build). This catches missing blobs and accidental dependencies on the build guest.
