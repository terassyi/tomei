package runtime

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/installer/command"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/executor"
	"github.com/terassyi/tomei/internal/resource"
)

// F7 (#319 design r5, G7 option A): the InstallPath of a delegation runtime is
// checked where tool installs use it. Tool commands get InstallPath/bin on PATH
// (tool.Installer.installByRuntime), so the engine registers a runtime for tool
// installs with the InstallPath returned by this seam:
//
//	// ToolInstallPath returns the InstallPath to give tool installs for the
//	// runtime name recorded as st. For a delegation runtime it is
//	// st.InstallPath when that passes checkCandidate (checkDir + d/bin under
//	// the root), else "" with a slog.Warn naming st.InstallPath and the
//	// reason, so that PATH falls back to the no-InstallPath order (BinDir,
//	// then the inherited PATH). Any other runtime type gets st.InstallPath
//	// unchanged.
//	func (i *Installer) ToolInstallPath(name string, st *resource.RuntimeState) string
//
// The engine calls it when it builds tool.RuntimeInfo (engine.go, RegisterRuntime
// after each layer); see engine_test.go TestEngine_Apply_RegistersCheckedRuntimeInstallPath.
// The PATH order without InstallPath is pinned by tool's TestInstallByRuntime_Path
// ("binDir only is prepended").

// toolInstallPather is the seam above. The test reaches it through an
// interface assertion so the package compiles (and its other tests run)
// before the seam exists.
type toolInstallPather interface {
	ToolInstallPath(name string, st *resource.RuntimeState) string
}

// TestDelegationLayout_ToolInstallPath is not parallel: it swaps the global
// logger.
func TestDelegationLayout_ToolInstallPath(t *testing.T) {
	tests := []struct {
		name string
		typ  resource.InstallType
		// setup lays out runtimesDir and returns the recorded InstallPath.
		setup func(t *testing.T, root string) string
		// kept is whether the InstallPath is returned unchanged.
		kept bool
	}{
		{
			name: "delegation: a checked dir with an in-root bin/ is kept",
			typ:  resource.InstallTypeDelegation,
			setup: func(t *testing.T, root string) string {
				t.Helper()
				d := filepath.Join(root, "1.0.0")
				writeLayoutBin(t, d, "lua", "1.0.0")
				return d
			},
			kept: true,
		},
		{
			name: "delegation: bin/ leading out of the root is dropped",
			typ:  resource.InstallTypeDelegation,
			setup: func(t *testing.T, root string) string {
				t.Helper()
				d := filepath.Join(root, "1.0.0")
				outside := t.TempDir()
				writeLayoutBin(t, outside, "lua", "outside")
				require.NoError(t, os.MkdirAll(d, 0755))
				require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(d, "bin")))
				return d
			},
		},
		{
			name: "delegation: the InstallPath itself leading out of the root is dropped",
			typ:  resource.InstallTypeDelegation,
			setup: func(t *testing.T, root string) string {
				t.Helper()
				d := filepath.Join(root, "1.0.0")
				outside := t.TempDir()
				writeLayoutBin(t, outside, "lua", "outside")
				require.NoError(t, os.MkdirAll(root, 0755))
				require.NoError(t, os.Symlink(outside, d))
				return d
			},
		},
		{
			name: "delegation: an InstallPath that is a regular file is dropped",
			typ:  resource.InstallTypeDelegation,
			setup: func(t *testing.T, root string) string {
				t.Helper()
				return writeFile(t, filepath.Join(root, "1.0.0"), "a file")
			},
		},
		{
			// R2 N5: origin/main recorded root/<version resolved before
			// bootstrap>, which need not exist (the tool laid out elsewhere).
			name: "delegation: an absent root/<resolved version> recorded by origin/main is kept",
			typ:  resource.InstallTypeDelegation,
			setup: func(t *testing.T, root string) string {
				t.Helper()
				require.NoError(t, os.MkdirAll(root, 0755))
				return filepath.Join(root, "1.2.3")
			},
			kept: true,
		},
		{
			name: "download: the InstallPath is unchanged even with bin/ out of the root",
			typ:  resource.InstallTypeDownload,
			setup: func(t *testing.T, root string) string {
				t.Helper()
				d := filepath.Join(root, "1.0.0")
				outside := t.TempDir()
				writeLayoutBin(t, outside, "lua", "outside")
				require.NoError(t, os.MkdirAll(d, 0755))
				require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(d, "bin")))
				return d
			},
			kept: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureWarnings(t)
			installer, runtimesDir := newTestInstaller(t, &mockCommandRunner{})
			seam, ok := any(installer).(toolInstallPather)
			if !ok {
				t.Fatal("(*Installer).ToolInstallPath(name string, st *resource.RuntimeState) string is not implemented (F7 seam)")
			}
			installPath := tt.setup(t, filepath.Join(runtimesDir, "mock"))
			st := &resource.RuntimeState{
				Type:        tt.typ,
				Version:     "1.0.0",
				SpecVersion: "1.0.0",
				InstallPath: installPath,
				BinDir:      filepath.Join(runtimesDir, "bin"),
			}

			got := seam.ToolInstallPath("mock", st)
			if tt.kept {
				assert.Equal(t, installPath, got)
				assert.Empty(t, logs.String(), "no warning")
				return
			}
			assert.Empty(t, got, "PATH must fall back to the no-InstallPath order")
			assert.Contains(t, logs.String(), installPath, "the dropped InstallPath is warned about")
		})
	}

	t.Run("delegation: an empty InstallPath stays empty without a warning", func(t *testing.T) {
		logs := captureWarnings(t)
		installer, runtimesDir := newTestInstaller(t, &mockCommandRunner{})
		seam, ok := any(installer).(toolInstallPather)
		if !ok {
			t.Fatal("(*Installer).ToolInstallPath(name string, st *resource.RuntimeState) string is not implemented (F7 seam)")
		}
		st := &resource.RuntimeState{
			Type: resource.InstallTypeDelegation, Version: "1.0.0", BinDir: filepath.Join(runtimesDir, "bin"),
		}
		assert.Empty(t, seam.ToolInstallPath("mock", st))
		assert.Empty(t, logs.String())
	})
}

// captureLogs swaps the default slog logger for one writing records of level
// and above to a buffer. Callers must not be parallel: the default logger is
// global.
func captureLogs(t *testing.T, level slog.Level) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// countLines returns the number of lines in s that contain every one of subs.
func countLines(s string, subs ...string) int {
	n := 0
	for line := range strings.Lines(s) {
		all := true
		for _, sub := range subs {
			if !strings.Contains(line, sub) {
				all = false
				break
			}
		}
		if all {
			n++
		}
	}
	return n
}

// TestDelegationLayout_ToolInstallPathWarnsOnce (H5) is not parallel: it
// swaps the global logger. A dropped InstallPath is warned about once per
// (runtime name, InstallPath) per process; repeats go to Debug.
func TestDelegationLayout_ToolInstallPathWarnsOnce(t *testing.T) {
	logs := captureLogs(t, slog.LevelDebug)
	installer, runtimesDir := newTestInstaller(t, &mockCommandRunner{})
	seam, ok := any(installer).(toolInstallPather)
	if !ok {
		t.Fatal("(*Installer).ToolInstallPath(name string, st *resource.RuntimeState) string is not implemented (F7 seam)")
	}
	root := filepath.Join(runtimesDir, "mock")
	// dropped returns the state of a delegation runtime whose InstallPath
	// root/<version> has a bin/ leading outside the root.
	dropped := func(version string) *resource.RuntimeState {
		d := filepath.Join(root, version)
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "outside")
		require.NoError(t, os.MkdirAll(d, 0755))
		require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(d, "bin")))
		return &resource.RuntimeState{
			Type: resource.InstallTypeDelegation, Version: version, SpecVersion: version,
			InstallPath: d, BinDir: filepath.Join(runtimesDir, "bin"),
		}
	}
	st1 := dropped("1.0.0")

	for range 3 {
		assert.Empty(t, seam.ToolInstallPath("mock", st1))
	}
	assert.Equal(t, 1, countLines(logs.String(), "level=WARN", st1.InstallPath),
		"warned once for the same runtime and InstallPath")
	assert.GreaterOrEqual(t, countLines(logs.String(), "level=DEBUG", st1.InstallPath), 1,
		"repeats are logged at Debug")

	st2 := dropped("2.0.0")
	assert.Empty(t, seam.ToolInstallPath("mock", st2))
	assert.Equal(t, 1, countLines(logs.String(), "level=WARN", st2.InstallPath),
		"another InstallPath of the same runtime is warned about")

	assert.Empty(t, seam.ToolInstallPath("other", st1))
	assert.Equal(t, 1, countLines(logs.String(), "level=WARN", "name=other", st1.InstallPath),
		"the same InstallPath recorded for another runtime is warned about")
}

// TestDelegationLayout_RootSpellingStableAcrossApplies (H3, A2) is not
// parallel: it swaps the global logger. With a ".." element in runtimesDir,
// root is resolveDir(runtimesDir) + "/" + name: the last element is not
// followed, so a bootstrap that makes runtimesDir/<name> a symlink to its own
// store does not change the root spelling on the next apply. The InstallPath
// recorded by the first apply stays the one recorded by the second, and tool
// installs keep getting it without a warning.
func TestDelegationLayout_RootSpellingStableAcrossApplies(t *testing.T) {
	logs := captureWarnings(t)
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "runtimes"), 0755))
	realBase, err := filepath.EvalSymlinks(base)
	require.NoError(t, err)
	store := filepath.Join(base, "store")
	runtimesDir := base + "/a/../runtimes"
	binDir := filepath.Join(base, "bin")
	wantRoot := filepath.Join(realBase, "runtimes", "mock")

	runner := &mockCommandRunner{checkResult: true}
	runner.onExecute = func([]string, command.Vars) {
		// The tool keeps its files in its own store and links
		// runtimesDir/<name> to it on first install.
		writeLayoutBin(t, filepath.Join(store, "1.0.0"), "lua", "1.0.0")
		link := filepath.Join(base, "runtimes", "mock")
		if _, err := os.Lstat(link); os.IsNotExist(err) {
			require.NoError(t, os.Symlink(store, link))
		}
	}
	rt := newLayoutSpec(binDir, "1.0.0", []string{"lua"})

	first := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
	st1, err := first.Install(context.Background(), rt, "mock")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(wantRoot, "1.0.0"), st1.InstallPath)
	link1 := readLink(t, filepath.Join(binDir, "lua"))
	assert.Equal(t, filepath.Join(wantRoot, "1.0.0", "bin", "lua"), link1)

	// The next apply is a new process: a new Installer with the same config.
	second := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
	ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
	st2, err := second.Install(ctx, rt, "mock")
	require.NoError(t, err)
	assert.Equal(t, st1.InstallPath, st2.InstallPath, "the root spelling does not change")
	assert.Equal(t, link1, readLink(t, filepath.Join(binDir, "lua")), "the link is not rewritten")
	assert.Equal(t, filepath.Join(wantRoot, "1.0.0"), command.InstallDirOf(runner.executeWithEnvCalls[1].vars),
		"bootstrap gets the same {{.InstallDir}} on the next apply")

	third := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
	assert.Equal(t, st1.InstallPath, third.ToolInstallPath("mock", st1), "tool installs keep the recorded InstallPath")
	assert.Empty(t, logs.String(), "no warning")
}
