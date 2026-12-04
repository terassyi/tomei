# Usage

Command reference for `tomei`.

## tomei init

Initialize `tomei` directories, state file, and aqua registry.

```
tomei init [flags]
```

| Flag | Description |
|------|-------------|
| `--yes`, `-y` | Skip confirmation prompt and create config.cue with defaults |
| `--force` | Force reinitialization (resets state.json) |
| `--no-color` | Disable colored output |

Creates the following:

```
~/.config/tomei/           # Config directory
└── config.cue             # Path settings
~/.local/share/tomei/      # Data directory
├── state.json             # State file
├── tools/                 # Tool install directory
└── runtimes/              # Runtime install directory
~/.local/bin/              # Symlink directory
```

## tomei cue init

Initialize a CUE module directory for use with tomei manifests.

```
tomei cue init [dir] [flags]
```

| Flag | Description |
|------|-------------|
| `--module-name` | CUE module name (default: `manifests.local@v0`) |
| `--force` | Overwrite existing files |

Creates the following:

```
<dir>/
├── cue.mod/
│   └── module.cue         # CUE module declaration with tomei dependency
└── tomei_platform.cue     # Platform @tag() declarations
```

After initialization, set `CUE_REGISTRY` for CUE tooling:

```bash
eval $(tomei env)
```

See [CUE Ecosystem Integration](cue-ecosystem.md) for details.

## tomei cue update

Update tomei module dependencies in `cue.mod/module.cue` to the latest published version.

```
tomei cue update [dir] [flags]
```

| Flag | Description |
|------|-------------|
| `--dry-run` | Show updates without writing changes |

Scans the `deps` block for first-party `tomei.terassyi.net` dependencies and updates their version to the latest available from the OCI registry.

```bash
# Update in current directory
tomei cue update

# Preview changes without writing
tomei cue update --dry-run

# Update in specified directory
tomei cue update ./manifests
```

## tomei cue scaffold

Generate a CUE manifest scaffold for a resource kind.

```
tomei cue scaffold <kind> [flags]
```

| Flag | Description |
|------|-------------|
| `--bare` | Output without schema import (for use without `cue.mod/`) |

Supported kinds: `tool`, `runtime`, `installer`, `installer-repository`, `toolset`

By default, the output includes `import "tomei.terassyi.net/schema"` and type constraints (e.g., `schema.#Tool &`). Use `--bare` for plain CUE without schema imports.

```bash
# Generate a Tool scaffold with schema import
tomei cue scaffold tool

# Generate without schema import
tomei cue scaffold runtime --bare

# Redirect to file
tomei cue scaffold tool > tools.cue
```

## tomei cue eval

Evaluate CUE manifests with tomei configuration applied.

```
tomei cue eval <files or directories...>
```

Unlike plain `cue eval`, this command automatically:
- Configures the OCI registry for tomei module resolution
- Injects `@tag()` values (`os`, `arch`, `headless`) from the current platform
- Excludes `config.cue` from evaluation

Output is CUE text format.

```bash
# Evaluate a directory
tomei cue eval ./manifests/

# Evaluate a specific file
tomei cue eval tools.cue
```

## tomei cue export

Export CUE manifests as JSON with tomei configuration applied.

```
tomei cue export <files or directories...>
```

Same as `tomei cue eval` but outputs indented JSON instead of CUE text.

```bash
# Export as JSON
tomei cue export ./manifests/

# Pipe to jq
tomei cue export tools.cue | jq '.myTool'
```

## tomei validate

Validate CUE manifests and detect circular dependencies.

```
tomei validate <files or directories...> [flags]
```

| Flag | Description |
|------|-------------|
| `--no-color` | Disable colored output |
| `--ignore-cosign` | Skip cosign signature verification for CUE module dependencies (global flag) |

Checks:
- CUE syntax errors
- Schema conformance (field types, required fields)
- Circular dependency detection in the resource graph

## tomei plan

Show the dependency graph and execution plan without applying changes.

```
tomei plan <files or directories...> [flags]
```

| Flag | Description |
|------|-------------|
| `--sync` | Sync aqua registry to latest version before planning, and show `latest` tools as re-resolved (except tools built by a floating runtime, which are held back, see [Update flags and floating runtimes](#update-flags-and-floating-runtimes)) |
| `--update-tools` | Show plan as if updating tools with non-exact versions (latest + alias), with the same exception |
| `--update-runtimes` | Show plan as if updating runtimes with non-exact versions (latest + alias) |
| `--update-all` | Show plan as if updating all tools and runtimes with non-exact versions |
| `--output`, `-o` | Output format: `text` (default), `json`, `yaml` |
| `--no-color` | Disable colored output |
| `--ignore-cosign` | Skip cosign signature verification for CUE module dependencies (global flag) |

Displays:
- Dependency tree
- Execution layers (parallel groups)
- Actions per resource (install, upgrade, reinstall, remove, none)
- Summary (counts by action type)

## tomei apply

Install, upgrade, or remove resources to match the manifests.

```
tomei apply <files or directories...> [flags]
```

| Flag | Description |
|------|-------------|
| `--yes`, `-y` | Skip confirmation prompt |
| `--sync` | Sync aqua registry to latest version before applying, and re-resolve tools with `latest` versions. Tools built by a floating runtime are held back (see [Update flags and floating runtimes](#update-flags-and-floating-runtimes)). A failed refresh of an installed tool keeps its previous version and does not fail the apply when tomei can confirm the previous install (see [Failed refreshes](#failed-refreshes)) |
| `--update-tools` | Update tools with non-exact versions (latest + alias) to latest, with the same exceptions as `--sync` |
| `--update-runtimes` | Update runtimes with non-exact versions (latest + alias) to latest. Delegation runtimes with `bootstrap.update` use the lightweight update command instead of re-running the full bootstrap installer |
| `--update-all` | Update all tools and runtimes with non-exact versions. Same lightweight update behavior as `--update-runtimes` for delegation runtimes |
| `--parallel <n>` | Max parallel installations, 1–20 (default 5) |
| `--timeout` | Per-download timeout (e.g., `5m`, `10m`, `1h`; default `5m`) |
| `--quiet` | Suppress progress output |
| `--no-color` | Disable colored output |
| `--ignore-min-release-age` | Bypass the `minimumReleaseAge` gate and install regardless of upstream release age (aqua gating fails open when the registry entry or the GitHub release cannot be found) |
| `--ignore-cosign` | Skip cosign signature verification for CUE module dependencies (global flag) |

Before applying, `tomei apply` shows the execution plan and asks for confirmation (`y/N`). Use `--yes` to skip the prompt. If the current state already matches the manifests, no changes are made.

`tomei apply` requires `tomei init` to have been run first.

```bash
# Apply all manifests in the current directory
tomei apply .

# Apply specific files
tomei apply tools.cue runtime.cue

# Sync aqua registry and apply
tomei apply --sync .

# Update all non-exact tools (latest + alias versions)
tomei apply --update-tools .

# Update runtimes with alias versions (e.g., Rust "stable")
tomei apply --update-runtimes .

# Update both tools and runtimes
tomei apply --update-all .

# Control parallelism
tomei apply --parallel 4 .
```

### Update flags and floating runtimes

Each update flag re-resolves one kind of resource, and `--update-all` combines
them:

- `--sync`: tools with `latest` versions
- `--update-tools`: tools with `latest` or alias versions
- `--update-runtimes`: runtimes with `latest` or alias versions
- `--update-all`: `--update-tools` and `--update-runtimes` together

`--sync` and `--update-tools` never update a runtime. A tool built by its
runtime (e.g. `cargo install` with the active rustc, `go install` with the
active Go) is resolved against that runtime, so re-resolving a floating tool
while its floating runtime stays put can produce a combination that never
existed upstream (a new crate that needs a newer rustc than the installed
`"stable"`). Such a tool is held back instead: it is not re-resolved and stays
installed as it is. `tomei plan` prints a notice (to stderr with `-o json` /
`-o yaml`), and `tomei apply` prints it in its plan preview and again after
the run, next to the other skipped tools:

```
Note: 1 tool(s) held back (left installed as they are): their floating runtime is not updated in this run, ...
  - cargo-binstall (runtime rust)
Use --update-all (or add --update-runtimes) to update them together with their runtime.
```

A tool is held back when all of the following hold:

- it would be re-resolved because of a flag (`latest` with `--sync`, `latest`
  or alias with `--update-tools`);
- following its dependencies (`runtimeRef`, `installerRef`, `repositoryRef`,
  and an Installer's `toolRef` / `runtimeRef` / `dependsOn`, through any tool
  in between) reaches a runtime whose version is `latest` or an alias (the
  rule `--update-runtimes` uses; a delegation runtime without
  `bootstrap.resolveVersion` records an alias as exact and does not count);
- that runtime is not updated in this run: it is installed, it is not
  tainted, and its declared version did not change;
- the tool itself has no other change in this run: a tool whose `version` or
  `sha` in the manifest changes is upgraded as usual.

Tools on an exact runtime, tools that do not depend on a runtime, and new
tools (not installed yet) behave as before. Only the resources handled in this
run are considered: the privileged-tool filter and `--system-only` limit what
is tainted and what is followed, and `tomei plan` previews the same set.

With `--update-all` (or `--update-runtimes` added), the runtime is updated
first and the tool is re-resolved after it, in DAG layer order.

A `sync_update` / `update_requested` taint left in state by an earlier run
that failed is checked the same way on every apply, with or without flags: if
the tool would be held back, the taint is cleared, so a taint left by a failed
run does not make every apply fail. Otherwise the tool is refreshed; if that
refresh fails, it is handled as described in [Failed refreshes](#failed-refreshes);
when that failure is soft, the taint is cleared too. `runtime_upgraded` taints are not affected.

User-visible change: `--sync` / `--update-tools` alone no longer update
`cargo install` / `go install` style tools with a `latest` or alias version
whose runtime is floating. They print the notice instead of failing; use
`--update-all` to update them.

Every preset runtime is floating by default: go, bun and deno default to
`"latest"`, rust to `"stable"`, and the python (uv) and node (pnpm) presets to
`"latest"`, each with `resolveVersion`. So with the default presets, `latest`
tools installed through a runtime (`go install`, `cargo install`, `uv tool
install`, `pnpm add -g`, `bun add -g`, `deno install`) are held back by
`--sync` / `--update-tools` alone. Not affected:

- runtimes pinned to an exact version (e.g. `version: "1.26.0"`): their
  tools are re-resolved by `--sync` / `--update-tools` as before;
- tools installed by aqua or download (no runtime).

When a runtime's version changes and it has `taintOnUpgrade: true`, every tool
built by it is rebuilt once in the same run, exact-pinned tools included. If
a tool's rebuild fails (tools of one delegation runtime or installer run one
after another and stop at the first such failure, since a failed package
manager run may leave its shared state broken), the later layers do not run; the tools not
rebuilt keep `taintReason: "runtime_upgraded"` in state and are rebuilt by
the next apply, with or without flags. This includes `latest` / alias tools
selected by `--update-tools` / `--update-all`: once their runtime has changed,
their taint becomes `runtime_upgraded`, so the next apply rebuilds them
instead of holding them back. `tomei plan` lists every
`taintOnUpgrade` dependent of a runtime it would update as a reinstall; they
are only rebuilt when the runtime's version actually changes.

In the progress view, these rebuilds appear inside the regular layers (after
their runtime's layer), not under a separate "Reinstall:" heading. They are
counted as reinstalled in the summary, unless the tool's own version changes
in the same run, in which case they count as upgraded.

### Failed refreshes

A refresh requested by an update flag is optional work: the tool is already
installed and its manifest did not change, so the declared state is met by the
installed version. When such a refresh fails, the previous version is kept and
the apply continues. The failure is soft when all of the following hold:

- the tool is installed and is re-resolved only because of a `sync_update` /
  `update_requested` taint (`--sync`, `--update-tools`, `--update-all`, or such
  a taint left in state by an earlier run);
- nothing else about the tool changed: its `version`, `sha`, `binaryName`,
  `privileged` (commands, download and registry tools), `package` (except
  the commands pattern), `runtimeRef`, `installerRef`, `source` (explicit
  download), `commands`, `args` and `repositoryRef` match the installed state. `args` and
  `repositoryRef` are recorded in state since this release, so a tool that
  declares one of them and was installed before keeps hard failures until its
  next successful install or refresh;
- the run was not canceled (Ctrl-C, timeout);
- the previous install is confirmed to be still there after the failure: the
  recorded binary path resolves (aqua, download, and runtime delegation such as
  `go install`), or `commands.check` passes (commands pattern). For runtime
  delegation the recorded path is `toolBinPath/<binaryName or tool name>`; set
  `binaryName` when the installed binary has another name (e.g. `rg` for
  `ripgrep`), otherwise the install cannot be confirmed and the failure stays
  hard.

Everything else stays a hard failure and fails the apply as before: a first
install, a manifest change, a `runtime_upgraded` rebuild (its runtime already
changed under it), a commands-pattern tool without `commands.check` or whose
check fails, and a tool installed through a delegation Installer (e.g.
`brew install`), whose previous install tomei cannot confirm.

For a soft failure:

- the tool keeps its previous version in state, and its flag taint is cleared,
  so a plain apply does not retry it; rerun with the same flag to retry;
- the rest of the run goes on: other tools of the same layer and of the same
  delegation group (a soft failure does not stop the group), later layers, and
  removals;
- it is logged at warning level (visible with `--quiet` at the default log level), its log is kept for
  `tomei logs`, the progress view shows it as "not refreshed", and the summary
  counts it as `Not refreshed`, not `Failed`;
- the exit code is 0 when nothing else failed.

After the run, apply lists these tools next to the other skipped tools:

```
1 tool(s) not refreshed (previous version kept):
  - gh: failed to install Tool gh: ... (see: tomei logs tool/gh)
Run with --sync again to retry the refresh.
```

The retry hint follows the taint that requested the refresh (`--sync` for
`sync_update`, `--update-tools` / `--update-all` for `update_requested`), not
the flags of the current run. A tool built by a floating runtime (see
[held-back tools](#update-flags-and-floating-runtimes)) is refreshed only
together with that runtime, so its hint names the runtime instead:

```
Run with --update-all (or --update-tools --update-runtimes) again to retry the refresh of gopls, staticcheck together with their runtime go.
```

### Pinning a Tool to a git commit SHA

For tools installed via `runtimeRef: "go"`, set `spec.sha` to a 40-character
lowercase hex commit SHA to pin the install to an exact commit instead of
a tag. `go install pkg@<sha>` resolves the SHA through `GOPROXY` and
verifies the module zip against `GOSUMDB`, so the install is reproducible
and integrity-checked.

```cue
gopls: {
    apiVersion: "tomei.terassyi.net/v1beta1"
    kind:       "Tool"
    metadata: name: "gopls"
    spec: {
        runtimeRef: "go"
        package:    "golang.org/x/tools/gopls"
        sha:        "0123456789abcdef0123456789abcdef01234567"
    }
}
```

Constraints:

- `sha` and `version` are mutually exclusive.
- `sha` requires `runtimeRef: "go"`; other installers reject `sha` at
  validate time.
- Short SHAs and tag-like strings (e.g. `v1.2.3`) are rejected — only
  40-char lowercase hex matches.
- SHA-pinned tools are NOT tainted by `--sync` / `--update-tools` (a SHA
  is the strictest form of exact pin).
- `tomei plan` displays the SHA truncated to 12 characters; state retains
  the full SHA.

### Minimum release age gate

`minimumReleaseAge` refuses to install a tool version whose upstream release is
younger than a configured threshold — a supply-chain defense against freshly
compromised releases. It is **opt-in**: declare it on an `Installer`/`Runtime`
spec (the builtin installers carry no threshold). Format is a
[Go duration](https://pkg.go.dev/time#ParseDuration) — note there is no day
unit, so use `"168h"` for a week and `"24h"` for a day. See the
[schema reference](cue-schema.md#minimum-release-age) for the full enforcement
matrix.

**aqua-installed tools** — override the builtin `aqua` installer (the override
must keep `type: "download"`); tomei checks the GitHub release `published_at`:

```cue
aqua: {
    apiVersion: "tomei.terassyi.net/v1beta1"
    kind:       "Installer"
    metadata: name: "aqua"
    spec: {
        type:              "download"
        minimumReleaseAge: "168h"
    }
}
```

**Raw-download tools** — the gate attaches to a `type: "download"` installer and
fires for any tool that installs from a `source.url`, using the HTTP
`Last-Modified` header. You need both the installer (with the threshold) and a
tool that references it:

```cue
download: {
    apiVersion: "tomei.terassyi.net/v1beta1"
    kind:       "Installer"
    metadata: name: "download"
    spec: {
        type:              "download"
        minimumReleaseAge: "168h"
    }
}

jq: {
    apiVersion: "tomei.terassyi.net/v1beta1"
    kind:       "Tool"
    metadata: name: "jq"
    spec: {
        installerRef: "download"
        version:      "1.7.1"
        source: url: "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-amd64"
    }
}
```

(`jq-linux-amd64` is platform-specific; real manifests typically template the
asset name by OS/arch.)

> `Last-Modified` reflects the object's storage modification time, not
> necessarily the release date (a re-upload resets it). Treat download-URL
> gating as a weaker signal than the aqua `published_at` check.

**Delegation installers and runtimes are NOT gated by tomei.** Setting
`minimumReleaseAge` on a delegation `Installer`, or on any `Runtime` (tools
installed via `runtimeRef` are never gated, regardless of the runtime's `type`),
does not make tomei check anything — it only renders the value as the
`{{.MinimumReleaseAge}}` template variable (the literal duration string, e.g.
`168h`) for your install commands. Most delegation installers (`cargo binstall`,
`brew`, `go install`) accept no release-age flag, so honoring the value requires a
shell guard you write yourself. The exception is `uv`, which has `--exclude-newer`
— but it takes an RFC3339 cutoff date, not the duration string this variable
renders, so you would still have to convert `now − minimumReleaseAge` to a date
yourself. Either way, tomei does not do it for you:

```cue
binstall: {
    apiVersion: "tomei.terassyi.net/v1beta1"
    kind:       "Installer"
    metadata: name: "binstall"
    spec: {
        type:    "delegation"
        toolRef: "cargo-binstall"
        minimumReleaseAge: "168h"
        // tomei does NOT enforce this — your command must. {{.MinimumReleaseAge}}
        // renders to the raw string "168h"; a real guard would resolve the
        // upstream release date and compare before delegating the install.
        commands: install: "your-release-age-guard {{.MinimumReleaseAge}} && cargo binstall -y {{.Package}}@{{.Version}}"
    }
}
```

`tomei plan` and `tomei validate` emit a lint warning when `minimumReleaseAge`
is set on a delegation installer or runtime but no install command references
`{{.MinimumReleaseAge}}` — i.e. a policy declared but not enforced.

**When a tool is gated**, `tomei apply` skips it and prints a summary:

```text
1 tool(s) skipped (release younger than minimumReleaseAge):
  - rg: released 18h0m0s ago, requires 168h0m0s (source: aqua-github-release)
Use --ignore-min-release-age to override.
```

If the release age can't be determined (network error, an aqua registry entry
that cannot be read or has no `repo_owner`/`repo_name`, a GitHub release that
does not exist, a missing `Last-Modified` header), the gate **fails open** — the
tool installs anyway and is reported separately. A *missing* skip line is
therefore not proof the gate held:

```text
1 tool(s): minimumReleaseAge could not be verified, installed anyway:
  - gh (source: aqua-github-release): no release timestamp available
```

`tomei plan` shows the same intent ahead of apply, annotating a change action
with `[⚠ would-skip: …]` (best-effort; apply re-fetches and re-decides).

- **First installs are gated too.** Bootstrapping a fresh environment, or adding
  a tool on its release day, will skip any tool younger than its threshold.
- `--ignore-min-release-age` (on `tomei apply` only) bypasses the gate for every
  tool in that run — use it for intentional fresh bootstraps, CI, or emergency
  restores. There is no `tomei plan` flag; plan only previews.
- Set `GITHUB_TOKEN` (or `GH_TOKEN`) for the aqua check: the GitHub API rate
  limit is 60/h unauthenticated vs 5000/h with a token.

### Self-Managed Tools (Commands Pattern)

Tools with `spec.commands` manage their own installation via shell commands, without needing a runtime or installer dependency.

On `tomei apply`, the engine runs `commands.install` followed by `commands.check` to verify success. `resolveVersion` captures the installed version for `tomei get`.

On `--update-tools`, the engine uses `commands.update` if defined, falling back to `commands.install`.
On removal (manifest deleted), the engine runs `commands.remove`.

Commands-pattern tools run in the first execution layer alongside download-pattern tools.

See [CUE Schema Reference — ToolCommandSet](cue-schema.md#toolcommandset) for field details.

### System Package Management (`--system`)

`--system` enables system-level package management and privileged tool operations. tomei itself still runs as the invoking user; manifests must use `sudo` explicitly on commands that need elevation. With `--system`, tomei pre-acquires the sudo timestamp (`sudo -v`) and keeps it refreshed so those explicit `sudo …` calls typically do not re-prompt for a password.

```bash
# Show what would change for system resources
tomei plan --system .

# Apply (user is prompted for sudo password once)
tomei apply --system .
```

System resources:

| Kind | Purpose |
|------|---------|
| `SystemInstaller` | Declares a host package manager (currently `apt` only). Validates the package manager is available and captures its version. |
| `SystemPackageRepository` | Third-party APT repository (e.g., Docker, Kubernetes). Concrete installer (APT-based) places the GPG keyring at `/usr/share/keyrings/<name>.gpg`, writes the source entry to `/etc/apt/sources.list.d/<name>.list`, and runs `apt-get update`. On non-apt hosts the resource fails with a clear "platform unsupported" error. |
| `SystemPackage` | Single-package shorthand for `SystemPackageSet`. Expands to a one-element set at load time; same execution path. |
| `SystemPackageSet` | Set of system packages to install. Concrete installer (APT-based) runs `apt-get install` / `apt-get remove` and probes installed versions via `dpkg-query`. On non-apt hosts the resource fails with a clear "platform unsupported" error. |

Example manifest (no preset ships for `apt` — declare it inline):

```cue
apiVersion: "tomei.terassyi.net/v1beta1"
kind:       "SystemInstaller"
metadata: name: "apt"
spec: {
    pattern:    "delegation"
    privileged: true
    commands: {
        install: {command: "sudo apt-get install -y"}
        remove:  {command: "sudo apt-get remove -y"}
        check:   {command: "dpkg -s"}
    }
}
```

For a single package, use `SystemPackage` (shorthand that expands to a one-element `SystemPackageSet`):

```cue
apiVersion: "tomei.terassyi.net/v1beta1"
kind:       "SystemPackage"
metadata: name: "git"
spec: {
    installerRef: "apt"
    package:      "git"
}
```

Both `SystemPackage` and `SystemPackageSet` require `--system` (or `--system-only`) at apply time. See [CUE Schema → SystemPackage](./cue-schema.md#systempackage) for field details.

#### Privileged tools (`spec.privileged`)

A download/registry tool can set `spec.privileged: true` to place its symlink in the system bin directory (default `/usr/local/bin`) instead of `~/.local/bin` — useful for binaries that must sit on a system-wide `PATH`. The binary itself still lives under the user-owned tools directory (`~/.local/share/tomei/tools/<name>/<version>/`); only the symlink is privileged, placed via `os.Symlink` with a `sudo -n ln -snf` fallback on a permission error.

```cue
_os:   string @tag(os)
_arch: string @tag(arch)

apiVersion: "tomei.terassyi.net/v1beta1"
kind:       "Tool"
metadata: name: "gh"
spec: {
    installerRef: "download"
    privileged:   true
    version:      "2.62.0"
    source: {
        url: "https://github.com/cli/cli/releases/download/v\(spec.version)/gh_\(spec.version)_\(_os)_\(_arch).tar.gz"
        checksum: url: "https://github.com/cli/cli/releases/download/v\(spec.version)/gh_\(spec.version)_checksums.txt"
    }
}
```

Like system resources, privileged tools require `--system` (or `--system-only`); without it they are skipped. `privileged: true` is **rejected with `runtimeRef`** and **ignored** for installer/name-delegation tools (the installer owns placement). See [CUE Schema → Tool](./cue-schema.md#tool) and [design.md §11 Privileged Tools](./design.md#11-privileged-tools).

Without `--system`, system resources and privileged tools are skipped at apply time:

```text
$ tomei apply .
2 system resource(s) skipped. Use 'tomei apply --system' to manage.
1 privileged resource(s) skipped. Use 'tomei apply --system' to install.
```

`tomei plan .` (without `--system`) shows the same resources marked `skip` in the graph and summary, without the count lines above.

#### Privileged + system reapply (`--system-only`)

`--system-only` is the inverse half of `--system`: it applies **only** privileged tools and system resources, forcing non-privileged resources (`Runtime`, non-privileged `Tool`, `Installer`, `InstallerRepository`) to skip. It is mutually exclusive with `--system`, but composes with `--yes`, `--sync`, and the `--update-*` flags. This is useful for CI provisioning and cron-driven privileged reapply, where the user-level environment is managed separately.

```bash
# CI / cron: reapply only privileged tools and system resources
tomei apply --system-only --yes .
# => N non-privileged resource(s) skipped (--system-only restricts apply to privileged tools and system resources).
```

`tomei plan --system-only .` honors the same scope, marking non-privileged resources as `skip` in the graph.

Behavior notes:

- **State location.** System state is stored at `~/.local/share/tomei/system/state.json`, per user. The system state directory is auto-created on first apply, but `tomei apply` still requires `tomei init` to have been run first because the user state file (`~/.local/share/tomei/state.json`) is checked unconditionally before any apply.
- **Multi-user limitation.** Each user maintains an independent view of system package state. tomei does not coordinate between users on the same host and does not detect out-of-band changes (e.g., manual `apt install` or distro upgrades). For shared servers, use a configuration management tool instead.
- **Sudo behavior.** tomei prompts for the sudo password once per run and reuses the cached credential. With passwordless sudo (e.g., `NOPASSWD` in `/etc/sudoers`, common in CI), no prompt is shown. Do not run `sudo tomei apply --system` — it may create or write state files as root, leaving permission issues later or operating on root's home directory instead of the invoking user's.
- **Removing a `SystemInstaller`.** Drops only the state entry — the underlying OS package manager is not uninstalled.
- **Unsupported platforms.** On non-Linux hosts (e.g., macOS) or distros without a registered package manager, distro detection falls back gracefully: removals (state cleanup) still work, but `Install` actions fail with errors of the form `system: installer: package manager validation unavailable (distro detection failed or unsupported platform)` for `SystemInstaller` and `system: repository "<name>": requires a supported Linux package manager (apt) on this host` for `SystemPackageRepository`.

### Version Resolvers

Runtime presets and commands-pattern tools can declare a `resolveVersion` field that automatically resolves the actual version at install time. Two built-in resolver syntaxes are available, plus a shell command fallback.

#### `github-release:owner/repo[:tagPrefix]`

Fetches the latest release tag from a GitHub repository via the Releases API.
The optional `tagPrefix` is stripped from the tag name.

```
resolveVersion: ["github-release:oven-sh/bun:bun-v"]
```

This calls `GET /repos/oven-sh/bun/releases/latest`, gets `tag_name: "bun-v1.2.3"`, strips `"bun-v"`, and returns `"1.2.3"`.

Uses `GITHUB_TOKEN` / `GH_TOKEN` if available for rate limit mitigation.

#### `http-text:URL:regex`

Fetches a plain-text URL via HTTP GET and applies a regex to extract the version.

```
resolveVersion: ["http-text:https://go.dev/VERSION?m=text:^go(.+)"]
resolveVersion: ["http-text:https://dl.deno.land/release-latest.txt:^v(.+)"]
```

The URL and regex are separated by the **last** `:` after the `://` scheme separator.
The first capture group of the regex is returned as the version string.
If the regex has no capture group, the full match is returned.

> **Limitation:** The regex portion must not contain literal `:` characters, as the last `:` is used as the delimiter.

#### Shell command fallback

If `resolveVersion` does not match a built-in syntax, it is executed as a shell command. The command should print the resolved version to stdout.

```
resolveVersion: ["curl -sL https://example.com/version | head -1"]
```

#### Exact version skip

When `spec.version` is set to an exact version (e.g., `"1.26.0"`), the `resolveVersion` step is skipped entirely. This allows a single preset to handle both pinned and latest versions:

```cue
// Pinned — resolveVersion is skipped
goRuntime: gopreset.#GoRuntime & {
    platform: {os: _os, arch: _arch}
    spec: version: "1.26.0"
}

// Latest — resolveVersion runs automatically
goRuntime: gopreset.#GoRuntime & {
    platform: {os: _os, arch: _arch}
}
```

## tomei get

Display installed resources from the current state.

```
tomei get <type> [name] [flags]
```

| Flag | Description |
|------|-------------|
| `--output`, `-o` | Output format: `table` (default), `wide`, `json` |

Resource types and aliases:

| Type | Aliases |
|------|---------|
| `tools` | `tool` |
| `runtimes` | `runtime`, `rt` |
| `installers` | `installer`, `inst` |
| `installerrepositories` | `installerrepository`, `instrepo` |

```bash
# List all tools
tomei get tools

# Get a specific tool
tomei get tools ripgrep

# Wide output with more columns
tomei get runtimes -o wide

# JSON output
tomei get tools -o json
```

## tomei env

Output environment variables defined by installed runtimes for shell integration.

```
tomei env [flags]
```

| Flag | Description |
|------|-------------|
| `--shell` | Shell type: `posix` (default, for bash/zsh), `fish` |
| `--export` | Write to file (`~/.config/tomei/env.sh` or `env.fish`) instead of stdout |

Add to your shell profile:

```bash
# bash / zsh
eval "$(tomei env)"

# fish
tomei env --shell fish | source
```

Outputs `export` statements for runtime environment variables (e.g., `GOROOT`, `GOBIN`, `CARGO_HOME`) and prepends runtime bin directories to `PATH`.

## tomei doctor

Diagnose the environment for unmanaged tools and conflicts.

```
tomei doctor [flags]
```

| Flag | Description |
|------|-------------|
| `--no-color` | Disable colored output |

Detects:
- Unmanaged tools in runtime bin directories (`~/go/bin/`, `~/.cargo/bin/`)
- Conflicts between `tomei`-managed and unmanaged tools
- State file integrity issues

Provides suggestions for adding unmanaged tools to manifests.

## tomei logs

Inspect installation logs from the last apply.

```
tomei logs [kind/name] [flags]
```

| Flag | Description |
|------|-------------|
| `--list` | List all log sessions |
| `--no-color` | Disable colored output |

```bash
# Show failed resources from the most recent session
tomei logs

# Show log for a specific resource
tomei logs tool/ripgrep

# List all sessions
tomei logs --list
```

## tomei state diff

Compare the current state with the backup taken before the last apply.

```
tomei state diff [flags]
```

| Flag | Description |
|------|-------------|
| `--output`, `-o` | Output format: `text` (default), `json` |
| `--no-color` | Disable colored output |

Shows additions, modifications, and removals grouped by resource kind.

## tomei uninit

Remove `tomei` directories and state. Symlinks in the bin directory pointing to `tomei`-managed tools are removed; the bin directory itself is preserved.

```
tomei uninit [flags]
```

| Flag | Description |
|------|-------------|
| `--yes`, `-y` | Skip confirmation prompt |
| `--keep-config` | Preserve the config directory |
| `--dry-run` | Show what would be removed without actually removing |
| `--no-color` | Disable colored output |

## tomei completion

Generate shell completion scripts.

```
tomei completion <shell>
```

Supported shells: `bash`, `zsh`, `fish`, `powershell`.

```bash
# bash
source <(tomei completion bash)

# zsh
tomei completion zsh > "${fpath[1]}/_tomei"

# fish
tomei completion fish | source

# powershell
tomei completion powershell | Out-String | Invoke-Expression
```

## tomei upgrade

Upgrade tomei itself to the latest version (or a specific version) from GitHub Releases.

```
tomei upgrade [flags]
```

| Flag | Description |
|------|-------------|
| `--dry-run` | Check for updates without installing |
| `--force` | Allow upgrade from development builds (not needed with `--version`) |
| `--version` | Install a specific version (e.g., `0.1.3`) |

```bash
# Check for available updates
tomei upgrade --dry-run

# Upgrade to the latest release
tomei upgrade

# Install a specific version
tomei upgrade --version 0.1.3

# Upgrade from a dev build
tomei upgrade --force
```

The upgrade process downloads the new binary from GitHub Releases, verifies its SHA-256 checksum, replaces the current binary, and verifies the installation.

Supported platforms: `linux/amd64`, `linux/arm64`, `darwin/arm64`. Running on an unsupported platform will produce an error.

Uses `GITHUB_TOKEN` / `GH_TOKEN` if available for API rate limit mitigation.

## tomei version

Print version information.

```
tomei version [flags]
```

| Flag | Description |
|------|-------------|
| `--output`, `-o` | Output format: `text` (default), `json` |

## Global Flags

| Flag | Description |
|------|-------------|
| `--system` | Enable system package management and privileged tool operations. Used with `apply` and `plan`. Mutually exclusive with `--system-only`. tomei itself runs as the invoking user; manifests use `sudo` explicitly for elevation, and tomei keeps the sudo timestamp refreshed so re-prompts are rare. Do not run `sudo tomei`. System state is stored per-user under `<dataDir>/system/` (by default `~/.local/share/tomei/system/`); in multi-user environments each user maintains an independent view, and out-of-band system changes are not detected. |
| `--system-only` | Apply (and plan) **only** privileged tools and system resources, forcing non-privileged resources to skip. Mutually exclusive with `--system`. Useful for CI provisioning and cron-driven privileged reapply. See [Privileged + system reapply](#privileged--system-reapply---system-only). |
| `--log-level` | Log verbosity: `debug`, `info`, `warn`, `error` (default `warn`). |

## Environment Variables

| Variable | Description |
|----------|-------------|
| `GITHUB_TOKEN` | GitHub personal access token for API rate limit mitigation |
| `GH_TOKEN` | Alternative to `GITHUB_TOKEN` (used by gh CLI) |

tomei checks `GITHUB_TOKEN` first, then falls back to `GH_TOKEN`. The token is used for GitHub API requests when downloading tools and resolving aqua registry packages.
