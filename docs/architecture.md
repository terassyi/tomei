# Architecture

This document describes how `tomei` is implemented.

## Configuration Loading

CUE manifests are loaded via OCI registry resolution:

```mermaid
flowchart TD
    A[User CUE files] --> B["Build modconfig.Registry (CUE_REGISTRY or built-in default)"]
    B --> C["load.Instances with Registry + Tags"]
    C --> D[Build CUE context & validate]
    D --> E[Unmarshal to Go Resource types via JSON]
```

The loader builds a `modconfig.Registry` from the `CUE_REGISTRY` environment variable (defaulting to `tomei.terassyi.net=ghcr.io/terassyi`). The registry resolves imports like `tomei.terassyi.net/presets/go` by fetching the published CUE module from the OCI registry. A `cue.mod/` directory is required for directory-mode loading (package-based CUE files). Use `tomei cue init` to generate it.

CUE's `@tag()` injection does not propagate to imported packages resolved via a registry. Therefore presets that need platform information accept explicit `platform` parameters from the user manifest (e.g., `gopreset.#GoRuntime & { platform: { os: _os, arch: _arch } }`).

### Schema validation

Schema constraints are enforced via CUE-native imports. Presets import `tomei.terassyi.net/schema`, so type constraints (HTTPS-only URLs, name patterns, required fields) are applied automatically when using presets. User manifests can also import the schema directly for explicit validation. The loader uses `cue.Value.Decode()` to convert validated CUE values into Go structs.

## Resource System

### Core types

```go
type Kind string   // "Runtime", "Tool", "Installer", "ToolSet", ...

type Spec interface {
    Validate() error
    Dependencies() []Ref
}

type State interface { isState() }

type Resource interface {
    Kind() Kind
    Name() string
    Labels() map[string]string
    Spec() Spec
}
```

### Version classification

```go
type VersionKind string
// VersionExact:  "1.25.5"  — compared directly
// VersionLatest: ""        — updated on --sync (unless its floating runtime stays put)
// VersionAlias:  "stable"  — resolved to actual version, aliases compared
```

### Expandable interface

For example, `ToolSet` implements `Expandable`. At load time, a `ToolSet` is expanded into a list of individual `Tool` resources.

```go
type Expandable interface {
    Resource
    Expand() ([]Resource, error)
}
```

## Dependency Graph

The `graph` package builds a DAG from resource dependencies.

### Data structure

```go
type dag struct {
    nodes    map[NodeID]*Node                // "Kind/Name" -> Node
    edges    map[NodeID]map[NodeID]struct{}  // dependency edges
    inDegree map[NodeID]int                  // number of dependencies
}
```

### Cycle detection

Uses DFS with three-color marking:

- **White**: unvisited
- **Gray**: in current DFS path
- **Black**: all descendants processed

An edge to a gray node is a back edge, indicating a cycle. Detected early by `tomei validate`.

### Topological sort

Kahn's algorithm produces execution **layers** — groups of nodes with no inter-dependencies. Nodes within a layer are sorted by kind priority (Runtime=100, Installer=200, Tool=300) then by name for deterministic ordering.

```
Layer 0: [Runtime/go]                          -- no dependencies
Layer 1: [Tool/bat, Tool/fd, Tool/gopls, ...]  -- depend on layer 0
```

## Execution Engine

The engine (`internal/installer/engine/`) orchestrates the full apply process.

### Flow

```mermaid
flowchart TD
    A["tomei apply config.cue"] --> B["Load & parse CUE → []Resource"]
    B --> C[Expand ToolSets → individual Tools]
    C --> D[Build DAG, detect cycles, compute layers]
    D --> E["Lock state file (flock), load current state"]
    E --> F["Create state backup"]
    F --> G{For each layer}
    G --> H[Reconcile: spec vs state → Actions]
    H --> I["Execute in parallel (semaphore)"]
    I --> J[Flush StateCache to disk]
    J --> G
    G -- all layers done --> K[Unlock state file]
```

### Reconciliation

The reconciler compares spec with state and generates actions:

| Condition | Action |
|-----------|--------|
| Spec exists, state doesn't | Install |
| Spec exists, state differs | Upgrade |
| Spec exists, state matches | None |
| State exists, spec doesn't | Remove |
| State has taintReason set | Reinstall |

### Parallel execution

- Configurable concurrency (1–20, default 5)
- Semaphore-based: goroutines per layer, up to the configured limit
- StateCache provides thread-safe in-memory state updates
- State is flushed to disk after each layer completes

### Delegation serialization

Tools installed via runtime delegation (e.g., `go install`, `pnpm add -g`) share global
state within the package manager. Concurrent invocations can corrupt this state (e.g.,
pnpm's global store overwrites). The engine partitions tool nodes by delegation key:

- **Download-pattern tools** (aqua, direct download): fully parallel
- **Same delegation key** (e.g., all `RuntimeRef: "pnpm"` tools): sequential within group
- **Different delegation keys**: parallel across groups

This is enforced in `executeToolNodesWithDelegationSerialization()`. The global semaphore
still limits total concurrency. Future optimization: batch multiple tools into a single
package manager invocation (e.g., `pnpm add -g X Y Z`).

### Self-managed tools (commands pattern)

Tools with `spec.commands` use their own install/update/remove commands.
They have no runtime or installer dependency, so they appear in the first
execution layer alongside download-pattern tools. They run fully in parallel
(no shared state like delegation tools).

On upgrade (`--update-tools` taint), the engine uses `commands.update` if defined,
falling back to `commands.install`. The commands are persisted in `state.json`
so that `commands.remove` can be executed when the tool is removed from the manifest.

Note: changes to `commands.remove` alone do not trigger reconciliation. The updated
remove command takes effect after the next actual upgrade (version change or --update-tools).

### Events

The engine emits events (`EventStart`, `EventProgress`, `EventOutput`, `EventComplete`, `EventError`) consumed by the UI layer for progress display.

## State Management

### File structure

```
~/.local/share/tomei/
├── state.lock   # flock file (contains PID of holder)
└── state.json   # persisted state
```

### Locking

Uses `flock` (advisory lock) on `state.lock`. On successful lock acquisition, the process writes its PID. On failure, reads the existing PID for a helpful error message.

### Write flow

1. Acquire flock on `state.lock`
2. Write PID
3. Read `state.json`
4. Write to `state.json.tmp`
5. `rename(state.json.tmp, state.json)` — atomic
6. Release flock

### StateCache

During execution, state is held in memory by `StateCache`:

- Mutex-protected for concurrent access from parallel goroutines
- `dirty` flag tracks whether changes need flushing
- `Flush()` writes to disk after each execution layer
- `cachedStore[S]` + `mapAccessor[S]` provide type-safe access to each state map (Tools, Runtimes, etc.)

### state.json structure

```json
{
  "version": "1",
  "registry": { ... },
  "runtimes": { "<name>": { "type", "version", "digest", "installPath", ... } },
  "installers": { "<name>": { ... } },
  "installerRepositories": { "<name>": { ... } },
  "tools": { "<name>": { "installerRef", "version", "digest", "binPath", "taintReason", ... } }
}
```

## Installer Implementation

### Download pattern

```mermaid
flowchart LR
    A[HTTP GET] --> B[Verify checksum] --> C[Extract archive] --> D[Place binary] --> E[Create symlink]
```

1. **download/**: Fetches files via HTTP with progress callbacks. Supports `GITHUB_TOKEN` / `GH_TOKEN` for authenticated requests.
2. **checksum/**: Verifies SHA256 (or MD5) against inline value or remote checksum file.
3. **extract/**: Handles tar.gz, tar.xz, zip, and raw (single binary) archives.
4. **place/**: Copies the binary to the install path and creates a symlink in `~/.local/bin/`.

### Delegation pattern

```mermaid
flowchart LR
    A[Execute install command] --> B[Verify with check command] --> C[Create symlinks if needed]
```

Uses `exec.Command` with explicit arguments (no shell injection). Environment variables from Runtime's `env` field are automatically set. When `binaries` and `binDir` are configured, symlinks are created in `~/.local/bin/` after successful installation.

### Aqua registry integration

The aqua registry is cloned as a shallow git repository. Package metadata (download URLs, binary names, archive types) is resolved from the registry at apply time.

### PATH propagation for toolRef

When an Installer has a `toolRef` (e.g., Installer/binstall depends on Tool/cargo-binstall), `tomei` prepends the referenced tool's bin directory to `PATH` when executing delegation commands.

## Taint Logic

### Update flags

Before execution, `applyUpdateTaints` marks what the update flags re-resolve: `--sync` taints `latest` tools (`sync_update`), `--update-tools` taints `latest` and alias tools (`update_requested`), `--update-runtimes` taints runtimes whose `EffectiveVersionKind` is `latest` / alias (`update_requested`). Only the resources the engine handles in this run (scope-filtered) are tainted, and an existing taint reason is kept. `tomei plan` computes the same taints over the same scope-filtered resources.

Invariant: one apply never re-resolves a floating tool against a floating runtime that stays put. After the flag taints are set, every tool carrying a flag-derived taint (`sync_update` / `update_requested`, including one persisted by an earlier run, with or without flags) whose state is floating, and that the tool reconciler (`ToolComparator`) would not act on without the taint (no spec version / SHA change), is checked: the engine walks `Spec().Dependencies()` upward over the engine's resources with a visited set.

| Node | Behaviour |
|------|-----------|
| Installer / InstallerRepository / Tool (exact, floating, or not in state) | pass through |
| Runtime | floating (`EffectiveVersionKind` `latest` / alias) and not refreshed in this run → the tool is held back; otherwise end this branch |
| not in the engine's resources | stop |

"Not refreshed in this run" uses only what is known before execution: the runtime is installed and `RuntimeComparator` (the runtime reconciler's comparator) reports no change, i.e. it is not tainted and its declared version did not change. A held-back tool's taint is cleared (and saved), and `ApplyUpdateTaints` returns it so plan can print a notice pointing at `--update-all`; the Engine keeps the list of the last `Apply` (`HeldBack()`, logged at info level). Apply prints the notice only in its plan preview, not again after the run. `runtime_upgraded` taints are not checked: their runtime already changed.

### Refresh-only failures

A node error means "the declared state is not met" and aborts the apply after the current layer. A failed refresh of an installed tool whose spec did not change is not such an error when tomei can affirm that the previous install survived it. `executeToolNode` classifies a failed tool action in one place (`isRefreshOnlyFailure`) from data it already has; the failure is soft when:

- the action is an upgrade of an installed tool whose taint is flag-derived (`sync_update` / `update_requested`);
- `ToolComparator` reports no change without the taint, and `reconciler.ToolInputsDiffer` reports none: the single definition of a change of the declared install inputs (`installerRef`, `runtimeRef`, `package` except for the commands pattern, `source` when declared (explicit download; the source aqua resolves is not compared), `commands`, `args`, `repositoryRef`, and `privileged` for download and registry tools, while for the commands pattern `ToolComparator` owns it), strict and compared as persisted (JSON-equal, so nil and empty fold). `ToolComparator` and plan do not use it yet (#326);
- the context is not canceled;
- the previous install is affirmed after the failure: `ToolInstaller.CheckInstalled` (runs `commands.check`; false without one) for the commands pattern, never for a delegation Installer (no `BinPath` to check), `os.Stat(BinPath)` otherwise (download, aqua, runtime delegation).

A soft failure saves a copy of the previous `ToolState` with its taint cleared (version, `UpdatedAt` and `BinPath` unchanged), logs a warning, records the tool in `RefreshFailed()` (reset at the start of each `Apply`, like `HeldBack()`), emits the usual `EventError` with `RefreshOnly` set (consumers terminate the task and count it as not refreshed; the log store keeps the failure log), and returns nil, so the layer, later layers and removals continue, and its delegation group is not stopped. Every other failure, including `runtime_upgraded` rebuilds, is hard and keeps the taint. The cmd layer prints the not-refreshed section from `RefreshFailed()`, with a retry hint derived from each `Runtime` (the floating runtime that would hold the tool back, found by the hold-back walk with every floating runtime counted as not refreshed, judged on the runtime state after this run's runtime phase, i.e. what hold-back sees on the next run: retry with `--update-all`) or else its `TaintReason`, and leaves these tools out of the failure details; the exit code stays 0 when only soft failures occurred.

### Runtime upgrades (taintOnUpgrade)

When a Runtime with `taintOnUpgrade: true` changes version in a layer, all Tools with `runtimeRef` pointing to it are marked with `taintReason: "runtime_upgraded"` right after that layer's runtime phase. A flag-derived taint (`sync_update` / `update_requested`) on such a tool is rewritten to `runtime_upgraded`, so a tool not rebuilt in this run (its install failed, or the run stopped before its layer) is rebuilt by the next apply instead of being held back; a `runtime_upgraded` taint is kept. Tools not in this run's resources are tainted too. The per-layer state flush writes the runtime's new version and these taints together, so a later failure does not lose the rebuild. Each dependent is reinstalled once, in its own later DAG layer; there is no separate taint phase after the layers. A rebuild whose only reason is the runtime change is reported as a reinstall; if the tool's own version also changes in the run (spec change, SHA change, or re-resolution), it is reported as an upgrade, matching the reconciler, which checks version drift before taint.

This ensures that tools compiled against a specific runtime version are rebuilt when the runtime changes (e.g., `go install` tools after a Go upgrade), exact-pinned tools included.

## Logging

Uses `log/slog` for structured logging.

| Level | Usage |
|-------|-------|
| Debug | HTTP response details, file sizes, algorithm attempts |
| Info | Operation start/completion pairs (download started, checksum verified) |
| Warn | Recoverable issues, skipped operations |
| Error | Failures affecting functionality (also returns error) |

Guidelines:
- Use structured key-value pairs: `slog.Info("downloading", "url", url, "dest", path)`
- Keep messages concise and human-readable
- Debug for development/troubleshooting, Info for operation tracking

## Error Handling

Structured errors with categories and codes (`internal/errors/`):

```go
type Error struct {
    Category Category         // config, validation, dependency, install, ...
    Code     Code             // E101, E201, E301, ...
    Message  string
    Details  map[string]any
    Hint     string           // Actionable advice
    Cause    error
}
```

Error codes:
- **E1xx**: Dependency errors (cyclic, missing)
- **E2xx**: Config errors (parse, validation)
- **E3xx**: Install errors (failed, checksum mismatch)
- **E4xx**: Network errors
- **E5xx**: State errors (locked, corrupt)
- **E6xx**: Registry errors

## Testing Strategy

### Unit tests

Location: `internal/*/_test.go`

- Single component in isolation with mocks/stubs
- No network access, no file system side effects (`t.TempDir()`)
- Fast execution (< 1s per test)
- Table-driven tests with `testify`
- Property-based tests with `rapid` for invariant verification

### Integration tests

Location: `tests/`

- Multiple component integration (CUE config → Resource → State)
- Mock installers (no real downloads)
- Real file system operations in temp directories

### E2E tests

Location: `e2e/`

- **Must run in Docker containers** (`make test-e2e`)
- Real downloads and installations
- Ginkgo v2 BDD framework
- Supports linux amd64/arm64 via `GOARCH` override
- Schema management tests: schema validation, init guard, apply confirmation

## Versioning

### Binary versioning

The `tomei` binary version follows semver and is tracked via `v*` git tags (e.g., `v0.1.0`). Releases are built by goreleaser.

### CUE module versioning

The CUE module (`tomei.terassyi.net@v0`) version is **independent of the binary version**. Module versions follow semver and are tracked via `cuemodule/v*` git tags (e.g., `cuemodule/v0.0.1`).

This separation allows schema and presets to evolve on their own cadence without forcing a tomei binary release. While in `@v0`, breaking changes to the module are permitted.

See [Module Publishing](module-publishing.md) for the publish workflow.

## CI

Defined in `.github/workflows/`.

### ci.yaml

Triggered on push to `main` and pull requests. Jobs run in sequence:

1. **Build** — compile `tomei`
2. **Unit Test** + **Lint** + **CUE Validate** — run in parallel after build
3. **Integration Test** — after all parallel jobs pass
4. **Build E2E** — cross-compile for linux/amd64, linux/arm64, darwin/arm64
5. **E2E Test** — matrix of platform x mode (native + container for linux, native for darwin)

### release.yaml

Triggered on `v*` tag push or manual `workflow_dispatch`.

- Runs CI first (or verifies CI already passed for manual dispatch)
- Uses `goreleaser` to build and publish releases
- Cross-compiles linux/darwin x amd64/arm64

See [Releasing](releasing.md) for the release process.

### publish-module.yaml

Triggered on `cuemodule/v*` tag push (dry run) or manual `workflow_dispatch` (publish).

See [Module Publishing](module-publishing.md) for details.
