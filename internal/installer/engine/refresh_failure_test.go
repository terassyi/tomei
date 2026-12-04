package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/age"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// Acceptance tests for #313: a failed refresh of an installed floating tool
// whose spec did not change ("refresh-only") does not abort the apply when the
// previous install is affirmed to be still present. Such a failure is soft:
// Apply returns nil, the previous state is kept with its flag taint cleared,
// the failure is listed by RefreshFailed() and emitted as an EventError with
// RefreshOnly set. Everything else stays a hard failure, as before.

// rfBinPath creates an installed binary the way download/aqua lay it out: a
// link in a bin directory pointing into a per-version directory. The returned
// path is the link (what ToolState.BinPath records).
func rfBinPath(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(dir, "tools", name, "v1.0.0", name)
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755))
	link := filepath.Join(dir, "bin", name)
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(t, os.Symlink(target, link))
	return link
}

// rfMissingBinPath is a BinPath that does not exist.
func rfMissingBinPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "bin", name)
}

// rfDanglingBinPath is a BinPath link whose target is gone.
func rfDanglingBinPath(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	link := filepath.Join(dir, "bin", name)
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(dir, "tools", name, "v1.0.0", name), link))
	return link
}

// rfLatestAqua is a latest aqua tool (no version) of package o/<name>.
func rfLatestAqua(name string) *resource.Tool {
	return newToolResource(name, resource.ToolSpec{InstallerRef: resource.InstallerNameAqua, Package: &resource.Package{Owner: "o", Repo: name}})
}

// rfAquaState is the state of rfLatestAqua(name) installed at v1.0.0. The
// Package is a distinct pointer with the same value as the spec's. Source is
// the download source the aqua path resolved internally and records, as in
// production (the spec declares none).
func rfAquaState(name, binPath string) *resource.ToolState {
	return &resource.ToolState{
		InstallerRef: resource.InstallerNameAqua,
		Package:      &resource.Package{Owner: "o", Repo: name},
		Source:       &resource.DownloadSource{URL: "https://github.com/o/" + name + "/releases/download/v1.0.0/" + name + ".tar.gz", ArchiveType: "tar.gz"},
		Version:      "v1.0.0",
		VersionKind:  resource.VersionLatest,
		BinPath:      binPath,
		InstallPath:  filepath.Dir(binPath),
	}
}

func rfDownloadURL(name string) string { return "https://example.com/" + name + ".tar.gz" }

// rfLatestDownload is a latest download-pattern tool.
func rfLatestDownload(name string) *resource.Tool {
	return downloadToolResource(name, resource.InstallerNameDownload, rfDownloadURL(name), "")
}

// rfDownloadState is the state of rfLatestDownload(name) installed at 1.0.0.
// Like production (buildState), it records the declared source: a distinct
// value equal to the spec's.
func rfDownloadState(name, binPath string) *resource.ToolState {
	return &resource.ToolState{
		InstallerRef: resource.InstallerNameDownload,
		Source:       rfLatestDownload(name).ToolSpec.Source,
		Version:      "1.0.0",
		VersionKind:  resource.VersionLatest,
		BinPath:      binPath,
		InstallPath:  filepath.Dir(binPath),
	}
}

// rfExactGoRuntimeState is an installed exact go runtime matching rfExactGoRuntime.
func rfExactGoRuntimeState() *resource.RuntimeState {
	rs := oldGoRuntimeState()
	rs.Version, rs.SpecVersion, rs.InstallPath = "1.26.0", "1.26.0", "/runtimes/go/1.26.0"
	return rs
}

func rfExactGoRuntime() *resource.Runtime { return newRuntimeResource("go", newGoRuntimeSpec()) }

// rfGoTool is a latest go-install tool on runtime go.
func rfGoTool(name string) *resource.Tool {
	return newToolResource(name, resource.ToolSpec{RuntimeRef: "go", Package: &resource.Package{Name: "example.com/" + name}})
}

func rfGoToolState(name, binPath string) *resource.ToolState {
	return &resource.ToolState{
		RuntimeRef:  "go",
		Package:     &resource.Package{Name: "example.com/" + name},
		Version:     "",
		VersionKind: resource.VersionLatest,
		BinPath:     binPath,
	}
}

// rfCommandsSet is a commands-pattern command set; withCheck adds commands.check.
func rfCommandsSet(withCheck bool) *resource.ToolCommandSet {
	cs := &resource.ToolCommandSet{
		CommandSet: resource.CommandSet{Install: []string{"install-cmd"}, Remove: []string{"remove-cmd"}},
		Update:     []string{"update-cmd"},
	}
	if withCheck {
		cs.Check = []string{"check-cmd"}
	}
	return cs
}

func rfCommandsTool(name string, withCheck bool) *resource.Tool {
	return newToolResource(name, resource.ToolSpec{Commands: rfCommandsSet(withCheck)})
}

func rfCommandsState(withCheck bool) *resource.ToolState {
	return &resource.ToolState{
		Version:     "1.0.0",
		VersionKind: resource.VersionLatest,
		Commands:    rfCommandsSet(withCheck),
	}
}

// rfAttempts counts install attempts per tool, failed ones included.
type rfAttempts struct {
	mu sync.Mutex
	n  map[string]int
}

func (a *rfAttempts) get(name string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.n[name]
}

// rfToolMock wraps the recorder's tool mock: it counts attempts, makes the
// tools in failWith fail with the given error, and answers CheckInstalled
// with checkOK for tools that define commands.check (false otherwise, per
// the CheckInstalled contract).
func rfToolMock(rec *cascadeRecorder, failWith map[string]error, checkOK bool) (*mockToolInstaller, *rfAttempts) {
	att := &rfAttempts{n: map[string]int{}}
	m := rec.toolMock()
	inner := m.installFunc
	m.installFunc = func(ctx context.Context, res *resource.Tool, name string) (*resource.ToolState, error) {
		att.mu.Lock()
		att.n[name]++
		att.mu.Unlock()
		if err, ok := failWith[name]; ok {
			return nil, err
		}
		return inner(ctx, res, name)
	}
	m.checkInstalledFunc = func(_ context.Context, res *resource.Tool, _ string) bool {
		if res.ToolSpec == nil || res.ToolSpec.Commands == nil || len(res.ToolSpec.Commands.Check) == 0 {
			return false
		}
		return checkOK
	}
	return m, att
}

var errRFUpstream = errors.New("upstream unreachable")

func rfFind(list []RefreshFailure, name string) (RefreshFailure, bool) {
	for _, f := range list {
		if f.Name == name {
			return f, true
		}
	}
	return RefreshFailure{}, false
}

// assertSoftRefreshFailure checks the outcome of a refresh-only failure of
// tool name: the previous version is kept untainted, RefreshFailed lists it
// with its taint reason and error, and its EventError carries RefreshOnly.
func assertSoftRefreshFailure(t *testing.T, eng *Engine, store *state.Store[state.UserState], events *eventLog, name string, reason resource.TaintReason, prevVersion string) {
	t.Helper()
	ts := loadCascadeState(t, store).Tools[name]
	require.NotNil(t, ts, "the previous install of %s must stay in state", name)
	assert.Equal(t, prevVersion, ts.Version, "the previous version of %s is kept", name)
	assert.False(t, ts.IsTainted(), "the flag taint of %s is cleared on a soft failure (got %q)", name, ts.TaintReason)

	f, ok := rfFind(eng.RefreshFailed(), name)
	require.True(t, ok, "RefreshFailed must list %s, got %+v", name, eng.RefreshFailed())
	assert.Equal(t, resource.KindTool, f.Kind)
	assert.Equal(t, reason, f.TaintReason)
	require.Error(t, f.Error)

	if events != nil {
		errs := events.toolEvents(name, EventError)
		require.Len(t, errs, 1, "one EventError for %s", name)
		assert.True(t, errs[0].RefreshOnly, "the EventError of %s must be marked RefreshOnly", name)
		require.Error(t, errs[0].Error)
		assert.Empty(t, events.toolEvents(name, EventComplete))
	}
}

// assertHardRefreshFailure checks that tool name failed as before: not listed
// by RefreshFailed, its taint kept (wantTaint, "" for no state check), and
// its EventError not marked RefreshOnly.
func assertHardRefreshFailure(t *testing.T, eng *Engine, store *state.Store[state.UserState], events *eventLog, name string, wantTaint resource.TaintReason) {
	t.Helper()
	_, listed := rfFind(eng.RefreshFailed(), name)
	assert.False(t, listed, "a hard failure of %s must not be listed by RefreshFailed", name)
	if wantTaint != "" {
		ts := loadCascadeState(t, store).Tools[name]
		require.NotNil(t, ts)
		assert.Equal(t, wantTaint, ts.TaintReason, "a hard failure keeps the taint of %s", name)
	}
	if events != nil {
		errs := events.toolEvents(name, EventError)
		require.Len(t, errs, 1, "one EventError for %s", name)
		assert.False(t, errs[0].RefreshOnly, "a hard failure of %s must not be marked RefreshOnly", name)
	}
}

// #313 effects: --sync on an installed latest download/aqua tool whose
// refresh fails. The apply succeeds; the tool keeps its previous version
// untainted; a same-layer sibling is refreshed; an unrelated chain in later
// layers runs; an orphan is removed.
func TestApply_RefreshFailure_SyncLatestTool_SoftAndContinues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		tool    func(name string) *resource.Tool
		state   func(name, binPath string) *resource.ToolState
		version string
	}{
		{
			name:    "aqua",
			tool:    rfLatestAqua,
			state:   rfAquaState,
			version: "v1.0.0",
		},
		{
			name:    "download",
			tool:    rfLatestDownload,
			state:   rfDownloadState,
			version: "1.0.0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			initial := state.NewUserState()
			initial.Tools["gh"] = tt.state("gh", rfBinPath(t, "gh"))
			initial.Tools["jq"] = tt.state("jq", rfBinPath(t, "jq"))
			initial.Tools["fd"] = &resource.ToolState{InstallerRef: resource.InstallerNameAqua, Package: &resource.Package{Owner: "o", Repo: "fd"}, Version: "v1.0.0", VersionKind: resource.VersionExact, SpecVersion: "v1.0.0", BinPath: "/bin/fd"}
			initial.Tools["orphan"] = &resource.ToolState{InstallerRef: resource.InstallerNameAqua, Version: "v1.0.0", VersionKind: resource.VersionExact, SpecVersion: "v1.0.0", BinPath: "/bin/orphan"}
			store := newCascadeStore(t, initial)

			// An unrelated chain in later layers: Installer x (toolRef fd) -> Tool late.
			instX := newInstallerResource("x", resource.InstallerSpec{Type: resource.InstallTypeDelegation, ToolRef: "fd", Commands: &resource.CommandsSpec{Install: []string{"x install {{.Package}}"}}})
			late := newToolResource("late", resource.ToolSpec{InstallerRef: "x", Version: "1.0.0", Package: &resource.Package{Name: "late"}})
			resources := []resource.Resource{tt.tool("gh"), tt.tool("jq"), aquaToolResource("fd", "o", "fd", "v1.0.0"), instX, late}

			rec := newCascadeRecorder()
			tm, att := rfToolMock(rec, map[string]error{"gh": errRFUpstream}, false)
			eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
			eng.SetUpdateConfig(UpdateConfig{SyncMode: true})
			events := &eventLog{}
			eng.SetEventHandler(events.handle)

			require.NoError(t, eng.Apply(context.Background(), resources), "a refresh-only failure must not fail the apply")

			assert.Equal(t, 1, att.get("gh"))
			assertSoftRefreshFailure(t, eng, store, events, "gh", resource.TaintReasonSyncUpdate, tt.version)
			f, _ := rfFind(eng.RefreshFailed(), "gh")
			require.ErrorIs(t, f.Error, errRFUpstream)
			assert.Empty(t, f.Runtime, "no floating runtime holds gh back")
			assert.Len(t, eng.RefreshFailed(), 1)

			st := loadCascadeState(t, store)
			assert.Equal(t, 1, rec.count("Tool/jq"), "the same-layer sibling is refreshed")
			assert.False(t, st.Tools["jq"].IsTainted())
			assert.Equal(t, 1, rec.count("Tool/late"), "an unrelated later-layer chain runs")
			assert.Contains(t, st.Tools, "late")
			rec.mu.Lock()
			removed := rec.removed["orphan"]
			rec.mu.Unlock()
			assert.Equal(t, 1, removed, "removals run")
			assert.NotContains(t, st.Tools, "orphan")
		})
	}
}

// #313: --update-tools on an installed alias tool whose refresh fails is soft
// too, and is reported with the update_requested reason.
func TestApply_RefreshFailure_UpdateToolsAliasTool_Soft(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	ts := rfAquaState("gh", rfBinPath(t, "gh"))
	ts.Version, ts.VersionKind, ts.SpecVersion = "v1.2.0", resource.VersionAlias, "stable"
	initial.Tools["gh"] = ts
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, att := rfToolMock(rec, map[string]error{"gh": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{UpdateTools: true})
	events := &eventLog{}
	eng.SetEventHandler(events.handle)

	resources := []resource.Resource{aquaToolResource("gh", "o", "gh", "stable")}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, att.get("gh"))
	assertSoftRefreshFailure(t, eng, store, events, "gh", resource.TaintReasonUpdateRequested, "v1.2.0")
}

// #313 (A1, D4): a runtimeRef delegation tool whose BinPath is still present
// fails softly, and a refresh-only failure does not stop the remaining members
// of its delegation group (single-group fast path).
func TestApply_RefreshFailure_DelegationGroupContinues(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["go"] = rfExactGoRuntimeState()
	initial.Tools["aaa"] = rfGoToolState("aaa", rfBinPath(t, "aaa"))
	initial.Tools["bbb"] = rfGoToolState("bbb", rfBinPath(t, "bbb"))
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, att := rfToolMock(rec, map[string]error{"aaa": errRFUpstream, "bbb": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})
	events := &eventLog{}
	eng.SetEventHandler(events.handle)

	resources := []resource.Resource{rfExactGoRuntime(), rfGoTool("aaa"), rfGoTool("bbb")}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, att.get("aaa"), "every group member is attempted")
	assert.Equal(t, 1, att.get("bbb"), "every group member is attempted")
	assertSoftRefreshFailure(t, eng, store, events, "aaa", resource.TaintReasonSyncUpdate, "")
	assertSoftRefreshFailure(t, eng, store, events, "bbb", resource.TaintReasonSyncUpdate, "")

	got := eng.RefreshFailed()
	require.Len(t, got, 2)
	assert.Equal(t, "aaa", got[0].Name, "RefreshFailed is sorted by name")
	assert.Equal(t, "bbb", got[1].Name, "RefreshFailed is sorted by name")
	assert.Empty(t, got[0].Runtime, "an exact runtime never holds a tool back")
	assert.Empty(t, got[1].Runtime, "an exact runtime never holds a tool back")
}

// #313 (D4): the same in the mixed path (download tools and a delegation
// group in one layer): the failing member does not stop its group, and the
// download sibling is refreshed.
func TestApply_RefreshFailure_DelegationGroupContinues_Mixed(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["go"] = rfExactGoRuntimeState()
	initial.Tools["aaa"] = rfGoToolState("aaa", rfBinPath(t, "aaa"))
	initial.Tools["bbb"] = rfGoToolState("bbb", rfBinPath(t, "bbb"))
	initial.Tools["gh"] = rfAquaState("gh", rfBinPath(t, "gh"))
	store := newCascadeStore(t, initial)

	// Both members fail, so the test does not depend on their order.
	rec := newCascadeRecorder()
	tm, att := rfToolMock(rec, map[string]error{"aaa": errRFUpstream, "bbb": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})

	resources := []resource.Resource{rfExactGoRuntime(), rfGoTool("aaa"), rfGoTool("bbb"), rfLatestAqua("gh")}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, att.get("aaa"))
	assert.Equal(t, 1, att.get("bbb"))
	assert.Equal(t, 1, rec.count("Tool/gh"), "the download sibling is refreshed")
	assertSoftRefreshFailure(t, eng, store, nil, "aaa", resource.TaintReasonSyncUpdate, "")
	assertSoftRefreshFailure(t, eng, store, nil, "bbb", resource.TaintReasonSyncUpdate, "")
}

// #313 (D4): a hard failure in a delegation group still stops the group
// (fail-fast unchanged). Both members would fail hard (BinPath missing), so
// only one is attempted.
func TestApply_RefreshFailure_DelegationGroupHardFailFast(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["go"] = rfExactGoRuntimeState()
	initial.Tools["aaa"] = rfGoToolState("aaa", rfMissingBinPath(t, "aaa"))
	initial.Tools["bbb"] = rfGoToolState("bbb", rfMissingBinPath(t, "bbb"))
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, att := rfToolMock(rec, map[string]error{"aaa": errRFUpstream, "bbb": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})

	resources := []resource.Resource{rfExactGoRuntime(), rfGoTool("aaa"), rfGoTool("bbb")}
	require.Error(t, eng.Apply(context.Background(), resources))
	assert.Equal(t, 1, att.get("aaa")+att.get("bbb"), "fail-fast: only one member is attempted")
	assert.Empty(t, eng.RefreshFailed())
}

// #313 (A1): a commands-pattern tool fails softly only when commands.check
// is defined and passes after the failed update.
func TestApply_RefreshFailure_CommandsCheckPasses_Soft(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Tools["cmdtool"] = rfCommandsState(true)
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, att := rfToolMock(rec, map[string]error{"cmdtool": errors.New("failed to execute command: exit status 1")}, true)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})
	events := &eventLog{}
	eng.SetEventHandler(events.handle)

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{rfCommandsTool("cmdtool", true)}))
	assert.Equal(t, 1, att.get("cmdtool"))
	assertSoftRefreshFailure(t, eng, store, events, "cmdtool", resource.TaintReasonSyncUpdate, "1.0.0")
}

// #313 (A7): a flag taint persisted by an earlier (aborted) run makes a plain
// run refresh the tool; its failure is soft and reported with the persisted
// reason, and the taint is cleared so the next plain run does not retry.
func TestApply_RefreshFailure_PersistedFlagTaintOnPlainRun_Soft(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	ts := rfAquaState("gh", rfBinPath(t, "gh"))
	ts.Taint(resource.TaintReasonSyncUpdate)
	initial.Tools["gh"] = ts
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, att := rfToolMock(rec, map[string]error{"gh": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	events := &eventLog{}
	eng.SetEventHandler(events.handle)

	resources := []resource.Resource{rfLatestAqua("gh")}
	require.NoError(t, eng.Apply(context.Background(), resources))
	assert.Equal(t, 1, att.get("gh"))
	assertSoftRefreshFailure(t, eng, store, events, "gh", resource.TaintReasonSyncUpdate, "v1.0.0")

	// The next plain run does not retry.
	eng2 := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	require.NoError(t, eng2.Apply(context.Background(), resources))
	assert.Equal(t, 1, att.get("gh"), "the next plain run must not retry the refresh")
	assert.Empty(t, eng2.RefreshFailed())
}

// rfStableGoRuntime is a floating (alias "stable") go runtime spec and its
// installed state at 1.26.0, as the runtime installer records it. With
// rec.runtimeVersion["go"] = "1.26.0" the mock re-resolves it to the same
// version and records it as alias again, so a refresh neither changes the
// version (no runtime_upgraded rewrite) nor makes it exact.
func rfStableGoRuntime() (*resource.RuntimeSpec, *resource.RuntimeState) {
	spec := newGoRuntimeSpec()
	spec.Version = "stable"
	rs := rfExactGoRuntimeState()
	rs.VersionKind, rs.SpecVersion = resource.VersionAlias, "stable"
	return spec, rs
}

// #313: --update-all where the floating runtime re-resolves to the same
// version. The runtime does not change, so the tool keeps its flag taint
// (update_requested), and its failed refresh is soft.
func TestApply_RefreshFailure_UpdateAllUnchangedRuntime_Soft(t *testing.T) {
	t.Parallel()

	spec, rs := rfStableGoRuntime()

	initial := state.NewUserState()
	initial.Runtimes["go"] = rs
	initial.Tools["golatest"] = rfGoToolState("golatest", rfBinPath(t, "golatest"))
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	rec.runtimeVersion["go"] = "1.26.0"
	tm, att := rfToolMock(rec, map[string]error{"golatest": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
	events := &eventLog{}
	eng.SetEventHandler(events.handle)

	resources := []resource.Resource{newRuntimeResource("go", spec), rfGoTool("golatest")}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, rec.count("Runtime/go"), "the runtime is refreshed")
	assert.Equal(t, "1.26.0", loadCascadeState(t, store).Runtimes["go"].Version)
	assert.Equal(t, resource.VersionAlias, loadCascadeState(t, store).Runtimes["go"].VersionKind, "the runtime stays floating after the refresh")
	assert.Equal(t, 1, att.get("golatest"))
	assertSoftRefreshFailure(t, eng, store, events, "golatest", resource.TaintReasonUpdateRequested, "")

	// H2 (Copilot #325): --update-tools alone would hold golatest back (go is
	// floating and would not be refreshed), so the failure names the runtime
	// a retry must refresh together with it.
	f, _ := rfFind(eng.RefreshFailed(), "golatest")
	assert.Equal(t, "go", f.Runtime, "the floating runtime that would hold golatest back")
}

// H2 (Copilot #325): the floating runtime is found through an installer too
// (tool -> installer -> runtime), as the hold-back walk does. The installer is
// a download-type one, so the tool's failure can be soft (BinPath affirmed).
func TestApply_RefreshFailure_UpdateAllUnchangedRuntimeViaInstaller_Runtime(t *testing.T) {
	t.Parallel()

	spec, rs := rfStableGoRuntime()

	initial := state.NewUserState()
	initial.Runtimes["go"] = rs
	ts := rfDownloadState("gh", rfBinPath(t, "gh"))
	ts.InstallerRef = "dl"
	initial.Tools["gh"] = ts
	store := newCascadeStore(t, initial)

	dl := downloadInstallerResource("dl", "")
	dl.InstallerSpec.RuntimeRef = "go"
	tool := rfLatestDownload("gh")
	tool.ToolSpec.InstallerRef = "dl"

	rec := newCascadeRecorder()
	rec.runtimeVersion["go"] = "1.26.0"
	tm, att := rfToolMock(rec, map[string]error{"gh": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{UpdateTools: true, UpdateRuntimes: true})

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{newRuntimeResource("go", spec), dl, tool}))

	assert.Equal(t, 1, rec.count("Runtime/go"), "the runtime is refreshed")
	assert.Equal(t, 1, att.get("gh"))
	assertSoftRefreshFailure(t, eng, store, nil, "gh", resource.TaintReasonUpdateRequested, "1.0.0")
	f, _ := rfFind(eng.RefreshFailed(), "gh")
	assert.Equal(t, "go", f.Runtime, "the floating runtime reached through installer dl")
}

// H2 (Copilot #325): RefreshFailure.Runtime is judged on the runtime as the
// next flag-only run sees it, i.e. after this run's refresh. Here the runtime
// spec changes from exact to floating in this run: before the run it held
// nothing back (so the tool was refreshed), after it the runtime is floating
// and a next --update-tools run would hold the tool back, so the failure
// names it.
func TestApply_RefreshFailure_RuntimeBecomesFloating_Runtime(t *testing.T) {
	t.Parallel()

	spec, _ := rfStableGoRuntime()

	initial := state.NewUserState()
	initial.Runtimes["go"] = rfExactGoRuntimeState() // exact 1.26.0 before the run
	initial.Tools["golatest"] = rfGoToolState("golatest", rfBinPath(t, "golatest"))
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	rec.runtimeVersion["go"] = "1.26.0"
	tm, att := rfToolMock(rec, map[string]error{"golatest": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{UpdateTools: true})

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{newRuntimeResource("go", spec), rfGoTool("golatest")}))

	assert.Equal(t, 1, rec.count("Runtime/go"), "the runtime is reinstalled for its spec change")
	rsAfter := loadCascadeState(t, store).Runtimes["go"]
	assert.Equal(t, "1.26.0", rsAfter.Version, "same resolved version: no runtime_upgraded rewrite")
	assert.Equal(t, resource.VersionAlias, rsAfter.VersionKind, "the runtime is floating after the run")
	assert.Equal(t, 1, att.get("golatest"), "not held back in this run: the runtime was exact before it")
	assertSoftRefreshFailure(t, eng, store, nil, "golatest", resource.TaintReasonUpdateRequested, "")
	f, _ := rfFind(eng.RefreshFailed(), "golatest")
	assert.Equal(t, "go", f.Runtime, "the next --update-tools run would hold golatest back by go")
}

// #313: recorded inputs equal to the spec (args, source) keep a refresh-only
// failure soft; the input check must not turn every such failure hard.
func TestApply_RefreshFailure_RecordedInputsUnchanged_Soft(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["go"] = rfExactGoRuntimeState()
	ts := rfGoToolState("gotool", rfBinPath(t, "gotool"))
	ts.Args = []string{"-tags", "netgo"}
	initial.Tools["gotool"] = ts
	store := newCascadeStore(t, initial)

	tool := rfGoTool("gotool")
	tool.ToolSpec.Args = []string{"-tags", "netgo"}

	rec := newCascadeRecorder()
	tm, att := rfToolMock(rec, map[string]error{"gotool": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{rfExactGoRuntime(), tool}))
	assert.Equal(t, 1, att.get("gotool"))
	assertSoftRefreshFailure(t, eng, store, nil, "gotool", resource.TaintReasonSyncUpdate, "")
}

// #313: failures that are not refresh-only, or whose previous install cannot
// be affirmed, stay hard: Apply returns an error, the taint is kept, nothing
// is listed by RefreshFailed, and the EventError is not RefreshOnly.
func TestApply_RefreshFailure_HardCasesUnchanged(t *testing.T) {
	t.Parallel()

	type setup struct {
		initial   *state.UserState
		resources []resource.Resource
		cfg       UpdateConfig
		failWith  error
		checkOK   bool
		// wantTaint is the taint the failed tool keeps ("" skips the check).
		wantTaint resource.TaintReason
		// privileged sets a privilege handler on the engine.
		privileged bool
	}

	tests := []struct {
		name  string
		setup func(t *testing.T) setup
	}{
		{
			name: "first install",
			setup: func(_ *testing.T) setup {
				return setup{
					initial:   state.NewUserState(),
					resources: []resource.Resource{rfLatestAqua("gh")},
					cfg:       UpdateConfig{SyncMode: true},
				}
			},
		},
		{
			name: "spec version change",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfAquaState("gh", rfBinPath(t, "gh"))
				return setup{
					initial:   st,
					resources: []resource.Resource{aquaToolResource("gh", "o", "gh", "v2.0.0")},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "sha change with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Runtimes["go"] = rfExactGoRuntimeState()
				ts := rfGoToolState("gh", rfBinPath(t, "gh"))
				ts.SHA = "1111111111111111111111111111111111111111"
				ts.Taint(resource.TaintReasonUpdateRequested)
				st.Tools["gh"] = ts
				tool := rfGoTool("gh")
				tool.ToolSpec.SHA = "2222222222222222222222222222222222222222"
				return setup{
					initial:   st,
					resources: []resource.Resource{rfExactGoRuntime(), tool},
					wantTaint: resource.TaintReasonUpdateRequested,
				}
			},
		},
		{
			name: "binaryName change with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfAquaState("gh", rfBinPath(t, "gh"))
				tool := rfLatestAqua("gh")
				tool.ToolSpec.BinaryName = "gh2"
				return setup{
					initial:   st,
					resources: []resource.Resource{tool},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "privileged change with a flag taint (commands, passing check)",
			setup: func(_ *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfCommandsState(true)
				tool := rfCommandsTool("gh", true)
				tool.ToolSpec.Privileged = true
				return setup{
					initial:    st,
					resources:  []resource.Resource{tool},
					cfg:        UpdateConfig{SyncMode: true},
					checkOK:    true,
					wantTaint:  resource.TaintReasonSyncUpdate,
					privileged: true,
				}
			},
		},
		{
			name: "package change with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				ts := rfAquaState("gh", rfBinPath(t, "gh"))
				ts.Package = &resource.Package{Owner: "o", Repo: "gh-legacy"}
				st.Tools["gh"] = ts
				return setup{
					initial:   st,
					resources: []resource.Resource{rfLatestAqua("gh")},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "runtimeRef change with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Runtimes["go"] = rfExactGoRuntimeState()
				ts := rfGoToolState("gh", rfBinPath(t, "gh"))
				ts.RuntimeRef = "go-legacy"
				st.Tools["gh"] = ts
				return setup{
					initial:   st,
					resources: []resource.Resource{rfExactGoRuntime(), rfGoTool("gh")},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "installerRef change with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				ts := rfAquaState("gh", rfBinPath(t, "gh"))
				ts.InstallerRef = "aqua-legacy"
				st.Tools["gh"] = ts
				return setup{
					initial:   st,
					resources: []resource.Resource{rfLatestAqua("gh")},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			// Copilot #325: the previous binary is still present, but the
			// declared source is no longer what is installed.
			name: "download source url change with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfDownloadState("gh", rfBinPath(t, "gh"))
				tool := rfLatestDownload("gh")
				tool.ToolSpec.Source.URL = "https://mirror.example.com/gh.tar.gz"
				return setup{
					initial:   st,
					resources: []resource.Resource{tool},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "download source checksum change with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfDownloadState("gh", rfBinPath(t, "gh"))
				tool := rfLatestDownload("gh")
				tool.ToolSpec.Source.Checksum = &resource.Checksum{Value: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}
				return setup{
					initial:   st,
					resources: []resource.Resource{tool},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			// Copilot #325: commands.check still passes for the old install,
			// but the declared commands are not what installed it.
			name: "commands change with a flag taint (passing check)",
			setup: func(_ *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfCommandsState(true)
				tool := rfCommandsTool("gh", true)
				tool.ToolSpec.Commands.Update = []string{"update-cmd --channel beta"}
				return setup{
					initial:   st,
					resources: []resource.Resource{tool},
					cfg:       UpdateConfig{SyncMode: true},
					checkOK:   true,
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			// R1 #325: privileged routes a download/registry tool's symlink to
			// the system bin dir; the previous binary is still present, but not
			// where the declared privileged puts it.
			name: "aqua privileged set with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfAquaState("gh", rfBinPath(t, "gh"))
				tool := rfLatestAqua("gh")
				tool.ToolSpec.Privileged = true
				return setup{
					initial:    st,
					resources:  []resource.Resource{tool},
					cfg:        UpdateConfig{SyncMode: true},
					wantTaint:  resource.TaintReasonSyncUpdate,
					privileged: true,
				}
			},
		},
		{
			name: "aqua privileged unset with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				ts := rfAquaState("gh", rfBinPath(t, "gh"))
				ts.Privileged, ts.BinDirKind = true, resource.BinDirKindSystem
				st.Tools["gh"] = ts
				return setup{
					initial:    st,
					resources:  []resource.Resource{rfLatestAqua("gh")},
					cfg:        UpdateConfig{SyncMode: true},
					wantTaint:  resource.TaintReasonSyncUpdate,
					privileged: true,
				}
			},
		},
		{
			name: "download privileged set with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfDownloadState("gh", rfBinPath(t, "gh"))
				tool := rfLatestDownload("gh")
				tool.ToolSpec.Privileged = true
				return setup{
					initial:    st,
					resources:  []resource.Resource{tool},
					cfg:        UpdateConfig{SyncMode: true},
					wantTaint:  resource.TaintReasonSyncUpdate,
					privileged: true,
				}
			},
		},
		{
			name: "args change with a flag taint",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Runtimes["go"] = rfExactGoRuntimeState()
				ts := rfGoToolState("gh", rfBinPath(t, "gh"))
				ts.Args = []string{"-tags", "netgo"}
				st.Tools["gh"] = ts
				tool := rfGoTool("gh")
				tool.ToolSpec.Args = []string{"-tags", "osusergo"}
				return setup{
					initial:   st,
					resources: []resource.Resource{rfExactGoRuntime(), tool},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			// A state written before args were recorded cannot affirm the
			// declared args: strict, so the failure stays hard (as before #313)
			// until the next successful install records them.
			name: "old state without args, spec has args",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Runtimes["go"] = rfExactGoRuntimeState()
				st.Tools["gh"] = rfGoToolState("gh", rfBinPath(t, "gh"))
				tool := rfGoTool("gh")
				tool.ToolSpec.Args = []string{"-tags", "netgo"}
				return setup{
					initial:   st,
					resources: []resource.Resource{rfExactGoRuntime(), tool},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "runtime_upgraded rebuild",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Runtimes["go"] = rfExactGoRuntimeState()
				ts := rfGoToolState("gh", rfBinPath(t, "gh"))
				ts.Taint(resource.TaintReasonRuntimeUpgraded)
				st.Tools["gh"] = ts
				return setup{
					initial:   st,
					resources: []resource.Resource{rfExactGoRuntime(), rfGoTool("gh")},
					wantTaint: resource.TaintReasonRuntimeUpgraded,
				}
			},
		},
		{
			name: "BinPath missing",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfAquaState("gh", rfMissingBinPath(t, "gh"))
				return setup{
					initial:   st,
					resources: []resource.Resource{rfLatestAqua("gh")},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "BinPath link dangling",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfAquaState("gh", rfDanglingBinPath(t, "gh"))
				return setup{
					initial:   st,
					resources: []resource.Resource{rfLatestAqua("gh")},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "runtimeRef delegation BinPath missing",
			setup: func(t *testing.T) setup {
				st := state.NewUserState()
				st.Runtimes["go"] = rfExactGoRuntimeState()
				st.Tools["gh"] = rfGoToolState("gh", rfMissingBinPath(t, "gh"))
				return setup{
					initial:   st,
					resources: []resource.Resource{rfExactGoRuntime(), rfGoTool("gh")},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "commands check fails after the update",
			setup: func(_ *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfCommandsState(true)
				return setup{
					initial:   st,
					resources: []resource.Resource{rfCommandsTool("gh", true)},
					cfg:       UpdateConfig{SyncMode: true},
					failWith:  errors.New("check command failed after install"),
					checkOK:   false,
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "commands without check",
			setup: func(_ *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = rfCommandsState(false)
				return setup{
					initial:   st,
					resources: []resource.Resource{rfCommandsTool("gh", false)},
					cfg:       UpdateConfig{SyncMode: true},
					checkOK:   true,
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
		{
			name: "installer delegation",
			setup: func(_ *testing.T) setup {
				st := state.NewUserState()
				st.Tools["gh"] = &resource.ToolState{
					InstallerRef: "brew",
					Package:      &resource.Package{Name: "gh"},
					Version:      "",
					VersionKind:  resource.VersionLatest,
					BinPath:      "",
				}
				brew := newInstallerResource("brew", resource.InstallerSpec{Type: resource.InstallTypeDelegation, Commands: &resource.CommandsSpec{Install: []string{"brew install {{.Package}}"}}})
				tool := newToolResource("gh", resource.ToolSpec{InstallerRef: "brew", Package: &resource.Package{Name: "gh"}})
				return setup{
					initial:   st,
					resources: []resource.Resource{brew, tool},
					cfg:       UpdateConfig{SyncMode: true},
					wantTaint: resource.TaintReasonSyncUpdate,
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := tt.setup(t)
			failWith := s.failWith
			if failWith == nil {
				failWith = errRFUpstream
			}
			store := newCascadeStore(t, s.initial)
			rec := newCascadeRecorder()
			tm, att := rfToolMock(rec, map[string]error{"gh": failWith}, s.checkOK)
			eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
			eng.SetUpdateConfig(s.cfg)
			if s.privileged {
				eng.SetPrivilegeHandler(&noopPrivilegeHandler{})
			}
			events := &eventLog{}
			eng.SetEventHandler(events.handle)

			require.Error(t, eng.Apply(context.Background(), s.resources), "a hard failure fails the apply")
			assert.Equal(t, 1, att.get("gh"))
			assertHardRefreshFailure(t, eng, store, events, "gh", s.wantTaint)
			assert.Empty(t, eng.RefreshFailed())
		})
	}
}

// #313 (A2): a refresh interrupted by cancelation is never soft: the taint
// is kept so the refresh is retried, and nothing is listed.
func TestApply_RefreshFailure_CanceledKeepsTaint(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Tools["gh"] = rfAquaState("gh", rfBinPath(t, "gh"))
	store := newCascadeStore(t, initial)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := newCascadeRecorder()
	tm, _ := rfToolMock(rec, nil, false)
	tm.installFunc = func(ctx context.Context, _ *resource.Tool, _ string) (*resource.ToolState, error) {
		cancel()
		return nil, fmt.Errorf("download interrupted: %w", ctx.Err())
	}
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})

	require.Error(t, eng.Apply(ctx, []resource.Resource{rfLatestAqua("gh")}))
	assert.Empty(t, eng.RefreshFailed())
	assert.Equal(t, resource.TaintReasonSyncUpdate, loadCascadeState(t, store).Tools["gh"].TaintReason, "a canceled refresh keeps its taint")
}

// #313: a hard and a soft failure in one run. The apply fails (because of
// the hard one); the soft one is still listed and its taint cleared, while
// the hard one keeps its taint.
func TestApply_RefreshFailure_HardAndSoftInOneRun(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Tools["gh"] = rfAquaState("gh", rfBinPath(t, "gh"))
	initial.Tools["jq"] = rfAquaState("jq", rfMissingBinPath(t, "jq"))
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, _ := rfToolMock(rec, map[string]error{"gh": errRFUpstream, "jq": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})
	events := &eventLog{}
	eng.SetEventHandler(events.handle)

	require.Error(t, eng.Apply(context.Background(), []resource.Resource{rfLatestAqua("gh"), rfLatestAqua("jq")}))
	assertSoftRefreshFailure(t, eng, store, events, "gh", resource.TaintReasonSyncUpdate, "v1.0.0")
	assertHardRefreshFailure(t, eng, store, events, "jq", resource.TaintReasonSyncUpdate)
	assert.Len(t, eng.RefreshFailed(), 1)
}

// #313: a refresh skipped by the minimumReleaseAge gate is not a refresh
// failure.
func TestApply_RefreshFailure_ReleaseAgeSkipNotListed(t *testing.T) {
	t.Parallel()

	const url = "https://example.com/young.tar.gz"
	initial := state.NewUserState()
	initial.Tools["young"] = rfDownloadState("young", rfBinPath(t, "young"))
	initial.Tools["young"].InstallerRef = "dl"
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, att := rfToolMock(rec, map[string]error{"young": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})
	key := age.Key{Source: age.SourceLastModified, URL: url}
	eng.SetAgeFetcher(&fakeFetcher{times: map[age.Key]time.Time{key: time.Now().Add(-1 * time.Hour)}})

	resources := []resource.Resource{downloadInstallerResource("dl", "168h"), downloadToolResource("young", "dl", url, "")}
	require.NoError(t, eng.Apply(context.Background(), resources))
	assert.Equal(t, 0, att.get("young"), "the gate skips the refresh")
	require.Len(t, eng.SkippedReleaseAge(), 1)
	assert.Empty(t, eng.RefreshFailed(), "a release-age skip is not a refresh failure")
}

// #313: RefreshFailed reflects only the last Apply of a reused Engine.
func TestApply_RefreshFailure_ResetOnReusedEngine(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Tools["gh"] = rfAquaState("gh", rfBinPath(t, "gh"))
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, _ := rfToolMock(rec, map[string]error{"gh": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})

	resources := []resource.Resource{rfLatestAqua("gh")}
	require.NoError(t, eng.Apply(context.Background(), resources))
	require.Len(t, eng.RefreshFailed(), 1)

	eng.SetUpdateConfig(UpdateConfig{})
	require.NoError(t, eng.Apply(context.Background(), resources))
	assert.Empty(t, eng.RefreshFailed(), "RefreshFailed is reset at the start of each Apply")
}

// #313 (A5): a soft refresh failure is logged at Warn, so it is visible under
// --quiet (which suppresses the post-apply sections but not Warn logs).
//
// Cannot t.Parallel(): slog.SetDefault mutates global state.
func TestApply_RefreshFailure_WarnLogged(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	initial := state.NewUserState()
	initial.Tools["gh"] = rfAquaState("gh", rfBinPath(t, "gh"))
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	tm, _ := rfToolMock(rec, map[string]error{"gh": errRFUpstream}, false)
	eng := NewEngine(tm, rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{rfLatestAqua("gh")}))
	out := buf.String()
	assert.Contains(t, out, "level=WARN")
	assert.Contains(t, out, "not refreshed")
	assert.Contains(t, out, "tool=gh")
	assert.Contains(t, out, string(resource.TaintReasonSyncUpdate))
	assert.Contains(t, out, errRFUpstream.Error())
}
