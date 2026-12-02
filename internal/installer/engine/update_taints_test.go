package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// Helpers for building declared resources in applyUpdateTaints tests.

func newToolResource(name string, spec resource.ToolSpec) *resource.Tool {
	return &resource.Tool{
		BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: name}},
		ToolSpec:     &spec,
	}
}

func newRuntimeResource(name string, spec *resource.RuntimeSpec) *resource.Runtime {
	return &resource.Runtime{
		BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindRuntime, Metadata: resource.Metadata{Name: name}},
		RuntimeSpec:  spec,
	}
}

func newInstallerResource(name string, spec resource.InstallerSpec) *resource.Installer {
	return &resource.Installer{
		BaseResource:  resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindInstaller, Metadata: resource.Metadata{Name: name}},
		InstallerSpec: &spec,
	}
}

func newRepositoryResource(name, installerRef string) *resource.InstallerRepository {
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
	return newRuntimeResource("rust", delegationSpecWithResolve("stable"))
}

// binstallChain declares eza -> Installer binstall -> Tool cargo-binstall -> Runtime rust.
func binstallChain() []resource.Resource {
	return []resource.Resource{
		rustRuntime(),
		newToolResource("cargo-binstall", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "cargo-binstall"}}),
		newInstallerResource("binstall", resource.InstallerSpec{
			Type:     resource.InstallTypeDelegation,
			ToolRef:  "cargo-binstall",
			Commands: &resource.CommandsSpec{Install: []string{"cargo binstall {{.Package}}"}},
		}),
		newToolResource("eza", resource.ToolSpec{InstallerRef: "binstall", Package: &resource.Package{Name: "eza"}}),
	}
}

// TestApplyUpdateTaints_FloatingRuntimeHoldBack covers #314: a flag-derived
// taint (sync_update / update_requested) on a floating tool is withheld when a
// floating runtime the tool depends on is not refreshed in this run; the tool
// is left as is and reported. The same check clears such taints persisted by
// earlier runs, with or without flags.
func TestApplyUpdateTaints_FloatingRuntimeHoldBack(t *testing.T) {
	t.Parallel()

	const (
		none    = resource.TaintReason("")
		sync    = resource.TaintReasonSyncUpdate
		update  = resource.TaintReasonUpdateRequested
		rtUpgrd = resource.TaintReasonRuntimeUpgraded
	)
	tainted := func(s *resource.ToolState, reason resource.TaintReason) *resource.ToolState {
		s.Taint(reason)
		return s
	}
	crateOn := func(runtime string) *resource.Tool {
		return newToolResource("crate", resource.ToolSpec{RuntimeRef: runtime, Package: &resource.Package{Name: "crate"}})
	}
	goRuntime := func() *resource.Runtime {
		return newRuntimeResource("go", &resource.RuntimeSpec{Type: resource.InstallTypeDownload, Version: "1.25.6"})
	}

	tests := []struct {
		name         string
		cfg          UpdateConfig
		resources    []resource.Resource
		tools        map[string]*resource.ToolState
		runtimes     map[string]*resource.RuntimeState
		wantTools    map[string]resource.TaintReason
		wantRuntimes map[string]resource.TaintReason
		wantHeld     map[string]string // tool -> runtime
	}{
		{
			name:         "--sync: latest tool on a floating runtime that is not refreshed is left as is",
			cfg:          UpdateConfig{SyncMode: true},
			resources:    []resource.Resource{rustRuntime(), crateOn("rust")},
			tools:        map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": none},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
			wantHeld:     map[string]string{"crate": "rust"},
		},
		{
			name:         "--update-tools: alias tool on a floating runtime is left as is",
			cfg:          UpdateConfig{UpdateTools: true},
			resources:    []resource.Resource{rustRuntime(), newToolResource("rustfmt", resource.ToolSpec{RuntimeRef: "rust", Version: "stable", Package: &resource.Package{Name: "rustfmt"}})},
			tools:        map[string]*resource.ToolState{"rustfmt": aliasToolState("rust")},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"rustfmt": none},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
			wantHeld:     map[string]string{"rustfmt": "rust"},
		},
		{
			name:         "--update-all: the runtime is refreshed in this run, so the tool is re-resolved",
			cfg:          UpdateConfig{UpdateTools: true, UpdateRuntimes: true},
			resources:    []resource.Resource{rustRuntime(), crateOn("rust")},
			tools:        map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": update},
			wantRuntimes: map[string]resource.TaintReason{"rust": update},
		},
		{
			name:         "--sync with --update-runtimes: the tool is re-resolved",
			cfg:          UpdateConfig{SyncMode: true, UpdateRuntimes: true},
			resources:    []resource.Resource{rustRuntime(), crateOn("rust")},
			tools:        map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": update},
		},
		{
			name:      "runtime whose spec version changed is refreshed in this run",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{newRuntimeResource("rust", delegationSpecWithResolve("beta")), crateOn("rust")},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"crate": sync},
		},
		{
			name:      "runtime still tainted by an earlier run is refreshed in this run",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{rustRuntime(), crateOn("rust")},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes: map[string]*resource.RuntimeState{"rust": func() *resource.RuntimeState {
				s := aliasRuntimeState()
				s.Taint(update)
				return s
			}()},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{"rust": update},
		},
		{
			name:      "runtime not installed yet is installed in this run",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{rustRuntime(), crateOn("rust")},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:  map[string]*resource.RuntimeState{},
			wantTools: map[string]resource.TaintReason{"crate": sync},
		},
		{
			name:         "exact runtime: behaves as before",
			cfg:          UpdateConfig{SyncMode: true},
			resources:    []resource.Resource{goRuntime(), crateOn("go")},
			tools:        map[string]*resource.ToolState{"crate": latestToolState("go")},
			runtimes:     map[string]*resource.RuntimeState{"go": exactRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": sync},
			wantRuntimes: map[string]resource.TaintReason{"go": none},
		},
		{
			name:      "tool without a runtime: behaves as before",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{newToolResource("fd", resource.ToolSpec{InstallerRef: "aqua", Package: &resource.Package{Owner: "sharkdp", Repo: "fd"}})},
			tools:     map[string]*resource.ToolState{"fd": {Version: "9.0.0", VersionKind: resource.VersionLatest, InstallerRef: "aqua"}},
			wantTools: map[string]resource.TaintReason{"fd": sync},
		},
		{
			name:      "legacy fake-exact runtime with resolveVersion is floating",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{rustRuntime(), crateOn("rust")},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes: map[string]*resource.RuntimeState{"rust": {
				Type: resource.InstallTypeDelegation, Version: "stable", VersionKind: resource.VersionExact, SpecVersion: "stable",
			}},
			wantTools: map[string]resource.TaintReason{"crate": none},
			wantHeld:  map[string]string{"crate": "rust"},
		},
		{
			name: "fake-exact delegation runtime without resolveVersion is exact",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				newRuntimeResource("mine", &resource.RuntimeSpec{
					Type:      resource.InstallTypeDelegation,
					Version:   "stable",
					Bootstrap: &resource.RuntimeBootstrapSpec{CommandSet: resource.CommandSet{Install: []string{"install"}}},
				}),
				crateOn("mine"),
			},
			tools: map[string]*resource.ToolState{"crate": latestToolState("mine")},
			runtimes: map[string]*resource.RuntimeState{"mine": {
				Type: resource.InstallTypeDelegation, Version: "stable", VersionKind: resource.VersionExact, SpecVersion: "stable",
			}},
			wantTools: map[string]resource.TaintReason{"crate": sync},
		},
		{
			name:      "walk passes through an installer toolRef and an exact tool",
			cfg:       UpdateConfig{SyncMode: true},
			resources: binstallChain(),
			tools: map[string]*resource.ToolState{
				"eza":            {Version: "0.20.0", VersionKind: resource.VersionLatest, InstallerRef: "binstall"},
				"cargo-binstall": exactToolState(),
			},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"eza": none, "cargo-binstall": none},
			wantHeld:  map[string]string{"eza": "rust"},
		},
		{
			name:      "walk passes through a tool not in state",
			cfg:       UpdateConfig{SyncMode: true},
			resources: binstallChain(),
			tools: map[string]*resource.ToolState{
				"eza": {Version: "0.20.0", VersionKind: resource.VersionLatest, InstallerRef: "binstall"},
			},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"eza": none},
			wantHeld:  map[string]string{"eza": "rust"},
		},
		{
			name: "walk follows an installer runtimeRef (rustup-component)",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				newInstallerResource("rustup", resource.InstallerSpec{
					Type:       resource.InstallTypeDelegation,
					RuntimeRef: "rust",
					Commands:   &resource.CommandsSpec{Install: []string{"rustup component add {{.Package}}"}},
				}),
				newToolResource("rustfmt", resource.ToolSpec{InstallerRef: "rustup", Package: &resource.Package{Name: "rustfmt"}}),
			},
			tools:     map[string]*resource.ToolState{"rustfmt": {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "rustup"}},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"rustfmt": none},
			wantHeld:  map[string]string{"rustfmt": "rust"},
		},
		{
			name: "walk follows repositoryRef -> InstallerRepository -> Installer -> toolRef",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				newToolResource("helper", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "helper"}}),
				newInstallerResource("pm", resource.InstallerSpec{
					Type:     resource.InstallTypeDelegation,
					ToolRef:  "helper",
					Commands: &resource.CommandsSpec{Install: []string{"pm install {{.Package}}"}},
				}),
				newRepositoryResource("repo", "pm"),
				newToolResource("chart", resource.ToolSpec{InstallerRef: "pm", RepositoryRef: "repo", Package: &resource.Package{Name: "chart"}}),
			},
			tools: map[string]*resource.ToolState{
				"chart":  {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "pm"},
				"helper": exactToolState(),
			},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"chart": none},
			wantHeld:  map[string]string{"chart": "rust"},
		},
		{
			name: "walk follows an installer dependsOn",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				newToolResource("helper", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "helper"}}),
				newInstallerResource("inst", resource.InstallerSpec{
					Type:      resource.InstallTypeDelegation,
					DependsOn: []string{"helper"},
					Commands:  &resource.CommandsSpec{Install: []string{"inst {{.Package}}"}},
				}),
				newToolResource("eza", resource.ToolSpec{InstallerRef: "inst", Package: &resource.Package{Name: "eza"}}),
			},
			tools: map[string]*resource.ToolState{
				"eza":    {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "inst"},
				"helper": exactToolState(),
			},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"eza": none},
			wantHeld:  map[string]string{"eza": "rust"},
		},
		{
			// e.g. --system-only: the runtime is not handled in this run.
			name:      "a runtime outside the engine's resources stops the walk",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{crateOn("rust")},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"crate": sync},
		},
		{
			name:         "persisted sync_update taint is cleared without flags when the runtime is not refreshed",
			cfg:          UpdateConfig{},
			resources:    []resource.Resource{rustRuntime(), crateOn("rust")},
			tools:        map[string]*resource.ToolState{"crate": tainted(latestToolState("rust"), sync)},
			runtimes:     map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools:    map[string]resource.TaintReason{"crate": none},
			wantRuntimes: map[string]resource.TaintReason{"rust": none},
			wantHeld:     map[string]string{"crate": "rust"},
		},
		{
			name:      "persisted update_requested taint is cleared with another flag when the runtime is not refreshed",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{rustRuntime(), newToolResource("rustfmt", resource.ToolSpec{RuntimeRef: "rust", Version: "stable", Package: &resource.Package{Name: "rustfmt"}})},
			tools:     map[string]*resource.ToolState{"rustfmt": tainted(aliasToolState("rust"), update)},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"rustfmt": none},
			wantHeld:  map[string]string{"rustfmt": "rust"},
		},
		{
			name:      "persisted sync_update taint is kept when the runtime is refreshed in this run",
			cfg:       UpdateConfig{},
			resources: []resource.Resource{newRuntimeResource("rust", delegationSpecWithResolve("beta")), crateOn("rust")},
			tools:     map[string]*resource.ToolState{"crate": tainted(latestToolState("rust"), sync)},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"crate": sync},
		},
		{
			// The reconciler upgrades it for the version change (checked
			// before taint), so it is re-resolved anyway: not held back.
			name:      "--sync: tool whose spec version is pinned in this run is not held back",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{rustRuntime(), newToolResource("crate", resource.ToolSpec{RuntimeRef: "rust", Version: "2.0.0", Package: &resource.Package{Name: "crate"}})},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"crate": sync},
		},
		{
			name:      "--update-tools: tool whose spec switches to a sha in this run is not held back",
			cfg:       UpdateConfig{UpdateTools: true},
			resources: []resource.Resource{rustRuntime(), newToolResource("crate", resource.ToolSpec{RuntimeRef: "rust", SHA: "0123456789abcdef0123456789abcdef01234567", Package: &resource.Package{Name: "crate"}})},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"crate": update},
		},
		{
			name:      "persisted update_requested taint on an exact tool is kept and not held back",
			cfg:       UpdateConfig{},
			resources: []resource.Resource{rustRuntime(), newToolResource("pinned", resource.ToolSpec{RuntimeRef: "rust", Version: "1.0.0", Package: &resource.Package{Name: "pinned"}})},
			tools:     map[string]*resource.ToolState{"pinned": tainted(exactToolState(), update)},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"pinned": update},
		},
		{
			name: "tool resource without a spec does not panic",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{rustRuntime(), &resource.Tool{
				BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "crate"}},
			}},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust")},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"crate": sync},
		},
		{
			name:      "runtime_upgraded taint is not affected",
			cfg:       UpdateConfig{SyncMode: true},
			resources: []resource.Resource{rustRuntime(), crateOn("rust")},
			tools:     map[string]*resource.ToolState{"crate": tainted(latestToolState("rust"), rtUpgrd)},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"crate": rtUpgrd},
		},
		{
			name:      "an existing taint reason is kept",
			cfg:       UpdateConfig{SyncMode: true, UpdateTools: true},
			resources: []resource.Resource{goRuntime(), crateOn("go"), newToolResource("rustfmt", resource.ToolSpec{Version: "stable", Package: &resource.Package{Name: "rustfmt"}})},
			tools: map[string]*resource.ToolState{
				"crate":   latestToolState("go"),
				"rustfmt": aliasToolState(""),
			},
			runtimes:  map[string]*resource.RuntimeState{"go": exactRuntimeState()},
			wantTools: map[string]resource.TaintReason{"crate": sync, "rustfmt": update},
		},
		{
			name: "a tool outside the engine's resources is not tainted",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				newToolResource("priv", resource.ToolSpec{Privileged: true, Commands: &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"x"}}}}),
			},
			tools: map[string]*resource.ToolState{
				"priv":   latestToolState(""),
				"normal": latestToolState(""),
			},
			wantTools: map[string]resource.TaintReason{"priv": sync, "normal": none},
		},
		{
			name: "cyclic resources terminate",
			cfg:  UpdateConfig{SyncMode: true},
			resources: []resource.Resource{
				rustRuntime(),
				newInstallerResource("inst-a", resource.InstallerSpec{Type: resource.InstallTypeDelegation, ToolRef: "tool-b", Commands: &resource.CommandsSpec{Install: []string{"a"}}}),
				newInstallerResource("inst-b", resource.InstallerSpec{Type: resource.InstallTypeDelegation, ToolRef: "tool-a", RuntimeRef: "rust", Commands: &resource.CommandsSpec{Install: []string{"b"}}}),
				newToolResource("tool-a", resource.ToolSpec{InstallerRef: "inst-a", Package: &resource.Package{Name: "a"}}),
				newToolResource("tool-b", resource.ToolSpec{InstallerRef: "inst-b", Package: &resource.Package{Name: "b"}}),
			},
			tools: map[string]*resource.ToolState{
				"tool-a": {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "inst-a"},
				"tool-b": {Version: "1.0.0", VersionKind: resource.VersionLatest, InstallerRef: "inst-b"},
			},
			runtimes:  map[string]*resource.RuntimeState{"rust": aliasRuntimeState()},
			wantTools: map[string]resource.TaintReason{"tool-a": none, "tool-b": none},
			wantHeld:  map[string]string{"tool-a": "rust", "tool-b": "rust"},
		},
		{
			name: "nil state entries do not panic",
			cfg:  UpdateConfig{SyncMode: true, UpdateTools: true, UpdateRuntimes: true},
			resources: []resource.Resource{
				rustRuntime(),
				goRuntime(),
				crateOn("rust"),
				newToolResource("gone", resource.ToolSpec{RuntimeRef: "go", Package: &resource.Package{Name: "gone"}}),
			},
			tools:     map[string]*resource.ToolState{"crate": latestToolState("rust"), "gone": nil},
			runtimes:  map[string]*resource.RuntimeState{"rust": nil, "go": nil},
			wantTools: map[string]resource.TaintReason{"crate": sync},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := state.NewUserState()
			st.Tools = tt.tools
			st.Runtimes = tt.runtimes

			var held []HeldBackTool
			assert.NotPanics(t, func() {
				held = ApplyUpdateTaints(st, tt.cfg, tt.resources)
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
			gotHeld := make(map[string]string, len(held))
			for _, h := range held {
				gotHeld[h.Tool] = h.Runtime
			}
			wantHeld := tt.wantHeld
			if wantHeld == nil {
				wantHeld = map[string]string{}
			}
			assert.Equal(t, wantHeld, gotHeld, "held-back tools")
		})
	}
}

// declaredTools declares a Tool resource for every tool state, so that update
// taints (limited to the engine's resources) cover the whole state.
func declaredTools(tools map[string]*resource.ToolState) []resource.Resource {
	var resources []resource.Resource
	for name, s := range tools {
		resources = append(resources, newToolResource(name, resource.ToolSpec{Version: s.SpecVersion, RuntimeRef: s.RuntimeRef, InstallerRef: s.InstallerRef}))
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
		resources = append(resources, newRuntimeResource(name, spec))
	}
	return resources
}
