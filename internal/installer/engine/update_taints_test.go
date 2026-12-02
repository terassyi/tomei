package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// Helpers for building declared resources in applyUpdateTaints tests.

func closureTool(name string, spec resource.ToolSpec) *resource.Tool {
	return &resource.Tool{
		BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: name}},
		ToolSpec:     &spec,
	}
}

func closureRuntime(name string, spec *resource.RuntimeSpec) *resource.Runtime {
	return &resource.Runtime{
		BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindRuntime, Metadata: resource.Metadata{Name: name}},
		RuntimeSpec:  spec,
	}
}

func closureInstaller(name string, spec resource.InstallerSpec) *resource.Installer {
	return &resource.Installer{
		BaseResource:  resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindInstaller, Metadata: resource.Metadata{Name: name}},
		InstallerSpec: &spec,
	}
}

func closureRepository(name, installerRef string) *resource.InstallerRepository {
	return &resource.InstallerRepository{
		BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindInstallerRepository, Metadata: resource.Metadata{Name: name}},
		InstallerRepositorySpec: &resource.InstallerRepositorySpec{
			InstallerRef: installerRef,
			Source:       resource.InstallerRepositorySourceSpec{Type: resource.InstallerRepositorySourceDelegation},
		},
	}
}

func latestToolState(runtimeRef string) *resource.ToolState {
	return &resource.ToolState{Version: "1.0.0", VersionKind: resource.VersionLatest, RuntimeRef: runtimeRef}
}

func aliasToolState(runtimeRef string) *resource.ToolState {
	return &resource.ToolState{Version: "1.0.0", VersionKind: resource.VersionAlias, SpecVersion: "stable", RuntimeRef: runtimeRef}
}

func exactToolState() *resource.ToolState {
	return &resource.ToolState{Version: "1.0.0", VersionKind: resource.VersionExact, SpecVersion: "1.0.0", RuntimeRef: "rust"}
}

func aliasRuntimeState() *resource.RuntimeState {
	return &resource.RuntimeState{
		Type:           resource.InstallTypeDelegation,
		Version:        "1.99.1",
		VersionKind:    resource.VersionAlias,
		SpecVersion:    "stable",
		TaintOnUpgrade: true,
	}
}

func exactRuntimeState() *resource.RuntimeState {
	return &resource.RuntimeState{
		Type:        resource.InstallTypeDownload,
		Version:     "1.25.6",
		VersionKind: resource.VersionExact,
		SpecVersion: "1.25.6",
	}
}

// rustRuntime is a rust-preset-shaped floating delegation runtime.
func rustRuntime() *resource.Runtime {
	return closureRuntime("rust", delegationSpecWithResolve("stable"))
}

// binstallChain declares eza -> Installer binstall -> Tool cargo-binstall -> Runtime rust.
func binstallChain() []resource.Resource {
	return []resource.Resource{
		rustRuntime(),
		closureTool("cargo-binstall", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "cargo-binstall"}}),
		closureInstaller("binstall", resource.InstallerSpec{
			Type:     resource.InstallTypeDelegation,
			ToolRef:  "cargo-binstall",
			Commands: &resource.CommandsSpec{Install: []string{"cargo binstall {{.Package}}"}},
		}),
		closureTool("eza", resource.ToolSpec{InstallerRef: "binstall", Package: &resource.Package{Name: "eza"}}),
	}
}

// TestApplyUpdateTaints_DependencyClosure covers #314: update flags only
// select seeds, and the selection is closed over the seeds' floating
// dependencies within the resources handled in this run.
func TestApplyUpdateTaints_DependencyClosure(t *testing.T) {
	t.Parallel()

	const (
		none    = resource.TaintReason("")
		sync    = resource.TaintReasonSyncUpdate
		update  = resource.TaintReasonUpdateRequested
		depRef  = resource.TaintReasonDependencyRefresh
		rtUpgrd = resource.TaintReasonRuntimeUpgraded
	)

	tests := []struct {
		name         string
		cfg          UpdateConfig
		resources    []resource.Resource
		tools        map[string]*resource.ToolState
		runtimes     map[string]*resource.RuntimeState
		wantTools    map[string]resource.TaintReason
		wantRuntimes map[string]resource.TaintReason
	}{
		{
			name: "direct runtimeRef: --sync refreshes the floating runtime of a latest tool",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}}),
			},
			tools:        map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name:      "installer toolRef chain: floating intermediate tool and runtime are refreshed",
			cfg:       UpdateConfig{SyncMode: true},
			resources: binstallChain(),
			tools: map[string]*resource.ToolState{
				"eza":            {Version: "0.20.0", VersionKind: resource.VersionLatest, InstallerRef: "binstall"},
				"cargo-binstall": aliasToolState("rust"),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"eza": sync, "cargo-binstall": depRef},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "installer runtimeRef (rustup-component): the runtime is refreshed",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureInstaller("rustup", resource.InstallerSpec{
					Type:       resource.InstallTypeDelegation,
					RuntimeRef: "rust",
					Commands:   &resource.CommandsSpec{Install: []string{"rustup component add {{.Package}}"}},
				}),
				closureTool("rustfmt", resource.ToolSpec{InstallerRef: "rustup", Package: &resource.Package{Name: "rustfmt"}}),
			},
			tools:        map[string]*resource.ToolState{"rustfmt": {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "rustup"}},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"rustfmt": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name:      "exact intermediate tool is not tainted, but the walk continues to the runtime",
			cfg:       UpdateConfig{SyncMode: true},
			resources: binstallChain(),
			tools: map[string]*resource.ToolState{
				"eza":            {Version: "0.20.0", VersionKind: resource.VersionLatest, InstallerRef: "binstall"},
				"cargo-binstall": exactToolState(),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"eza": sync, "cargo-binstall": none},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name:      "SHA-pinned intermediate tool is not tainted, but the walk continues to the runtime",
			cfg:       UpdateConfig{SyncMode: true},
			resources: binstallChain(),
			tools: map[string]*resource.ToolState{
				"eza": {Version: "0.20.0", VersionKind: resource.VersionLatest, InstallerRef: "binstall"},
				// A legacy state could carry an alias kind next to a SHA; the SHA pin wins.
				"cargo-binstall": {VersionKind: resource.VersionAlias, SHA: "0123456789abcdef0123456789abcdef01234567", RuntimeRef: "rust"},
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"eza": sync, "cargo-binstall": none},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "exact runtime is not tainted",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				closureRuntime("go", &resource.RuntimeSpec{Type: resource.InstallTypeDownload, Version: "1.25.6"}),
				closureTool("gopls", resource.ToolSpec{RuntimeRef: "go", Package: &resource.Package{Name: "golang.org/x/tools/gopls"}}),
			},
			tools:        map[string]*resource.ToolState{"gopls": latestToolState("go")},
			runtimes:     map[string]*resource.RuntimeState{"go": exactRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"gopls": sync},
			wantRuntimes: map[string]resource.TaintReason{"go": none},
		},
		{
			// #318 keeps an alias of a delegation runtime without resolveVersion
			// as exact; the closure uses the same predicate and leaves it alone.
			name: "fake-exact delegation runtime without resolveVersion is not tainted",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				closureRuntime("mine", &resource.RuntimeSpec{
					Type:      resource.InstallTypeDelegation,
					Version:   "stable",
					Bootstrap: &resource.RuntimeBootstrapSpec{CommandSet: resource.CommandSet{Install: []string{"install"}}},
				}),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "mine", Package: &resource.Package{Name: "crate"}}),
			},
			tools: map[string]*resource.ToolState{"crate": latestToolState("mine")},
			runtimes: map[string]*resource.RuntimeState{"mine": {
				Type: resource.InstallTypeDelegation, Version: "stable", VersionKind: resource.VersionExact, SpecVersion: "stable",
			}},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{"mine": none},
		},
		{
			// Legacy {stable, exact} state written before #318 is read as alias
			// for a delegation runtime with resolveVersion (#309).
			name: "legacy fake-exact runtime with resolveVersion is refreshed",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}}),
			},
			tools: map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes: map[string]*resource.RuntimeState{"rust": {
				Type: resource.InstallTypeDelegation, Version: "stable", VersionKind: resource.VersionExact, SpecVersion: "stable",
			}},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "no flag means no change, even with persisted taints",
			cfg:  UpdateConfig{},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}}),
				closureTool("other", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "other"}}),
			},
			tools: map[string]*resource.ToolState{
				"crate": func() *resource.ToolState { s := latestToolState("rust"); s.Taint(sync); return s }(),
				"other": latestToolState("rust"),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": sync, "other": none},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
		},
		{
			name: "persisted flag taint from an earlier failed run is a seed",
			cfg:  UpdateConfig{UpdateTools: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "crate"}}),
			},
			tools: map[string]*resource.ToolState{
				// Exact now, so no flag selects it; the persisted taint does.
				"crate": func() *resource.ToolState { s := exactToolState(); s.Taint(sync); return s }(),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "persisted dependency_refresh taint is a seed",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "crate"}}),
			},
			tools: map[string]*resource.ToolState{
				"crate": func() *resource.ToolState { s := exactToolState(); s.Taint(depRef); return s }(),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": depRef},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "persisted runtime_upgraded taint is not a seed",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("pinned", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "pinned"}}),
			},
			tools: map[string]*resource.ToolState{
				"pinned": func() *resource.ToolState { s := exactToolState(); s.Taint(rtUpgrd); return s }(),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"pinned": rtUpgrd},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
		},
		{
			name: "seed reason is preserved",
			cfg:  UpdateConfig{SyncMode: true, UpdateTools: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}}),
				closureTool("pinned", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "pinned"}}),
			},
			tools: map[string]*resource.ToolState{
				"crate": latestToolState("rust"),
				// Selected by --update-tools? No (exact); kept with its earlier reason.
				"pinned": func() *resource.ToolState { s := exactToolState(); s.Taint(rtUpgrd); return s }(),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": sync, "pinned": rtUpgrd},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "existing runtime taint reason is kept by the closure",
			cfg:  UpdateConfig{SyncMode: true, UpdateRuntimes: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}}),
			},
			tools:        map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": update},
		},
		{
			name: "UpdateTools closes too",
			cfg:  UpdateConfig{UpdateTools: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("rustfmt", resource.ToolSpec{RuntimeRef: "rust", Version: "stable", Package: &resource.Package{Name: "rustfmt"}}),
			},
			tools:        map[string]*resource.ToolState{"rustfmt": aliasToolState("rust")},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"rustfmt": update},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			// e.g. --system-only: the runtime and the non-privileged tool are
			// not in the engine's resources, so neither is tainted, and the
			// walk does not fall back to state-only refs.
			name: "resources filtered out of this run are not tainted",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				closureTool("priv", resource.ToolSpec{RuntimeRef: "rust", Privileged: true, Package: &resource.Package{Name: "priv"}}),
			},
			tools: map[string]*resource.ToolState{
				"priv":   latestToolState("rust"),
				"normal": latestToolState(""),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"priv": sync, "normal": none},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
		},
		{
			// The intermediate is installed in this run (not in state yet): a
			// floating one is passed through, since cargo-binstall built now
			// with the old rustc would be the same mismatch.
			name:      "a floating dependency not in state is passed through",
			cfg:       UpdateConfig{SyncMode: true},
			resources: binstallChain(),
			tools: map[string]*resource.ToolState{
				"eza": {Version: "0.20.0", VersionKind: resource.VersionLatest, InstallerRef: "binstall"},
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"eza": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "an exact dependency not in state stops the walk",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("cargo-binstall", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "cargo-binstall"}}),
				closureInstaller("binstall", resource.InstallerSpec{
					Type:     resource.InstallTypeDelegation,
					ToolRef:  "cargo-binstall",
					Commands: &resource.CommandsSpec{Install: []string{"cargo binstall {{.Package}}"}},
				}),
				closureTool("eza", resource.ToolSpec{InstallerRef: "binstall", Package: &resource.Package{Name: "eza"}}),
			},
			tools: map[string]*resource.ToolState{
				"eza": {Version: "0.20.0", VersionKind: resource.VersionLatest, InstallerRef: "binstall"},
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"eza": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
		},
		{
			// e.g. cargo-binstall (latest) added for the first time on an old rust.
			name: "a floating tool installed in this run is a seed",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("cargo-binstall", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "cargo-binstall"}}),
			},
			tools:        map[string]*resource.ToolState{},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "an alias tool installed in this run is a seed",
			cfg:  UpdateConfig{UpdateTools: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("rustfmt", resource.ToolSpec{RuntimeRef: "rust", Version: "stable", Package: &resource.Package{Name: "rustfmt"}}),
			},
			tools:        map[string]*resource.ToolState{"rustfmt": nil},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			// State is exact, the spec now floats: the tool is upgraded by the
			// spec change (not tainted) and its floating runtime is refreshed.
			name: "a tool whose spec changed from exact to latest is a seed",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Version: "latest", Package: &resource.Package{Name: "crate"}}),
			},
			tools:        map[string]*resource.ToolState{"crate": exactToolState()},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": none},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "an exact tool installed in this run is not a seed",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "crate"}}),
			},
			tools:        map[string]*resource.ToolState{},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
		},
		{
			name: "no flag: a floating tool installed in this run changes nothing",
			cfg:  UpdateConfig{},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("cargo-binstall", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "cargo-binstall"}}),
			},
			tools:        map[string]*resource.ToolState{},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
		},
		{
			name: "repositoryRef chain: repository -> installer -> toolRef / runtimeRef",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("helper", resource.ToolSpec{RuntimeRef: "rust", Version: "stable", Package: &resource.Package{Name: "helper"}}),
				closureInstaller("pm", resource.InstallerSpec{
					Type:       resource.InstallTypeDelegation,
					ToolRef:    "helper",
					RuntimeRef: "rust",
					Commands:   &resource.CommandsSpec{Install: []string{"pm install {{.Package}}"}},
				}),
				closureRepository("repo", "pm"),
				closureTool("chart", resource.ToolSpec{InstallerRef: "pm", RepositoryRef: "repo", Package: &resource.Package{Name: "chart"}}),
			},
			tools: map[string]*resource.ToolState{
				"chart":  {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "pm"},
				"helper": aliasToolState("rust"),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"chart": sync, "helper": depRef},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "installer dependsOn is followed",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureTool("helper", resource.ToolSpec{RuntimeRef: "rust", Version: "stable", Package: &resource.Package{Name: "helper"}}),
				closureInstaller("inst", resource.InstallerSpec{
					Type:      resource.InstallTypeDelegation,
					DependsOn: []string{"helper"},
					Commands:  &resource.CommandsSpec{Install: []string{"inst {{.Package}}"}},
				}),
				closureTool("eza", resource.ToolSpec{InstallerRef: "inst", Package: &resource.Package{Name: "eza"}}),
			},
			tools: map[string]*resource.ToolState{
				"eza":    {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "inst"},
				"helper": aliasToolState("rust"),
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"eza": sync, "helper": depRef},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "--sync and --update-tools together: alias tool is update_requested, latest is sync_update",
			cfg:  UpdateConfig{SyncMode: true, UpdateTools: true},
			resources: []resource.Resource{
				closureTool("fd", resource.ToolSpec{Package: &resource.Package{Name: "fd"}}),
				closureTool("rustfmt", resource.ToolSpec{Version: "stable", Package: &resource.Package{Name: "rustfmt"}}),
			},
			tools: map[string]*resource.ToolState{
				"fd":      latestToolState(""),
				"rustfmt": aliasToolState(""),
			},
			wantTools: map[string]resource.TaintReason{"fd": sync, "rustfmt": update},
		},
		{
			name: "cyclic resources terminate",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureInstaller("inst-a", resource.InstallerSpec{Type: resource.InstallTypeDelegation, ToolRef: "tool-b", Commands: &resource.CommandsSpec{Install: []string{"a"}}}),
				closureInstaller("inst-b", resource.InstallerSpec{Type: resource.InstallTypeDelegation, ToolRef: "tool-a", RuntimeRef: "rust", Commands: &resource.CommandsSpec{Install: []string{"b"}}}),
				closureTool("tool-a", resource.ToolSpec{InstallerRef: "inst-a", Package: &resource.Package{Name: "a"}}),
				closureTool("tool-b", resource.ToolSpec{InstallerRef: "inst-b", Package: &resource.Package{Name: "b"}}),
			},
			tools: map[string]*resource.ToolState{
				"tool-a": {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "inst-a"},
				"tool-b": {Version: "1.0.0", VersionKind: resource.VersionAlias, InstallerRef: "inst-b"},
			},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"tool-a": sync, "tool-b": depRef},
			wantRuntimes: map[string]resource.TaintReason{"rust": depRef},
		},
		{
			name: "nil state entries do not panic",
			cfg:  UpdateConfig{SyncMode: true, UpdateTools: true, UpdateRuntimes: true},
			resources: []resource.Resource{
				rustRuntime(),
				closureRuntime("go", &resource.RuntimeSpec{Type: resource.InstallTypeDownload, Version: "1.25.6"}),
				closureTool("crate", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}}),
				closureTool("gone", resource.ToolSpec{RuntimeRef: "go", Package: &resource.Package{Name: "gone"}}),
			},
			tools:        map[string]*resource.ToolState{"crate": latestToolState("rust"), "gone": nil},
			runtimes:     map[string]*resource.RuntimeState{"rust": nil, "go": nil},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := state.NewUserState()
			st.Tools = tt.tools
			st.Runtimes = tt.runtimes

			assert.NotPanics(t, func() {
				ApplyUpdateTaints(st, tt.cfg, tt.resources)
			})

			for name, want := range tt.wantTools {
				if assert.NotNil(t, st.Tools[name], "tool %s", name) {
					assert.Equal(t, want, st.Tools[name].TaintReason, "tool %s taint reason", name)
				}
			}
			for name, want := range tt.wantRuntimes {
				if assert.NotNil(t, st.Runtimes[name], "runtime %s", name) {
					assert.Equal(t, want, st.Runtimes[name].TaintReason, "runtime %s taint reason", name)
				}
			}
		})
	}
}

// declaredTools declares a Tool resource for every tool state, so that seeds
// (limited to the engine's resources) cover the whole state.
func declaredTools(tools map[string]*resource.ToolState) []resource.Resource {
	var resources []resource.Resource
	for name, s := range tools {
		resources = append(resources, closureTool(name, resource.ToolSpec{Version: s.SpecVersion, RuntimeRef: s.RuntimeRef, InstallerRef: s.InstallerRef}))
	}
	return resources
}

// declaredRuntimes declares a Runtime resource for every runtime state, using
// specs[name] when given and a spec mirroring the state otherwise. Names in
// undeclared are left out.
func declaredRuntimes(runtimes map[string]*resource.RuntimeState, specs map[string]*resource.RuntimeSpec, undeclared []string) []resource.Resource {
	skip := make(map[string]bool, len(undeclared))
	for _, name := range undeclared {
		skip[name] = true
	}
	var resources []resource.Resource
	for name, s := range runtimes {
		if skip[name] {
			continue
		}
		spec := specs[name]
		if spec == nil {
			spec = &resource.RuntimeSpec{Type: s.Type, Version: s.SpecVersion}
		}
		resources = append(resources, closureRuntime(name, spec))
	}
	return resources
}
