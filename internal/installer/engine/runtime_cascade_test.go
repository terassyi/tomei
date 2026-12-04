package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/age"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// cascadeRecorder counts installs per resource and records their order, so
// tests can assert that a dependent tool is installed exactly once per apply
// and only after its runtime.
type cascadeRecorder struct {
	mu      sync.Mutex
	order   []string
	counts  map[string]int
	removed map[string]int

	// runtimeVersion overrides the version a runtime install records
	// (e.g. what an alias resolves to upstream). Empty means the spec version.
	runtimeVersion map[string]string
	// failRuntime / failTool make the named install fail.
	failRuntime map[string]bool
	failTool    map[string]bool
}

func newCascadeRecorder() *cascadeRecorder {
	return &cascadeRecorder{
		counts:         make(map[string]int),
		removed:        make(map[string]int),
		runtimeVersion: make(map[string]string),
		failRuntime:    make(map[string]bool),
		failTool:       make(map[string]bool),
	}
}

func (r *cascadeRecorder) record(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = append(r.order, key)
	r.counts[key]++
}

func (r *cascadeRecorder) count(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[key]
}

func (r *cascadeRecorder) indexOf(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, k := range r.order {
		if k == key {
			return i
		}
	}
	return -1
}

func (r *cascadeRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = nil
	r.counts = make(map[string]int)
	r.removed = make(map[string]int)
}

func (r *cascadeRecorder) toolMock() *mockToolInstaller {
	return &mockToolInstaller{
		installFunc: func(_ context.Context, res *resource.Tool, name string) (*resource.ToolState, error) {
			r.mu.Lock()
			fail := r.failTool[name]
			r.mu.Unlock()
			if fail {
				return nil, errors.New("tool install failed")
			}
			r.record("Tool/" + name)
			version := res.ToolSpec.Version
			if version == "" {
				version = "9.9.9"
			}
			return &resource.ToolState{
				InstallerRef: res.ToolSpec.InstallerRef,
				RuntimeRef:   res.ToolSpec.RuntimeRef,
				Package:      res.ToolSpec.Package,
				Version:      version,
				VersionKind:  resource.ClassifyVersion(res.ToolSpec.Version),
				SpecVersion:  res.ToolSpec.Version,
				Privileged:   res.ToolSpec.Privileged,
				InstallPath:  "/tools/" + name,
				BinPath:      "/bin/" + name,
			}, nil
		},
		removeFunc: func(_ context.Context, _ *resource.ToolState, name string) error {
			r.mu.Lock()
			r.removed[name]++
			r.mu.Unlock()
			return nil
		},
	}
}

func (r *cascadeRecorder) runtimeMock() *mockRuntimeInstaller {
	return &mockRuntimeInstaller{
		installFunc: func(_ context.Context, res *resource.Runtime, name string) (*resource.RuntimeState, error) {
			r.mu.Lock()
			fail := r.failRuntime[name]
			version := r.runtimeVersion[name]
			r.mu.Unlock()
			if fail {
				return nil, errors.New("runtime install failed")
			}
			r.record("Runtime/" + name)
			kind := resource.VersionExact
			if version == "" {
				version = res.RuntimeSpec.Version
			} else if !resource.IsExactVersion(res.RuntimeSpec.Version) {
				kind = resource.VersionAlias
			}
			return &resource.RuntimeState{
				Type:           res.RuntimeSpec.Type,
				Version:        version,
				VersionKind:    kind,
				SpecVersion:    res.RuntimeSpec.Version,
				InstallPath:    "/runtimes/" + name + "/" + version,
				ToolBinPath:    res.RuntimeSpec.ToolBinPath,
				TaintOnUpgrade: res.RuntimeSpec.TaintOnUpgrade,
			}, nil
		},
	}
}

func newGoRuntimeSpec() *resource.RuntimeSpec {
	return &resource.RuntimeSpec{
		Type:           resource.InstallTypeDownload,
		Version:        "1.26.0",
		ToolBinPath:    "~/go/bin",
		TaintOnUpgrade: true,
		Commands:       &resource.CommandsSpec{Install: []string{"go install {{.Package}}@{{.Version}}"}},
	}
}

func oldGoRuntimeState() *resource.RuntimeState {
	return &resource.RuntimeState{
		Type:           resource.InstallTypeDownload,
		Version:        "1.25.0",
		VersionKind:    resource.VersionExact,
		SpecVersion:    "1.25.0",
		InstallPath:    "/runtimes/go/1.25.0",
		ToolBinPath:    "~/go/bin",
		TaintOnUpgrade: true,
	}
}

func newCascadeStore(t *testing.T, initial *state.UserState) *state.Store[state.UserState] {
	t.Helper()
	store, err := state.NewStore[state.UserState](t.TempDir())
	require.NoError(t, err)
	require.NoError(t, store.Lock())
	require.NoError(t, store.Save(initial))
	require.NoError(t, store.Unlock())
	return store
}

func loadCascadeState(t *testing.T, store *state.Store[state.UserState]) *state.UserState {
	t.Helper()
	require.NoError(t, store.Lock())
	defer func() { _ = store.Unlock() }()
	st, err := store.Load()
	require.NoError(t, err)
	return st
}

type eventLog struct {
	mu     sync.Mutex
	events []Event
}

func (l *eventLog) handle(e Event) {
	l.mu.Lock()
	l.events = append(l.events, e)
	l.mu.Unlock()
}

func (l *eventLog) toolEvents(name string, typ EventType) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Event
	for _, e := range l.events {
		if e.Kind == resource.KindTool && e.Name == name && e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func (l *eventLog) layerStarts(phase Phase) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Event
	for _, e := range l.events {
		if e.Type == EventLayerStart && e.Phase == phase {
			out = append(out, e)
		}
	}
	return out
}

// #310: with --update-all, a floating dependent tool re-resolved in its own
// layer must not be installed again by the taintOnUpgrade cascade, and an
// exact-pinned dependent is rebuilt exactly once.
func TestApply_UpdateAll_RuntimeChange_InstallsEachDependentOnce(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["go"] = oldGoRuntimeState()
	initial.Tools["floating"] = &resource.ToolState{RuntimeRef: "go", Version: "0.1.0", VersionKind: resource.VersionLatest, BinPath: "/bin/floating"}
	initial.Tools["pinned"] = &resource.ToolState{RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0", BinPath: "/bin/pinned"}
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
	events := &eventLog{}
	eng.SetEventHandler(events.handle)

	resources := []resource.Resource{
		newRuntimeResource("go", newGoRuntimeSpec()),
		newToolResource("floating", resource.ToolSpec{RuntimeRef: "go", Package: &resource.Package{Name: "example.com/floating"}}),
		newToolResource("pinned", resource.ToolSpec{RuntimeRef: "go", Version: "0.16.0", Package: &resource.Package{Name: "example.com/pinned"}}),
	}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, rec.count("Runtime/go"))
	assert.Equal(t, 1, rec.count("Tool/floating"), "floating dependent must be installed exactly once")
	assert.Equal(t, 1, rec.count("Tool/pinned"), "exact dependent must be rebuilt exactly once")
	assert.Less(t, rec.indexOf("Runtime/go"), rec.indexOf("Tool/floating"))
	assert.Less(t, rec.indexOf("Runtime/go"), rec.indexOf("Tool/pinned"))

	st := loadCascadeState(t, store)
	assert.Equal(t, "1.26.0", st.Runtimes["go"].Version)
	assert.False(t, st.Tools["floating"].IsTainted())
	assert.False(t, st.Tools["pinned"].IsTainted())

	// The runtime_upgraded rebuild is reported as a taint reinstall from the
	// tool's own layer (counted as Reinstalled by the UI). The flag-selected
	// floating tool's taint becomes runtime_upgraded too, but its
	// re-resolution changes its version, so it is reported as a regular DAG
	// action (an upgrade).
	pinnedStarts := events.toolEvents("pinned", EventStart)
	require.Len(t, pinnedStarts, 1)
	assert.Equal(t, PhaseTaint, pinnedStarts[0].Phase)
	pinnedCompletes := events.toolEvents("pinned", EventComplete)
	require.Len(t, pinnedCompletes, 1)
	assert.Equal(t, PhaseTaint, pinnedCompletes[0].Phase)
	floatingCompletes := events.toolEvents("floating", EventComplete)
	require.Len(t, floatingCompletes, 1)
	assert.Equal(t, PhaseDAG, floatingCompletes[0].Phase)
	assert.Empty(t, events.layerStarts(PhaseTaint), "dependents are rebuilt in their own DAG layer, not in a trailing taint layer")
}

// floatingRustState is an installed rust "stable" (1.0.0) with a latest tool
// and an exact-pinned tool built by it.
func floatingRustState() *state.UserState {
	st := state.NewUserState()
	st.Runtimes["rust"] = &resource.RuntimeState{
		Type:           resource.InstallTypeDelegation,
		Version:        "1.0.0",
		VersionKind:    resource.VersionAlias,
		SpecVersion:    "stable",
		InstallPath:    "/runtimes/rust/1.0.0",
		ToolBinPath:    "~/.cargo/bin",
		TaintOnUpgrade: true,
	}
	st.Tools["crate"] = &resource.ToolState{RuntimeRef: "rust", Version: "1.0.0", VersionKind: resource.VersionLatest, BinPath: "/bin/crate"}
	st.Tools["pinned-crate"] = &resource.ToolState{RuntimeRef: "rust", Version: "0.1.0", VersionKind: resource.VersionExact, SpecVersion: "0.1.0", BinPath: "/bin/pinned-crate"}
	return st
}

func floatingRustResources() []resource.Resource {
	return []resource.Resource{
		newRuntimeResource("rust", floatingRustSpec()),
		newToolResource("crate", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "crate"}}),
		newToolResource("pinned-crate", resource.ToolSpec{RuntimeRef: "rust", Version: "0.1.0", Package: &resource.Package{Name: "pinned-crate"}}),
	}
}

// #314: --sync does not update runtimes, so a latest tool on a floating
// runtime is not re-resolved against the old toolchain: nothing runs and no
// taint is left.
func TestApply_Sync_LeavesToolOnFloatingRuntime(t *testing.T) {
	t.Parallel()
	store := newCascadeStore(t, floatingRustState())

	rec := newCascadeRecorder()
	rec.runtimeVersion["rust"] = "2.0.0" // upstream stable moved
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})
	require.NoError(t, eng.Apply(context.Background(), floatingRustResources()))

	assert.Empty(t, rec.order, "--sync must neither update the runtime nor re-resolve the tool")
	st := loadCascadeState(t, store)
	assert.Equal(t, "1.0.0", st.Runtimes["rust"].Version)
	assert.False(t, st.Runtimes["rust"].IsTainted())
	assert.False(t, st.Tools["crate"].IsTainted(), "no flag-derived taint may be persisted")
}

// #314: a sync_update taint persisted by an earlier run is cleared (and
// persisted as cleared) by a plain apply when the runtime is not refreshed.
func TestApply_ClearsStaleFlagTaintOnFloatingRuntime(t *testing.T) {
	t.Parallel()
	initial := floatingRustState()
	initial.Tools["crate"].Taint(resource.TaintReasonSyncUpdate)
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	require.NoError(t, eng.Apply(context.Background(), floatingRustResources()))

	assert.Empty(t, rec.order)
	assert.False(t, loadCascadeState(t, store).Tools["crate"].IsTainted(), "the taint left by the earlier run must be cleared in state")
}

// #314 + #310: --update-all refreshes the floating runtime first, then
// re-resolves the latest tool; each dependent is installed once, taints are
// cleared, and the next apply is a no-op.
func TestApply_UpdateAll_RefreshesFloatingRuntimeBeforeLatestTool(t *testing.T) {
	t.Parallel()
	store := newCascadeStore(t, floatingRustState())

	rec := newCascadeRecorder()
	rec.runtimeVersion["rust"] = "2.0.0" // upstream stable moved
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
	resources := floatingRustResources()
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, rec.count("Runtime/rust"))
	assert.Equal(t, 1, rec.count("Tool/crate"), "latest tool must be installed exactly once")
	assert.Equal(t, 1, rec.count("Tool/pinned-crate"), "pinned tool must be rebuilt exactly once")
	assert.Less(t, rec.indexOf("Runtime/rust"), rec.indexOf("Tool/crate"), "runtime must be refreshed before the latest tool")

	st := loadCascadeState(t, store)
	assert.Equal(t, "2.0.0", st.Runtimes["rust"].Version)
	assert.False(t, st.Runtimes["rust"].IsTainted())
	assert.False(t, st.Tools["crate"].IsTainted())
	assert.False(t, st.Tools["pinned-crate"].IsTainted())

	// Second apply without flags is a no-op.
	rec.reset()
	eng2 := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	require.NoError(t, eng2.Apply(context.Background(), resources))
	assert.Empty(t, rec.order, "second apply must be a no-op")
}

// #310: the dependents' taint is persisted together with the runtime's new
// version, so a failure later in the run does not lose the rebuild.
func TestApply_RuntimeChange_TaintSurvivesFailure(t *testing.T) {
	t.Parallel()

	t.Run("another node in the runtime's layer fails", func(t *testing.T) {
		t.Parallel()
		initial := state.NewUserState()
		initial.Runtimes["go"] = oldGoRuntimeState()
		initial.Tools["gopls"] = &resource.ToolState{RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0", BinPath: "/bin/gopls"}
		store := newCascadeStore(t, initial)

		resources := []resource.Resource{
			newRuntimeResource("go", newGoRuntimeSpec()),
			newRuntimeResource("broken", &resource.RuntimeSpec{Type: resource.InstallTypeDownload, Version: "1.0.0"}),
			newToolResource("gopls", resource.ToolSpec{RuntimeRef: "go", Version: "0.16.0", Package: &resource.Package{Name: "golang.org/x/tools/gopls"}}),
		}

		rec := newCascadeRecorder()
		rec.failRuntime["broken"] = true
		eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		require.Error(t, eng.Apply(context.Background(), resources))
		assert.Equal(t, 1, rec.count("Runtime/go"))
		assert.Equal(t, 0, rec.count("Tool/gopls"))

		st := loadCascadeState(t, store)
		assert.Equal(t, "1.26.0", st.Runtimes["go"].Version)
		assert.Equal(t, resource.TaintReasonRuntimeUpgraded, st.Tools["gopls"].TaintReason,
			"the rebuild must be persisted with the runtime's new version")

		// Next run, no flags: the persisted taint rebuilds the dependent.
		rec.reset()
		rec.failRuntime["broken"] = false
		eng2 := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		require.NoError(t, eng2.Apply(context.Background(), resources))
		assert.Equal(t, 0, rec.count("Runtime/go"))
		assert.Equal(t, 1, rec.count("Tool/gopls"), "dependent must be rebuilt on the next run")
		assert.False(t, loadCascadeState(t, store).Tools["gopls"].IsTainted())
	})

	t.Run("a sibling of the dependent fails", func(t *testing.T) {
		t.Parallel()
		initial := state.NewUserState()
		initial.Runtimes["go"] = oldGoRuntimeState()
		initial.Tools["gopls"] = &resource.ToolState{RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0", BinPath: "/bin/gopls"}
		store := newCascadeStore(t, initial)

		resources := []resource.Resource{
			newRuntimeResource("go", newGoRuntimeSpec()),
			newToolResource("gopls", resource.ToolSpec{RuntimeRef: "go", Version: "0.16.0", Package: &resource.Package{Name: "golang.org/x/tools/gopls"}}),
			// A download tool in the same layer as gopls (delegation tools of
			// one runtime run fail-fast in sequence, so use another group).
			newToolResource("broken", resource.ToolSpec{
				InstallerRef: resource.InstallerNameDownload,
				Version:      "1.0.0",
				Source:       &resource.DownloadSource{URL: "https://example.com/broken.tar.gz"},
			}),
		}

		rec := newCascadeRecorder()
		rec.failTool["broken"] = true
		eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		require.Error(t, eng.Apply(context.Background(), resources))
		assert.Equal(t, 1, rec.count("Tool/gopls"), "dependent is rebuilt in its own layer despite the sibling failure")
		assert.False(t, loadCascadeState(t, store).Tools["gopls"].IsTainted())
	})
}

// #310: removing handleTaintedTools also removes its full re-reconcile, which
// executed ActionRemove for tools no longer in the manifest without the
// guards of handleRemovals.
func TestApply_RuntimeChange_KeepsRemovalGuards(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["go"] = oldGoRuntimeState()
	initial.Tools["gopls"] = &resource.ToolState{RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0", BinPath: "/bin/gopls"}
	initial.Tools["priv-old"] = &resource.ToolState{
		Version:    "1.0.0",
		Privileged: true,
		Commands:   &resource.ToolCommandSet{CommandSet: resource.CommandSet{Remove: []string{"echo remove"}}},
	}
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	// No privilege handler: privileged removals must be skipped.
	resources := []resource.Resource{
		newRuntimeResource("go", newGoRuntimeSpec()),
		newToolResource("gopls", resource.ToolSpec{RuntimeRef: "go", Version: "0.16.0", Package: &resource.Package{Name: "golang.org/x/tools/gopls"}}),
	}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, rec.count("Tool/gopls"))
	rec.mu.Lock()
	removed := rec.removed["priv-old"]
	rec.mu.Unlock()
	assert.Equal(t, 0, removed, "privileged tool must not be removed without --system")
	assert.Contains(t, loadCascadeState(t, store).Tools, "priv-old")
	assert.Equal(t, 1, eng.SkippedPrivileged())
}

// #310: a tool skipped by the minimumReleaseAge gate stays skipped in a run
// where a runtime version changes.
func TestApply_RuntimeChange_KeepsReleaseAgeGate(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["go"] = oldGoRuntimeState()
	initial.Tools["gopls"] = &resource.ToolState{RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0", BinPath: "/bin/gopls"}
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	key := age.Key{Source: age.SourceAquaGitHubReleases, Owner: "cli", Repo: "cli", Tag: "v2.0.0"}
	eng.SetAgeFetcher(&fakeFetcher{times: map[age.Key]time.Time{key: time.Now().Add(-1 * time.Hour)}})
	eng.SetReleaseTagResolver(cliReleaseTagResolver(), gateRegistryRef)

	resources := []resource.Resource{
		newRuntimeResource("go", newGoRuntimeSpec()),
		newToolResource("gopls", resource.ToolSpec{RuntimeRef: "go", Version: "0.16.0", Package: &resource.Package{Name: "golang.org/x/tools/gopls"}}),
		aquaInstallerOverride(),
		aquaToolResource("gh", "cli", "cli", "v2.0.0"),
	}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, rec.count("Tool/gopls"))
	assert.Equal(t, 0, rec.count("Tool/gh"), "young release must stay skipped")
	assert.NotContains(t, loadCascadeState(t, store).Tools, "gh")
}

// #314: a floating tool added in this run is installed with the runtime as
// it is; --sync does not refresh the runtime for it.
func TestApply_Sync_NewFloatingToolLeavesRuntime(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["rust"] = floatingRustState().Runtimes["rust"]
	store := newCascadeStore(t, initial)

	rec := newCascadeRecorder()
	rec.runtimeVersion["rust"] = "2.0.0"
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})

	resources := []resource.Resource{
		newRuntimeResource("rust", floatingRustSpec()),
		newToolResource("cargo-binstall", resource.ToolSpec{RuntimeRef: "rust", Package: &resource.Package{Name: "cargo-binstall"}}),
	}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 0, rec.count("Runtime/rust"), "--sync must not update the runtime")
	assert.Equal(t, 1, rec.count("Tool/cargo-binstall"))
	assert.Equal(t, "1.0.0", loadCascadeState(t, store).Runtimes["rust"].Version)
}

func floatingRustSpec() *resource.RuntimeSpec {
	spec := delegationSpecWithResolve("stable")
	spec.ToolBinPath = "~/.cargo/bin"
	spec.TaintOnUpgrade = true
	spec.Commands = &resource.CommandsSpec{Install: []string{"cargo install {{.Package}}"}}
	return spec
}

// #310 review: a runtime_upgraded rebuild is reported as a taint reinstall
// only when the tool's version does not change in the same run; otherwise it
// is a regular upgrade (the reconciler checks version drift before taint).
func TestApply_RuntimeUpgradedRebuild_Phase(t *testing.T) {
	t.Parallel()

	completePhase := func(t *testing.T, events *eventLog, name string) Phase {
		t.Helper()
		completes := events.toolEvents(name, EventComplete)
		require.Len(t, completes, 1)
		return completes[0].Phase
	}

	t.Run("spec version changes in the same run", func(t *testing.T) {
		t.Parallel()
		initial := state.NewUserState()
		initial.Runtimes["go"] = oldGoRuntimeState()
		initial.Tools["gopls"] = &resource.ToolState{RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0", BinPath: "/bin/gopls"}
		store := newCascadeStore(t, initial)

		rec := newCascadeRecorder()
		eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		events := &eventLog{}
		eng.SetEventHandler(events.handle)
		require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
			newRuntimeResource("go", newGoRuntimeSpec()),
			newToolResource("gopls", resource.ToolSpec{RuntimeRef: "go", Version: "0.17.0", Package: &resource.Package{Name: "golang.org/x/tools/gopls"}}),
		}))
		assert.Equal(t, 1, rec.count("Tool/gopls"))
		assert.Equal(t, PhaseDAG, completePhase(t, events, "gopls"), "a version change is an upgrade, not a taint reinstall")
	})

	t.Run("re-resolution changes the version", func(t *testing.T) {
		t.Parallel()
		initial := state.NewUserState()
		initial.Runtimes["go"] = &resource.RuntimeState{Type: resource.InstallTypeDownload, Version: "1.26.0", VersionKind: resource.VersionExact, SpecVersion: "1.26.0", TaintOnUpgrade: true}
		initial.Tools["floating"] = &resource.ToolState{
			RuntimeRef: "go", Version: "1.0.0", VersionKind: resource.VersionLatest, BinPath: "/bin/floating",
			TaintReason: resource.TaintReasonRuntimeUpgraded,
		}
		store := newCascadeStore(t, initial)

		rec := newCascadeRecorder() // the mock resolves latest to 9.9.9
		eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		events := &eventLog{}
		eng.SetEventHandler(events.handle)
		require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
			newRuntimeResource("go", newGoRuntimeSpec()),
			newToolResource("floating", resource.ToolSpec{RuntimeRef: "go", Package: &resource.Package{Name: "example.com/floating"}}),
		}))
		assert.Equal(t, 1, rec.count("Tool/floating"))
		assert.Equal(t, PhaseDAG, completePhase(t, events, "floating"), "a re-resolved version change is an upgrade")
	})

	t.Run("runtime_upgraded taint left by an earlier run, no version change", func(t *testing.T) {
		t.Parallel()
		initial := state.NewUserState()
		initial.Runtimes["go"] = &resource.RuntimeState{Type: resource.InstallTypeDownload, Version: "1.26.0", VersionKind: resource.VersionExact, SpecVersion: "1.26.0", TaintOnUpgrade: true}
		initial.Tools["gopls"] = &resource.ToolState{
			RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0", BinPath: "/bin/gopls",
			TaintReason: resource.TaintReasonRuntimeUpgraded,
		}
		store := newCascadeStore(t, initial)

		rec := newCascadeRecorder()
		eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		events := &eventLog{}
		eng.SetEventHandler(events.handle)
		require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
			newRuntimeResource("go", newGoRuntimeSpec()),
			newToolResource("gopls", resource.ToolSpec{RuntimeRef: "go", Version: "0.16.0", Package: &resource.Package{Name: "golang.org/x/tools/gopls"}}),
		}))
		assert.Equal(t, 0, rec.count("Runtime/go"))
		assert.Equal(t, 1, rec.count("Tool/gopls"))
		starts := events.toolEvents("gopls", EventStart)
		require.Len(t, starts, 1)
		assert.Equal(t, PhaseTaint, starts[0].Phase)
		assert.Equal(t, PhaseTaint, completePhase(t, events, "gopls"))
	})
}

// --update-all refreshes the floating runtime, but upstream did not move:
// the exact dependent is not rebuilt, and the next apply is a no-op.
func TestApply_UpdateAll_RuntimeRefreshWithoutVersionChange(t *testing.T) {
	t.Parallel()
	store := newCascadeStore(t, floatingRustState())

	rec := newCascadeRecorder()
	rec.runtimeVersion["rust"] = "1.0.0" // upstream stable did not move
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{UpdateTools: true, UpdateRuntimes: true})

	resources := floatingRustResources()
	require.NoError(t, eng.Apply(context.Background(), resources))
	assert.Equal(t, 1, rec.count("Runtime/rust"))
	assert.Equal(t, 1, rec.count("Tool/crate"))
	assert.Equal(t, 0, rec.count("Tool/pinned-crate"), "no version change, no taintOnUpgrade rebuild")
	assert.False(t, loadCascadeState(t, store).Tools["pinned-crate"].IsTainted())

	rec.reset()
	eng2 := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	require.NoError(t, eng2.Apply(context.Background(), resources))
	assert.Empty(t, rec.order, "second apply must be a no-op")
}

// A delegation group stops at its first failure (fail-fast). Dependents of
// the upgraded runtime that did not get rebuilt keep their taint and are
// rebuilt on the next run.
func TestApply_RuntimeChange_DelegationFailFastKeepsTaint(t *testing.T) {
	t.Parallel()

	initial := state.NewUserState()
	initial.Runtimes["go"] = oldGoRuntimeState()
	for _, name := range []string{"gopls", "staticcheck"} {
		initial.Tools[name] = &resource.ToolState{RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0", BinPath: "/bin/" + name}
	}
	store := newCascadeStore(t, initial)

	resources := []resource.Resource{
		newRuntimeResource("go", newGoRuntimeSpec()),
		newToolResource("gopls", resource.ToolSpec{RuntimeRef: "go", Version: "0.16.0", Package: &resource.Package{Name: "golang.org/x/tools/gopls"}}),
		newToolResource("staticcheck", resource.ToolSpec{RuntimeRef: "go", Version: "0.16.0", Package: &resource.Package{Name: "honnef.co/go/tools/cmd/staticcheck"}}),
	}

	rec := newCascadeRecorder()
	rec.failTool["staticcheck"] = true
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	require.Error(t, eng.Apply(context.Background(), resources))

	st := loadCascadeState(t, store)
	assert.Equal(t, "1.26.0", st.Runtimes["go"].Version)
	assert.Equal(t, resource.TaintReasonRuntimeUpgraded, st.Tools["staticcheck"].TaintReason, "the failed rebuild keeps its taint")
	// gopls ran before or was skipped by the fail-fast: either rebuilt
	// (taint cleared) or still tainted.
	goplsRebuilt := rec.count("Tool/gopls") == 1
	assert.Equal(t, !goplsRebuilt, st.Tools["gopls"].IsTainted())

	rec.reset()
	rec.failTool["staticcheck"] = false
	eng2 := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	require.NoError(t, eng2.Apply(context.Background(), resources))
	assert.Equal(t, 1, rec.count("Tool/staticcheck"), "the failed dependent is rebuilt on the next run")
	if goplsRebuilt {
		assert.Equal(t, 0, rec.count("Tool/gopls"))
	} else {
		assert.Equal(t, 1, rec.count("Tool/gopls"))
	}
	st = loadCascadeState(t, store)
	assert.False(t, st.Tools["gopls"].IsTainted())
	assert.False(t, st.Tools["staticcheck"].IsTainted())
}

// #314 review: a floating tool whose runtime changed version in a run but that
// was not rebuilt in that run (its own install failed, or the run stopped
// before its layer) must be rebuilt by the next apply, with or without flags.
// Its flag-derived taint is rewritten to runtime_upgraded when the runtime
// changes, so the hold-back check (which clears flag taints whose floating
// runtime is not refreshed) does not drop the rebuild and leave the tool
// built by the old toolchain.
func TestApply_UpdateAll_UnrebuiltFloatingToolIsRebuiltNextRun(t *testing.T) {
	t.Parallel()

	// nextRunRebuildsOnce runs a plain apply (no flags) and checks that every
	// tool still tainted after the failed run is rebuilt exactly once, and
	// that the apply after it is a no-op.
	nextRunRebuildsOnce := func(t *testing.T, rec *cascadeRecorder, store *state.Store[state.UserState], resources []resource.Resource, wantRebuilt []string) {
		t.Helper()
		rec.reset()
		eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		require.NoError(t, eng.Apply(context.Background(), resources))
		assert.Equal(t, 0, rec.count("Runtime/rust"), "the runtime is not updated again")
		for _, name := range wantRebuilt {
			assert.Equal(t, 1, rec.count("Tool/"+name), "%s must be rebuilt exactly once by the next apply", name)
		}
		assert.Empty(t, eng.HeldBack(), "a tool whose runtime already changed is not held back")
		st := loadCascadeState(t, store)
		for name, ts := range st.Tools {
			assert.False(t, ts.IsTainted(), "tool %s still tainted", name)
		}

		rec.reset()
		eng2 := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		require.NoError(t, eng2.Apply(context.Background(), resources))
		assert.Empty(t, rec.order, "the apply after the rebuild must be a no-op")
	}

	t.Run("the floating tool's own rebuild fails", func(t *testing.T) {
		t.Parallel()
		store := newCascadeStore(t, floatingRustState())
		resources := floatingRustResources()

		rec := newCascadeRecorder()
		rec.runtimeVersion["rust"] = "2.0.0" // upstream stable moved
		rec.failTool["crate"] = true
		eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		eng.SetUpdateConfig(UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
		require.Error(t, eng.Apply(context.Background(), resources))

		st := loadCascadeState(t, store)
		assert.Equal(t, "2.0.0", st.Runtimes["rust"].Version)
		assert.Equal(t, resource.TaintReasonRuntimeUpgraded, st.Tools["crate"].TaintReason,
			"the flag taint of a dependent whose runtime changed must become runtime_upgraded")
		// pinned-crate shares the delegation group (fail-fast): either rebuilt
		// before crate failed, or still tainted.
		wantRebuilt := []string{"crate"}
		if st.Tools["pinned-crate"].IsTainted() {
			assert.Equal(t, resource.TaintReasonRuntimeUpgraded, st.Tools["pinned-crate"].TaintReason)
			wantRebuilt = append(wantRebuilt, "pinned-crate")
		}

		rec.failTool["crate"] = false
		nextRunRebuildsOnce(t, rec, store, resources, wantRebuilt)
	})

	t.Run("the run stops before the floating tool's layer", func(t *testing.T) {
		t.Parallel()
		store := newCascadeStore(t, floatingRustState())
		resources := append(floatingRustResources(),
			newRuntimeResource("broken", &resource.RuntimeSpec{Type: resource.InstallTypeDownload, Version: "1.0.0"}))

		rec := newCascadeRecorder()
		rec.runtimeVersion["rust"] = "2.0.0"
		rec.failRuntime["broken"] = true
		eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
		eng.SetUpdateConfig(UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
		require.Error(t, eng.Apply(context.Background(), resources))
		assert.Equal(t, 1, rec.count("Runtime/rust"))
		assert.Equal(t, 0, rec.count("Tool/crate"), "the tool layer does not run")

		st := loadCascadeState(t, store)
		assert.Equal(t, "2.0.0", st.Runtimes["rust"].Version)
		assert.Equal(t, resource.TaintReasonRuntimeUpgraded, st.Tools["crate"].TaintReason)
		assert.Equal(t, resource.TaintReasonRuntimeUpgraded, st.Tools["pinned-crate"].TaintReason)

		rec.failRuntime["broken"] = false
		nextRunRebuildsOnce(t, rec, store, resources, []string{"crate", "pinned-crate"})
	})
}

// #314 review: the engine reports the tools it held back in the last Apply,
// so apply can report them after the run (not only in the plan preview).
func TestApply_ReportsHeldBackTools(t *testing.T) {
	t.Parallel()
	store := newCascadeStore(t, floatingRustState())
	resources := floatingRustResources()

	rec := newCascadeRecorder()
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})
	require.NoError(t, eng.Apply(context.Background(), resources))
	assert.Empty(t, rec.order)
	assert.Equal(t, []HeldBackTool{{Tool: "crate", Runtime: "rust"}}, eng.HeldBack())

	// The list reflects only the last Apply on a reused Engine.
	eng.SetUpdateConfig(UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
	require.NoError(t, eng.Apply(context.Background(), resources))
	assert.Empty(t, eng.HeldBack(), "--update-all refreshes the runtime, so nothing is held back")
}

// #314 review: a tool whose spec version changes in the same run is upgraded
// by the reconciler (version drift is checked before taint), so it is not
// held back, even when its state is floating and its floating runtime stays.
func TestApply_Sync_SpecVersionChangeIsNotHeldBack(t *testing.T) {
	t.Parallel()
	store := newCascadeStore(t, floatingRustState())

	rec := newCascadeRecorder()
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)
	eng.SetUpdateConfig(UpdateConfig{SyncMode: true})
	resources := []resource.Resource{
		newRuntimeResource("rust", floatingRustSpec()),
		newToolResource("crate", resource.ToolSpec{RuntimeRef: "rust", Version: "2.0.0", Package: &resource.Package{Name: "crate"}}),
		newToolResource("pinned-crate", resource.ToolSpec{RuntimeRef: "rust", Version: "0.1.0", Package: &resource.Package{Name: "pinned-crate"}}),
	}
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, rec.count("Tool/crate"), "the pinned spec version is installed")
	assert.Empty(t, eng.HeldBack(), "a tool upgraded by its spec change must not be reported as held back")
	st := loadCascadeState(t, store)
	assert.Equal(t, "2.0.0", st.Tools["crate"].Version)
	assert.False(t, st.Tools["crate"].IsTainted())
}

// TestTaintDependentTools_Rules pins how taintDependentTools rewrites the
// taint of tools built by a runtime (#310, #314 review). For a runtime whose
// version changed in this run (in updatedRuntimes) with taintOnUpgrade, a
// flag-derived taint becomes runtime_upgraded, so a rebuild that does not
// happen in this run is not dropped by the next run's hold-back check; any
// other dependent is left untouched. taintDependentTools does not look at the
// run's resources, so dependents not in them are tainted too. The taints reach
// disk through the state cache's flush.
func TestTaintDependentTools_Rules(t *testing.T) {
	t.Parallel()

	const (
		none    = resource.TaintReason("")
		sync    = resource.TaintReasonSyncUpdate
		update  = resource.TaintReasonUpdateRequested
		rtUpgrd = resource.TaintReasonRuntimeUpgraded
	)

	tests := []struct {
		name           string
		taintOnUpgrade bool
		changed        bool // the runtime is in updatedRuntimes
		before         resource.TaintReason
		want           resource.TaintReason
	}{
		{name: "changed taintOnUpgrade runtime: sync_update becomes runtime_upgraded", taintOnUpgrade: true, changed: true, before: sync, want: rtUpgrd},
		{name: "changed taintOnUpgrade runtime: update_requested becomes runtime_upgraded", taintOnUpgrade: true, changed: true, before: update, want: rtUpgrd},
		{name: "changed taintOnUpgrade runtime: runtime_upgraded stays", taintOnUpgrade: true, changed: true, before: rtUpgrd, want: rtUpgrd},
		{name: "changed taintOnUpgrade runtime: untainted becomes runtime_upgraded", taintOnUpgrade: true, changed: true, before: none, want: rtUpgrd},
		{name: "changed runtime without taintOnUpgrade: sync_update stays", taintOnUpgrade: false, changed: true, before: sync, want: sync},
		{name: "unchanged runtime: sync_update stays", taintOnUpgrade: true, changed: false, before: sync, want: sync},
		{name: "unchanged runtime: untainted stays untainted", taintOnUpgrade: true, changed: false, before: none, want: none},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			initial := state.NewUserState()
			rs := oldGoRuntimeState()
			rs.TaintOnUpgrade = tt.taintOnUpgrade
			initial.Runtimes["go"] = rs
			initial.Tools["gopls"] = &resource.ToolState{
				RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0",
				TaintReason: tt.before,
			}
			store := newCascadeStore(t, initial)

			got := runTaintDependentTools(t, store, map[string]bool{"go": tt.changed})
			assert.Equal(t, tt.want, got.Tools["gopls"].TaintReason)
		})
	}

	t.Run("a dependent not in the run's resources is tainted too", func(t *testing.T) {
		t.Parallel()
		initial := state.NewUserState()
		initial.Runtimes["go"] = oldGoRuntimeState()
		// taintDependentTools walks every tool in state; leftover stands for
		// a tool not handed to the engine in this run (e.g. outside the scope).
		initial.Tools["gopls"] = &resource.ToolState{RuntimeRef: "go", Version: "0.16.0", VersionKind: resource.VersionExact, SpecVersion: "0.16.0"}
		initial.Tools["leftover"] = &resource.ToolState{RuntimeRef: "go", Version: "1.0.0", VersionKind: resource.VersionLatest}
		store := newCascadeStore(t, initial)

		got := runTaintDependentTools(t, store, map[string]bool{"go": true})
		assert.Equal(t, rtUpgrd, got.Tools["gopls"].TaintReason)
		assert.Equal(t, rtUpgrd, got.Tools["leftover"].TaintReason)
	})
}

// runTaintDependentTools runs taintDependentTools on the state in store the
// way executeLayer does (on the state cache, then flushed), and returns the
// state loaded back from disk.
func runTaintDependentTools(t *testing.T, store *state.Store[state.UserState], updatedRuntimes map[string]bool) *state.UserState {
	t.Helper()
	rec := newCascadeRecorder()
	eng := NewEngine(rec.toolMock(), rec.runtimeMock(), &mockInstallerRepositoryInstaller{}, store)

	require.NoError(t, store.Lock())
	st, err := store.Load()
	require.NoError(t, err)
	eng.stateCache.Init(st)
	eng.taintDependentTools(eng.stateCache.Snapshot(), updatedRuntimes)
	require.NoError(t, eng.stateCache.Flush())
	require.NoError(t, store.Unlock())

	return loadCascadeState(t, store)
}
