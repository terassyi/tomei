//go:build integration

package tests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/installer/engine"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// updateFlagsTestEnv holds common test infrastructure for update-flags integration tests.
type updateFlagsTestEnv struct {
	configDir string
	store     *state.Store[state.UserState]
}

// setupUpdateFlagsTest creates a temporary directory structure, config dir, and state store.
func setupUpdateFlagsTest(t *testing.T) *updateFlagsTestEnv {
	t.Helper()
	tmpDir := t.TempDir()
	configDir := filepath.Join(tmpDir, "config")
	require.NoError(t, os.MkdirAll(configDir, 0755))

	stateDir := filepath.Join(tmpDir, "state")
	store, err := state.NewStore[state.UserState](stateDir)
	require.NoError(t, err)

	return &updateFlagsTestEnv{configDir: configDir, store: store}
}

// writeManifest writes a CUE manifest file into the config directory.
func (e *updateFlagsTestEnv) writeManifest(t *testing.T, filename, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(e.configDir, filename), []byte(content), 0644))
}

// loadResources loads resources from the config directory.
func (e *updateFlagsTestEnv) loadResources(t *testing.T) []resource.Resource {
	t.Helper()
	return loadResources(t, e.configDir)
}

// populateState pre-populates the state store with the given initial state.
func (e *updateFlagsTestEnv) populateState(t *testing.T, st *state.UserState) {
	t.Helper()
	require.NoError(t, e.store.Lock())
	require.NoError(t, e.store.Save(st))
	require.NoError(t, e.store.Unlock())
}

// TestEngine_UpdateTools_TaintsNonExactTools tests that SetUpdateTools taints
// non-exact (latest + alias) tools during PlanAll, causing upgrade actions.
func TestEngine_UpdateTools_TaintsNonExactTools(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	// Manifest: two tools — one with empty version (latest), one exact
	cueContent := `package tomei

latestTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "latest-tool"
	spec: {
		installerRef: "download"
		source: { url: "https://example.com/latest-tool" }
	}
}

exactTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "exact-tool"
	spec: {
		installerRef: "download"
		version: "1.0.0"
		source: { url: "https://example.com/exact-tool" }
	}
}
`
	env.writeManifest(t, "tools.cue", cueContent)
	resources := env.loadResources(t)

	initialState := state.NewUserState()
	initialState.Tools["latest-tool"] = &resource.ToolState{
		InstallerRef: "download",
		Version:      "2.0.0",
		VersionKind:  resource.VersionLatest,
		BinPath:      "/mock/bin/latest-tool",
	}
	initialState.Tools["exact-tool"] = &resource.ToolState{
		InstallerRef: "download",
		Version:      "1.0.0",
		VersionKind:  resource.VersionExact,
		BinPath:      "/mock/bin/exact-tool",
	}
	env.populateState(t, initialState)

	mockTool := newMockToolInstaller()
	mockRuntime := newMockRuntimeInstaller()

	ctx := context.Background()

	// Without update flag: PlanAll shows no actions (versions match state)
	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	runtimeActions, _, toolActions, err := eng.PlanAll(ctx, resources)
	require.NoError(t, err)
	assert.Empty(t, runtimeActions)
	assert.Empty(t, toolActions, "expected no actions without --update-tools")

	// With update flag: PlanAll should show update for latest-tool only
	engWithUpdate := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engWithUpdate.SetUpdateConfig(engine.UpdateConfig{UpdateTools: true})

	runtimeActions, _, toolActions, err = engWithUpdate.PlanAll(ctx, resources)
	require.NoError(t, err)
	assert.Empty(t, runtimeActions)
	require.Len(t, toolActions, 1, "expected 1 action for latest-tool")
	assert.Equal(t, "latest-tool", toolActions[0].Name)
	assert.Equal(t, resource.ActionUpgrade, toolActions[0].Type)
}

// TestEngine_UpdateRuntimes_TaintsNonExactRuntimes tests that SetUpdateRuntimes
// taints alias-versioned runtimes during PlanAll.
func TestEngine_UpdateRuntimes_TaintsNonExactRuntimes(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	cueContent := `package tomei

mockRuntime: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Runtime"
	metadata: name: "mock"
	spec: {
		type: "delegation"
		version: "stable"
		toolBinPath: "/mock/bin"
		bootstrap: {
			install: ["echo installing"]
			check: ["true"]
		}
	}
}
`
	env.writeManifest(t, "runtime.cue", cueContent)
	resources := env.loadResources(t)

	initialState := state.NewUserState()
	initialState.Runtimes["mock"] = &resource.RuntimeState{
		Type:        resource.InstallTypeDelegation,
		Version:     "1.0.0",
		VersionKind: resource.VersionAlias,
		SpecVersion: "stable",
		ToolBinPath: "/mock/bin",
	}
	env.populateState(t, initialState)

	mockTool := newMockToolInstaller()
	mockRuntime := newMockRuntimeInstaller()

	ctx := context.Background()

	// Without update flag: no actions
	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	runtimeActions, _, _, err := eng.PlanAll(ctx, resources)
	require.NoError(t, err)
	assert.Empty(t, runtimeActions)

	// With --update-runtimes: should show update action
	engWithUpdate := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engWithUpdate.SetUpdateConfig(engine.UpdateConfig{UpdateRuntimes: true})

	runtimeActions, _, _, err = engWithUpdate.PlanAll(ctx, resources)
	require.NoError(t, err)
	require.Len(t, runtimeActions, 1, "expected 1 action for mock runtime")
	assert.Equal(t, "mock", runtimeActions[0].Name)
	assert.Equal(t, resource.ActionUpgrade, runtimeActions[0].Type)
}

// TestEngine_UpdateRuntimes_CascadesToTools tests that updating a runtime
// triggers reinstallation of dependent tools only when the version actually changes.
func TestEngine_UpdateRuntimes_CascadesToTools(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	cueContent := `package tomei

goRuntime: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Runtime"
	metadata: name: "go"
	spec: {
		type: "download"
		version: "1.26.0"
		source: { url: "https://example.com/go.tar.gz" }
		binaries: ["go", "gofmt"]
		toolBinPath: "~/go/bin"
		commands: {
			install: ["go install {{.Package}}@{{.Version}}"]
			remove: ["rm -f {{.BinPath}}"]
		}
		taintOnUpgrade: true
	}
}

gopls: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "gopls"
	spec: {
		runtimeRef: "go"
		package: "golang.org/x/tools/gopls"
		version: "v0.16.0"
	}
}
`
	env.writeManifest(t, "resources.cue", cueContent)
	resources := env.loadResources(t)

	// Pre-populate state: runtime at older version
	initialState := state.NewUserState()
	initialState.Runtimes["go"] = &resource.RuntimeState{
		Type:           resource.InstallTypeDownload,
		Version:        "1.25.5",
		InstallPath:    "/mock/runtimes/go/1.25.5",
		Binaries:       []string{"go", "gofmt"},
		ToolBinPath:    "~/go/bin",
		TaintOnUpgrade: true,
	}
	initialState.Tools["gopls"] = &resource.ToolState{
		RuntimeRef: "go",
		Version:    "v0.16.0",
		BinPath:    "/mock/bin/gopls",
	}
	env.populateState(t, initialState)

	mockTool := newMockToolInstaller()
	// Mock runtime returns updated version
	mockRuntime := newMockRuntimeInstaller()
	mockRuntime.installFunc = func(_ context.Context, res *resource.Runtime, _ string) (*resource.RuntimeState, error) {
		return &resource.RuntimeState{
			Type:           res.RuntimeSpec.Type,
			Version:        "1.26.0",
			InstallPath:    "/mock/runtimes/go/1.26.0",
			Binaries:       res.RuntimeSpec.Binaries,
			ToolBinPath:    res.RuntimeSpec.ToolBinPath,
			Commands:       res.RuntimeSpec.Commands,
			TaintOnUpgrade: res.RuntimeSpec.TaintOnUpgrade,
		}, nil
	}

	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)

	ctx := context.Background()

	// Apply upgrade — version change 1.25.5 → 1.26.0
	err := eng.Apply(ctx, resources)
	require.NoError(t, err)

	// Verify runtime was upgraded and tool was reinstalled (taint cascade)
	require.NoError(t, env.store.Lock())
	st, err := env.store.Load()
	require.NoError(t, err)
	_ = env.store.Unlock()

	assert.Equal(t, "1.26.0", st.Runtimes["go"].Version)
	assert.Contains(t, mockTool.installed, "gopls", "gopls should be reinstalled due to cascade")
	assert.False(t, st.Tools["gopls"].IsTainted(), "taint should be cleared after reinstall")
}

// TestEngine_UpdateRuntimes_NoCascadeWhenVersionUnchanged tests that when
// an exact-versioned runtime is not tainted by --update-runtimes,
// so no reinstall occurs and dependent tools are NOT cascaded.
func TestEngine_UpdateRuntimes_ExactVersionNotTainted(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	cueContent := `package tomei

goRuntime: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Runtime"
	metadata: name: "go"
	spec: {
		type: "download"
		version: "1.25.5"
		source: { url: "https://example.com/go.tar.gz" }
		binaries: ["go", "gofmt"]
		toolBinPath: "~/go/bin"
		commands: {
			install: ["go install {{.Package}}@{{.Version}}"]
			remove: ["rm -f {{.BinPath}}"]
		}
		taintOnUpgrade: true
	}
}

gopls: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "gopls"
	spec: {
		runtimeRef: "go"
		package: "golang.org/x/tools/gopls"
		version: "v0.16.0"
	}
}
`
	env.writeManifest(t, "resources.cue", cueContent)
	resources := env.loadResources(t)

	// Pre-populate state: runtime with alias version kind, already resolved to 1.25.5
	initialState := state.NewUserState()
	initialState.Runtimes["go"] = &resource.RuntimeState{
		Type:           resource.InstallTypeDownload,
		Version:        "1.25.5",
		InstallPath:    "/mock/runtimes/go/1.25.5",
		Binaries:       []string{"go", "gofmt"},
		ToolBinPath:    "~/go/bin",
		TaintOnUpgrade: true,
	}
	initialState.Tools["gopls"] = &resource.ToolState{
		RuntimeRef: "go",
		Version:    "v0.16.0",
		BinPath:    "/mock/bin/gopls",
	}
	env.populateState(t, initialState)

	// Track tool installations count
	toolInstallCount := 0
	mockTool := newMockToolInstaller()
	mockTool.installFunc = func(_ context.Context, res *resource.Tool, name string) (*resource.ToolState, error) {
		toolInstallCount++
		return &resource.ToolState{
			RuntimeRef: res.ToolSpec.RuntimeRef,
			Package:    res.ToolSpec.Package,
			Version:    res.ToolSpec.Version,
			BinPath:    filepath.Join("/mock/bin", name),
		}, nil
	}

	// Runtime installer always returns the SAME version (no actual change)
	mockRuntime := newMockRuntimeInstaller()
	mockRuntime.installFunc = func(_ context.Context, res *resource.Runtime, name string) (*resource.RuntimeState, error) {
		return &resource.RuntimeState{
			Type:           res.RuntimeSpec.Type,
			Version:        "1.25.5", // same version — no actual upgrade
			InstallPath:    filepath.Join("/mock/runtimes", name, "1.25.5"),
			Binaries:       res.RuntimeSpec.Binaries,
			ToolBinPath:    res.RuntimeSpec.ToolBinPath,
			Commands:       res.RuntimeSpec.Commands,
			TaintOnUpgrade: res.RuntimeSpec.TaintOnUpgrade,
		}, nil
	}

	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)

	ctx := context.Background()

	// Apply with state already matching — idempotent, no install calls
	err := eng.Apply(ctx, resources)
	require.NoError(t, err)
	assert.Equal(t, 0, toolInstallCount, "no tool installs on idempotent apply")

	// Taint runtime via --update-runtimes and apply.
	// The runtime will be "reinstalled" (mock returns same version 1.25.5).
	// Since version is unchanged, cascade should NOT happen.
	engWithUpdate := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engWithUpdate.SetUpdateConfig(engine.UpdateConfig{UpdateRuntimes: true})

	err = engWithUpdate.Apply(ctx, resources)
	require.NoError(t, err)

	// Tool install count should still be 0 (no cascade)
	assert.Equal(t, 0, toolInstallCount,
		"expected no tool reinstallation when runtime version is unchanged")
}

// TestEngine_UpdateTools_SyncVsUpdate tests that --sync only taints VersionLatest,
// while --update-tools taints both VersionLatest and VersionAlias.
func TestEngine_UpdateTools_SyncVsUpdate(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	// Manifest with latest-tool (version omitted) and alias-tool and exact-tool
	cueContent := `package tomei

latestTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "latest-tool"
	spec: {
		installerRef: "download"
		source: { url: "https://example.com/latest-tool" }
	}
}

aliasTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "alias-tool"
	spec: {
		installerRef: "download"
		version: "stable"
		source: { url: "https://example.com/alias-tool" }
	}
}

exactTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "exact-tool"
	spec: {
		installerRef: "download"
		version: "1.0.0"
		source: { url: "https://example.com/exact-tool" }
	}
}
`
	env.writeManifest(t, "tools.cue", cueContent)
	resources := env.loadResources(t)

	initialState := state.NewUserState()
	initialState.Tools["latest-tool"] = &resource.ToolState{
		InstallerRef: "download",
		Version:      "2.0.0",
		VersionKind:  resource.VersionLatest,
		BinPath:      "/mock/bin/latest-tool",
	}
	initialState.Tools["alias-tool"] = &resource.ToolState{
		InstallerRef: "download",
		Version:      "2.0.0",
		VersionKind:  resource.VersionAlias,
		SpecVersion:  "stable",
		BinPath:      "/mock/bin/alias-tool",
	}
	initialState.Tools["exact-tool"] = &resource.ToolState{
		InstallerRef: "download",
		Version:      "1.0.0",
		VersionKind:  resource.VersionExact,
		BinPath:      "/mock/bin/exact-tool",
	}
	env.populateState(t, initialState)

	mockTool := newMockToolInstaller()
	mockRuntime := newMockRuntimeInstaller()

	ctx := context.Background()

	// --sync only: should taint latest-tool only (not alias-tool)
	engSync := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engSync.SetUpdateConfig(engine.UpdateConfig{SyncMode: true})

	_, _, toolActions, err := engSync.PlanAll(ctx, resources)
	require.NoError(t, err)
	require.Len(t, toolActions, 1, "sync should taint only latest-tool")
	assert.Equal(t, "latest-tool", toolActions[0].Name)

	// --update-tools: should taint latest-tool AND alias-tool
	engUpdate := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engUpdate.SetUpdateConfig(engine.UpdateConfig{UpdateTools: true})

	_, _, toolActions, err = engUpdate.PlanAll(ctx, resources)
	require.NoError(t, err)
	require.Len(t, toolActions, 2, "update-tools should taint latest + alias")
	names := map[string]bool{}
	for _, a := range toolActions {
		names[a.Name] = true
	}
	assert.True(t, names["latest-tool"])
	assert.True(t, names["alias-tool"])
	assert.False(t, names["exact-tool"], "exact-tool should not be tainted")
}

// TestEngine_DownloadRuntime_ResolveVersion tests that a download runtime with
// resolveVersion produces VersionAlias state and responds to --update-runtimes.
func TestEngine_DownloadRuntime_ResolveVersion(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	// Manifest: download runtime with resolveVersion + dependent tool
	cueContent := `package tomei

goRuntime: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Runtime"
	metadata: name: "go"
	spec: {
		type: "download"
		version: "latest"
		resolveVersion: ["echo 1.25.6"]
		source: { url: "https://example.com/go.tar.gz" }
		binaries: ["go", "gofmt"]
		toolBinPath: "~/go/bin"
		commands: {
			install: ["go install {{.Package}}@{{.Version}}"]
			remove: ["rm -f {{.BinPath}}"]
		}
		taintOnUpgrade: true
	}
}

gopls: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "gopls"
	spec: {
		runtimeRef: "go"
		package: "golang.org/x/tools/gopls"
		version: "v0.16.0"
	}
}
`
	env.writeManifest(t, "resources.cue", cueContent)
	resources := env.loadResources(t)

	// Pre-populate state: runtime with alias version kind, already resolved to 1.25.6
	initialState := state.NewUserState()
	initialState.Runtimes["go"] = &resource.RuntimeState{
		Type:           resource.InstallTypeDownload,
		Version:        "1.25.6",
		VersionKind:    resource.VersionAlias,
		SpecVersion:    "latest",
		InstallPath:    "/mock/runtimes/go/1.25.6",
		Binaries:       []string{"go", "gofmt"},
		ToolBinPath:    "~/go/bin",
		TaintOnUpgrade: true,
	}
	initialState.Tools["gopls"] = &resource.ToolState{
		RuntimeRef: "go",
		Version:    "v0.16.0",
		BinPath:    "/mock/bin/gopls",
	}
	env.populateState(t, initialState)

	mockTool := newMockToolInstaller()
	mockRuntime := newMockRuntimeInstaller()
	// Runtime installer returns same version (simulating re-resolution returning same result)
	mockRuntime.installFunc = func(_ context.Context, res *resource.Runtime, name string) (*resource.RuntimeState, error) {
		return &resource.RuntimeState{
			Type:           res.RuntimeSpec.Type,
			Version:        "1.25.6", // same version
			VersionKind:    resource.VersionAlias,
			SpecVersion:    "latest",
			InstallPath:    filepath.Join("/mock/runtimes", name, "1.25.6"),
			Binaries:       res.RuntimeSpec.Binaries,
			ToolBinPath:    res.RuntimeSpec.ToolBinPath,
			Commands:       res.RuntimeSpec.Commands,
			TaintOnUpgrade: res.RuntimeSpec.TaintOnUpgrade,
		}, nil
	}

	ctx := context.Background()

	// Without --update-runtimes: no actions (alias matches specVersion)
	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	runtimeActions, _, toolActions, err := eng.PlanAll(ctx, resources)
	require.NoError(t, err)
	assert.Empty(t, runtimeActions, "expected no runtime actions without --update-runtimes")
	assert.Empty(t, toolActions, "expected no tool actions")

	// With --update-runtimes: should taint download runtime with VersionAlias
	engWithUpdate := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engWithUpdate.SetUpdateConfig(engine.UpdateConfig{UpdateRuntimes: true})

	runtimeActions, _, _, err = engWithUpdate.PlanAll(ctx, resources)
	require.NoError(t, err)
	require.Len(t, runtimeActions, 1, "expected 1 runtime action for go")
	assert.Equal(t, "go", runtimeActions[0].Name)
	assert.Equal(t, resource.ActionUpgrade, runtimeActions[0].Type)
}

// TestEngine_DownloadRuntime_ResolveVersion_NoCascadeOnSameVersion tests that
// --update-runtimes on a download runtime with resolveVersion does NOT cascade
// to tools when the resolved version is unchanged.
func TestEngine_DownloadRuntime_ResolveVersion_NoCascadeOnSameVersion(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	cueContent := `package tomei

goRuntime: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Runtime"
	metadata: name: "go"
	spec: {
		type: "download"
		version: "latest"
		resolveVersion: ["echo 1.25.6"]
		source: { url: "https://example.com/go.tar.gz" }
		binaries: ["go", "gofmt"]
		toolBinPath: "~/go/bin"
		commands: {
			install: ["go install {{.Package}}@{{.Version}}"]
			remove: ["rm -f {{.BinPath}}"]
		}
		taintOnUpgrade: true
	}
}

gopls: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "gopls"
	spec: {
		runtimeRef: "go"
		package: "golang.org/x/tools/gopls"
		version: "v0.16.0"
	}
}
`
	env.writeManifest(t, "resources.cue", cueContent)
	resources := env.loadResources(t)

	initialState := state.NewUserState()
	initialState.Runtimes["go"] = &resource.RuntimeState{
		Type:           resource.InstallTypeDownload,
		Version:        "1.25.6",
		VersionKind:    resource.VersionAlias,
		SpecVersion:    "latest",
		InstallPath:    "/mock/runtimes/go/1.25.6",
		Binaries:       []string{"go", "gofmt"},
		ToolBinPath:    "~/go/bin",
		TaintOnUpgrade: true,
	}
	initialState.Tools["gopls"] = &resource.ToolState{
		RuntimeRef: "go",
		Version:    "v0.16.0",
		BinPath:    "/mock/bin/gopls",
	}
	env.populateState(t, initialState)

	toolInstallCount := 0
	mockTool := newMockToolInstaller()
	mockTool.installFunc = func(_ context.Context, res *resource.Tool, name string) (*resource.ToolState, error) {
		toolInstallCount++
		return &resource.ToolState{
			RuntimeRef: res.ToolSpec.RuntimeRef,
			Package:    res.ToolSpec.Package,
			Version:    res.ToolSpec.Version,
			BinPath:    filepath.Join("/mock/bin", name),
		}, nil
	}

	// Runtime installer returns same version (no actual upgrade)
	mockRuntime := newMockRuntimeInstaller()
	mockRuntime.installFunc = func(_ context.Context, res *resource.Runtime, name string) (*resource.RuntimeState, error) {
		return &resource.RuntimeState{
			Type:           res.RuntimeSpec.Type,
			Version:        "1.25.6", // same version
			VersionKind:    resource.VersionAlias,
			SpecVersion:    "latest",
			InstallPath:    filepath.Join("/mock/runtimes", name, "1.25.6"),
			Binaries:       res.RuntimeSpec.Binaries,
			ToolBinPath:    res.RuntimeSpec.ToolBinPath,
			Commands:       res.RuntimeSpec.Commands,
			TaintOnUpgrade: res.RuntimeSpec.TaintOnUpgrade,
		}, nil
	}

	ctx := context.Background()

	// Apply with --update-runtimes; runtime re-resolved to same version
	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	eng.SetUpdateConfig(engine.UpdateConfig{UpdateRuntimes: true})

	err := eng.Apply(ctx, resources)
	require.NoError(t, err)

	// Tool should NOT be reinstalled (version unchanged → no cascade)
	assert.Equal(t, 0, toolInstallCount,
		"expected no tool reinstallation when download runtime resolves to same version")
}

// TestEngine_UpdateTools_CommandsTool tests that a commands-pattern tool with
// VersionKind=VersionLatest is tainted and re-installed when --update-tools is set.
func TestEngine_UpdateTools_CommandsTool(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	// Manifest: commands-pattern tool with empty version (latest)
	cueContent := `package tomei

myTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "mytool"
	spec: {
		commands: {
			install: ["echo installing mytool"]
			check: ["echo ok"]
		}
	}
}
`
	env.writeManifest(t, "tools.cue", cueContent)
	resources := env.loadResources(t)

	// Pre-populate state: commands-pattern tool with VersionLatest
	initialState := state.NewUserState()
	initialState.Tools["mytool"] = &resource.ToolState{
		Version:     "1.0.0",
		VersionKind: resource.VersionLatest,
		SpecVersion: "",
		Commands: &resource.ToolCommandSet{
			CommandSet: resource.CommandSet{
				Install: []string{"echo installing mytool"},
				Check:   []string{"echo ok"},
			},
		},
	}
	env.populateState(t, initialState)

	mockTool := newMockToolInstaller()
	mockRuntime := newMockRuntimeInstaller()

	ctx := context.Background()

	// Without --update-tools: no actions (version matches state since VersionLatest is unchanged)
	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	runtimeActions, _, toolActions, err := eng.PlanAll(ctx, resources)
	require.NoError(t, err)
	assert.Empty(t, runtimeActions)
	assert.Empty(t, toolActions, "expected no actions without --update-tools")

	// With --update-tools: should taint the VersionLatest commands-pattern tool
	engWithUpdate := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engWithUpdate.SetUpdateConfig(engine.UpdateConfig{UpdateTools: true})

	runtimeActions, _, toolActions, err = engWithUpdate.PlanAll(ctx, resources)
	require.NoError(t, err)
	assert.Empty(t, runtimeActions)
	require.Len(t, toolActions, 1, "expected 1 action for mytool")
	assert.Equal(t, "mytool", toolActions[0].Name)
	assert.Equal(t, resource.ActionUpgrade, toolActions[0].Type)

	// Actually apply with --update-tools to verify the tool is re-installed
	installCount := 0
	mockToolForApply := newMockToolInstaller()
	mockToolForApply.installFunc = func(_ context.Context, res *resource.Tool, _ string) (*resource.ToolState, error) {
		installCount++
		return &resource.ToolState{
			Version:     "2.0.0",
			VersionKind: resource.VersionLatest,
			SpecVersion: "",
			Commands:    res.ToolSpec.Commands,
		}, nil
	}

	engApply := engine.NewEngine(mockToolForApply, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engApply.SetUpdateConfig(engine.UpdateConfig{UpdateTools: true})

	err = engApply.Apply(ctx, resources)
	require.NoError(t, err)
	assert.Equal(t, 1, installCount, "commands-pattern tool should be re-installed")

	// Verify state was updated
	require.NoError(t, env.store.Lock())
	st, err := env.store.Load()
	require.NoError(t, err)
	_ = env.store.Unlock()

	require.Contains(t, st.Tools, "mytool")
	assert.Equal(t, "2.0.0", st.Tools["mytool"].Version)
	assert.False(t, st.Tools["mytool"].IsTainted(), "taint should be cleared after re-install")
}

// TestEngine_UpdateAll_TaintsBothToolsAndRuntimes tests the --update-all
// behavior: both non-exact tools and runtimes are tainted.
func TestEngine_UpdateAll_TaintsBothToolsAndRuntimes(t *testing.T) {
	env := setupUpdateFlagsTest(t)

	cueContent := `package tomei

mockRuntime: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Runtime"
	metadata: name: "mock"
	spec: {
		type: "delegation"
		version: "stable"
		toolBinPath: "/mock/bin"
		bootstrap: {
			install: ["echo installing"]
			check: ["true"]
		}
	}
}

latestTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "latest-tool"
	spec: {
		installerRef: "download"
		source: { url: "https://example.com/latest-tool" }
	}
}

exactTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "exact-tool"
	spec: {
		installerRef: "download"
		version: "1.0.0"
		source: { url: "https://example.com/exact-tool" }
	}
}
`
	env.writeManifest(t, "resources.cue", cueContent)
	resources := env.loadResources(t)

	initialState := state.NewUserState()
	initialState.Runtimes["mock"] = &resource.RuntimeState{
		Type:        resource.InstallTypeDelegation,
		Version:     "1.0.0",
		VersionKind: resource.VersionAlias,
		SpecVersion: "stable",
		ToolBinPath: "/mock/bin",
	}
	initialState.Tools["latest-tool"] = &resource.ToolState{
		InstallerRef: "download",
		Version:      "2.0.0",
		VersionKind:  resource.VersionLatest,
		BinPath:      "/mock/bin/latest-tool",
	}
	initialState.Tools["exact-tool"] = &resource.ToolState{
		InstallerRef: "download",
		Version:      "1.0.0",
		VersionKind:  resource.VersionExact,
		BinPath:      "/mock/bin/exact-tool",
	}
	env.populateState(t, initialState)

	mockTool := newMockToolInstaller()
	mockRuntime := newMockRuntimeInstaller()

	ctx := context.Background()

	// --update-all: both flags on
	engAll := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engAll.SetUpdateConfig(engine.UpdateConfig{UpdateTools: true, UpdateRuntimes: true})

	runtimeActions, _, toolActions, err := engAll.PlanAll(ctx, resources)
	require.NoError(t, err)

	// Runtime with alias should be tainted
	require.Len(t, runtimeActions, 1, "expected 1 runtime action for alias runtime")
	assert.Equal(t, "mock", runtimeActions[0].Name)

	// latest-tool should be tainted; exact-tool should not
	require.Len(t, toolActions, 1, "expected 1 tool action for latest-tool")
	assert.Equal(t, "latest-tool", toolActions[0].Name)
}

// floatingRustManifest declares a rust-preset-shaped floating delegation
// runtime (version "stable", resolveVersion, taintOnUpgrade) with a latest
// tool and an exact-pinned tool built by it.
const floatingRustManifest = `package tomei

rust: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Runtime"
	metadata: name: "rust"
	spec: {
		type: "delegation"
		version: "stable"
		toolBinPath: "~/.cargo/bin"
		bootstrap: {
			install: ["rustup toolchain install {{.Version}}"]
			check: ["rustc --version"]
			resolveVersion: ["rustc --version"]
		}
		commands: {
			install: ["cargo install {{.Package}}"]
			remove: ["cargo uninstall {{.Name}}"]
		}
		taintOnUpgrade: true
	}
}

crate: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "crate"
	spec: {
		runtimeRef: "rust"
		package: "crate"
	}
}

pinnedCrate: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind: "Tool"
	metadata: name: "pinned-crate"
	spec: {
		runtimeRef: "rust"
		package: "pinned-crate"
		version: "0.1.0"
	}
}
`

func floatingRustState() *state.UserState {
	st := state.NewUserState()
	st.Runtimes["rust"] = &resource.RuntimeState{
		Type:           resource.InstallTypeDelegation,
		Version:        "1.0.0",
		VersionKind:    resource.VersionAlias,
		SpecVersion:    "stable",
		ToolBinPath:    "~/.cargo/bin",
		TaintOnUpgrade: true,
	}
	st.Tools["crate"] = &resource.ToolState{
		RuntimeRef:  "rust",
		Version:     "1.0.0",
		VersionKind: resource.VersionLatest,
		BinPath:     "/mock/bin/crate",
	}
	st.Tools["pinned-crate"] = &resource.ToolState{
		RuntimeRef:  "rust",
		Version:     "0.1.0",
		VersionKind: resource.VersionExact,
		SpecVersion: "0.1.0",
		BinPath:     "/mock/bin/pinned-crate",
	}
	return st
}

// installCounter counts installs per resource (the mocks' installed map only
// records the last one) and their order.
type installCounter struct {
	mu     sync.Mutex
	order  []string
	counts map[string]int
}

func newInstallCounter() *installCounter {
	return &installCounter{counts: make(map[string]int)}
}

func (c *installCounter) add(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order = append(c.order, key)
	c.counts[key]++
}

func (c *installCounter) count(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[key]
}

func (c *installCounter) index(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Index(c.order, key)
}

func (c *installCounter) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.order)
}

// countingMocks returns tool and runtime mocks that count installs. A runtime
// install records runtimeVersion (what its alias resolves to upstream).
func countingMocks(c *installCounter, runtimeVersion string) (*mockToolInstaller, *mockRuntimeInstaller) {
	mockTool := newMockToolInstaller()
	mockTool.installFunc = func(_ context.Context, res *resource.Tool, name string) (*resource.ToolState, error) {
		c.add("Tool/" + name)
		version := res.ToolSpec.Version
		if version == "" {
			version = "2.0.0"
		}
		return &resource.ToolState{
			RuntimeRef:  res.ToolSpec.RuntimeRef,
			Package:     res.ToolSpec.Package,
			Version:     version,
			VersionKind: resource.ClassifyVersion(res.ToolSpec.Version),
			SpecVersion: res.ToolSpec.Version,
			BinPath:     filepath.Join("/mock/bin", name),
		}, nil
	}
	mockRuntime := newMockRuntimeInstaller()
	mockRuntime.installFunc = func(_ context.Context, res *resource.Runtime, name string) (*resource.RuntimeState, error) {
		c.add("Runtime/" + name)
		version, kind := runtimeVersion, resource.VersionAlias
		if resource.IsExactVersion(res.RuntimeSpec.Version) {
			version, kind = res.RuntimeSpec.Version, resource.VersionExact
		}
		return &resource.RuntimeState{
			Type:           res.RuntimeSpec.Type,
			Version:        version,
			VersionKind:    kind,
			SpecVersion:    res.RuntimeSpec.Version,
			ToolBinPath:    res.RuntimeSpec.ToolBinPath,
			Commands:       res.RuntimeSpec.Commands,
			TaintOnUpgrade: res.RuntimeSpec.TaintOnUpgrade,
		}, nil
	}
	return mockTool, mockRuntime
}

// TestEngine_SyncMode_LeavesFloatingRuntimeTool_PlanAll tests #314: --sync
// does not update runtimes, so a latest tool on a floating runtime is not
// re-resolved; --update-all plans both.
func TestEngine_SyncMode_LeavesFloatingRuntimeTool_PlanAll(t *testing.T) {
	env := setupUpdateFlagsTest(t)
	env.writeManifest(t, "resources.cue", floatingRustManifest)
	resources := env.loadResources(t)
	env.populateState(t, floatingRustState())

	mockTool, mockRuntime := countingMocks(newInstallCounter(), "2.0.0")
	ctx := context.Background()

	engSync := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engSync.SetUpdateConfig(engine.UpdateConfig{SyncMode: true})
	runtimeActions, _, toolActions, err := engSync.PlanAll(ctx, resources)
	require.NoError(t, err)
	assert.Empty(t, runtimeActions, "--sync must not update the runtime")
	assert.Empty(t, toolActions, "a latest tool on a floating runtime is left as is")

	engAll := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engAll.SetUpdateConfig(engine.UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
	runtimeActions, _, toolActions, err = engAll.PlanAll(ctx, resources)
	require.NoError(t, err)
	require.Len(t, runtimeActions, 1)
	assert.Equal(t, "rust", runtimeActions[0].Name)
	require.Len(t, toolActions, 1)
	assert.Equal(t, "crate", toolActions[0].Name)
}

// TestEngine_UpdateAll_Apply_RefreshesFloatingRuntime applies with mocks:
// --sync alone changes nothing; --update-all upgrades the runtime before the
// latest tool, installs every dependent once, clears the taints, and the next
// apply is a no-op (#314, #310).
func TestEngine_UpdateAll_Apply_RefreshesFloatingRuntime(t *testing.T) {
	env := setupUpdateFlagsTest(t)
	env.writeManifest(t, "resources.cue", floatingRustManifest)
	resources := env.loadResources(t)
	env.populateState(t, floatingRustState())

	counter := newInstallCounter()
	mockTool, mockRuntime := countingMocks(counter, "2.0.0")
	ctx := context.Background()

	engSync := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	engSync.SetUpdateConfig(engine.UpdateConfig{SyncMode: true})
	require.NoError(t, engSync.Apply(ctx, resources))
	assert.Equal(t, 0, counter.total(), "--sync alone must change nothing here")

	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	eng.SetUpdateConfig(engine.UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
	require.NoError(t, eng.Apply(ctx, resources))

	assert.Equal(t, 1, counter.count("Runtime/rust"))
	assert.Equal(t, 1, counter.count("Tool/crate"), "latest tool must be installed exactly once")
	assert.Equal(t, 1, counter.count("Tool/pinned-crate"), "pinned tool must be rebuilt exactly once")
	assert.Less(t, counter.index("Runtime/rust"), counter.index("Tool/crate"))
	assert.Less(t, counter.index("Runtime/rust"), counter.index("Tool/pinned-crate"))

	require.NoError(t, env.store.Lock())
	st, err := env.store.Load()
	require.NoError(t, err)
	_ = env.store.Unlock()
	assert.Equal(t, "2.0.0", st.Runtimes["rust"].Version)
	assert.False(t, st.Runtimes["rust"].IsTainted())
	assert.False(t, st.Tools["crate"].IsTainted())
	assert.False(t, st.Tools["pinned-crate"].IsTainted())

	before := counter.total()
	engAgain := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	require.NoError(t, engAgain.Apply(ctx, resources))
	assert.Equal(t, before, counter.total(), "second apply must be a no-op")
}

// TestEngine_UpdateAll_RuntimeChange_InstallsDependentsOnce tests that a
// runtime version change under --update-all installs each dependent tool
// exactly once (#310): the floating one is not reinstalled by the cascade,
// and the exact-pinned one is still rebuilt by taintOnUpgrade.
func TestEngine_UpdateAll_RuntimeChange_InstallsDependentsOnce(t *testing.T) {
	env := setupUpdateFlagsTest(t)
	env.writeManifest(t, "resources.cue", strings.Replace(floatingRustManifest, `version: "stable"`, `version: "2.0.0"`, 1))
	resources := env.loadResources(t)
	env.populateState(t, floatingRustState())

	counter := newInstallCounter()
	mockTool, mockRuntime := countingMocks(counter, "")

	eng := engine.NewEngine(mockTool, mockRuntime, newMockInstallerRepositoryInstaller(), env.store)
	eng.SetUpdateConfig(engine.UpdateConfig{UpdateTools: true, UpdateRuntimes: true})
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.Equal(t, 1, counter.count("Runtime/rust"))
	assert.Equal(t, 1, counter.count("Tool/crate"), "floating dependent must be installed exactly once")
	assert.Equal(t, 1, counter.count("Tool/pinned-crate"), "exact dependent must be rebuilt exactly once")
}
