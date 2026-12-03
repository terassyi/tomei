package runtime

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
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

// Tests for the PR #320 review round 4 (#319 design r4).
//
// I-1: every directory the layout hands out (commands' {{.InstallDir}}, link
// sources, state installPath, the remove target) is absolute, has no ".."
// element as written, and is strictly under the real root with its existing
// components resolved strictly: an absent component is accepted, and a
// dangling symlink component is followed to its target, accepted when it
// leads under the root and rejected when it leads outside (G1 A1). It is
// checked again after bootstrap, against the root re-derived then (G2 B3).

// TestDelegationLayout_CheckedDir_RelativeRuntimesDir is not parallel: it
// changes the working directory (t.Chdir).
func TestDelegationLayout_CheckedDir_RelativeRuntimesDir(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	cwd, err := os.Getwd()
	require.NoError(t, err)

	runner := &mockCommandRunner{checkResult: true}
	installer := NewInstallerWithRunner(download.NewDownloader(), "rt", runner)
	binDir := filepath.Join(t.TempDir(), "bin")
	primary := filepath.Join(cwd, "rt", "mock", "1.0.0")
	writeLayoutBin(t, primary, "lua", "1.0.0")

	state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
	require.NoError(t, err)

	require.Len(t, runner.executeWithEnvCalls, 1)
	assert.Equal(t, primary, command.InstallDirOf(runner.executeWithEnvCalls[0].vars), "{{.InstallDir}} must be absolute")
	target := readLink(t, filepath.Join(binDir, "lua"))
	assert.True(t, filepath.IsAbs(target), "link target must be absolute, got %q", target)
	assert.Equal(t, filepath.Join(primary, "bin", "lua"), target)
	_, err = os.Stat(filepath.Join(binDir, "lua"))
	require.NoError(t, err, "binDir/lua must resolve")
	assert.Equal(t, primary, state.InstallPath, "state installPath must be absolute")
}

// TestDelegationLayout_CheckedDir_DotDotRuntimesDir pins G1 A2: a configured
// runtimesDir with a ".." element is used as its real path, so ".." after a
// symlinked component means what the kernel makes of it.
func TestDelegationLayout_CheckedDir_DotDotRuntimesDir(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	// base/a/link -> base/real/sub, so base/a/link/../rt is base/real/rt for
	// the kernel but base/a/rt when cleaned lexically.
	require.NoError(t, os.MkdirAll(filepath.Join(base, "real", "sub"), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0755))
	require.NoError(t, os.Symlink(filepath.Join(base, "real", "sub"), filepath.Join(base, "a", "link")))
	runtimesDir := filepath.Join(base, "a", "link") + "/../rt"
	primary := filepath.Join(base, "real", "rt", "mock", "1.0.0")
	writeLayoutBin(t, primary, "lua", "1.0.0")

	runner := &mockCommandRunner{checkResult: true}
	installer := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
	binDir := filepath.Join(t.TempDir(), "bin")

	state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
	require.NoError(t, err)
	require.Len(t, runner.executeWithEnvCalls, 1)
	assert.Equal(t, primary, command.InstallDirOf(runner.executeWithEnvCalls[0].vars), "{{.InstallDir}} must be under the real root")
	assert.Equal(t, filepath.Join(primary, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
	_, err = os.Stat(filepath.Join(binDir, "lua"))
	require.NoError(t, err, "binDir/lua must resolve")
	assert.Equal(t, primary, state.InstallPath)
}

func TestDelegationLayout_CheckedDir(t *testing.T) {
	t.Parallel()

	t.Run("a saved installPath with a .. element is not given to remove", func(t *testing.T) {
		t.Parallel()
		for _, existing := range []bool{false, true} {
			runner := &mockCommandRunner{}
			installer, runtimesDir := newTestInstaller(t, runner)
			if existing {
				require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock", "x"), 0755))
				require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock", "1.2.3"), 0755))
			}
			st := &resource.RuntimeState{
				Type:          resource.InstallTypeDelegation,
				Version:       "1.2.3",
				SpecVersion:   "stable",
				InstallPath:   filepath.Join(runtimesDir, "mock") + "/x/../1.2.3",
				RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
			}
			require.NoError(t, installer.Remove(context.Background(), st, "mock"), "existing=%v", existing)
			require.Len(t, runner.executeWithEnvCalls, 1, "existing=%v", existing)
			assert.Equal(t, filepath.Join(runtimesDir, "mock", "stable"), command.InstallDirOf(runner.executeWithEnvCalls[0].vars),
				"remove must get the primary dir (existing=%v)", existing)
		}
	})

	t.Run("a saved installPath through a dangling symlink out of the root is not given to remove", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock"), 0755))
		require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(runtimesDir, "mock", "evil")))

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

	t.Run("a dangling symlink component in the version path", func(t *testing.T) {
		t.Parallel()
		// A dangling component is followed (#319 design r4, G1 A1): accepted
		// when it leads under the root, rejected before any command when it
		// leads outside.
		tests := []struct {
			name    string
			version string
			// link is the symlink created under runtimesDir/mock, target its
			// (missing) destination.
			link     string
			target   func(runtimesDir, outside string) string
			accepted bool
		}{
			{
				name: "parent leading out of the root is rejected", version: "channels/stable", link: "channels",
				target: func(_, outside string) string { return filepath.Join(outside, "gone") },
			},
			{
				name: "version dir itself leading out of the root is rejected", version: "stable", link: "stable",
				target: func(_, outside string) string { return filepath.Join(outside, "gone") },
			},
			{
				name: "relative link leading out of the root is rejected", version: "stable", link: "stable",
				target: func(string, string) string { return "../../../gone-outside" },
			},
			{
				name: "parent leading to an absent dir inside the root is accepted", version: "channels/stable", link: "channels",
				target:   func(d, _ string) string { return filepath.Join(d, "mock", "gone") },
				accepted: true,
			},
			{
				name: "leftover stable -> 1.2.0 with 1.2.0 absent is accepted", version: "stable", link: "stable",
				target:   func(string, string) string { return "1.2.0" },
				accepted: true,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				runner := &mockCommandRunner{checkResult: true}
				installer, runtimesDir := newTestInstaller(t, runner)
				require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock"), 0755))
				require.NoError(t, os.Symlink(tt.target(runtimesDir, t.TempDir()), filepath.Join(runtimesDir, "mock", tt.link)))

				rt := newLayoutSpec(filepath.Join(runtimesDir, "bin"), tt.version, nil, func(s *resource.RuntimeSpec) {
					s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
				})
				state, err := installer.Install(context.Background(), rt, "mock")
				if tt.accepted {
					require.NoError(t, err)
					require.Len(t, runner.executeWithEnvCalls, 1, "bootstrap must run")
					return
				}
				require.Error(t, err)
				assert.Nil(t, state)
				assert.Empty(t, runner.executeWithEnvCalls, "bootstrap must not run")
				assert.Empty(t, runner.captureCalls, "resolveVersion must not run")
				assert.Empty(t, runner.checkCalls, "check must not run")
			})
		}
	})

	t.Run("an absent component in the version path is accepted", func(t *testing.T) {
		t.Parallel()
		// presets: runtimesDir/<name> does not exist before the first bootstrap.
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		want := filepath.Join(runtimesDir, "mock", "channels", "stable")

		_, err := installer.Install(context.Background(), newLayoutSpec(filepath.Join(runtimesDir, "bin"), "channels/stable", nil), "mock")
		require.NoError(t, err)
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, want, command.InstallDirOf(runner.executeWithEnvCalls[0].vars))
	})

	t.Run("bootstrap turning the primary into a symlink out of the root fails the install", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "evil")
		writeLayoutBin(t, outside, "luac", "evil")
		runner.onExecute = func(_ []string, vars command.Vars) {
			// {{.InstallDir}} escapes the root after bootstrap.
			require.NoError(t, os.MkdirAll(filepath.Dir(command.InstallDirOf(vars)), 0755))
			require.NoError(t, os.Symlink(outside, command.InstallDirOf(vars)))
		}

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua", "luac"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state, "no state is recorded")
		require.Len(t, runner.executeWithEnvCalls, 1, "bootstrap ran")
		assert.Equal(t, oldBin, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
		_, err = os.Lstat(filepath.Join(binDir, "luac"))
		assert.True(t, os.IsNotExist(err), "no link is written")
	})

	t.Run("bootstrap turning the primary into a symlink out of the root fails even with a valid fallback", func(t *testing.T) {
		t.Parallel()
		// G1 A4: the escaped primary is an apply error; the fallback is not used.
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "0.9.0"), "lua", "0.9.0")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "evil")
		runner.onExecute = func(_ []string, vars command.Vars) {
			require.NoError(t, os.Symlink(outside, command.InstallDirOf(vars)))
		}

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.Error(t, err)
		assert.Nil(t, state, "no state is recorded")
		require.Len(t, runner.executeWithEnvCalls, 1, "bootstrap ran")
		assert.Equal(t, oldBin, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
	})
}

// I-2: the source of a binary is the first usable location among dir/bin/<b>
// and dir/<b>: it exists and is not a directory, following it does not pass
// through binDir/<b>, and its entry (parent resolved) is under the real root,
// so that the link tomei writes is one it recognizes as managed.
func TestDelegationLayout_UsableLocation(t *testing.T) {
	t.Parallel()

	// writeRootBin writes dir/<binary> (not in bin/) as an executable file.
	writeRootBin := func(t *testing.T, dir, binary, content string) string {
		t.Helper()
		p := filepath.Join(dir, binary)
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0755))
		return p
	}

	t.Run("dir/<b> is linked when dir/bin/<b> resolves through binDir/<b>", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		newDir := filepath.Join(runtimesDir, "mock", "2.0.0")
		require.NoError(t, os.MkdirAll(filepath.Join(newDir, "bin"), 0755))
		require.NoError(t, os.Symlink(filepath.Join(binDir, "lua"), filepath.Join(newDir, "bin", "lua")))
		rootBin := writeRootBin(t, newDir, "lua", "2.0.0")

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, rootBin, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, newDir, state.InstallPath)
	})

	t.Run("dir/bin a symlink out of the root rejects the candidate even with dir/<b> usable", func(t *testing.T) {
		t.Parallel()
		// #319 design r5 E1 (reverses D7): an out-of-root bin/ rejects the
		// whole candidate; it no longer falls through to dir/<b>.
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		dir := filepath.Join(runtimesDir, "mock", "1.0.0")
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "outside")
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(dir, "bin")))
		writeRootBin(t, dir, "lua", "1.0.0")

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assertNamesEntry(t, err, filepath.Join(dir, "bin"), "names d/bin")
		_, err = os.Lstat(filepath.Join(binDir, "lua"))
		assert.True(t, os.IsNotExist(err), "no link is written")
	})

	// The primary only has lua through bin/ symlinked out of the root.
	outOfRootPrimary := func(t *testing.T, runtimesDir, version string) {
		t.Helper()
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "outside")
		dir := filepath.Join(runtimesDir, "mock", version)
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(dir, "bin")))
	}

	t.Run("a rejected location in the primary is an error even with a usable fallback", func(t *testing.T) {
		t.Parallel()
		// G2-round3 D1 (symmetric with A4).
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "0.9.0"), "lua", "0.9.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		outOfRootPrimary(t, runtimesDir, "stable")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assertNamesEntry(t, err, filepath.Join(runtimesDir, "mock", "stable", "bin"), "names d/bin (r5 E1)")
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
	})

	t.Run("a rejected location in the fallback while the primary is usable is not an error", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		primary := filepath.Join(runtimesDir, "mock", "stable")
		primaryBin := writeLayoutBin(t, primary, "lua", "stable")
		outOfRootPrimary(t, runtimesDir, "1.0.0") // the fallback's bin/ leads out of the root

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)
		assert.Equal(t, primaryBin, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, primary, state.InstallPath)
	})

	t.Run("an out-of-root location is not used: no other source is an error", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		outOfRootPrimary(t, runtimesDir, "1.0.0")

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assertNamesEntry(t, err, filepath.Join(runtimesDir, "mock", "1.0.0", "bin"), "names d/bin (r5 E1)")
		_, err = os.Lstat(filepath.Join(binDir, "lua"))
		assert.True(t, os.IsNotExist(err), "no unmanaged link is written")
	})

	t.Run("an out-of-root location is a rejection: a valid managed link is not silently kept", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		outOfRootPrimary(t, runtimesDir, "2.0.0")

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		// G2-round2 C-a: keeping the links applies only when every candidate
		// is absent; a rejected one is an error.
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assertNamesEntry(t, err, filepath.Join(runtimesDir, "mock", "2.0.0", "bin"), "names d/bin (r5 E1)")
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
	})
}

// Tests for the G2 amendments of #319 design r4.

// assertNamesRoot asserts that err's message names root itself, not only a
// path under it.
func assertNamesRoot(t *testing.T, err error, root string) {
	t.Helper()
	assert.Regexp(t, regexp.QuoteMeta(root)+`($|[^/])`, err.Error(), "names the root")
}

// B1: anything resolving outside runtimesDir/<name> is rejected in install,
// link and remove, with an error naming the path and the root.
func TestDelegationLayout_OutOfRootRejected(t *testing.T) {
	t.Parallel()

	t.Run("bootstrap symlinking the version dir out of the root", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		outside := t.TempDir()
		realOutside, err := filepath.EvalSymlinks(outside)
		require.NoError(t, err)
		writeLayoutBin(t, outside, "lua", "evil")
		runner.onExecute = func(_ []string, vars command.Vars) {
			require.NoError(t, os.MkdirAll(filepath.Dir(command.InstallDirOf(vars)), 0755))
			require.NoError(t, os.Symlink(outside, command.InstallDirOf(vars)))
		}

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Contains(t, err.Error(), filepath.Join(runtimesDir, "mock", "1.0.0"), "names the InstallDir")
		assertNamesRoot(t, err, filepath.Join(runtimesDir, "mock"))
		assert.Contains(t, err.Error(), realOutside, "names what it resolved to")
		assert.NotContains(t, err.Error(), "invalid spec.version")
		_, err = os.Lstat(filepath.Join(binDir, "lua"))
		assert.True(t, os.IsNotExist(err), "no link is written")
	})

	t.Run("re-run with an existing out-of-root version dir", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		outside := t.TempDir()
		realOutside, err := filepath.EvalSymlinks(outside)
		require.NoError(t, err)
		writeLayoutBin(t, outside, "lua", "evil")
		require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock"), 0755))
		require.NoError(t, os.Symlink(outside, filepath.Join(runtimesDir, "mock", "1.0.0")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Contains(t, err.Error(), filepath.Join(runtimesDir, "mock", "1.0.0"), "names the InstallDir")
		assertNamesRoot(t, err, filepath.Join(runtimesDir, "mock"))
		assert.Contains(t, err.Error(), realOutside, "names what it resolved to")
		assert.NotContains(t, err.Error(), "invalid spec.version")
		_, err = os.Lstat(filepath.Join(binDir, "lua"))
		assert.True(t, os.IsNotExist(err), "no link is written")
	})

	t.Run("bin/ symlinked out of the root with no other location", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "evil")
		dir := filepath.Join(runtimesDir, "mock", "1.0.0")
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(dir, "bin")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assertNamesEntry(t, err, filepath.Join(dir, "bin"), "names d/bin (r5 E1)")
	})

	t.Run("remove with an out-of-root version dir runs no command", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock"), 0755))
		require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(runtimesDir, "mock", "1.0.0")))

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			SpecVersion:   "1.0.0",
			InstallPath:   filepath.Join(runtimesDir, "mock", "1.0.0"),
			RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
		}
		require.Error(t, installer.Remove(context.Background(), st, "mock"))
		assert.Empty(t, runner.executeWithEnvCalls, "remove command must not run")
	})
}

// B2: runtimesDir/<name> is a dangling symlink; a link tomei wrote under it
// is still recognized as managed.
func TestDelegationLayout_DanglingRoot(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, runner *mockCommandRunner) (*Installer, string) {
		t.Helper()
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(runtimesDir, "mock")))
		require.NoError(t, os.Symlink(filepath.Join(runtimesDir, "mock", "1.0.0", "bin", "a"), filepath.Join(binDir, "a")))
		return installer, binDir
	}

	for _, removeCmd := range [][]string{nil, {"remove-cmd {{.InstallDir}}"}} {
		t.Run("remove deletes the dangling managed link (remove command "+strconv.FormatBool(removeCmd != nil)+")", func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{}
			installer, binDir := setup(t, runner)
			st := &resource.RuntimeState{
				Type:          resource.InstallTypeDelegation,
				Version:       "1.0.0",
				SpecVersion:   "1.0.0",
				Binaries:      []string{"a"},
				BinDir:        binDir,
				RemoveCommand: removeCmd,
			}
			require.NoError(t, installer.Remove(context.Background(), st, "mock"))
			_, err := os.Lstat(filepath.Join(binDir, "a"))
			assert.True(t, os.IsNotExist(err), "the dangling managed link must be removed")
		})
	}

	t.Run("install without a source is an error, not a silent success", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, binDir := setup(t, runner)
		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"a"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
	})
}

// B3: bootstrap creating runtimesDir/<name> itself as a symlink (here to
// ../store/<name>) succeeds on the first install: containment is checked
// against the root re-derived after bootstrap.
func TestDelegationLayout_BootstrapCreatesRootSymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	runtimesDir := filepath.Join(base, "runtimes")
	require.NoError(t, os.MkdirAll(runtimesDir, 0755))
	runner := &mockCommandRunner{checkResult: true}
	installer := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
	binDir := filepath.Join(base, "bin")
	runner.onExecute = func([]string, command.Vars) {
		writeLayoutBin(t, filepath.Join(base, "store", "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.Symlink(filepath.Join("..", "store", "mock"), filepath.Join(runtimesDir, "mock")))
	}

	state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
	require.NoError(t, err)
	content, err := os.ReadFile(filepath.Join(binDir, "lua"))
	require.NoError(t, err, "binDir/lua must resolve")
	assert.Equal(t, "1.0.0", string(content))
	assert.Equal(t, filepath.Join(runtimesDir, "mock", "1.0.0"), state.InstallPath)
}

// TestDelegationLayout_RemoveWarnsOnRejectedInstallPath (B4) is not parallel:
// it swaps the global logger.
func TestDelegationLayout_RemoveWarnsOnRejectedInstallPath(t *testing.T) {
	logs := captureWarnings(t)
	runner := &mockCommandRunner{}
	installer, runtimesDir := newTestInstaller(t, runner)
	installPath := filepath.Join(runtimesDir, "mock") + "/x/../1.2.3"
	st := &resource.RuntimeState{
		Type:          resource.InstallTypeDelegation,
		Version:       "1.2.3",
		SpecVersion:   "stable",
		InstallPath:   installPath,
		RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
	}
	require.NoError(t, installer.Remove(context.Background(), st, "mock"))
	require.Len(t, runner.executeWithEnvCalls, 1)
	assert.Equal(t, filepath.Join(runtimesDir, "mock", "stable"), command.InstallDirOf(runner.executeWithEnvCalls[0].vars))
	assert.Contains(t, logs.String(), installPath, "the rejected installPath is warned about")
}

// TestDelegationLayout_DotDotRuntimesDirRootReplaced: runtimesDir has a ".."
// element (root is its real path, G1 A2) and bootstrap replaces
// runtimesDir/<name> with a symlink to another directory. The strings handed
// out keep the spelling bootstrap received; containment is checked against
// the root re-resolved after bootstrap (G2 B3).
func TestDelegationLayout_DotDotRuntimesDirRootReplaced(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (base, runtimesDir, realRoot string) {
		t.Helper()
		base, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(base, "real", "sub"), 0755))
		require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0755))
		require.NoError(t, os.Symlink(filepath.Join(base, "real", "sub"), filepath.Join(base, "a", "link")))
		runtimesDir = filepath.Join(base, "a", "link") + "/../rt"
		realRoot = filepath.Join(base, "real", "rt", "mock")
		require.NoError(t, os.MkdirAll(realRoot, 0755))
		return base, runtimesDir, realRoot
	}

	t.Run("a new target keeping containment links with the InstallDir spelling", func(t *testing.T) {
		t.Parallel()
		base, runtimesDir, realRoot := setup(t)
		runner := &mockCommandRunner{checkResult: true}
		installer := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
		binDir := filepath.Join(base, "bin")
		var installDir string
		runner.onExecute = func(_ []string, vars command.Vars) {
			installDir = command.InstallDirOf(vars)
			store := filepath.Join(base, "store", "mock")
			writeLayoutBin(t, filepath.Join(store, "1.0.0"), "lua", "1.0.0")
			require.NoError(t, os.RemoveAll(realRoot))
			require.NoError(t, os.Symlink(store, realRoot))
		}

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		require.NotEmpty(t, installDir)
		assert.Equal(t, installDir, state.InstallPath)
		assert.Equal(t, filepath.Join(installDir, "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
		content, err := os.ReadFile(filepath.Join(binDir, "lua"))
		require.NoError(t, err, "binDir/lua must resolve")
		assert.Equal(t, "1.0.0", string(content))
	})

	t.Run("a new target leaving the root fails the install", func(t *testing.T) {
		t.Parallel()
		base, runtimesDir, realRoot := setup(t)
		runner := &mockCommandRunner{checkResult: true}
		installer := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
		binDir := filepath.Join(base, "bin")
		oldBin := writeLayoutBin(t, filepath.Join(realRoot, "0.9.0"), "lua", "0.9.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "evil")
		runner.onExecute = func([]string, command.Vars) {
			// runtimes/mock -> store/mock, whose 1.0.0 leads out of it.
			store := filepath.Join(base, "store", "mock")
			require.NoError(t, os.MkdirAll(store, 0755))
			require.NoError(t, os.Symlink(outside, filepath.Join(store, "1.0.0")))
			require.NoError(t, os.RemoveAll(realRoot))
			require.NoError(t, os.Symlink(store, realRoot))
		}

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state, "no state is recorded")
		assert.Equal(t, oldBin, readLink(t, filepath.Join(binDir, "lua")), "binDir is left as is")
	})
}

// Tests for the G2-round2 amendments of #319 design r4 (I-4: a rejection is
// never silently turned into something else).

// C-a: a rejected candidate is an error, not a reason to keep the links.
func TestDelegationLayout_RejectionNotKept(t *testing.T) {
	t.Parallel()

	t.Run("bootstrap making the new bin/ a symlink out of the root", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "evil")
		runner.onExecute = func(_ []string, vars command.Vars) {
			dir := command.InstallDirOf(vars)
			require.NoError(t, os.MkdirAll(dir, 0755))
			require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(dir, "bin")))
		}

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "binDir/lua still points at 1.0.0")
	})

	t.Run("a fallback dropped for containment while the primary is absent", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "0.9.0"), "lua", "0.9.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "evil")
		fallback := filepath.Join(runtimesDir, "mock", "1.0.0")
		require.NoError(t, os.Symlink(outside, fallback))

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Contains(t, err.Error(), fallback, "names the dropped fallback")
		assert.Contains(t, err.Error(), "outside")
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
	})
}

// C-b: a link tomei wrote (its target spelled under root) stays managed even
// when a component of it later resolves out of the root.
func TestDelegationLayout_WrittenLinkStaysManaged(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*Installer, string, string) {
		t.Helper()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(runtimesDir, "foo", "1.2.3", "bin", "foo"), filepath.Join(binDir, "foo")))
		// root/1.2.3 later becomes a valid symlink out of the root.
		outside := t.TempDir()
		writeLayoutBin(t, outside, "foo", "outside")
		require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "foo"), 0755))
		require.NoError(t, os.Symlink(outside, filepath.Join(runtimesDir, "foo", "1.2.3")))
		return installer, runtimesDir, binDir
	}

	t.Run("remove deletes it", func(t *testing.T) {
		t.Parallel()
		installer, _, binDir := setup(t)
		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.2.3",
			SpecVersion:   "stable",
			Binaries:      []string{"foo"},
			BinDir:        binDir,
			RemoveCommand: []string{"remove-cmd"},
		}
		require.NoError(t, installer.Remove(context.Background(), st, "foo"))
		_, err := os.Lstat(filepath.Join(binDir, "foo"))
		assert.True(t, os.IsNotExist(err), "binDir/foo must be removed as managed")
	})

	t.Run("install of a valid version relinks it", func(t *testing.T) {
		t.Parallel()
		installer, runtimesDir, binDir := setup(t)
		newBin := writeLayoutBin(t, filepath.Join(runtimesDir, "foo", "2.0.0"), "foo", "2.0.0")
		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"foo"}), "foo")
		require.NoError(t, err)
		assert.Equal(t, newBin, readLink(t, filepath.Join(binDir, "foo")))
		assert.Equal(t, filepath.Join(runtimesDir, "foo", "2.0.0"), state.InstallPath)
	})
}

// C-c: remove with an old state whose version dir resolves out of the root
// fails before any command, naming the path to remove manually.
func TestDelegationLayout_RemoveRecoveryHint(t *testing.T) {
	t.Parallel()
	runner := &mockCommandRunner{}
	installer, runtimesDir := newTestInstaller(t, runner)
	dir := filepath.Join(runtimesDir, "mock", "1.2.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0755))
	require.NoError(t, os.Symlink(t.TempDir(), dir))

	// A state written before specVersion existed.
	st := &resource.RuntimeState{
		Type:          resource.InstallTypeDelegation,
		Version:       "1.2.3",
		RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
	}
	err := installer.Remove(context.Background(), st, "mock")
	require.Error(t, err)
	assert.Empty(t, runner.executeWithEnvCalls, "remove command must not run")
	assert.Contains(t, err.Error(), dir)
	assert.Regexp(t, `(?i)manual`, err.Error(), "the error carries a manual-removal hint")
	// C-f: remove-side validation errors are layout errors.
	assert.Contains(t, err.Error(), "runtimesDir layout:")
	assert.NotContains(t, err.Error(), "bootstrap remove failed")
}

// C-e: resolveDir and binary locations do not swallow what they cannot judge.
func TestDelegationLayout_StrictResolution(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"missing/../1.2.0", "missing/../../gone"} {
		t.Run("a dangling link target with .. after an absent component: "+target, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{checkResult: true}
			installer, runtimesDir := newTestInstaller(t, runner)
			require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock"), 0755))
			require.NoError(t, os.Symlink(target, filepath.Join(runtimesDir, "mock", "stable")))

			state, err := installer.Install(context.Background(), newLayoutSpec(filepath.Join(runtimesDir, "bin"), "stable", nil), "mock")
			require.Error(t, err)
			assert.Nil(t, state)
			assert.Empty(t, runner.executeWithEnvCalls, "bootstrap must not run")
		})
	}

	t.Run("a binary location whose Stat fails other than not-exist is named", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		loc := filepath.Join(runtimesDir, "mock", "1.0.0", "bin", "lua")
		require.NoError(t, os.MkdirAll(filepath.Dir(loc), 0755))
		require.NoError(t, os.Symlink("lua", loc)) // ELOOP

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Contains(t, err.Error(), loc, "names the location that could not be judged")
	})
}

// Tests for the G2-round3 amendments of #319 design r4.

// D5: remove with a recorded declared version that is lexically invalid
// fails before any command, with a recovery hint.
func TestDelegationLayout_RemoveInvalidRecordedVersion(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"a/../b", "/abs"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{}
			installer, _ := newTestInstaller(t, runner)
			// A state written before specVersion existed.
			st := &resource.RuntimeState{
				Type:          resource.InstallTypeDelegation,
				Version:       version,
				RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
			}
			err := installer.Remove(context.Background(), st, "mock")
			require.Error(t, err)
			assert.Empty(t, runner.executeWithEnvCalls, "remove command must not run")
			assert.Regexp(t, `(?i)manual|state`, err.Error(), "the error carries a recovery hint")
		})
	}
}

// TestDelegationLayout_Round3Warnings is not parallel: it swaps the global
// logger.
func TestDelegationLayout_Round3Warnings(t *testing.T) {
	t.Run("D2: a saved installPath spelled outside the root is warned about and not used", func(t *testing.T) {
		logs := captureWarnings(t)
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock", "1.0.0"), 0755))
		foreign := filepath.Join(t.TempDir(), "link")
		require.NoError(t, os.Symlink(filepath.Join(runtimesDir, "mock", "1.0.0"), foreign))

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			SpecVersion:   "stable",
			InstallPath:   foreign,
			RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
		}
		require.NoError(t, installer.Remove(context.Background(), st, "mock"))
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "stable"), command.InstallDirOf(runner.executeWithEnvCalls[0].vars))
		assert.Contains(t, logs.String(), foreign, "the rejected installPath is warned about")
	})

	t.Run("D4: the dangling unmanaged link warning names the recovery", func(t *testing.T) {
		logs := captureWarnings(t)
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(binDir, "lua")))

		_, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Contains(t, logs.String(), "dangling")
		assert.Regexp(t, `(?i)remove`, logs.String(), "the warning tells to remove the link")
	})

	t.Run("D6: no found-in-both warning when the primary is the fallback through an in-root symlink", func(t *testing.T) {
		logs := captureWarnings(t)
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.Symlink("1.0.0", filepath.Join(runtimesDir, "mock", "stable")))

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		_, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)
		_, err = os.Stat(filepath.Join(binDir, "lua"))
		require.NoError(t, err, "binDir/lua must resolve")
		assert.NotContains(t, logs.String(), "found in both")
	})
}
