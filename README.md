# gobsi

`gobsi` builds [OCI](https://github.com/opencontainers/image-spec) **source-container
images** — images whose layers carry the *source* (SRPMs and arbitrary source
directories) that a binary artifact was built from, rather than a runnable
filesystem.

It is a Go rewrite of the [BuildSourceImage](https://github.com/containers/BuildSourceImage)
(BSI) shell tool. Both a CLI and a Go API are provided: the CLI for standalone
use, the `pkg/` API for embedding in other tools.

## What it does

Given one or more inputs, `gobsi` produces an OCI image layout directory:

- **SRPMs** — every `*.src.rpm` found under a directory (recursively) becomes a
  layer, annotated with metadata read from the RPM header (name, version,
  release, epoch, license, build time, pkgid).
- **Extra source directories** — a catch-all for source material not covered by
  the SRPM driver. Each directory's entire tree is packed verbatim (recursively,
  no filtering) into a reproducible tar and added as a layer. Typical contents
  are things like vendored dependencies, patches, build scripts, licenses, or
  the source of software that isn't shipped as an RPM.
- **Source images to merge** — one or more existing OCI source-image layouts
  (built by `gobsi` or BSI). Their layers are copied into the output and
  deduplicated, so the same source is never carried twice. This can be combined
  with fresh SRPM/extra-source inputs, or used on its own to combine several
  existing source images into one.

At least one input (SRPMs, an extra source directory, or an image to merge) is
required. The result is a spec-compliant OCI image layout with `oci-layout`,
`index.json`, and a `blobs/sha256/` store.

### Deduplication

Layers are deduplicated by the checksum of the artifact packed inside them, not
by the outer layer digest. BSI and `gobsi` pack the same artifact into
differently-built layer tars, so their outer digests differ even when the
artifact inside is byte-identical; a registry round-trip can likewise recompress
a layer and change its digest. Keying on the artifact's own checksum sees
through both, where the outer digest would hide the duplicate.

What that checksum covers determines the scope:

- **SRPMs** are keyed on the SRPM file's own hash, which is identical across
  tools, so an SRPM is collapsed whether it was built by `gobsi` or by BSI.
- **Extra sources** are keyed on `gobsi`'s deterministic tar hash, which is
  unique to `gobsi`, so extra sources only deduplicate against other
  `gobsi`-built layers.

Deduplication applies both among freshly built layers and to layers pulled in
via `--merge`. Merged layers come first and stay in their original order, as a
child image keeps its parent's layers intact and appends its own on top; when
the same artifact appears on both sides, the parent's copy is the one kept.

`gobsi` does no network I/O: it does not pull, push, or fetch SRPMs. It operates
purely on local inputs and writes a local OCI layout.

## Install

```sh
go install github.com/konflux-ci/gobsi/cmd/gobsi@latest
```

Or build from source:

```sh
go build -o gobsi ./cmd/gobsi
```

## Usage

```
gobsi -o <output-dir> [-s <srpm-dir>] [-e <extra-src-dir>]... [-m <image-dir>]... [-d]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--output` | `-o` | Output OCI image layout directory (**required**) |
| `--srpm-dir` | `-s` | Directory of `*.src.rpm` files to add (searched recursively) |
| `--extra-src-dir` | `-e` | Extra source directory to add as a layer |
| `--merge` | `-m` | Source OCI image layout directory to merge (layers are deduplicated) |
| `--debug` | `-d` | Enable debug logging |

`--extra-src-dir` and `--merge` may each be repeated to add several.

### Examples

Build from a directory of SRPMs:

```sh
gobsi -s ./srpms -o ./source-image
```

Build from extra source directories:

```sh
gobsi -e ./vendored-sources -e ./patches -o ./source-image
```

Combine both:

```sh
gobsi -s ./srpms -e ./vendored-sources -o ./source-image
```

Merge existing source images into a fresh build, deduplicating shared source:

```sh
gobsi -s ./srpms -m ./base-source-image -o ./source-image
```

Combine several existing source images into one, with no fresh inputs:

```sh
gobsi -m ./source-image-a -m ./source-image-b -o ./combined-source-image
```

The output directory can then be consumed by any OCI-aware tool, e.g.:

```sh
skopeo copy oci:./source-image docker://registry.example.com/app:latest-source
```

## Library API

The build logic lives in `pkg/` and can be called directly:

```go
import "github.com/konflux-ci/gobsi/pkg/gobsi"

err := gobsi.BuildSourceImage(gobsi.BuildConfig{
    SRPMDir:   "./srpms",
    ExtraDirs: []string{"./vendored-sources"},
    MergeDirs: []string{"./base-source-image"},
    OutputDir: "./source-image",
})
```

## Implementation notes

- **Source types** (`internal/source`) — each input kind produces `Artifact`s with
  their own `DriverName` (`rpm_dir`, `extra_src_dir`) and metadata. SRPM metadata
  is read from the RPM header via
  [`cavaliergopher/rpm`](https://github.com/cavaliergopher/rpm); the whole file
  is also hashed so every artifact carries a checksum.
- **OCI layout** (`internal/oci`) — builds the layout, per-artifact gzip-compressed
  layer tars, config, manifest, and index using the official
  [`opencontainers/image-spec`](https://github.com/opencontainers/image-spec)
  Go types. Each layer tar mirrors the content layout BSI produces
  (`blobs/sha256/<checksum>` plus a `<driver>/` symlink), with normalized modes,
  zeroed mtimes/ownership, deterministic ordering, and deterministic gzip
  encoding, so builds are reproducible (see [Reproducibility](#reproducibility)).
  The layer descriptor digest covers the compressed blob; the image
  config's diff ID covers the uncompressed tar.
- **Artifact metadata** is emitted as `source.artifact.*` OCI descriptor
  annotations on each layer.
- **Merging** (`internal/oci/merge.go`) — loads an existing OCI source-image layout,
  copies its layer blobs into the output, and recovers each layer's inner
  artifact hash (decompressing gzip layers, whether gobsi or another tool
  compressed them) so it can be deduplicated against everything already added.

### Reproducibility

Layer tars are written deterministically: entries are ordered depth-first by
path segment, mtimes and ownership are zeroed, directory/file modes are
normalized, and gzip headers contain no build-time data. The same inputs yield
byte-identical uncompressed tars, and so identical diff IDs. The compressed
layer blobs, and so the layer digests, are byte-identical when built with the
same Go toolchain; Go does not guarantee identical `compress/gzip` output
across releases.

## Development and Testing

### Requirements

- A Go toolchain.
- For the integration test only: `rpmbuild` and `tar` on `PATH`. It skips itself
  when either is missing, so unit tests run anywhere.

### Repository layout

```
cmd/gobsi         CLI entry point
internal/oci      OCI layout, layer tars, config/manifest/index, image merging
internal/pathutil path-segment ordering for deterministic tars
internal/source   source drivers: SRPM and extra-source-dir → Artifacts
pkg/gobsi         build orchestration (the public API)
test/integration  end-to-end build test
```

### Testing

```sh
go test ./...                      # run the whole suite
go test ./pkg/... ./internal/...   # unit tests only (no external tools needed)
go test ./test/integration         # integration test only (needs rpmbuild and tar)
```

The suite has two layers:

- **Unit tests** live next to the code in `pkg/`. They need no external tools.
- **Integration test** (`test/integration`) exercises a full build end to end.
  It builds a real SRPM with `rpmbuild`, runs the build via the API, and
  inspects the resulting OCI layout. It **skips** itself if `rpmbuild` or `tar`
  is unavailable.
