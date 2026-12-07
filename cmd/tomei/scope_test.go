package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/graph"
	"github.com/terassyi/tomei/internal/installer/engine"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// TestScopeResources_ScopesUpdateTaints pins the resources apply hands to
// the user Engine, which plan also uses for its update-taint preview (#314):
// update taints never reach resources the run skips, so plan and apply agree
// on what an update flag re-resolves.
func TestScopeResources_ScopesUpdateTaints(t *testing.T) {
	t.Parallel()

	rust := &resource.Runtime{
		BaseResource: resource.BaseResource{ResourceKind: resource.KindRuntime, Metadata: resource.Metadata{Name: "rust"}},
		RuntimeSpec:  &resource.RuntimeSpec{Type: resource.InstallTypeDownload, Version: "1.0.0"},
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
			Type: resource.InstallTypeDownload, Version: "1.0.0", VersionKind: resource.VersionExact, SpecVersion: "1.0.0",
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
				"Tool/crate": resource.TaintReasonSyncUpdate,
				"Tool/priv":  "",
			},
		},
		{
			scope:     ScopeSystemOnly,
			wantNames: []string{"priv"},
			want: map[string]resource.TaintReason{
				"Tool/crate": "",
				"Tool/priv":  resource.TaintReasonSyncUpdate,
			},
		},
		{
			scope:     ScopeAll,
			wantNames: []string{"rust", "crate", "priv"},
			want: map[string]resource.TaintReason{
				"Tool/crate": resource.TaintReasonSyncUpdate,
				"Tool/priv":  resource.TaintReasonSyncUpdate,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.scope.String(), func(t *testing.T) {
			t.Parallel()
			scoped := scopeResources(resources, tt.scope).user
			var names []string
			for _, r := range scoped {
				names = append(names, r.Name())
			}
			assert.ElementsMatch(t, tt.wantNames, names)

			st := newState()
			engine.ApplyUpdateTaints(st, engine.UpdateConfig{SyncMode: true}, scoped)
			for key, want := range tt.want {
				name := key[len("Tool/"):]
				require.NotNil(t, st.Tools[name])
				assert.Equal(t, want, st.Tools[name].TaintReason, key)
			}
		})
	}
}

// TestResourceInfoFromState_UpdateTaintScope runs the production plan path
// (resourceInfoFromState after the state is loaded) with an injected state:
// update taints are computed over the scope-filtered resources only, as apply
// does, and a tool held back by its floating runtime is shown as
// none and reported.
func TestResourceInfoFromState_UpdateTaintScope(t *testing.T) {
	t.Parallel()

	resources := []resource.Resource{
		&resource.Runtime{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindRuntime, Metadata: resource.Metadata{Name: "rust"}},
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDelegation,
				Version: "stable",
				Bootstrap: &resource.RuntimeBootstrapSpec{
					CommandSet:     resource.CommandSet{Install: []string{"install"}},
					ResolveVersion: []string{"rustc --version"},
				},
			},
		},
		&resource.Runtime{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindRuntime, Metadata: resource.Metadata{Name: "go"}},
			RuntimeSpec:  &resource.RuntimeSpec{Type: resource.InstallTypeDownload, Version: "1.25.6"},
		},
		&resource.Tool{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "crate"}},
			ToolSpec:     &resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}},
		},
		&resource.Tool{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "gotool"}},
			ToolSpec:     &resource.ToolSpec{RuntimeRef: "go", Package: &resource.Package{Name: "example.com/gotool"}},
		},
		&resource.Tool{
			BaseResource: resource.BaseResource{ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "priv"}},
			ToolSpec: &resource.ToolSpec{
				Commands:   &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"echo priv"}}},
				Privileged: true,
			},
		},
	}
	newState := func() *state.UserState {
		st := state.NewUserState()
		st.Runtimes["rust"] = &resource.RuntimeState{
			Type: resource.InstallTypeDelegation, Version: "1.0.0", VersionKind: resource.VersionAlias, SpecVersion: "stable",
		}
		st.Runtimes["go"] = &resource.RuntimeState{
			Type: resource.InstallTypeDownload, Version: "1.25.6", VersionKind: resource.VersionExact, SpecVersion: "1.25.6",
		}
		st.Tools["crate"] = &resource.ToolState{RuntimeRef: "rust", Version: "1.0.0", VersionKind: resource.VersionLatest}
		st.Tools["gotool"] = &resource.ToolState{RuntimeRef: "go", Version: "1.0.0", VersionKind: resource.VersionLatest}
		st.Tools["priv"] = &resource.ToolState{Version: "1.0.0", VersionKind: resource.VersionLatest, Privileged: true}
		return st
	}
	action := func(info map[graph.NodeID]graph.ResourceInfo, kind resource.Kind, name string) resource.ActionType {
		return info[graph.NewNodeID(kind, name)].Action
	}
	heldNames := func(held []engine.HeldBackTool) map[string]string {
		m := map[string]string{}
		for _, h := range held {
			m[h.Tool] = h.Runtime
		}
		return m
	}

	t.Run("user scope --sync: skipped privileged tool untouched, floating-runtime tool held back", func(t *testing.T) {
		t.Parallel()
		st := newState()
		info, held := resourceInfoFromState(resources, engine.UpdateConfig{SyncMode: true}, ScopeUser, st, nil)
		assert.Equal(t, resource.ActionReinstall, action(info, resource.KindTool, "gotool"), "a latest tool on an exact runtime is re-resolved")
		assert.Equal(t, resource.ActionNone, action(info, resource.KindTool, "crate"), "a latest tool on a floating runtime is held back")
		assert.Equal(t, resource.ActionNone, action(info, resource.KindRuntime, "rust"), "--sync does not update runtimes")
		assert.Equal(t, map[string]string{"crate": "rust"}, heldNames(held))
		assert.Empty(t, st.Tools["priv"].TaintReason, "a skipped privileged tool must not be tainted")
	})

	t.Run("system-only scope --sync: skipped non-privileged tools untouched", func(t *testing.T) {
		t.Parallel()
		st := newState()
		_, held := resourceInfoFromState(resources, engine.UpdateConfig{SyncMode: true}, ScopeSystemOnly, st, nil)
		assert.Empty(t, st.Tools["gotool"].TaintReason, "a skipped non-privileged tool must not be tainted")
		assert.Empty(t, st.Tools["crate"].TaintReason)
		assert.Equal(t, resource.TaintReasonSyncUpdate, st.Tools["priv"].TaintReason)
		assert.Empty(t, held)
	})

	t.Run("--update-all: runtime and tool are both re-resolved", func(t *testing.T) {
		t.Parallel()
		st := newState()
		info, held := resourceInfoFromState(resources, engine.UpdateConfig{UpdateTools: true, UpdateRuntimes: true}, ScopeUser, st, nil)
		assert.Equal(t, resource.ActionReinstall, action(info, resource.KindRuntime, "rust"))
		assert.Equal(t, resource.ActionReinstall, action(info, resource.KindTool, "crate"))
		assert.Empty(t, held)
	})

	t.Run("no flag: a sync_update taint left by an earlier run is shown as none and reported", func(t *testing.T) {
		t.Parallel()
		st := newState()
		st.Tools["crate"].Taint(resource.TaintReasonSyncUpdate)
		info, held := resourceInfoFromState(resources, engine.UpdateConfig{}, ScopeUser, st, nil)
		assert.Equal(t, resource.ActionNone, action(info, resource.KindTool, "crate"))
		assert.Equal(t, map[string]string{"crate": "rust"}, heldNames(held))
	})
}

// TestPrintHeldBackNotice pins the notice shown by plan, by apply's plan
// preview and after apply for held-back tools: it names the tool and its
// runtime and points at --update-all.
func TestPrintHeldBackNotice(t *testing.T) {
	t.Parallel()
	var w bytes.Buffer
	printHeldBackNotice(&w, nil)
	assert.Empty(t, w.String(), "no notice without held-back tools")

	printHeldBackNotice(&w, []engine.HeldBackTool{{Tool: "crate", Runtime: "rust"}})
	out := w.String()
	assert.Contains(t, out, "crate")
	assert.Contains(t, out, "rust")
	assert.Contains(t, out, "--update-all")
	assert.Contains(t, out, "held back", "plan, apply and the docs use one term for these tools")
}

// TestScopeResources_IsPure pins the scope split shared by apply and plan: it
// returns the system, kept and skipped sets and emits nothing (apply logs the
// skips itself).
func TestScopeResources_IsPure(t *testing.T) {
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
	sysInstaller := &resource.SystemInstaller{
		BaseResource: resource.BaseResource{ResourceKind: resource.KindSystemInstaller, Metadata: resource.Metadata{Name: "apt"}},
	}
	input := []resource.Resource{plain, priv, sysInstaller}

	s := scopeResources(input, ScopeUser)
	assert.Equal(t, []resource.Resource{plain}, s.user)
	assert.Equal(t, []resource.Resource{sysInstaller}, s.system)
	assert.Equal(t, []resource.Resource{priv}, s.skippedPrivileged)
	assert.Empty(t, s.skippedNonPrivileged)

	s = scopeResources(input, ScopeSystemOnly)
	assert.Equal(t, []resource.Resource{priv}, s.user)
	assert.Equal(t, []resource.Resource{sysInstaller}, s.system)
	assert.Empty(t, s.skippedPrivileged)
	assert.Equal(t, []resource.Resource{plain}, s.skippedNonPrivileged)

	s = scopeResources(input, ScopeAll)
	assert.Equal(t, []resource.Resource{plain, priv}, s.user)
	assert.Equal(t, []resource.Resource{sysInstaller}, s.system)
	assert.Empty(t, s.skippedPrivileged)
	assert.Empty(t, s.skippedNonPrivileged)

	assert.Empty(t, buf.String(), "the scope filter must not log")
}

// fakeSkipReporter is an applySkipReporter with canned results.
type fakeSkipReporter struct {
	releaseAge    []engine.SkipInfo
	heldBack      []engine.HeldBackTool
	refreshFailed []engine.RefreshFailure
}

func (fakeSkipReporter) SkippedPrivileged() int                        { return 0 }
func (f fakeSkipReporter) SkippedReleaseAge() []engine.SkipInfo        { return f.releaseAge }
func (fakeSkipReporter) UnverifiedReleaseAge() []engine.UnverifiedInfo { return nil }
func (f fakeSkipReporter) HeldBack() []engine.HeldBackTool             { return f.heldBack }
func (f fakeSkipReporter) RefreshFailed() []engine.RefreshFailure      { return f.refreshFailed }

// TestReportApplySkips_HeldBack pins that apply does not repeat the
// held-back notice after the run (#331): the plan preview already showed it,
// before the confirmation prompt and also with --quiet. The other skip reports
// in the same call are still printed.
func TestReportApplySkips_HeldBack(t *testing.T) {
	t.Parallel()

	var w bytes.Buffer
	reportApplySkips(&w, fakeSkipReporter{})
	assert.Empty(t, w.String())

	held := []engine.HeldBackTool{{Tool: "crate", Runtime: "rust"}}
	reportApplySkips(&w, fakeSkipReporter{heldBack: held})
	assert.Empty(t, w.String(), "the plan preview already showed the held-back notice")

	var all bytes.Buffer
	reportApplySkips(&all, fakeSkipReporter{
		releaseAge: []engine.SkipInfo{{Kind: resource.KindTool, Name: "young", MinAge: 72 * time.Hour, ActualAge: time.Hour}},
		heldBack:   held,
		refreshFailed: []engine.RefreshFailure{
			{Kind: resource.KindTool, Name: "gh", TaintReason: resource.TaintReasonSyncUpdate, Error: errors.New("upstream unreachable")},
		},
	})
	out := all.String()
	assert.Contains(t, out, "young", "the release-age skip is still reported")
	assert.Contains(t, out, "minimumReleaseAge")
	assert.Contains(t, out, "gh", "the refresh failure is still reported")
	assert.Contains(t, out, "not refreshed")
	assert.NotContains(t, out, "crate", "the held-back tool is not listed again after the run")
	assert.NotContains(t, out, "held back")
	assert.NotContains(t, out, "--update-all")
}

// TestWriteStructuredPlan_NoticeOnStderr pins that plan -o json / -o yaml
// print the held-back notice to stderr and keep stdout machine-readable.
func TestWriteStructuredPlan_NoticeOnStderr(t *testing.T) {
	t.Parallel()

	result := &planResult{
		resourceInfo: map[graph.NodeID]graph.ResourceInfo{},
		heldBack:     []engine.HeldBackTool{{Tool: "crate", Runtime: "rust"}},
	}
	for _, format := range []string{outputJSON, outputYAML} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			var out, errW bytes.Buffer
			require.NoError(t, writeStructuredPlan(&out, &errW, format, result))
			assert.Contains(t, errW.String(), "crate")
			assert.Contains(t, errW.String(), "--update-all")
			assert.NotContains(t, out.String(), "--update-all", "the notice must not reach stdout")
			var v any
			if format == outputJSON {
				require.NoError(t, json.Unmarshal(out.Bytes(), &v), "stdout must stay valid JSON:\n%s", out.String())
			} else {
				require.NoError(t, yaml.Unmarshal(out.Bytes(), &v), "stdout must stay valid YAML:\n%s", out.String())
			}
		})
	}
}
