# Releasing

## Overview

`tomei` releases are built and published by [goreleaser](https://goreleaser.com/) via GitHub Actions. Pushing a `v*` tag runs CI and a goreleaser snapshot build (a dry run). The GitHub Release is published by running the Release workflow manually (`workflow_dispatch`) on that tag after its CI has passed.

## Targets

goreleaser cross-compiles for the following platforms:

- linux/amd64
- linux/arm64
- darwin/arm64

Each archive contains the `tomei` binary, `LICENSE`, `NOTICE`, and `README.md`. SHA-256 checksums are generated for all archives.

## Version Information

The following values are injected at build time via `-ldflags`:

| Variable | Source |
|----------|--------|
| `main.version` | Git tag (e.g. `0.1.0`) |
| `main.commit` | Short commit hash |
| `main.buildDate` | Build timestamp |

These are the same variables used by `make build`.

## Release Flow

### 1. Tag and push (dry run)

Release tags are signed:

```bash
git tag -s v0.1.0 -m "v0.1.0"
git push origin v0.1.0
```

The tag push triggers `.github/workflows/release.yaml`:

1. CI runs (build, test, lint, integration test, E2E)
2. On CI success, goreleaser runs `release --snapshot`: archives are built but nothing is published

### 2. Publish the release

Run the Release workflow on the tag (`workflow_dispatch`, `dry-run: false`):

```bash
gh workflow run release.yaml --ref v0.1.0 -f dry-run=false
```

It verifies that the CI of the tag push has passed, then goreleaser builds the archives and publishes the GitHub Release. The same run re-releases a tag. With `dry-run: true` it only builds a snapshot.

### 3. Release notes

goreleaser writes a commit changelog as the release body. Put the user-facing notes (behaviour changes, upgrade steps, known limits) above it with `gh release edit v0.1.0 --notes-file <file>`.

## Dry Run

To test the release locally without publishing:

```bash
goreleaser release --snapshot --clean
```

## CUE Module Release

The CUE module (`tomei.terassyi.net@v0`) is released separately from the binary. See [Module Publishing](module-publishing.md) for details.

### Coordinated release

When releasing both the binary and the CUE module, tag the CUE module first so that `tomei cue init` resolves the correct version:

```bash
# 1. CUE module (the push is a dry run; workflow_dispatch publishes)
git tag -s cuemodule/v0.1.0 -m "cuemodule v0.1.0"
git push origin cuemodule/v0.1.0
gh workflow run publish-module.yaml --ref cuemodule/v0.1.0

# 2. Bump the default module version used by `tomei cue init` (offline
#    fallback) and the version references in docs/examples/demo, in a PR:
#    internal/cuemod/init.go DefaultModuleVer and its test, docs/*.md,
#    examples/real-world and demo cue.mod/module.cue. Merge it.

# 3. Binary, tagged on the merge commit of step 2, then published
git tag -s v0.1.0 -m "v0.1.0" <merge commit>
git push origin v0.1.0
gh workflow run release.yaml --ref v0.1.0 -f dry-run=false
```

## Configuration

- goreleaser: [`.goreleaser.yaml`](../.goreleaser.yaml)
- GitHub Actions: [`.github/workflows/release.yaml`](../.github/workflows/release.yaml)
- CUE publish: [`.github/workflows/publish-module.yaml`](../.github/workflows/publish-module.yaml)
