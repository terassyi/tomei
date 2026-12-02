package main

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/graph"
	"github.com/terassyi/tomei/internal/installer/engine"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// TestScopeUserResources_ScopesUpdateTaints pins the resources apply hands to
// the user Engine, which plan also uses for its update-taint preview (#314):
// seeds and the dependency closure never reach resources the run skips, so
// plan and apply agree on what an update flag re-resolves.
func TestScopeUserResources_ScopesUpdateTaints(t *testing.T) {
	t.Parallel()

	rust := &resource.Runtime{
		BaseResource: resource.BaseResource{ResourceKind: resource.KindRuntime, Metadata: resource.Metadata{Name: "rust"}},
		RuntimeSpec:  &resource.RuntimeSpec{Type: resource.InstallTypeDelegation, Version: "stable"},
	}
	crate := &resource.Tool{
		BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "crate"}},
		ToolSpec:     &resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}},
	}
	priv := &resource.Tool{
		BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "priv"}},
		ToolSpec: &resource.ToolSpec{
			Commands:   &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"echo priv"}}},
			Privileged: true,
		},
	}
	sysInstaller := &resource.SystemInstaller{
		BaseResource: resource.BaseResource{ResourceKind: resource.KindSystemInstaller, Metadata: resource.Metadata{Name: "apt"}},
	}
	resources := []resource.Resource{rust, crate, priv, sysInstaller}

	newState := func() *state.UserState {
		st := state.NewUserState()
		st.Runtimes["rust"] = &resource.RuntimeState{
			Type: resource.InstallTypeDelegation, Version: "1.0.0", VersionKind: resource.VersionAlias, SpecVersion: "stable",
		}
		st.Tools["crate"] = &resource.ToolState{RuntimeRef: "rust", Version: "1.0.0", VersionKind: resource.VersionLatest}
		st.Tools["priv"] = &resource.ToolState{Version: "1.0.0", VersionKind: resource.VersionLatest, Privileged: true}
		return st
	}

	tests := []struct {
		scope     ApplyScope
		wantNames []string
		want      map[string]resource.TaintReason // "Kind/name" -> reason
	}{
		{
			scope:     ScopeUser,
			wantNames: []string{"rust", "crate"},
			want: map[string]resource.TaintReason{
				"Runtime/rust": resource.TaintReasonDependencyRefresh,
				"Tool/crate":   resource.TaintReasonSyncUpdate,
				"Tool/priv":    "",
			},
		},
		{
			scope:     ScopeSystemOnly,
			wantNames: []string{"priv"},
			want: map[string]resource.TaintReason{
				"Runtime/rust": "",
				"Tool/crate":   "",
				"Tool/priv":    resource.TaintReasonSyncUpdate,
			},
		},
		{
			scope:     ScopeAll,
			wantNames: []string{"rust", "crate", "priv"},
			want: map[string]resource.TaintReason{
				"Runtime/rust": resource.TaintReasonDependencyRefresh,
				"Tool/crate":   resource.TaintReasonSyncUpdate,
				"Tool/priv":    resource.TaintReasonSyncUpdate,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.scope.String(), func(t *testing.T) {
			t.Parallel()
			userResources, _ := resource.FilterSystemKinds(resources)
			scoped, _, _ := scopeUserResources(userResources, tt.scope)
			var names []string
			for _, r := range scoped {
				names = append(names, r.Name())
			}
			assert.ElementsMatch(t, tt.wantNames, names)

			st := newState()
			engine.ApplyUpdateTaints(st, engine.UpdateConfig{SyncMode: true}, scoped)
			for key, want := range tt.want {
				var got resource.TaintReason
				switch key {
				case "Runtime/rust":
					require.NotNil(t, st.Runtimes["rust"])
					got = st.Runtimes["rust"].TaintReason
				default:
					name := key[len("Tool/"):]
					require.NotNil(t, st.Tools[name])
					got = st.Tools[name].TaintReason
				}
				assert.Equal(t, want, got, key)
			}
		})
	}
}

// TestResourceInfoFromState_UpdateTaintScope runs the production plan path
// (buildResourceInfo after the state is loaded) with an injected state: update
// taints are computed over the scope-filtered resources only, as apply does.
func TestResourceInfoFromState_UpdateTaintScope(t *testing.T) {
	t.Parallel()

	runtimeRes := func(name string) *resource.Runtime {
		return &resource.Runtime{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindRuntime, Metadata: resource.Metadata{Name: name}},
			RuntimeSpec:  &resource.RuntimeSpec{Type: resource.InstallTypeDelegation, Version: "stable"},
		}
	}
	resources := []resource.Resource{
		runtimeRes("rust"),
		runtimeRes("sysrt"),
		// non-privileged latest tool on rust
		&resource.Tool{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "crate"}},
			ToolSpec:     &resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}},
		},
		// privileged latest download tool whose installer depends on sysrt
		&resource.Installer{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindInstaller, Metadata: resource.Metadata{Name: "privinst"}},
			InstallerSpec: &resource.InstallerSpec{
				Type:       resource.InstallTypeDelegation,
				RuntimeRef: "sysrt",
				Commands:   &resource.CommandsSpec{Install: []string{"install {{.Package}}"}},
			},
		},
		&resource.Tool{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "priv"}},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "privinst",
				Source:       &resource.DownloadSource{URL: "https://example.com/priv.tar.gz"},
				Privileged:   true,
			},
		},
	}
	newState := func() *state.UserState {
		st := state.NewUserState()
		for _, name := range []string{"rust", "sysrt"} {
			st.Runtimes[name] = &resource.RuntimeState{
				Type: resource.InstallTypeDelegation, Version: "1.0.0", VersionKind: resource.VersionAlias, SpecVersion: "stable",
			}
		}
		st.Tools["crate"] = &resource.ToolState{RuntimeRef: "rust", Version: "1.0.0", VersionKind: resource.VersionLatest}
		st.Tools["priv"] = &resource.ToolState{InstallerRef: "privinst", Version: "1.0.0", VersionKind: resource.VersionLatest, Privileged: true}
		return st
	}
	sync := engine.UpdateConfig{SyncMode: true}
	action := func(info map[graph.NodeID]graph.ResourceInfo, kind resource.Kind, name string) resource.ActionType {
		return info[graph.NewNodeID(kind, name)].Action
	}

	t.Run("user scope: the skipped privileged tool is not a seed", func(t *testing.T) {
		t.Parallel()
		st := newState()
		info := resourceInfoFromState(resources, sync, ScopeUser, st, nil)
		assert.Equal(t, resource.ActionReinstall, action(info, resource.KindRuntime, "rust"), "--sync refreshes the floating runtime of a latest tool")
		assert.Equal(t, resource.ActionNone, action(info, resource.KindRuntime, "sysrt"), "a skipped privileged tool must not refresh its runtime")
		assert.Empty(t, st.Runtimes["sysrt"].TaintReason)
		assert.Empty(t, st.Tools["priv"].TaintReason)
	})

	t.Run("system-only scope: the skipped non-privileged tool is not a seed", func(t *testing.T) {
		t.Parallel()
		st := newState()
		info := resourceInfoFromState(resources, sync, ScopeSystemOnly, st, nil)
		assert.Equal(t, resource.ActionSkip, action(info, resource.KindRuntime, "rust"))
		assert.Empty(t, st.Runtimes["rust"].TaintReason, "a skipped non-privileged tool must not taint its runtime")
		assert.Empty(t, st.Tools["crate"].TaintReason)
		assert.Equal(t, resource.TaintReasonSyncUpdate, st.Tools["priv"].TaintReason)
	})
}

// TestScopeUserResources_IsPure pins the scope filter shared by apply and
// plan: it returns the kept and skipped sets and emits nothing (apply logs
// the skips itself).
func TestScopeUserResources_IsPure(t *testing.T) {
	var buf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	plain := &resource.Tool{
		BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "plain"}},
		ToolSpec:     &resource.ToolSpec{Commands: &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"echo plain"}}}},
	}
	priv := &resource.Tool{
		BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "priv"}},
		ToolSpec: &resource.ToolSpec{
			Commands:   &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"echo priv"}}},
			Privileged: true,
		},
	}
	input := []resource.Resource{plain, priv}

	kept, skippedPriv, skippedNonPriv := scopeUserResources(input, ScopeUser)
	assert.Equal(t, []resource.Resource{plain}, kept)
	assert.Equal(t, []resource.Resource{priv}, skippedPriv)
	assert.Empty(t, skippedNonPriv)

	kept, skippedPriv, skippedNonPriv = scopeUserResources(input, ScopeSystemOnly)
	assert.Equal(t, []resource.Resource{priv}, kept)
	assert.Empty(t, skippedPriv)
	assert.Equal(t, []resource.Resource{plain}, skippedNonPriv)

	kept, skippedPriv, skippedNonPriv = scopeUserResources(input, ScopeAll)
	assert.Equal(t, input, kept)
	assert.Empty(t, skippedPriv)
	assert.Empty(t, skippedNonPriv)

	assert.Empty(t, buf.String(), "the scope filter must not log")
}
