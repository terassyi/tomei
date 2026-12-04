# Module Publishing

The CUE module `tomei.terassyi.net@v0` is published to `ghcr.io/terassyi` as an OCI artifact. This module contains schema definitions and presets that users import in their manifests.

## Versioning

The module version is **independent of the tomei binary version**. Module versions follow semver and are tracked via git tags with the `cuemodule/` prefix (following Go multi-module convention, matching the `cuemodule/` directory):

```
cuemodule/v0.1.0   # CUE module version
v0.1.0             # tomei binary version (separate)
```

While in `@v0`, breaking changes are permitted.

### Version in `tomei cue init`

`tomei cue init` queries the OCI registry for the latest published tag and writes it to `deps` in `cue.mod/module.cue`:

```cue
deps: {
    "tomei.terassyi.net@v0": v: "v0.3.0"
}
```

This pins the exact version for reproducibility. To update to a newer module version, run `tomei cue update`.

## Publish Flow

### Triggers

| Trigger | Action |
|---------|--------|
| `git push` tag `cuemodule/v*` | Dry run only (`cue fmt --check` + `cue vet`) |
| `workflow_dispatch` on tag `cuemodule/v*` | Verify tag exists, then publish to ghcr.io |

### Steps

1. Create and push a tag:
   ```bash
   git tag -s cuemodule/v0.1.0 -m "cuemodule v0.1.0"
   git push origin cuemodule/v0.1.0
   ```
2. CI runs dry-run validation automatically (formatting + schema validation)
3. Trigger `workflow_dispatch` on `Publish CUE Module` workflow, selecting the `cuemodule/v0.1.0` tag

### Validation

The publish workflow runs the following checks before publishing:

- `cue fmt --check ./...` — formatting consistency
- `cue vet ./...` — schema validation

These checks also run in CI on every PR via the `cue-validate` job.

## Source Layout

```
cuemodule/
├── cue.mod/module.cue          # Module declaration (tomei.terassyi.net@v0)
├── schema/schema.cue           # Resource schema (#Tool, #Runtime, etc.)
├── presets/
│   ├── aqua/aqua.cue           # Aqua toolset preset
│   ├── bun/bun.cue             # Bun runtime preset
│   ├── deno/deno.cue           # Deno runtime preset
│   ├── go/go.cue               # Go runtime preset
│   ├── node/node.cue           # Node.js runtime preset
│   ├── python/python.cue       # Python runtime preset
│   └── rust/rust.cue           # Rust runtime preset
├── embed.go                    # go:embed for SchemaCUE (schema unit tests)
├── embed_presets.go            # go:embed for PresetsFS (integration test mock registry)
└── schema_test.go              # Schema compilation tests
```

## Related Files

- `.github/workflows/publish-module.yaml` — publish workflow
- `.github/actions/cue-validate/` — CUE formatting and validation composite action
- `.github/actions/determine-version/` — version resolution composite action
- `.github/actions/verify-tag/` — git tag existence check composite action
