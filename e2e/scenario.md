# E2E Test Scenarios

This document describes the scenarios verified by tomei's E2E tests.

## Test Environment

- **Container**: Ubuntu 24.04-based Docker container (arm64)
- **Image**: `tomei-ubuntu:test`
- **Container Name**: `tomei-e2e-ubuntu`
- **User**: `testuser` (non-root)
- **Environment Variable**: `TOMEI_E2E_CONTAINER` specifies the container name
- **Config Files**: CUE manifests pre-copied to `/home/testuser/manifests/`

## Test Suite Overview

| Suite | Tests | Description |
|-------|-------|-------------|
| tomei on Ubuntu | 33 | Basic commands, installation, env export, idempotency, doctor, runtime upgrade, resource removal |
| Schema Management | 3 | Manifest validation without schema import, init guard, apply confirmation |
| State Backup and Diff | 13 | Backup creation, diff (text/JSON), idempotent diff, upgrade diff, removal diff, backup overwrite |
| Aqua Registry | 10 | Registry initialization, tool installation via aqua registry, OS/arch resolution |
| Delegation Runtime | 9 | Rust runtime installation via delegation, cargo install tool, idempotency |
| Installer Repository | 13 | Helm repository management via delegation, dependency chain (InstallerRepository → Tool), removal |
| Dependency Resolution | 15 | Circular dependency detection, parallel installation, --parallel flag, dependency chains, toolRef chain |
| CUE Ecosystem | 15 | tomei cue init, env CUE_REGISTRY, validate with cue.mod, scaffold, eval, export |
| Update Flags | 12 | --update-runtimes, --update-tools, --update-all plan/apply with alias-versioned delegation runtime, bootstrap.update command verification |
| Commands Pattern | 9 | Self-managed tool install (mise via curl, update-tool via mock), update, remove, resolveVersion, idempotency |
| Refresh Failure | 4 | A failed `--sync` refresh of an installed latest tool keeps the previous install, exits 0, is reported, and is not retried by a plain run (#313) |
| pnpm Layout (real pnpm) | 6 | `node.#PnpmRuntime` of the checkout with the real installer: 10.29.3 fresh, 10.29.3 → 12.14.0, tools under 12, 12.14.0 → 10.29.3, idempotency, fresh 12.14.0 (#304) |

## Scenario Flow

```mermaid
flowchart TD
    subgraph S1["1. tomei on Ubuntu"]
        direction TB
        S1_1["1.1 Basic Commands<br/>version / init / validate / plan"]
        S1_2["1.2 Apply<br/>Runtime(go 1.25.5) + Tool(gh) + Tool(gopls)"]
        S1_3["1.3-1.5 Verify<br/>directories / symlinks / state.json"]
        S1_5a["1.5a Environment Export<br/>tomei env / --shell fish / --export"]
        S1_6["1.6 Idempotency<br/>total_actions=0"]
        S1_7["1.7 Delegation<br/>gopls via go install"]
        S1_8["1.8 Doctor<br/>unmanaged tool detection"]
        S1_9["1.9 Runtime Upgrade<br/>go 1.25.5 → 1.25.6 + taint"]
        S1_10["1.10 Resource Removal<br/>dependency guard + tool/runtime removal"]

        S1_1 --> S1_2 --> S1_3 --> S1_5a --> S1_6 --> S1_7 --> S1_8 --> S1_9 --> S1_10
    end

    subgraph S1b["1b. State Backup and Diff"]
        direction TB
        S1b_1["1b.1 Diff Before First Apply<br/>No backup found message"]
        S1b_2["1b.2 Backup Creation<br/>state.json.bak created / differs from current"]
        S1b_3["1b.3 Diff After First Apply<br/>text / JSON / --no-color"]
        S1b_4["1b.4 Idempotent Diff<br/>No changes since last apply"]
        S1b_5["1b.5 Diff After Upgrade<br/>modified (old → new version)"]
        S1b_6["1b.6 Diff After Removal<br/>removed tool in diff"]
        S1b_7["1b.7 Backup Overwrite<br/>backup updated on each apply"]

        S1b_1 --> S1b_2 --> S1b_3 --> S1b_4 --> S1b_5 --> S1b_6 --> S1b_7
    end

    subgraph S2["2. Aqua Registry"]
        direction TB
        S2_1["2.1 Init<br/>registry ref in state.json"]
        S2_2["2.2 Install<br/>rg 15.1.0 / fd 10.3.0 / jq 1.8.1"]
        S2_3["2.3-2.5 Verify<br/>arch / state / --sync"]
        S2_6["2.6 Idempotency"]
        S2_7["2.7 Upgrade/Downgrade<br/>version switch + idempotency"]

        S2_1 --> S2_2 --> S2_3 --> S2_6 --> S2_7
    end

    subgraph S3["3. Delegation Runtime"]
        direction TB
        S3_1["3.1 Rust Runtime<br/>delegation install + cargo"]
        S3_2["3.2 Cargo Install Tool<br/>sd via cargo install"]
        S3_3["3.3 Idempotency<br/>subsequent applies"]

        S3_1 --> S3_2 --> S3_3
    end

    subgraph S4["4. Installer Repository"]
        direction TB
        S4_1["4.1 Delegation: Helm Repository<br/>aqua → helm tool → bitnami repo"]
        S4_2["4.2 Dependency Chain<br/>InstallerRepository → Tool (helm pull)"]
        S4_3["4.3 Removal<br/>bitnami repo + common-chart removal"]

        S4_1 --> S4_2 --> S4_3
    end

    subgraph S5["5. Dependency Resolution"]
        direction TB
        S5_1["5.1 Circular Detection<br/>2-node / 3-node / invalid"]
        S5_2["5.2 Parallel Install<br/>rg + fd + bat (download)"]
        S5_2_1["5.2.1 --parallel Flag<br/>--parallel 1 (seq) / default<br/>Downloads: header once"]
        S5_2_2["5.2.2 Mixed Parallel<br/>Runtime(go) → Tool(gopls)<br/>dependency order in parallel"]
        S5_3["5.3 ToolRef Chain<br/>aqua → jq → jq-installer"]
        S5_4["5.4 Tool→Installer→Tool<br/>gh → gh-installer → tomei-src"]
        S5_5["5.5 Runtime→Tool Chain<br/>go → go-installer → gopls"]

        S5_1 --> S5_2 --> S5_2_1 --> S5_2_2 --> S5_3 --> S5_4 --> S5_5
    end

    subgraph S6["6. Update Flags"]
        direction TB
        S6_1["6.1 Setup<br/>Mock delegation runtime (alias) + tool"]
        S6_2["6.2 --update-runtimes<br/>Plan shows reinstall, apply reinstalls alias runtime"]
        S6_3["6.3 --update-tools<br/>Plan/apply reinstalls latest-versioned tool"]
        S6_4["6.4 --update-all<br/>Plan/apply reinstalls both runtime and tool"]

        S6_1 --> S6_2 --> S6_3 --> S6_4
    end

    subgraph S7["7. Commands Pattern"]
        direction TB
        S7_1["7.1 Validate & Plan<br/>mise + update-tool"]
        S7_2["7.2 Install<br/>Shell commands (mkdir/echo)"]
        S7_3["7.3 State & Get<br/>resolveVersion, 'commands' display"]
        S7_4["7.4 Idempotency<br/>No changes on re-apply"]
        S7_5["7.5 --update-tools<br/>update command used"]
        S7_6["7.6 Removal<br/>remove command executed"]

        S7_1 --> S7_2 --> S7_3 --> S7_4 --> S7_5 --> S7_6
    end

    S1 --> S1b --> S2 --> S3 --> S4 --> S5 --> S6 --> S7
```

### Dependency Graph Patterns

```mermaid
graph LR
    subgraph P1["Download Pattern"]
        I1[Installer/aqua] --> T1[Tool/rg]
        I1 --> T2[Tool/fd]
        I1 --> T3[Tool/bat]
    end

    subgraph P2["Delegation Pattern"]
        R1[Runtime/go] --> I2[Installer/go]
        I2 --> T4[Tool/gopls]
    end

    subgraph P3["ToolRef Chain"]
        I3[Installer/aqua] --> T5[Tool/jq]
        T5 -.->|toolRef| I4[Installer/jq-installer]
    end

    subgraph P4["Mixed Chain"]
        I5[Installer/download] --> T6[Tool/gh]
        T6 -.->|toolRef| I6[Installer/gh]
        I6 --> T7[Tool/tomei-src]
    end

    subgraph P5["InstallerRepository Chain"]
        T8[Tool/helm via aqua]
        T8 -.->|toolRef| I8[Installer/helm]
        I8 --> IR1[InstallerRepository/bitnami]
        IR1 -.->|repositoryRef| T9[Tool/common-chart]
    end
```

---

## 1. tomei on Ubuntu (Basic Functionality)

### 1.1 Basic Commands

#### `tomei version`
- Displays version information
- Output contains "tomei version"

#### `tomei init`
- Run with `--yes --force` options
- Verifies creation of:
  - `~/.config/tomei/config.cue` (contains `package tomei`)
  - `~/.local/share/tomei/` directory
  - `~/.local/bin/` directory
  - `~/.local/share/tomei/state.json` (contains `version` field)

#### `tomei validate`
- Validates CUE configuration in `~/manifests/`
- Outputs "Validation successful"
- Displays recognized resources:
  - Tool/gh
  - Tool/gopls
  - Runtime/go

#### `tomei plan`
- Shows execution plan
- Output contains "Found" and "resource"

### 1.2 Runtime and Tool Installation

#### `tomei apply` (Initial Run)
- Installs Runtime (Go 1.25.5)
- Installs Tool (gh 2.86.0 - download pattern)
- Installs Tool (gopls v0.21.0 - runtime delegation pattern)
- Output contains:
  - "installing runtime", "name=go", "runtime installed"
  - "installing tool", "name=gh", "tool installed"
  - "name=gopls"

### 1.3 Runtime Installation Verification

#### Directory Structure
- Placed in `~/.local/share/tomei/runtimes/go/1.25.5/`
- `bin/` directory exists

#### Symbolic Links
- `~/go/bin/go` → `~/.local/share/tomei/runtimes/go/1.25.5/bin/go`
- `~/go/bin/gofmt` → `~/.local/share/tomei/runtimes/go/1.25.5/bin/gofmt`
- Verifies go and gofmt symlinks are **NOT** in `~/.local/bin/`

#### Execution Verification
- `GOTOOLCHAIN=local ~/go/bin/go version` → contains "go1.25.5"
- `~/go/bin/gofmt -h` → contains "usage"

### 1.4 Tool Installation Verification (Download Pattern)

#### Directory Structure
- Placed in `~/.local/share/tomei/tools/gh/2.86.0/`
- `gh` binary exists

#### Symbolic Links
- `~/.local/bin/gh` → binary in tools directory

#### Execution Verification
- `~/.local/bin/gh --version` → contains "gh version 2.86.0"

### 1.5 State Management (state.json)

#### Recorded Contents
- `runtimes` section:
  - go runtime version: "1.25.5"
  - binDir contains "go/bin"
- `tools` section:
  - gh tool version: "2.86.0"
  - gopls runtimeRef: "go"
  - gopls package: "golang.org/x/tools/gopls"

### 1.5a Environment Export

#### POSIX Output (`tomei env`)
1. Run `tomei env`
2. Verify:
   - Output contains `export GOROOT=`
   - Output contains `export GOBIN=`
   - Output contains `go/bin` and `.local/bin` in PATH
   - Output is eval-safe and PATH works: `eval '<output>' && GOTOOLCHAIN=local go version` succeeds

#### Fish Output (`tomei env --shell fish`)
1. Run `tomei env --shell fish`
2. Verify:
   - Output contains `set -gx GOROOT`
   - Output contains `fish_add_path`

#### File Export (`tomei env --export`)
1. Run `tomei env --export`
2. Verify:
   - Output mentions `env.sh` file
   - File `~/.config/tomei/env.sh` exists
   - File contains `export GOROOT=`
   - File contains `export PATH=`

### 1.6 Idempotency

#### Subsequent Applies
- Outputs "total_actions=0" (no changes)
- Does NOT contain "installed successfully"

#### Functionality Check
- go, gh, gopls continue to work correctly

### 1.7 Runtime Delegation (go install)

#### gopls Installation Results
- Binary placed at `~/go/bin/gopls`
- `~/go/bin/gopls version` is executable
- Contains "golang.org/x/tools/gopls" and "v0.21.0"

### 1.8 Doctor (Environment Health Check)

#### Clean Environment
- Outputs "No issues found"

#### Unmanaged Tool Detection
1. Install goimports using tomei-managed Go:
   ```bash
   export GOROOT=$HOME/.local/share/tomei/runtimes/go/1.25.5
   export GOBIN=$HOME/go/bin
   ~/go/bin/go install golang.org/x/tools/cmd/goimports@latest
   ```
2. Run `tomei doctor`
3. Verify:
   - Displayed in "[go]" section
   - "goimports" detected as "unmanaged"
   - Suggestions section is shown

### 1.9 Runtime Upgrade (1.25.5 → 1.25.6)

#### Plan Before Upgrade
1. Swap runtime config with upgraded version:
   ```bash
   mv ~/manifests/runtime.cue ~/manifests/runtime.cue.old
   mv ~/manifests/runtime.cue.upgrade ~/manifests/runtime.cue
   ```
2. Run `tomei plan` to preview changes
3. Verify:
   - Output contains "Runtime/go"
   - Output contains "Execution Plan"

#### Upgrade Process
1. Run `tomei apply`
2. Verify:
   - Output contains "installing runtime", "name=go", "version=1.25.6"

#### Post-Upgrade Verification
- `GOTOOLCHAIN=local ~/go/bin/go version` → contains "go1.25.6"
- New runtime placed in `~/.local/share/tomei/runtimes/go/1.25.6/`
- Symlink `~/go/bin/go` points to new version (contains "1.25.6")

#### Taint Logic
- Dependent tools (gopls) are tainted and reinstalled
- gopls continues to work after runtime upgrade
- `~/go/bin/gopls version` → contains "golang.org/x/tools/gopls"

#### State Update
- state.json updated with new version: `"version": "1.25.6"`

#### Idempotency After Upgrade
- Second apply outputs "total_actions=0" (no changes)

### 1.10 Resource Removal

#### Removal Blocked by Dependent Tool
1. Hide runtime manifest:
   ```bash
   mv ~/manifests/runtime.cue ~/manifests/runtime.cue.hidden
   ```
2. Run `tomei apply ~/manifests/`
3. Verify:
   - Apply fails with error
   - Error contains "cannot remove runtime"
   - Error contains "gopls" (the dependent tool)
4. Restore runtime manifest:
   ```bash
   mv ~/manifests/runtime.cue.hidden ~/manifests/runtime.cue
   ```

#### Tool Removal (No Dependencies)
1. Hide tool manifest:
   ```bash
   mv ~/manifests/tools.cue ~/manifests/tools.cue.hidden
   ```
2. Run `tomei apply ~/manifests/`
3. Verify:
   - Apply succeeds
   - `~/.local/bin/gh` symlink no longer exists
   - state.json does not contain `"gh"`

#### Runtime and All Dependent Tools Removed Together
1. Hide runtime, delegation, and toolset manifests:
   ```bash
   mv ~/manifests/runtime.cue ~/manifests/runtime.cue.hidden
   mv ~/manifests/delegation.cue ~/manifests/delegation.cue.hidden
   mv ~/manifests/toolset.cue ~/manifests/toolset.cue.hidden
   ```
2. Run `tomei apply ~/manifests/`
3. Verify:
   - Apply succeeds (no blocking — all dependents removed)
   - `~/go/bin/go` symlink no longer exists
   - `~/go/bin/gopls` binary no longer exists
   - state.json does not contain `"go"` or `"gopls"`

---

## 1c. Schema Management

Schema validation relies on CUE-native imports. Presets (`tomei.terassyi.net/presets/*`) import the schema module, so type constraints are enforced automatically. Schema import tests that require OCI registry access are covered by `tests/cue_ecosystem_integration_test.go` using `modregistrytest`.

### 1c.1 Validation Without Schema Import

#### Valid Manifest
1. Run `tomei cue init` to set up `cue.mod/`
2. Write a manifest without `import "tomei.terassyi.net/schema"` (plain CUE fields)
3. Run `tomei validate` — succeeds with "Validation successful"

### 1c.2 Init Guard

#### Apply Before Init
1. Move `~/.local/share/tomei/state.json` to backup
2. Run `tomei apply --yes ~/schema-mgmt-test/fresh-home/tools.cue`
3. Error contains "tomei is not initialized" and "tomei init"
4. Restore `state.json` from backup

### 1c.3 Apply Confirmation Prompt

#### Proceeds with --yes
1. Run `tomei apply --yes ~/manifests/`
2. Command succeeds
3. Output does not contain `[y/N]` prompt

---

## 1b. State Backup and Diff

### 1b.1 Diff Before First Apply

#### No Backup Message
- Environment is reset (init --force, backup/tools/runtimes removed)
- Run `tomei state diff`
- Outputs "No backup found"

### 1b.2 Backup Creation

#### `state.json.bak` Created During Apply
1. Record `state.json` content before apply
2. Run `tomei apply ~/manifests/`
3. Verify `state.json.bak` exists
4. Verify backup content matches pre-apply state

#### Backup Differs from Current State
- Current `state.json` contains go/gh/gopls versions
- Backup does NOT contain gh version (was empty state before apply)

### 1b.3 Diff After First Apply

#### Text Format
- `tomei state diff` shows "State changes" header
- Shows `+` marker for added resources
- Shows go (with version), gh (with version), gopls
- Summary line contains "added"

#### JSON Format
- `tomei state diff --output json`
- Contains `"changes"` array, `"type": "added"`
- Contains `"kind": "runtime"`, `"name": "go"`
- Contains `"kind": "tool"`, `"name": "gh"`

#### `--no-color` Flag
- `tomei state diff --no-color`
- Output does NOT contain ANSI escape codes (`\x1b[`)
- Output still contains "State changes" and diff content

### 1b.4 Diff After Idempotent Apply

#### No Changes
1. Run `tomei apply ~/manifests/` (second time, no changes)
2. Run `tomei state diff`
3. Output contains "No changes since last apply"

### 1b.5 Diff After Version Upgrade

#### Backup Contains Old Version
1. Swap `runtime.cue` with `runtime.cue.upgrade` (go version change)
2. Run `tomei apply ~/manifests/`
3. Backup contains old go version
4. Current state contains new go version

#### Text Diff Shows Modification
- `tomei state diff` shows "State changes"
- Contains go, old version, new version
- Summary contains "modified"

#### JSON Diff Shows Modification
- `tomei state diff --output json`
- Contains `"type": "modified"`, `"name": "go"`
- Contains `"oldVersion"` and `"newVersion"` with correct versions

#### Cleanup
- Restore original `runtime.cue` and apply to revert

### 1b.6 Diff After Resource Removal

#### Text Diff Shows Removed
1. Hide `tools.cue` (rename to `.hidden`)
2. Run `tomei apply ~/manifests/`
3. `tomei state diff` shows gh with "removed"

#### JSON Diff Shows Removed
- `tomei state diff --output json`
- Contains `"type": "removed"`, `"name": "gh"`

#### Cleanup
- Restore `tools.cue` from `.hidden`

### 1b.7 Backup Overwrite

#### Overwrites on Each Apply
1. Record current backup content
2. Run `tomei apply ~/manifests/`
3. New backup content differs from previous backup

---

## 2. Aqua Registry Integration

### 2.1 Registry Initialization

#### `tomei init` with Registry
- Run `tomei init --yes --force`
- Verifies state.json contains:
  - `registry.aqua.ref` (e.g., "v4.465.0")
  - `registry.aqua.updatedAt`

#### Registry Ref Format
- ref matches pattern `v\d+\.\d+\.\d+`

### 2.2 Tool Installation via Aqua Registry

#### Configuration
- 3 Tools installed via aqua registry (package field):
  - ripgrep 15.1.0 (`BurntSushi/ripgrep`)
  - fd v10.3.0 (`sharkdp/fd`)
  - jq jq-1.8.1 (`jqlang/jq`)

#### Validation
- `tomei validate ~/manifests/registry/` succeeds
- Recognizes Tool/rg, Tool/fd, Tool/jq

#### Installation
- `tomei apply ~/manifests/registry/` installs all tools
- Output contains "installing tool" and "tool installed"

#### Version Verification
- `~/.local/bin/rg --version` → "ripgrep 15.1.0"
- `~/.local/bin/fd --version` → "fd 10.3.0"
- `~/.local/bin/jq --version` → "jq-1.8.1"

### 2.3 OS/Arch Resolution

#### Binary Architecture
- `file ~/.local/bin/rg` → "ARM aarch64"
- Verifies aqua registry replacements work correctly for linux-arm64

### 2.4 State Recording

#### Package Field
- state.json contains package info for each tool:
  - `tools.rg.package` = "BurntSushi/ripgrep"
  - `tools.fd.package` = "sharkdp/fd"
  - `tools.jq.package` = "jqlang/jq"

### 2.5 Registry Sync

#### `--sync` Flag
- `tomei apply --sync ~/manifests/registry/`
- Logs contain "aqua registry" message

### 2.6 Idempotency

#### Subsequent Applies
- Second `tomei apply ~/manifests/registry/` outputs "total_actions=0"
- All tools continue to work correctly

### 2.7 Version Upgrade/Downgrade

#### Downgrade to Older Version
1. Swap manifest to older versions:
   ```bash
   mv ~/manifests/registry/tools.cue ~/manifests/registry/tools.cue.new
   mv ~/manifests/registry/tools.cue.old ~/manifests/registry/tools.cue
   ```
2. Run `tomei apply ~/manifests/registry/`
3. Verify older versions installed:
   - `~/.local/bin/rg --version` → "ripgrep 14.1.1"
   - `~/.local/bin/fd --version` → "fd 10.2.0"
   - `~/.local/bin/jq --version` → "jq-1.7.1"

#### Upgrade to Newer Version
1. Swap manifest back to newer versions
2. Run `tomei apply ~/manifests/registry/`
3. Verify newer versions installed:
   - `~/.local/bin/rg --version` → "ripgrep 15.1.0"
   - `~/.local/bin/fd --version` → "fd 10.3.0"
   - `~/.local/bin/jq --version` → "jq-1.8.1"

#### Idempotency After Version Changes
- Second apply outputs "total_actions=0"

### 2.8 Version With version_prefix

jq releases are tagged `jq-<version>` (`version_prefix: jq-` in the aqua registry).

1. Set `_jqVersion` to the prefixed form `jq-1.8.1` and run `tomei apply ~/manifests/registry/`
2. `~/.local/bin/jq --version` → "jq-1.8.1"
3. Run apply again → "No changes to apply" (the prefixed form is stable in state)
4. Set `_jqVersion` back to `1.8.1`, apply, and verify `jq --version` again

---

## 4. Installer Repository

### 4.1 Delegation: Helm Repository

#### Configuration
- Tool/helm: latest (aqua registry, package: helm/helm)
- Installer/helm: delegation pattern, toolRef → Tool/helm, commands: helm repo add
- InstallerRepository/bitnami: delegation source, helm repo add/check/remove

#### Dependency Chain
```
Tool/helm (aqua) → Installer/helm (toolRef) → InstallerRepository/bitnami
```

#### Validation
- `tomei validate ~/installer-repo-test/helm-repo.cue` succeeds
- Recognizes Tool/helm, InstallerRepository/bitnami

#### Installation
- `tomei apply ~/installer-repo-test/helm-repo.cue` installs helm and adds bitnami repository

#### Helm Binary Verification
- `~/.local/bin/helm version` is executable
- Contains "Version:"

#### Repository Registration
- `helm repo list` → output contains "bitnami"

#### State Recording
- state.json `installerRepositories` section contains:
  - `"bitnami"` entry
  - `"sourceType": "delegation"`
  - `"installerRef": "helm"`

#### Idempotency
- Second `tomei apply ~/installer-repo-test/helm-repo.cue` succeeds
- `helm repo list` still contains "bitnami"

### 4.2 Dependency Chain: InstallerRepository → Tool (helm pull)

#### Configuration
- Same base as 4.1 (helm latest via aqua → bitnami)
- Installer/helm: delegation pattern, commands use `helm pull bitnami/{{.Package}}`
- Tool/common-chart: `package: "common"` (latest), `repositoryRef: "bitnami"`

#### Full Dependency Chain
```
Tool/helm (aqua) → Installer/helm (toolRef)
                        ↓
                InstallerRepository/bitnami
                        ↓ (repositoryRef)
                Tool/common-chart (helm pull bitnami/common)
```

#### Validation
- `tomei validate ~/installer-repo-test/repo-with-tool.cue` succeeds
- Recognizes Tool/helm, InstallerRepository/bitnami, Tool/common-chart

#### Installation
- `tomei apply ~/installer-repo-test/repo-with-tool.cue` succeeds
- InstallerRepository installed before dependent Tool (ordering guaranteed by repositoryRef)

#### Repository Registration
- `helm repo list` → output contains "bitnami"

#### Chart Download Verification
- `/tmp/tomei-e2e-charts/common-*.tgz` file exists (latest version)

#### State Recording
- state.json `tools` section contains `"common-chart"`
- state.json `installerRepositories` section contains `"bitnami"`

#### Idempotency
- Second `tomei apply ~/installer-repo-test/repo-with-tool.cue` succeeds without errors

### 4.3 Removal

#### Manifest Reduction
1. Apply a reduced manifest containing only Tool/helm (no InstallerRepository, no common-chart)
2. `tomei apply ~/installer-repo-test/helm-only.cue` succeeds

#### Verification
- `helm repo list` does NOT contain "bitnami" (repository removed)
- state.json does NOT contain `"bitnami"` in installerRepositories
- state.json does NOT contain `"common-chart"` in tools

---

## 5. Dependency Resolution

### 5.1 Circular Dependency Detection

#### Two-Node Cycle
```
Installer(a) → Tool(b) → Installer(a)
```
- Installer references Tool via toolRef
- Tool references that Installer via installerRef
- `tomei validate` returns error
- Error message contains "circular dependency"

#### Three-Node Cycle
```
Tool(a) → Installer(c) → Tool(c) → Installer(b) → Tool(a)
```
- Circular reference involving 3 resources
- `tomei validate` returns error
- Error message contains "circular dependency"

#### Both runtimeRef and toolRef Specified
- Installer specifies both runtimeRef and toolRef
- `tomei validate` returns error
- Error message contains "runtimeRef" and "toolRef"

### 5.2 Parallel Tool Installation

#### Configuration
- aqua installer (download pattern)
- 3 independent Tools:
  - ripgrep 14.1.1
  - fd 10.2.0
  - bat 0.24.0

#### Verification
1. `tomei validate` succeeds
2. `tomei apply` installs all 3 tools
3. Version check for each tool:
   - `~/.local/bin/rg --version` → "ripgrep 14.1.1"
   - `~/.local/bin/fd --version` → "fd 10.2.0"
   - `~/.local/bin/bat --version` → "bat 0.24.0"

#### Idempotency
- Second apply outputs "total_actions=0" or "no changes"

### 5.2.1 `--parallel` Flag Behavior

#### Sequential Execution (`--parallel 1`)
- `tomei apply --parallel 1 ~/dependency-test/parallel.cue`
- All 3 tools (rg, fd, bat) installed correctly
- Version verification:
  - `~/.local/bin/rg --version` → "ripgrep 14.1.1"
  - `~/.local/bin/fd --version` → "fd 10.2.0"
  - `~/.local/bin/bat --version` → "bat 0.26.1"
- Non-TTY output contains "Commands:" header exactly once

#### Default Parallelism (`--parallel 5`)
- `tomei apply ~/dependency-test/parallel.cue` (no flag, default)
- All 3 tools installed correctly
- Non-TTY output contains "Commands:" header exactly once (no duplicates from concurrent writes)

### 5.2.2 Runtime and Tool Mixed Parallel Execution

#### Configuration
```
Runtime(go) → Installer(go) → Tool(gopls)
```
- Same as runtime-chain.cue but executed with default parallelism

#### Verification
1. `tomei apply ~/dependency-test/runtime-chain.cue` succeeds
2. Go runtime installed before gopls (dependency order preserved in parallel mode):
   - `GOTOOLCHAIN=local ~/.local/share/tomei/runtimes/go/1.23.5/bin/go version` → "go1.23"
   - `~/go/bin/gopls version` → "golang.org/x/tools/gopls"
3. state.json records both "go" and "gopls"

### 5.3 ToolRef Dependency Chain

#### Configuration
```
Installer(aqua) → Tool(jq) → Installer(jq-installer)
```
- aqua: download pattern Installer
- jq: Tool installed via aqua
- jq-installer: Installer referencing jq via toolRef

#### Verification
1. `tomei validate` correctly recognizes dependencies:
   - Installer/aqua
   - Tool/jq
   - Installer/jq-installer
2. `tomei apply` installs jq
3. `~/.local/bin/jq --version` → contains "jq-1.7"

### 5.4 Tool → Installer → Tool Chain (gh clone)

#### Configuration
```
Tool(gh) → Installer(gh) [toolRef] → Tool(tomei-src)
```
- gh: Tool installed via download pattern
- gh installer: Installer referencing gh via toolRef, uses `gh repo clone`
- tomei-src: Tool (repository) cloned via gh installer

#### Verification
1. `tomei validate` recognizes all resources:
   - Tool/gh
   - Installer/gh
   - Tool/tomei-src
2. `tomei apply` installs gh tool first
3. gh is available: `~/.local/bin/gh --version`
4. tomei repository is cloned:
   - `~/repos/tomei-src/` directory exists
   - `~/repos/tomei-src/go.mod` exists
   - `~/repos/tomei-src/cmd/tomei/main.go` exists

### 5.5 Runtime → Tool Dependency Chain

#### Configuration
```
Runtime(go) → Installer(go) → Tool(gopls)
```
- Go Runtime 1.23.5: download pattern
- Go Installer: references Go Runtime via runtimeRef
- gopls Tool: references Go Installer via installerRef and Go Runtime via runtimeRef

#### Verification
1. `tomei validate` recognizes all resources:
   - Runtime/go
   - Installer/go
   - Tool/gopls
2. `tomei apply` installs in correct order:
   - Runtime installed first
   - Tool installed after
3. Go 1.23.5 correctly installed:
   - `GOTOOLCHAIN=local ~/.local/share/tomei/runtimes/go/1.23.5/bin/go version`
   - Contains "go1.23"
4. gopls correctly installed:
   - `~/go/bin/gopls version`
   - Contains "golang.org/x/tools/gopls"

---

## 5b. pnpm Layout (real pnpm, #304)

Fixture: `e2e/config/pnpm-layout-test/`. `runtime.cue` imports
`tomei.terassyi.net/presets/node`, resolved from `cue.mod/pkg/`, which setup
fills with `cuemodule/schema/schema.cue` and `cuemodule/presets/node/node.cue`
of the checkout (Dockerfile `COPY --from=cuemodule`, native
`copyTestConfigs`). pnpm 11+ installs into `$PNPM_HOME/bin/`, pnpm 10 into
`$PNPM_HOME`; the preset must expose `$PNPM_HOME/{pnpm,pnpx,node}` and global
bins in `$PNPM_HOME` for both, whatever was installed before.

Checked after every apply (P-1'):
- `~/.local/share/pnpm/pnpm --version` and `pnpm --version` after
  `eval "$(tomei env)"` print the declared version; `command -v pnpm` is
  `$PNPM_HOME/pnpm`; `$PNPM_HOME/pnpx` exists
- `$PNPM_HOME/node --version` and `node --version` (tomei env PATH) run
- 10.x: `$PNPM_HOME/pnpm` is a regular file, no `bin/{pnpm,pnpx,pn,pnx}`, no
  top-level `pn`/`pnx`; 11+: `$PNPM_HOME/{pnpm,pnpx}` are links into `bin/`,
  no regular top-level `pn`/`pnx`
- no `*.tomei-old` left; state records the declared version

### 5b.1 Fresh pnpm 10.29.3 + tool A
`prettier@3.5.3` runs from the tomei env PATH and is in `$PNPM_HOME`.

### 5b.2 pnpm 10.29.3 → 12.14.0
The prettier installed under 10 keeps running; `tomei env` exports
`pnpm_config_global_bin_dir`.

### 5b.3 Tool B and re-added tool A under 12.14.0
`json5@2.2.3` (new) and `prettier@3.6.2` (re-added) run from PATH and are in
`$PNPM_HOME`, not in `$PNPM_HOME/bin`.

### 5b.4 pnpm 12.14.0 → 10.29.3
The 10 layout is restored and the 11+ copies are gone.

### 5b.5 Idempotency
Re-apply prints "No changes to apply".

### 5b.6 Fresh pnpm 12.14.0 (#304 repro)
From an empty state and pnpm home: pnpm 12.14.0 with prettier and json5, both
on PATH and in `$PNPM_HOME`.

---

## Running Tests

### Prerequisites
1. Docker installed

### Execution Steps

From the repository root:

```bash
# Run all E2E tests (recommended)
make test-e2e
```

This command automatically:
1. Builds tomei binary for linux/arm64
2. Builds Docker image (`tomei-ubuntu:test`) with:
   - tomei binary installed at `/usr/local/bin/tomei`
   - Config files pre-copied to `/home/testuser/manifests/`
   - Non-root user (`testuser`) for realistic testing
3. Starts container (`tomei-e2e-ubuntu`)
4. Runs Ginkgo tests
5. Cleans up container

### Manual Execution (for debugging)

```bash
cd e2e

# Build binary and image
make build

# Start container
make up

# Run tests
make test

# Or exec into container for manual inspection
make exec

# Cleanup
make down
```

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `TOMEI_E2E_CONTAINER` | Container name for tests | `tomei-e2e-ubuntu` |

---

## Test Configuration Files

### `e2e/config/runtime.cue`
Go Runtime 1.25.5 definition (linux-arm64) - initial version

### `e2e/config/runtime.cue.upgrade`
Go Runtime 1.25.6 definition (linux-arm64) - upgraded version
(uses `.upgrade` extension to avoid CUE conflict when both files are in same directory)

### `e2e/config/tools.cue`
gh CLI 2.86.0 definition (linux-arm64, download pattern)

### `e2e/config/delegation.cue`
gopls v0.21.0 definition (runtime delegation pattern)

### `e2e/config/toolref.cue`
Tool → Installer → Tool chain definition:
- gh installer with toolRef (depends on gh tool)
- tomei-src tool (cloned via gh installer)

### `e2e/config/registry/tools.cue`
Aqua registry-based tool definitions:
- ripgrep 15.1.0 (package: BurntSushi/ripgrep)
- fd v10.3.0 (package: sharkdp/fd)
- jq jq-1.8.1 (package: jqlang/jq)

### `e2e/config/installer-repo-test/helm-repo.cue`
Helm repository management test:
- Tool/helm latest (aqua registry, package: helm/helm)
- Installer/helm (delegation, toolRef → helm, commands: helm repo add)
- InstallerRepository/bitnami (delegation source, helm repo add/check/remove)

### `e2e/config/installer-repo-test/repo-with-tool.cue`
Full dependency chain test:
- Tool/helm latest (aqua), InstallerRepository/bitnami (same base)
- Installer/helm (delegation, commands: helm pull bitnami/{{.Package}})
- Tool/common-chart (package: common, latest, repositoryRef: bitnami)

### `e2e/config/installer-repo-test/helm-only.cue`
Reduced manifest for removal test:
- Tool/helm latest (aqua) only (no InstallerRepository, no common-chart)

---

## 6. CUE Ecosystem

### 6.1 `tomei cue init`

#### Creates Module Files
1. Create a target directory
2. Run `tomei cue init <dir>`
3. Verify:
   - `cue.mod/module.cue` created
   - Contains `module: "manifests.local@v0"`, `language: version:`, `"tomei.terassyi.net@v0"`
   - `tomei_platform.cue` created
   - Contains `package tomei`, `@tag(os)`, `@tag(arch)`, `@tag(headless,type=bool)`

#### Refuses Overwrite Without `--force`
1. Run `tomei cue init <dir>` (creates files)
2. Run `tomei cue init <dir>` again (no --force)
3. Command fails (file already exists)

#### Overwrites With `--force`
1. Run `tomei cue init <dir>` (creates files)
2. Run `tomei cue init --force <dir>`
3. Command succeeds, files updated

#### Custom Module Name
1. Run `tomei cue init --module-name myproject@v0 <dir>`
2. Verify `cue.mod/module.cue` contains `module: "myproject@v0"`

#### Resolves Module Version from OCI Registry
1. Create a target directory
2. Run `tomei cue init <dir>` (queries ghcr.io for latest version)
3. Verify `cue.mod/module.cue`:
   - Contains `"tomei.terassyi.net@v0"`
   - Dependency version matches `v: "v0.\d+.\d+"` (resolved from registry, not hardcoded)

### 6.2 `tomei env` with CUE Module

#### CUE_REGISTRY Present When `cue.mod/` Exists
1. Run `tomei cue init <dir>` (creates `cue.mod/`)
2. Run `tomei env` from that directory
3. Output contains `CUE_REGISTRY`

#### CUE_REGISTRY Absent When No `cue.mod/`
1. Create a directory without `cue.mod/`
2. Run `tomei env` from that directory
3. Output does NOT contain `CUE_REGISTRY`

### 6.3 Validate with `cue.mod/`

#### Platform Tags Without Imports
1. Run `tomei cue init <dir>`
2. Write manifest with `@tag(os)` and `@tag(arch)` (no imports)
3. Run `tomei validate <dir>`
4. Validation succeeds, resource recognized

### 6.4 `tomei cue scaffold`

#### Schema Import Output
1. Run `tomei cue scaffold tool`
2. Output contains `import "tomei.terassyi.net/schema"` and `schema.#Tool`
3. Output contains `kind:       "Tool"`

#### Bare Output
1. Run `tomei cue scaffold tool --bare`
2. Output does NOT contain `import`
3. Output contains `kind:       "Tool"`

#### All Resource Kinds
1. Run `tomei cue scaffold <kind>` for each of: tool, runtime, installer, installer-repository, toolset
2. Each output contains `package tomei`

#### Unknown Kind
1. Run `tomei cue scaffold unknown`
2. Command fails with error

### 6.5 `tomei cue eval`

#### CUE Text Output
1. Run `tomei cue init <dir>` to set up `cue.mod/`
2. Write a manifest with a Tool resource
3. Run `tomei cue eval <dir>/`
4. Output contains `apiVersion`, `metadata.name`, `installerRef` values in CUE text format

#### @tag() Resolution
1. Write a manifest with `@tag(os)` and `@tag(arch)` in the eval directory
2. Run `tomei cue eval <dir>/`
3. Output contains a concrete URL with actual OS/arch values (e.g., `linux_amd64`, `darwin_arm64`)

### 6.6 `tomei cue export`

#### JSON Output
1. Run `tomei cue init <dir>` to set up `cue.mod/`
2. Write a manifest with a Tool resource
3. Run `tomei cue export <dir>/`
4. Output contains `"apiVersion"`, `"tomei.terassyi.net/v1beta1"`, `"jq"` in JSON format
5. Output is valid JSON (`json.Unmarshal` succeeds)

---

## 7. Update Flags (--update-runtimes / --update-all)

### 7.1 Initial Setup

#### Validation
- `tomei validate ~/update-flags-test/` succeeds
- Recognizes Runtime/mock-rt, Runtime/mock-exact-rt, Tool/mock-tool, Tool/latest-mock-tool and Tool/latest-exact-tool

#### Installation
- `tomei apply ~/update-flags-test/` installs the mock delegation runtime and tool
- state.json records:
  - Runtime/mock-rt with `versionKind: "alias"` and `specVersion: "stable"`
  - Resolved version: "1.0.0" (from `resolveVersion: ["echo 1.0.0"]`)
- Marker file `/tmp/mock-rt/marker` contains "installed" (bootstrap.install was used)
- `latest-exact-tool` is installed once (one line in `/tmp/mock-exact-rt/installs`)

#### Idempotency
- Second `tomei apply ~/update-flags-test/` outputs "total_actions=0"

### 7.2 `--update-runtimes`

#### Plan Preview
1. Run `tomei plan --update-runtimes ~/update-flags-test/`
2. Verify:
   - The `Runtime/mock-rt` line is marked `[↻ reinstall]` (alias runtime is tainted); `Runtime/mock-exact-rt` is not

#### Apply
1. Run `tomei apply --update-runtimes ~/update-flags-test/`
2. Verify:
   - Runtime is reinstalled using bootstrap.update command (not bootstrap.install)
   - Output contains "mock-rt"
   - Marker file `/tmp/mock-rt/marker` contains "updated"

#### Idempotency After Update
- `tomei apply ~/update-flags-test/` outputs "total_actions=0"

### 7.3 `--update-tools`

`--update-tools` does not update runtimes. `Tool/latest-exact-tool` (a
`latest` tool on the exact runtime `Runtime/mock-exact-rt`) is re-resolved as
before; `Tool/latest-mock-tool` (a `latest` tool on the alias runtime
`Runtime/mock-rt`) is held back with a notice.

#### Plan Preview
1. Run `tomei plan --update-tools ~/update-flags-test/`
2. Verify:
   - The `Tool/latest-exact-tool` line is marked `[↻ reinstall]`, and the summary says "1 to reinstall"
   - Neither `Tool/latest-mock-tool` nor `Runtime/mock-rt` is marked `[↻ reinstall]`
   - The held-back notice lists `- latest-mock-tool (runtime mock-rt)` and mentions `--update-all`

#### Apply
1. Reset `/tmp/mock-rt/marker` to "installed", then run `tomei apply --update-tools ~/update-flags-test/`
2. Verify:
   - `latest-exact-tool` is installed exactly once more (one more line in `/tmp/mock-exact-rt/installs`)
   - Marker file `/tmp/mock-rt/marker` still contains "installed" (bootstrap.update did not run)
   - The held-back notice line appears once, in the plan preview only

#### Idempotency After Update Tools
- `tomei apply ~/update-flags-test/` outputs "No changes to apply" and no held-back notice

### 7.4 `--update-all`

#### Plan Preview
1. Run `tomei plan --update-all ~/update-flags-test/`
2. Verify:
   - The `Runtime/mock-rt`, `Tool/latest-mock-tool` and `Tool/latest-exact-tool` lines are marked `[↻ reinstall]` (`Tool/mock-tool` is not)
   - No held-back notice (the runtime is updated in the same run)

#### Apply
1. Run `tomei apply --update-all ~/update-flags-test/`
2. Verify:
   - Both runtime and tool are processed
   - `latest-exact-tool` is installed exactly once more
   - Output contains "mock-rt"
   - Marker file `/tmp/mock-rt/marker` contains "updated" (bootstrap.update was used)

#### Idempotency After Update All
- `tomei apply ~/update-flags-test/` outputs "total_actions=0"

---

### `e2e/config/update-flags-test/runtime.cue`
Mock delegation runtime:
- Version: "stable" (alias)
- ResolveVersion: `echo 1.0.0`
- Bootstrap install: creates /tmp/mock-rt directory, writes "installed" to marker file
- Bootstrap update: writes "updated" to marker file (lightweight update path)

### `e2e/config/update-flags-test/tool.cue`
Mock tool:
- runtimeRef: "mock-rt"
- package: "mock-package"
- version: "0.1.0"

### `e2e/config/update-flags-test/latest-tool.cue`
Mock tool with latest version:
- runtimeRef: "mock-rt"
- package: "latest-mock-package"
- No version field (VersionLatest — tainted by --update-tools)

### `e2e/config/commands-test/update.cue`
Mock tool for verifying `commands.update` vs `commands.install` dispatch.
When `--update-tools` is used, the engine should run `commands.update` instead of
`commands.install`. The marker file distinguishes which command ran:
"installed" = install command, "updated" = update command.
Real tools (like mise) cannot distinguish this because their update
is not observable via a side-effect file.
- install: creates `/tmp/tomei-cmd-update-test/marker` with content "installed"
- update: overwrites marker with "updated"
- check: verifies marker file exists
- remove: removes `/tmp/tomei-cmd-update-test/` directory
- resolveVersion: echoes "2.0.0"

### `e2e/config/commands-test/mise.cue`
Real-world self-managed tool (mise — polyglot tool version manager):
- install: `curl -fsSL https://mise.jdx.dev/install.sh | sh` (downloads binary to `~/.local/bin/mise`)
- check: `mise --version`
- remove: `mise implode --yes` (removes binary and all data)
- resolveVersion: `mise --version | awk '{print $1}'` (extracts semver like "2026.2.19")

---

## 8. Commands Pattern (Self-Managed Tools)

### 8.1 Validate and Plan

#### Validation
- `tomei validate ~/commands-test/` succeeds
- Recognizes Tool/update-tool and Tool/mise

#### Plan
- `tomei plan ~/commands-test/` shows both tools
- Output contains "update-tool" and "mise"

### 8.2 Install via Commands Pattern

#### Apply
1. Run `tomei apply ~/commands-test/`
2. Verify:
   - Output contains "Apply complete!"
   - Marker file `/tmp/tomei-cmd-update-test/marker` contains "installed"
   - `mise --version` outputs a valid semver (real binary downloaded via curl)

### 8.3 State Recording and Display

#### State JSON
1. Run `tomei get tools -o json`
2. Verify:
   - Tool/update-tool version is "2.0.0" (from resolveVersion)
   - Tool/mise version matches `\d{4}\.\d+\.\d+` (resolved from `mise --version`)

#### Table Display
1. Run `tomei get tools`
2. Verify output contains "commands" (INSTALLER/RUNTIME column)

### 8.4 Idempotency

- Second `tomei apply ~/commands-test/` outputs "No changes to apply"
- Marker files preserved

### 8.5 Update with `--update-tools`

1. Run `tomei apply --yes --update-tools ~/commands-test/`
2. Verify:
   - update-tool's marker file changes to "updated" (update command used)
3. Subsequent `tomei apply ~/commands-test/` outputs "No changes to apply"

### 8.6 Removal

#### mise removal
1. Hide `mise.cue` (rename to `.hidden`)
2. Run `tomei apply ~/commands-test/`
3. Verify:
   - `which mise` fails (binary removed via `mise implode --yes`)
   - update-tool marker still exists (not affected)

#### Restore and re-install
1. Restore all hidden manifests
2. Run `tomei apply ~/commands-test/`
3. Verify mise binary works again

---

## 9. Refresh Failure (#313)

Fixture: `e2e/config/refresh-failure-test/`. `Runtime/rf-rt` is an exact
delegation runtime (so `--sync` holds nothing back); its install command copies
`/tmp/rf-upstream/version` into the tool's BinPath and fails while
`/tmp/rf-upstream/broken-<package>` exists. `Tool/rf-broken` and
`Tool/rf-sibling` are latest tools on it (one delegation group).

### 9.1 Initial Install
- Upstream is 1.0.0; `tomei apply ~/refresh-failure-test/` installs both tools (BinPath contents "1.0.0")

### 9.2 Refresh-Only Failure Is Soft
1. Publish 2.0.0 upstream and create `/tmp/rf-upstream/broken-rf-broken`
2. Run `tomei apply --sync ~/refresh-failure-test/`
3. Verify:
   - Exit code 0
   - Output contains "1 tool(s) not refreshed (previous version kept):", `tomei logs tool/rf-broken` and the `--sync` retry hint
   - Summary shows "Not refreshed: 1" and no "Failed:"
   - `tomei get tools rf-broken -o json`: version, updatedAt and binPath unchanged, no taintReason
   - rf-broken's BinPath still contains "1.0.0"; rf-sibling (same delegation group) was refreshed to "2.0.0"
   - `tomei logs tool/rf-broken` shows the mock's error output

### 9.3 No Retry on a Plain Run
- `tomei apply ~/refresh-failure-test/` (marker still present) outputs "No changes to apply" and no not-refreshed section

### 9.4 Recovery
- After removing the marker, `tomei apply --sync ~/refresh-failure-test/` refreshes rf-broken to "2.0.0" with no not-refreshed section

---

## CUE Tag Resolution

All CUE manifests use CUE native `@tag()` for environment values.
The loader passes `os`, `arch`, and `headless` tags via `load.Config{Tags: ...}`.

Manifests that need OS/arch declare:

```cue
_os:   string @tag(os)
_arch: string @tag(arch)
```

Presets (e.g., `gopreset.#GoRuntime`) handle this internally.
