package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/installer/engine"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// TestEngineUserResources_ScopesUpdateTaints pins the resources apply hands to
// the user Engine, which plan also uses for its update-taint preview (#314):
// seeds and the dependency closure never reach resources the run skips, so
// plan and apply agree on what an update flag re-resolves.
func TestEngineUserResources_ScopesUpdateTaints(t *testing.T) {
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
			scoped := engineUserResources(nil, resources, tt.scope)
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
