package runtime

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/installer/command"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/executor"
	"github.com/terassyi/tomei/internal/resource"
)

// Tests for the delegation runtimesDir layout contract (#319):
//   - {{.InstallDir}} = runtimesDir/<name>/<declared version>;
//   - the symlink source is the first of {primary, pre-bootstrap resolved
//     version dir} in which every binary that needs a link is found;
//   - only symlinks into runtimesDir/<name>/ are tomei-managed: they are
//     linked/relinked one by one and removed with the runtime, everything else
//     in binDir is left alone;
//   - the post-bootstrap resolveVersion runs after linking.

// writeLayoutBin writes dir/bin/<binary> with content as an executable file.
func writeLayoutBin(t *testing.T, dir, binary, content string) string {
	t.Helper()
	require.True(t, filepath.IsAbs(dir), "dir must be absolute, got %q", dir)
	p := filepath.Join(dir, "bin", binary)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0755))
	return p
}

// readLink returns the target of linkPath, failing when it is not a symlink.
func readLink(t *testing.T, linkPath string) string {
	t.Helper()
	info, err := os.Lstat(linkPath)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink, "%s must be a symlink", linkPath)
	target, err := os.Readlink(linkPath)
	require.NoError(t, err)
	return target
}

// newLayoutSpec is a delegation spec with binDir set and no remove command.
func newLayoutSpec(binDir, version string, binaries []string, opts ...func(*resource.RuntimeSpec)) *resource.Runtime {
	return newDelegationSpec(binDir, append([]func(*resource.RuntimeSpec){func(s *resource.RuntimeSpec) {
		s.Version = version
		s.ToolBinPath = ""
		s.BinDir = binDir
		s.Binaries = binaries
		s.Bootstrap.Install = []string{"install-cmd {{.InstallDir}}"}
		s.Bootstrap.Remove = nil
	}}, opts...)...)
}

func TestDelegationLayout_InstallDirVar(t *testing.T) {
	t.Parallel()

	t.Run("bootstrap, check and resolveVersion receive the declared-version dir", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.2.3"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		want := filepath.Join(runtimesDir, "mock", "stable")

		rt := newLayoutSpec(binDir, "stable", nil, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Env = map[string]string{"MOCK_HOME": "{{.InstallDir}}", "MOCK_V": "{{.Version}}"}
		})

		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)

		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, want, command.InstallDirOf(runner.executeWithEnvCalls[0].vars))
		assert.Equal(t, "stable", runner.executeWithEnvCalls[0].vars.Version)
		assert.Equal(t, want, runner.executeWithEnvCalls[0].env["MOCK_HOME"], "bootstrap env expands {{.InstallDir}}")
		require.Len(t, runner.checkCalls, 1)
		assert.Equal(t, want, command.InstallDirOf(runner.checkCalls[0].vars))
		require.NotEmpty(t, runner.captureCalls)
		for _, c := range runner.captureCalls {
			assert.Equal(t, want, command.InstallDirOf(c.vars), "resolveVersion receives {{.InstallDir}}")
		}
		assert.Equal(t, want, state.Env["MOCK_HOME"], "state env expands {{.InstallDir}}")
		assert.Equal(t, "1.2.3", state.Env["MOCK_V"], "env {{.Version}} keeps the pre-bootstrap resolved version")
	})

	t.Run("download state env expands {{.InstallDir}} to the install path", func(t *testing.T) {
		t.Parallel()
		installer := NewInstaller(download.NewDownloader(), t.TempDir())
		spec := &resource.RuntimeSpec{
			Type:    resource.InstallTypeDownload,
			Version: "1.25.1",
			Env:     map[string]string{"GOROOT": "{{.InstallDir}}", "GOV": "{{.Version}}"},
		}
		st := installer.buildStateResolved(spec, "/rt/go/1.25.1", "", "1.25.1", resource.VersionExact)
		assert.Equal(t, "/rt/go/1.25.1", st.Env["GOROOT"])
		assert.Equal(t, "1.25.1", st.Env["GOV"])
	})
}

func TestDelegationLayout_Linking(t *testing.T) {
	t.Parallel()

	t.Run("links a runtime laid out in {{.InstallDir}}", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		runner.onExecute = func(_ []string, vars command.Vars) {
			writeLayoutBin(t, command.InstallDirOf(vars), "lua", "1.0.0")
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		primary := filepath.Join(runtimesDir, "mock", "1.0.0")

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(primary, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, primary, state.InstallPath)
	})

	t.Run("relinks a stale managed link on an exact version upgrade", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		newDir := filepath.Join(runtimesDir, "mock", "2.0.0")
		newBin := writeLayoutBin(t, newDir, "lua", "2.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, newBin, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, newDir, state.InstallPath)
	})

	t.Run("relinks a relative managed link", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		newBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink("../mock/1.0.0/bin/lua", filepath.Join(binDir, "lua")))

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, newBin, readLink(t, filepath.Join(binDir, "lua")))
	})

	t.Run("relinks a dangling managed link", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		newBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(runtimesDir, "mock", "1.0.0", "bin", "lua"), filepath.Join(binDir, "lua")))

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, newBin, readLink(t, filepath.Join(binDir, "lua")))
	})

	t.Run("records installPath when the managed link is already current", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		primary := filepath.Join(runtimesDir, "mock", "1.0.0")
		bin := writeLayoutBin(t, primary, "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(bin, filepath.Join(binDir, "lua")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, bin, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, primary, state.InstallPath)
	})

	t.Run("mixed list: only the managed link changes on upgrade", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		newDir := filepath.Join(runtimesDir, "mock", "2.0.0")
		newBin := writeLayoutBin(t, newDir, "lua", "2.0.0")

		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "own-file"), []byte("owned"), 0755))
		external := filepath.Join(t.TempDir(), "own-ext")
		require.NoError(t, os.WriteFile(external, []byte("ext"), 0755))
		require.NoError(t, os.Symlink(external, filepath.Join(binDir, "own-ext")))

		rt := newLayoutSpec(binDir, "2.0.0", []string{"lua", "own-file", "own-ext"})
		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, newBin, readLink(t, filepath.Join(binDir, "lua")))
		info, err := os.Lstat(filepath.Join(binDir, "own-file"))
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular(), "own-file must stay a regular file")
		content, err := os.ReadFile(filepath.Join(binDir, "own-file"))
		require.NoError(t, err)
		assert.Equal(t, "owned", string(content))
		assert.Equal(t, external, readLink(t, filepath.Join(binDir, "own-ext")))
		assert.Equal(t, newDir, state.InstallPath)
	})

	t.Run("mixed list: first install links only the missing binary", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		primary := filepath.Join(runtimesDir, "mock", "1.0.0")
		bin := writeLayoutBin(t, primary, "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "own-file"), []byte("owned"), 0755))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua", "own-file"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, bin, readLink(t, filepath.Join(binDir, "lua")))
		info, err := os.Lstat(filepath.Join(binDir, "own-file"))
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular(), "own-file must stay a regular file")
		assert.Equal(t, primary, state.InstallPath)
	})

	t.Run("links into another runtime or a sibling prefix are not managed", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		other := writeLayoutBin(t, filepath.Join(runtimesDir, "other", "1.0.0"), "lua", "x")
		sibling := writeLayoutBin(t, filepath.Join(runtimesDir, "mock-extra", "1.0.0"), "luac", "x")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "luac", "2.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(other, filepath.Join(binDir, "lua")))
		require.NoError(t, os.Symlink(sibling, filepath.Join(binDir, "luac")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua", "luac"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, other, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, sibling, readLink(t, filepath.Join(binDir, "luac")))
		assert.Empty(t, state.InstallPath, "no link was needed")
	})

	t.Run("a valid managed link is kept when no dir has the binary (in-place update)", func(t *testing.T) {
		t.Parallel()
		// bootstrap.update rewrote runtimes/mock/1.0.0 in place while the spec
		// moved to 2.0.0: neither mock/2.0.0 nor the fallback exists.
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		oldDir := filepath.Join(runtimesDir, "mock", "1.0.0")
		oldBin := writeLayoutBin(t, oldDir, "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, oldBin, readLink(t, filepath.Join(binDir, "lua")), "the valid managed link is kept")
		assert.Empty(t, state.InstallPath, "the link points into no candidate version dir, so the full version dir is unknown")
		_ = oldDir
	})

	t.Run("a tool-made managed link outside bin/ is kept", func(t *testing.T) {
		t.Parallel()
		// The delegated tool links binDir/lua -> runtimes/mock/1.0.0/libexec/lua
		// itself; findBinary only looks at bin/<binary> and <binary>.
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		tree := filepath.Join(runtimesDir, "mock", "1.0.0")
		libexec := filepath.Join(tree, "libexec", "lua")
		require.NoError(t, os.MkdirAll(filepath.Dir(libexec), 0755))
		require.NoError(t, os.WriteFile(libexec, []byte("1.0.0"), 0755))
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(libexec, filepath.Join(binDir, "lua")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, libexec, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, tree, state.InstallPath)
	})

	t.Run("a dangling managed link with no source is an error", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		gone := filepath.Join(runtimesDir, "mock", "1.0.0", "bin", "lua")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(gone, filepath.Join(binDir, "lua")))

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
		assert.Equal(t, gone, readLink(t, filepath.Join(binDir, "lua")), "the link is left as is on error")
	})

	t.Run("a valid managed link plus a missing binary with no source is an error", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua", "luac"}), "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("an unmanaged dangling symlink is left alone", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		gone := filepath.Join(t.TempDir(), "gone", "lua")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(gone, filepath.Join(binDir, "lua")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, gone, readLink(t, filepath.Join(binDir, "lua")))
		assert.Empty(t, state.InstallPath)
	})

	t.Run("an Lstat error other than not-exist is returned", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		// binDir is a regular file: Lstat(binDir/lua) fails with ENOTDIR.
		binDir := filepath.Join(runtimesDir, "bin")
		require.NoError(t, os.WriteFile(binDir, []byte("not a dir"), 0644))
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), filepath.Join(binDir, "lua"))
	})

	t.Run("switches between an alias and an exact version", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		aliasDir := filepath.Join(runtimesDir, "mock", "stable")
		exactDir := filepath.Join(runtimesDir, "mock", "2.0.0")
		writeLayoutBin(t, aliasDir, "lua", "stable")
		writeLayoutBin(t, exactDir, "lua", "2.0.0")

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "stable", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(aliasDir, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, aliasDir, state.InstallPath)

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err = installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(exactDir, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, exactDir, state.InstallPath)

		state, err = installer.Install(ctx, newLayoutSpec(binDir, "stable", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(aliasDir, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, aliasDir, state.InstallPath)
	})

	t.Run("a failed bootstrap or check leaves the links as they are", func(t *testing.T) {
		t.Parallel()
		for _, failure := range []string{"bootstrap", "check"} {
			runner := &mockCommandRunner{checkResult: failure != "check"}
			if failure == "bootstrap" {
				runner.executeErr = errors.New("boom")
			}
			installer, runtimesDir := newTestInstaller(t, runner)
			binDir := filepath.Join(runtimesDir, "bin")
			oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
			writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")
			require.NoError(t, os.MkdirAll(binDir, 0755))
			require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))

			ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
			state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
			require.Error(t, err, failure)
			assert.Nil(t, state, failure)
			assert.Equal(t, oldBin, readLink(t, filepath.Join(binDir, "lua")), failure)
		}
	})

	t.Run("rust-like runtime with real files in binDir keeps installPath empty", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.83.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(t.TempDir(), "cargo-bin")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		for _, b := range []string{"rustc", "cargo"} {
			require.NoError(t, os.WriteFile(filepath.Join(binDir, b), []byte("real"), 0755))
		}

		rt := newLayoutSpec(binDir, "stable", []string{"rustc", "cargo"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"rustc --version"}
		})
		state, err := installer.Install(context.Background(), rt, "rust")
		require.NoError(t, err)
		assert.Empty(t, state.InstallPath)
		assert.Equal(t, "1.83.0", state.Version)
		_, err = os.Stat(filepath.Join(runtimesDir, "rust"))
		assert.True(t, os.IsNotExist(err), "tomei must not create runtimesDir/<name> itself")
	})
}

func TestDelegationLayout_SourceSelection(t *testing.T) {
	t.Parallel()

	// spec "stable" resolved to "1.0.0" before bootstrap: primary is
	// mock/stable, the fallback is mock/1.0.0.
	newAlias := func(binDir string, binaries []string) *resource.Runtime {
		return newLayoutSpec(binDir, "stable", binaries, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
	}

	t.Run("falls back to the pre-bootstrap version dir when the primary is missing", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		fallback := filepath.Join(runtimesDir, "mock", "1.0.0")
		bin := writeLayoutBin(t, fallback, "lua", "1.0.0")

		state, err := installer.Install(context.Background(), newAlias(binDir, []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, bin, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, fallback, state.InstallPath)
		_, err = os.Stat(filepath.Join(runtimesDir, "mock", "stable"))
		assert.True(t, os.IsNotExist(err), "tomei must not pre-create the primary dir")
	})

	t.Run("prefers the primary when both dirs have the binaries", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		primary := filepath.Join(runtimesDir, "mock", "stable")
		bin := writeLayoutBin(t, primary, "lua", "stable")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")

		state, err := installer.Install(context.Background(), newAlias(binDir, []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, bin, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, primary, state.InstallPath)
	})

	t.Run("falls back when the primary lacks one of the binaries", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "stable"), "lua", "stable")
		fallback := filepath.Join(runtimesDir, "mock", "1.0.0")
		writeLayoutBin(t, fallback, "lua", "1.0.0")
		writeLayoutBin(t, fallback, "luac", "1.0.0")

		state, err := installer.Install(context.Background(), newAlias(binDir, []string{"lua", "luac"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(fallback, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, filepath.Join(fallback, "bin", "luac"), readLink(t, filepath.Join(binDir, "luac")))
		assert.Equal(t, fallback, state.InstallPath)
	})

	t.Run("fails when neither dir has the binaries", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		_, err := installer.Install(context.Background(), newAlias(binDir, []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
}

// TestDelegationLayout_ResolverThroughBinDir models a resolveVersion that runs
// binDir/<binary>: it only answers once tomei's link is in place, and reports
// the version of the tree the link points into.
func TestDelegationLayout_ResolverThroughBinDir(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, upstream *string) (*Installer, string, string) {
		t.Helper()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		runner.onExecute = func(_ []string, vars command.Vars) {
			// Bootstrap rewrites the tree in place with the upstream release.
			require.True(t, filepath.IsAbs(command.InstallDirOf(vars)), "InstallDir must be absolute, got %q", command.InstallDirOf(vars))
			require.NoError(t, os.RemoveAll(command.InstallDirOf(vars)))
			writeLayoutBin(t, command.InstallDirOf(vars), "lua", *upstream)
		}
		runner.captureFn = func(_ []string, _ command.Vars) (string, error) {
			content, err := os.ReadFile(filepath.Join(binDir, "lua"))
			if err != nil {
				return "", errors.New("lua: not found")
			}
			return strings.TrimSpace(string(content)), nil
		}
		return installer, runtimesDir, binDir
	}
	spec := func(binDir string) *resource.Runtime {
		return newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.Update = []string{"update-cmd {{.InstallDir}}"}
			s.Bootstrap.ResolveVersion = []string{binDir + "/lua"}
		})
	}

	t.Run("first install resolves the concrete version through the new link", func(t *testing.T) {
		t.Parallel()
		upstream := "1.0.0"
		installer, runtimesDir, binDir := setup(t, &upstream)

		state, err := installer.Install(context.Background(), spec(binDir), "mock")
		require.NoError(t, err)
		primary := filepath.Join(runtimesDir, "mock", "stable")
		assert.Equal(t, filepath.Join(primary, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, "1.0.0", state.Version, "resolveVersion must run after the link is created")
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, primary, state.InstallPath)
	})

	t.Run("an in-place alias update records the new version and keeps the link", func(t *testing.T) {
		t.Parallel()
		upstream := "1.0.0"
		installer, runtimesDir, binDir := setup(t, &upstream)
		_, err := installer.Install(context.Background(), spec(binDir), "mock")
		require.NoError(t, err)

		upstream = "2.0.0"
		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, spec(binDir), "mock")
		require.NoError(t, err)
		primary := filepath.Join(runtimesDir, "mock", "stable")
		assert.Equal(t, filepath.Join(primary, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, "2.0.0", state.Version)
		assert.Equal(t, primary, state.InstallPath)
	})
}

func TestDelegationLayout_RemoveVars(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		specVersion string
		version     string
		installPath string
		wantVersion string
		wantDir     func(runtimesDir string) string
	}{
		{
			name:        "state installPath is passed as InstallDir",
			specVersion: "stable", version: "1.2.3", installPath: "mock/1.2.3",
			wantVersion: "stable",
			wantDir:     func(d string) string { return filepath.Join(d, "mock", "1.2.3") },
		},
		{
			name:        "empty installPath falls back to runtimesDir/<name>/<declared version>",
			specVersion: "stable", version: "1.2.3",
			wantVersion: "stable",
			wantDir:     func(d string) string { return filepath.Join(d, "mock", "stable") },
		},
		{
			name:    "state without specVersion uses version",
			version: "1.0.0",
			// pre-#291 state: no specVersion recorded
			wantVersion: "1.0.0",
			wantDir:     func(d string) string { return filepath.Join(d, "mock", "1.0.0") },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{}
			installer, runtimesDir := newTestInstaller(t, runner)

			// installPath is relative to runtimesDir in the table.
			installPath := ""
			if tt.installPath != "" {
				installPath = filepath.Join(runtimesDir, tt.installPath)
			}
			st := &resource.RuntimeState{
				Type:          resource.InstallTypeDelegation,
				InstallPath:   installPath,
				Version:       tt.version,
				SpecVersion:   tt.specVersion,
				RemoveCommand: []string{"remove-cmd {{.Version}} {{.InstallDir}}"},
			}
			require.NoError(t, installer.Remove(context.Background(), st, "mock"))
			require.Len(t, runner.executeWithEnvCalls, 1)
			vars := runner.executeWithEnvCalls[0].vars
			assert.Equal(t, tt.wantVersion, vars.Version)
			assert.Equal(t, tt.wantDir(runtimesDir), command.InstallDirOf(vars))
		})
	}
}

func TestDelegationLayout_RemoveManagedLinksOnly(t *testing.T) {
	t.Parallel()

	runner := &mockCommandRunner{}
	installer, runtimesDir := newTestInstaller(t, runner)
	binDir := filepath.Join(runtimesDir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0755))

	managed := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
	require.NoError(t, os.Symlink(managed, filepath.Join(binDir, "lua")))
	require.NoError(t, os.Symlink("../mock/1.0.0/bin/lua", filepath.Join(binDir, "lua-rel")))
	require.NoError(t, os.Symlink(filepath.Join(runtimesDir, "mock", "0.9.0", "bin", "luac"), filepath.Join(binDir, "luac")))
	external := filepath.Join(t.TempDir(), "ext")
	require.NoError(t, os.WriteFile(external, []byte("ext"), 0755))
	require.NoError(t, os.Symlink(external, filepath.Join(binDir, "own-ext")))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "own-file"), []byte("owned"), 0755))

	// A state written before #319: no specVersion, no installPath.
	st := &resource.RuntimeState{
		Type:          resource.InstallTypeDelegation,
		Version:       "1.0.0",
		Binaries:      []string{"lua", "lua-rel", "luac", "own-ext", "own-file"},
		BinDir:        binDir,
		RemoveCommand: []string{"remove-cmd"},
	}
	require.NoError(t, installer.Remove(context.Background(), st, "mock"))

	for _, b := range []string{"lua", "lua-rel", "luac"} {
		_, err := os.Lstat(filepath.Join(binDir, b))
		assert.True(t, os.IsNotExist(err), "managed link %s must be removed", b)
	}
	assert.Equal(t, external, readLink(t, filepath.Join(binDir, "own-ext")), "a symlink outside runtimesDir/<name> is not tomei's")
	assert.FileExists(t, filepath.Join(binDir, "own-file"))
}

// TestDownloadSymlinks_Unchanged pins the download pattern: every binary is
// (re)linked unconditionally, replacing whatever is in binDir.
func TestDownloadSymlinks_Unchanged(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	installPath := filepath.Join(tmpDir, "runtimes", "go", "1.25.1")
	binDir := filepath.Join(tmpDir, "bin")
	goBin := writeLayoutBin(t, installPath, "go", "go")
	gofmtBin := writeLayoutBin(t, installPath, "gofmt", "gofmt")
	require.NoError(t, os.MkdirAll(binDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "go"), []byte("other"), 0755))
	external := filepath.Join(tmpDir, "ext-gofmt")
	require.NoError(t, os.WriteFile(external, []byte("ext"), 0755))
	require.NoError(t, os.Symlink(external, filepath.Join(binDir, "gofmt")))

	installer := NewInstaller(download.NewDownloader(), filepath.Join(tmpDir, "runtimes"))
	got, err := installer.ensureSymlinks(installPath, &resource.RuntimeSpec{
		Type:     resource.InstallTypeDownload,
		Binaries: []string{"go", "gofmt"},
		BinDir:   binDir,
	})
	require.NoError(t, err)
	assert.Equal(t, binDir, got)
	assert.Equal(t, goBin, readLink(t, filepath.Join(binDir, "go")))
	assert.Equal(t, gofmtBin, readLink(t, filepath.Join(binDir, "gofmt")))

	// A missing binary in the install tree is still an error.
	err = installer.createSymlinks(installPath, []string{"missing"}, binDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestDelegationLayout_VersionOutsideRoot(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"..", ".", "../other", "a/../../other", "/abs"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{checkResult: true}
			installer, runtimesDir := newTestInstaller(t, runner)
			binDir := filepath.Join(runtimesDir, "bin")

			_, err := installer.Install(context.Background(), newLayoutSpec(binDir, version, []string{"lua"}), "mock")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "outside")
			assert.Empty(t, runner.executeWithEnvCalls, "bootstrap must not run")
		})
	}
}

func TestDelegationLayout_RemoveInstallDirValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		specVersion string
		installPath func(runtimesDir string) string
		wantDir     func(runtimesDir string) string
		wantErr     bool
	}{
		{
			name:        "installPath outside runtimesDir/<name> falls back to the declared-version dir",
			specVersion: "1.0.0",
			installPath: func(string) string { return "/elsewhere/mock/1.0.0" },
			wantDir:     func(d string) string { return filepath.Join(d, "mock", "1.0.0") },
		},
		{
			name:        "installPath escaping with .. falls back to the declared-version dir",
			specVersion: "1.0.0",
			installPath: func(d string) string { return filepath.Join(d, "mock") + "/../other/1.0.0" },
			wantDir:     func(d string) string { return filepath.Join(d, "mock", "1.0.0") },
		},
		{
			name:        "installPath of a sibling-prefixed runtime falls back",
			specVersion: "1.0.0",
			installPath: func(d string) string { return filepath.Join(d, "mock-extra", "1.0.0") },
			wantDir:     func(d string) string { return filepath.Join(d, "mock", "1.0.0") },
		},
		{
			name:        "a valid installPath does not excuse an invalid version",
			specVersion: "..",
			installPath: func(d string) string { return filepath.Join(d, "mock", "stable") },
			wantErr:     true,
		},
		{
			name:        "invalid installPath and invalid version is an error",
			specVersion: "../other",
			installPath: func(string) string { return "/elsewhere" },
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{}
			installer, runtimesDir := newTestInstaller(t, runner)
			st := &resource.RuntimeState{
				Type:          resource.InstallTypeDelegation,
				Version:       "1.0.0",
				SpecVersion:   tt.specVersion,
				InstallPath:   tt.installPath(runtimesDir),
				RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
			}
			err := installer.Remove(context.Background(), st, "mock")
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "outside")
				assert.Empty(t, runner.executeWithEnvCalls, "remove command must not run")
				return
			}
			require.NoError(t, err)
			require.Len(t, runner.executeWithEnvCalls, 1)
			assert.Equal(t, tt.wantDir(runtimesDir), command.InstallDirOf(runner.executeWithEnvCalls[0].vars))
		})
	}
}

func TestDelegationLayout_RemoveKeepsOtherRuntimesLinks(t *testing.T) {
	t.Parallel()
	runner := &mockCommandRunner{}
	installer, runtimesDir := newTestInstaller(t, runner)
	binDir := filepath.Join(runtimesDir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0755))
	other := writeLayoutBin(t, filepath.Join(runtimesDir, "other", "1.0.0"), "lua", "x")
	sibling := writeLayoutBin(t, filepath.Join(runtimesDir, "mock-extra", "1.0.0"), "luac", "x")
	require.NoError(t, os.Symlink(other, filepath.Join(binDir, "lua")))
	require.NoError(t, os.Symlink(sibling, filepath.Join(binDir, "luac")))

	st := &resource.RuntimeState{
		Type:          resource.InstallTypeDelegation,
		Version:       "1.0.0",
		Binaries:      []string{"lua", "luac"},
		BinDir:        binDir,
		RemoveCommand: []string{"remove-cmd"},
	}
	require.NoError(t, installer.Remove(context.Background(), st, "mock"))
	assert.Equal(t, other, readLink(t, filepath.Join(binDir, "lua")))
	assert.Equal(t, sibling, readLink(t, filepath.Join(binDir, "luac")))
}

// syncBuffer is a bytes.Buffer safe for a slog handler.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureWarnings swaps the default slog logger for one writing WARN records
// to a buffer. Callers must not be parallel: the default logger is global.
func captureWarnings(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// TestDelegationLayout_Warnings is not parallel: it swaps the global logger.
// Parallel tests of this package only start after it has finished.
func TestDelegationLayout_Warnings(t *testing.T) {
	t.Run("keeping a valid managed link without a source warns", func(t *testing.T) {
		logs := captureWarnings(t)
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Contains(t, logs.String(), "keeping")
	})

	t.Run("an unmanaged dangling symlink warns", func(t *testing.T) {
		logs := captureWarnings(t)
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(binDir, "lua")))

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Contains(t, logs.String(), "dangling")
	})

	t.Run("linking from the fallback while the version changed across bootstrap warns", func(t *testing.T) {
		logs := captureWarnings(t)
		runner := &mockCommandRunner{
			checkResult: true,
			captureSeq:  []captureResponse{{out: "1.0.0"}, {out: "2.0.0"}},
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)
		assert.Equal(t, "2.0.0", state.Version)
		assert.Contains(t, logs.String(), "differs")
	})

	t.Run("no fallback warning when the version did not change", func(t *testing.T) {
		logs := captureWarnings(t)
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		_, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)
		assert.NotContains(t, logs.String(), "differs")
	})
}

// Tests for the PR #320 review (Copilot).

func TestDelegationLayout_KeptLinkInstallPath(t *testing.T) {
	t.Parallel()

	t.Run("a nested version records no installPath when the version dir is unknown", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		beta := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "channels", "beta"), "lua", "beta")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(beta, filepath.Join(binDir, "lua")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "channels/stable", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, beta, readLink(t, filepath.Join(binDir, "lua")), "the valid managed link is kept")
		assert.Empty(t, state.InstallPath, "must not record the shared parent runtimes/mock/channels")
	})

	t.Run("a kept link under the fallback dir records the fallback dir", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		fallback := filepath.Join(runtimesDir, "mock", "1.0.0")
		libexec := filepath.Join(fallback, "libexec", "lua")
		require.NoError(t, os.MkdirAll(filepath.Dir(libexec), 0755))
		require.NoError(t, os.WriteFile(libexec, []byte("1.0.0"), 0755))
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(libexec, filepath.Join(binDir, "lua")))

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)
		assert.Equal(t, fallback, state.InstallPath)
	})
}

func TestDelegationLayout_RemoveValidatesBeforeUnlinking(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, removeCmd []string) (*mockCommandRunner, *Installer, string, *resource.RuntimeState) {
		t.Helper()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		bin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(bin, filepath.Join(binDir, "lua")))
		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			SpecVersion:   "../other",
			Binaries:      []string{"lua"},
			BinDir:        binDir,
			RemoveCommand: removeCmd,
		}
		return runner, installer, binDir, st
	}

	t.Run("invalid arguments leave the links in place", func(t *testing.T) {
		t.Parallel()
		runner, installer, binDir, st := setup(t, []string{"remove-cmd {{.InstallDir}}"})
		require.Error(t, installer.Remove(context.Background(), st, "mock"))
		assert.Empty(t, runner.executeWithEnvCalls)
		_, err := os.Lstat(filepath.Join(binDir, "lua"))
		require.NoError(t, err, "the managed link must stay when removal fails")
	})

	t.Run("without a remove command the links are still cleaned up", func(t *testing.T) {
		t.Parallel()
		_, installer, binDir, st := setup(t, nil)
		require.NoError(t, installer.Remove(context.Background(), st, "mock"))
		_, err := os.Lstat(filepath.Join(binDir, "lua"))
		assert.True(t, os.IsNotExist(err))
	})
}

func TestDelegationLayout_SharedBinDir(t *testing.T) {
	t.Parallel()

	t.Run("two runtimes linking into the same binDir concurrently", func(t *testing.T) {
		t.Parallel()
		runner := &concurrentRunner{}
		runtimesDir := t.TempDir()
		installer := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		names := map[string][]string{}
		for _, rt := range []string{"rta", "rtb"} {
			for n := range 20 {
				b := rt + "-" + strconv.Itoa(n)
				names[rt] = append(names[rt], b)
				writeLayoutBin(t, filepath.Join(runtimesDir, rt, "1.0.0"), b, rt)
			}
		}

		var wg sync.WaitGroup
		errs := make([]error, 2)
		for idx, rt := range []string{"rta", "rtb"} {
			wg.Go(func() {
				_, errs[idx] = installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", names[rt]), rt)
			})
		}
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		for rt, bins := range names {
			for _, b := range bins {
				assert.Equal(t, filepath.Join(runtimesDir, rt, "1.0.0", "bin", b), readLink(t, filepath.Join(binDir, b)))
			}
		}
	})

	t.Run("a binDir entry that appears before a missing link is created is not overwritten", func(t *testing.T) {
		t.Parallel()
		installer, runtimesDir := newTestInstaller(t, &mockCommandRunner{})
		binDir := filepath.Join(runtimesDir, "bin")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		bin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		layout, err := installer.newDelegationLayout("mock", "1.0.0")
		require.NoError(t, err)

		// lua was missing when the plan was made; another runtime's bootstrap
		// wrote it in the meantime.
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "lua"), []byte("owned"), 0755))
		require.NoError(t, layout.applyLinks(binDir, []string{"lua"}, map[string]string{"lua": bin}))

		info, err := os.Lstat(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular(), "the entry another owner created must be kept")
	})

	t.Run("a managed link taken over by another owner before relinking is not replaced", func(t *testing.T) {
		t.Parallel()
		installer, runtimesDir := newTestInstaller(t, &mockCommandRunner{})
		binDir := filepath.Join(runtimesDir, "bin")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		bin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")
		layout, err := installer.newDelegationLayout("mock", "2.0.0")
		require.NoError(t, err)
		external := filepath.Join(t.TempDir(), "lua")
		require.NoError(t, os.WriteFile(external, []byte("ext"), 0755))
		require.NoError(t, os.Symlink(external, filepath.Join(binDir, "lua")))

		require.NoError(t, layout.applyLinks(binDir, []string{"lua"}, map[string]string{"lua": bin}))
		assert.Equal(t, external, readLink(t, filepath.Join(binDir, "lua")))
	})
}

// concurrentRunner is a CommandRunner safe for concurrent use that succeeds
// at everything.
type concurrentRunner struct{}

func (*concurrentRunner) ExecuteWithEnv(context.Context, []string, command.Vars, map[string]string) error {
	return nil
}

func (*concurrentRunner) ExecuteWithOutput(context.Context, []string, command.Vars, map[string]string, command.OutputCallback) error {
	return nil
}

func (*concurrentRunner) ExecuteCapture(context.Context, []string, command.Vars, map[string]string) (string, error) {
	return "", errors.New("no resolver")
}

func (*concurrentRunner) Check(context.Context, []string, command.Vars, map[string]string) bool {
	return true
}

func TestDelegationLayout_RealPaths(t *testing.T) {
	t.Parallel()

	t.Run("a relative link through a symlinked binDir is judged from the real directory", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		other := t.TempDir()
		// binDir is runtimesDir/bin spelled lexically, but really other/bin.
		require.NoError(t, os.MkdirAll(filepath.Join(other, "bin"), 0755))
		binDir := filepath.Join(runtimesDir, "bin")
		require.NoError(t, os.Symlink(filepath.Join(other, "bin"), binDir))
		// A tool-owned file the relative link really reaches: other/mock/1.0.0/bin/lua.
		writeLayoutBin(t, filepath.Join(other, "mock", "1.0.0"), "lua", "tool")
		require.NoError(t, os.Symlink("../mock/1.0.0/bin/lua", filepath.Join(binDir, "lua")))
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, "../mock/1.0.0/bin/lua", readLink(t, filepath.Join(binDir, "lua")), "a tool-owned link must not be replaced")
		assert.Empty(t, state.InstallPath)

		st := &resource.RuntimeState{
			Type: resource.InstallTypeDelegation, Version: "2.0.0", Binaries: []string{"lua"}, BinDir: binDir,
		}
		require.NoError(t, installer.Remove(context.Background(), st, "mock"))
		assert.Equal(t, "../mock/1.0.0/bin/lua", readLink(t, filepath.Join(binDir, "lua")), "a tool-owned link must not be removed")
	})

	t.Run("a link spelled with the real runtimesDir is managed", func(t *testing.T) {
		t.Parallel()
		realDir := t.TempDir()
		runtimesDir := filepath.Join(t.TempDir(), "rt-link")
		require.NoError(t, os.Symlink(realDir, runtimesDir))
		installer := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, &mockCommandRunner{checkResult: true})
		binDir := filepath.Join(t.TempDir(), "bin")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		old := writeLayoutBin(t, filepath.Join(realDir, "mock", "1.0.0"), "lua", "1.0.0")
		writeLayoutBin(t, filepath.Join(realDir, "mock", "2.0.0"), "lua", "2.0.0")
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "2.0.0", "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "2.0.0"), state.InstallPath)
	})

	t.Run("a version whose existing parent is a symlink out of the root is rejected", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock"), 0755))
		require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(runtimesDir, "mock", "channels")))

		_, err := installer.Install(context.Background(), newLayoutSpec(filepath.Join(runtimesDir, "bin"), "channels/stable", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "outside")
		assert.Empty(t, runner.executeWithEnvCalls, "bootstrap must not run")
	})

	t.Run("a saved installPath through a symlink out of the root is not used", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock"), 0755))
		require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(runtimesDir, "mock", "evil")))

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			InstallPath:   filepath.Join(runtimesDir, "mock", "evil", "x"),
			RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
		}
		require.NoError(t, installer.Remove(context.Background(), st, "mock"))
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "1.0.0"), command.InstallDirOf(runner.executeWithEnvCalls[0].vars))
	})

	t.Run("a candidate that resolves through the link being replaced is skipped", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		// The new tree's bin/lua points back at binDir/lua.
		newBin := filepath.Join(runtimesDir, "mock", "2.0.0", "bin", "lua")
		require.NoError(t, os.MkdirAll(filepath.Dir(newBin), 0755))
		require.NoError(t, os.Symlink(filepath.Join(binDir, "lua"), newBin))

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "relinking would create a cycle")
		_, err = os.Stat(filepath.Join(binDir, "lua"))
		require.NoError(t, err, "binDir/lua must still resolve")
	})

	t.Run("a cycling primary falls back to the next candidate", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		fallbackBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "0.9.0"), "lua", "0.9.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		primaryBin := filepath.Join(runtimesDir, "mock", "stable", "bin", "lua")
		require.NoError(t, os.MkdirAll(filepath.Dir(primaryBin), 0755))
		require.NoError(t, os.Symlink(filepath.Join(binDir, "lua"), primaryBin))

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)
		assert.Equal(t, fallbackBin, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "1.0.0"), state.InstallPath)
	})

	t.Run("a source that is the link itself through a symlinked binDir is a no-op", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		tree := filepath.Join(runtimesDir, "mock", "1.0.0")
		libexec := filepath.Join(tree, "libexec", "lua")
		require.NoError(t, os.MkdirAll(filepath.Dir(libexec), 0755))
		require.NoError(t, os.WriteFile(libexec, []byte("1.0.0"), 0755))
		require.NoError(t, os.MkdirAll(filepath.Join(tree, "bin"), 0755))
		require.NoError(t, os.Symlink(libexec, filepath.Join(tree, "bin", "lua")))
		// binDir is the tree's own bin/ through a symlink.
		binDir := filepath.Join(t.TempDir(), "bin")
		require.NoError(t, os.Symlink(filepath.Join(tree, "bin"), binDir))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, libexec, readLink(t, filepath.Join(tree, "bin", "lua")), "the tree's own link must be left alone")
		_, err = os.Stat(filepath.Join(binDir, "lua"))
		require.NoError(t, err, "binDir/lua must still resolve")
		assert.Equal(t, tree, state.InstallPath)
	})
}

func TestDelegationLayout_DotDotInVersion(t *testing.T) {
	t.Parallel()

	// "a/../b" stays inside runtimes/<name> once cleaned, but bootstrap and
	// remove get {{.Version}} as written, and ".." after a symlink may lead
	// elsewhere.
	t.Run("install", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		_, err := installer.Install(context.Background(), newLayoutSpec(filepath.Join(runtimesDir, "bin"), "a/../b", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "..")
		assert.Empty(t, runner.executeWithEnvCalls, "bootstrap must not run")
	})

	t.Run("remove", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			SpecVersion:   "a/../b",
			InstallPath:   filepath.Join(runtimesDir, "mock", "b"),
			RemoveCommand: []string{"remove-cmd {{.Version}}"},
		}
		err := installer.Remove(context.Background(), st, "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "..")
		assert.Empty(t, runner.executeWithEnvCalls, "remove command must not run")
	})
}
