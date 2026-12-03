package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/installer/command"
	"github.com/terassyi/tomei/internal/installer/executor"
	"github.com/terassyi/tomei/internal/resource"
)

// Tests for #320 round 5 (#319 design r5, E1-E4 and amendments F1-F7).

// assertNamesEntry asserts that err's message names the path p itself, not
// only a path under it (p followed by the end or a character other than "/").
func assertNamesEntry(t *testing.T, err error, p, msg string) {
	t.Helper()
	require.Error(t, err)
	assert.Regexp(t, regexp.QuoteMeta(p)+`($|[^/])`, err.Error(), msg)
}

// writeFile writes p (and its parent directories) as an executable file.
func writeFile(t *testing.T, p, content string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0755))
	return p
}

// E1 / F2 / F3 / F4: a candidate directory d is usable only as a checked pair:
// d passes checkDir (an existing final entry must be a directory) and d/bin,
// whatever its type, resolves under the root. A failing d/bin rejects the whole
// candidate: d/<b> is not used instead.
func TestDelegationLayout_CandidateBin(t *testing.T) {
	t.Parallel()

	t.Run("fallback: d/bin out of the root with b at d is dropped and reported, links are not kept", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "0.9.0"), "lua", "0.9.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		fallback := filepath.Join(runtimesDir, "mock", "1.0.0")
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "outside")
		require.NoError(t, os.MkdirAll(fallback, 0755))
		require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(fallback, "bin")))
		writeFile(t, filepath.Join(fallback, "lua"), "1.0.0")

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err, "the primary is absent and the fallback is rejected: nothing is usable")
		assert.Nil(t, state)
		assertNamesEntry(t, err, filepath.Join(fallback, "bin"), "names the fallback's bin/")
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
	})

	t.Run("primary: a dangling d/bin leading out of the root with b missing is a rejection, not kept", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		dir := filepath.Join(runtimesDir, "mock", "2.0.0")
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(dir, "bin")))

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.Error(t, err, "an out-of-root bin/ is a rejection, never counted absent")
		assert.Nil(t, state)
		assertNamesEntry(t, err, filepath.Join(dir, "bin"), "names d/bin")
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
	})

	t.Run("primary: a dangling d/bin leading under the root with b missing keeps the links", func(t *testing.T) {
		t.Parallel()
		// Guard: only containment is required of d/bin; one that resolves
		// (dangling) under the root is not a rejection.
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		dir := filepath.Join(runtimesDir, "mock", "2.0.0")
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.Symlink(filepath.Join("..", "shared", "bin"), filepath.Join(dir, "bin")))

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		_, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the valid managed link is kept")
	})

	t.Run("primary: a d/bin that cannot be inspected is a rejection with its reason", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permissions")
		}
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		dir := filepath.Join(runtimesDir, "mock", "2.0.0")
		writeLayoutBin(t, dir, "lua", "2.0.0")
		require.NoError(t, os.Chmod(dir, 0)) // Lstat(dir/bin) fails with EACCES
		t.Cleanup(func() { _ = os.Chmod(dir, 0755) })

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assertNamesEntry(t, err, filepath.Join(dir, "bin"), "names d/bin")
		assert.Contains(t, err.Error(), "permission denied", "carries the reason")
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
	})

	t.Run("a regular file named bin in d is no bin dir: d/<b> is linked", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		dir := filepath.Join(runtimesDir, "mock", "1.0.0")
		writeFile(t, filepath.Join(dir, "bin"), "not a dir")
		rootBin := writeFile(t, filepath.Join(dir, "lua"), "1.0.0")

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, rootBin, readLink(t, filepath.Join(binDir, "lua")))
		assert.Equal(t, dir, state.InstallPath)
	})

	t.Run("nothing to link: an out-of-root d/bin fails neither install nor remove", func(t *testing.T) {
		t.Parallel()
		// F3: d/bin is checked only where tomei hands it out (link source,
		// recorded installPath).
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		writeFile(t, filepath.Join(binDir, "lua"), "real file put by the tool")
		dir := filepath.Join(runtimesDir, "mock", "1.0.0")
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "outside")
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(dir, "bin")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Empty(t, state.InstallPath)
		info, err := os.Lstat(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular(), "the tool's file is left alone")

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			SpecVersion:   "1.0.0",
			Binaries:      []string{"lua"},
			BinDir:        binDir,
			RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
		}
		require.NoError(t, installer.Remove(context.Background(), st, "mock"))
		require.Len(t, runner.executeWithEnvCalls, 2, "bootstrap and the remove command ran")
		assert.Equal(t, dir, command.InstallDirOf(runner.executeWithEnvCalls[1].vars))
	})

	t.Run("a fallback that is a regular file is dropped and reported, links are not kept", func(t *testing.T) {
		t.Parallel()
		// F4 / G6: a non-directory fallback goes through dropped and
		// suppresses keeping the links.
		runner := &mockCommandRunner{checkResult: true, captureResult: "1.0.0"}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		old := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "0.9.0"), "lua", "0.9.0")
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(old, filepath.Join(binDir, "lua")))
		fallback := writeFile(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "a file")

		rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Contains(t, err.Error(), fallback, "names the dropped fallback")
		assert.Contains(t, err.Error(), "not a directory")
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
	})

	t.Run("the declared version path is a regular file: install fails before any command", func(t *testing.T) {
		t.Parallel()
		// G6 / F5.
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		primary := writeFile(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "a file")

		rt := newLayoutSpec(filepath.Join(runtimesDir, "bin"), "1.0.0", []string{"lua"}, func(s *resource.RuntimeSpec) {
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
		})
		state, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Empty(t, runner.executeWithEnvCalls, "bootstrap must not run")
		assert.Empty(t, runner.captureCalls, "resolveVersion must not run")
		assert.Empty(t, runner.checkCalls, "check must not run")
		assert.Contains(t, err.Error(), primary)
		assert.Contains(t, err.Error(), "not a directory", "the hint says it is not a directory")
	})
}

// TestDelegationLayout_RemoveInstallPathIsFile (G6 / F5) is not parallel: it
// swaps the global logger. A saved installPath that is a regular file is
// warned about and the primary is used.
func TestDelegationLayout_RemoveInstallPathIsFile(t *testing.T) {
	logs := captureWarnings(t)
	runner := &mockCommandRunner{}
	installer, runtimesDir := newTestInstaller(t, runner)
	require.NoError(t, os.MkdirAll(filepath.Join(runtimesDir, "mock", "1.0.0"), 0755))
	installPath := writeFile(t, filepath.Join(runtimesDir, "mock", "old"), "a file")

	st := &resource.RuntimeState{
		Type:          resource.InstallTypeDelegation,
		Version:       "1.0.0",
		SpecVersion:   "1.0.0",
		InstallPath:   installPath,
		RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
	}
	require.NoError(t, installer.Remove(context.Background(), st, "mock"))
	require.Len(t, runner.executeWithEnvCalls, 1)
	assert.Equal(t, filepath.Join(runtimesDir, "mock", "1.0.0"), command.InstallDirOf(runner.executeWithEnvCalls[0].vars),
		"the primary is given to the remove command")
	assert.Contains(t, logs.String(), installPath, "the rejected installPath is warned about")
}

// F1: checkLocation still guards binary names with a separator, which can
// leave d/bin even when d/bin itself is in the root.
func TestDelegationLayout_BinaryNameWithSeparator(t *testing.T) {
	t.Parallel()
	runner := &mockCommandRunner{checkResult: true}
	installer, runtimesDir := newTestInstaller(t, runner)
	binDir := filepath.Join(runtimesDir, "bin")
	old := writeFile(t, filepath.Join(runtimesDir, "mock", "1.0.0", "bin", "libexec", "lua"), "1.0.0")
	require.NoError(t, os.MkdirAll(filepath.Join(binDir, "libexec"), 0755))
	require.NoError(t, os.Symlink(old, filepath.Join(binDir, "libexec", "lua")))
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "lua"), "outside")
	dir := filepath.Join(runtimesDir, "mock", "2.0.0")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "bin"), 0755))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "bin", "libexec")))

	ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
	state, err := installer.Install(ctx, newLayoutSpec(binDir, "2.0.0", []string{"libexec/lua"}), "mock")
	require.Error(t, err, "a location leaving the root is a rejection, not absent (the link is not kept)")
	assert.Nil(t, state)
	assert.Contains(t, err.Error(), filepath.Join(dir, "bin", "libexec", "lua"), "names the location")
	assert.Equal(t, old, readLink(t, filepath.Join(binDir, "libexec", "lua")), "no link to outside the root is written")
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	require.Len(t, entries, 1, "nothing is written outside the root")
}

// E2: a link's identity is the string tomei writes.
func TestDelegationLayout_WrittenIdentity(t *testing.T) {
	t.Parallel()

	// dotDotSetup writes binDir/lua -> root/a/../x with root/a -> outsideBase/a,
	// so the link reaches outsideBase/x, a foreign file, although its target is
	// spelled (and cleans lexically) under root. root/1.0.0/bin/lua exists.
	dotDotSetup := func(t *testing.T) (installer *Installer, binDir, written string) {
		t.Helper()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir = filepath.Join(runtimesDir, "bin")
		root := filepath.Join(runtimesDir, "mock")
		writeLayoutBin(t, filepath.Join(root, "1.0.0"), "lua", "1.0.0")
		outsideBase := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(outsideBase, "a"), 0755))
		writeFile(t, filepath.Join(outsideBase, "x"), "foreign")
		require.NoError(t, os.Symlink(filepath.Join(outsideBase, "a"), filepath.Join(root, "a")))
		written = root + "/a/../x"
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(written, filepath.Join(binDir, "lua")))
		return installer, binDir, written
	}

	t.Run("a written target with .. after a symlinked dir is not managed: apply leaves it", func(t *testing.T) {
		t.Parallel()
		installer, binDir, written := dotDotSetup(t)
		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, written, readLink(t, filepath.Join(binDir, "lua")), "apply leaves a foreign link alone")
		assert.Empty(t, state.InstallPath, "nothing was linked")
	})

	t.Run("a written target with .. after a symlinked dir is not managed: remove leaves it", func(t *testing.T) {
		t.Parallel()
		installer, binDir, written := dotDotSetup(t)
		st := &resource.RuntimeState{
			Type: resource.InstallTypeDelegation, Version: "1.0.0", Binaries: []string{"lua"}, BinDir: binDir,
		}
		require.NoError(t, installer.Remove(context.Background(), st, "mock"))
		assert.Equal(t, written, readLink(t, filepath.Join(binDir, "lua")), "remove leaves a foreign link alone")
	})

	t.Run("an alias spelling of the source is relinked to the exact string", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		root := filepath.Join(runtimesDir, "mock")
		want := writeLayoutBin(t, filepath.Join(root, "2.0.0"), "lua", "2.0.0")
		require.NoError(t, os.Symlink("2.0.0", filepath.Join(root, "stable")))
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(root, "stable", "bin", "lua"), filepath.Join(binDir, "lua")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.NoError(t, err)
		assert.Equal(t, want, readLink(t, filepath.Join(binDir, "lua")), "relinked to the string tomei writes")
		assert.Equal(t, filepath.Join(root, "2.0.0"), state.InstallPath)
	})
}

// TestDelegationLayout_ExactLinkNotRelinked (E2) swaps symlinkFunc and
// renameFunc, so it is not parallel: a link already equal to the exact string
// tomei writes is not touched.
func TestDelegationLayout_ExactLinkNotRelinked(t *testing.T) {
	runner := &mockCommandRunner{checkResult: true}
	installer, runtimesDir := newTestInstaller(t, runner)
	binDir := filepath.Join(runtimesDir, "bin")
	want := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")
	require.NoError(t, os.MkdirAll(binDir, 0755))
	require.NoError(t, os.Symlink(want, filepath.Join(binDir, "lua")))

	var calls []string
	injected := errors.New("unexpected relink")
	origSymlink, origRename := symlinkFunc, renameFunc
	symlinkFunc = func(oldname, newname string) error {
		calls = append(calls, "symlink "+oldname+" "+newname)
		return injected
	}
	renameFunc = func(oldpath, newpath string) error {
		calls = append(calls, "rename "+oldpath+" "+newpath)
		return injected
	}
	t.Cleanup(func() { symlinkFunc, renameFunc = origSymlink, origRename })

	state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
	require.NoError(t, err)
	assert.Empty(t, calls, "an exact link is not relinked")
	assert.Equal(t, want, readLink(t, filepath.Join(binDir, "lua")))
	assert.Equal(t, filepath.Join(runtimesDir, "mock", "2.0.0"), state.InstallPath)
}

// E3: check is a use of {{.InstallDir}}: the layout is checked again after
// bootstrap and before check, and again after check.
func TestDelegationLayout_RecheckAroundCheck(t *testing.T) {
	t.Parallel()

	t.Run("bootstrap making the primary escape the root: check does not run", func(t *testing.T) {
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
			require.NoError(t, os.Symlink(outside, command.InstallDirOf(vars)))
		}

		rt := newLayoutSpec(binDir, "2.0.0", []string{"lua"})
		require.NotEmpty(t, rt.RuntimeSpec.Bootstrap.Check, "the spec has a check command")
		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.Error(t, err)
		assert.Nil(t, state, "no state is recorded")
		require.Len(t, runner.executeWithEnvCalls, 1, "bootstrap ran")
		assert.Empty(t, runner.checkCalls, "check must not run with an escaped {{.InstallDir}}")
		assert.Equal(t, old, readLink(t, filepath.Join(binDir, "lua")), "the managed link is left as is")
		entries, err := os.ReadDir(binDir)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "nothing else is written to binDir")
	})

	t.Run("check making the primary escape the root is still caught", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "evil")
		runner.onCheck = func(_ []string, vars command.Vars) {
			dir := command.InstallDirOf(vars)
			require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0755))
			require.NoError(t, os.Symlink(outside, dir))
		}

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		require.Len(t, runner.checkCalls, 1, "check ran")
		_, err = os.Lstat(filepath.Join(binDir, "lua"))
		assert.True(t, os.IsNotExist(err), "no link is written")
	})
}

// E4 / F6: remove recovery hints by reason. The hint for an escaping entry
// names that entry (the first prefix of the version path leaving the root,
// so a symlink) and says to remove or repair the link itself; the others say
// to inspect and never recommend deleting.
//
// The test and subtest names avoid the words checked for below: t.TempDir
// paths contain them, and runtimesDir is masked in the message anyway.
func TestDelegationLayout_RecoveryHintsByReason(t *testing.T) {
	t.Parallel()

	newState := func(specVersion string) *resource.RuntimeState {
		return &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			SpecVersion:   specVersion,
			RemoveCommand: []string{"remove-cmd {{.InstallDir}}"},
		}
	}

	t.Run("a nested version whose parent escapes: names the parent link", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		root := filepath.Join(runtimesDir, "mock")
		outside := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(outside, "stable"), 0755))
		require.NoError(t, os.MkdirAll(root, 0755))
		require.NoError(t, os.Symlink(outside, filepath.Join(root, "channels")))

		err := installer.Remove(context.Background(), newState("channels/stable"), "mock")
		require.Error(t, err)
		assert.Empty(t, runner.executeWithEnvCalls, "the remove command must not run")
		assertNamesEntry(t, err, filepath.Join(root, "channels"), "names the escaping entry root/channels")
		assert.Regexp(t, `(?i)remove or repair`, err.Error())
		assert.Regexp(t, `(?i)link itself`, err.Error(), "says to act on the link, not what it points to")
		assert.Regexp(t, `(?i)manually`, err.Error(), "says the repair is manual")
	})

	t.Run("a version path that is no directory: inspect, no deletion advice", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		p := writeFile(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "a file")

		err := installer.Remove(context.Background(), newState("1.0.0"), "mock")
		require.Error(t, err)
		assert.Empty(t, runner.executeWithEnvCalls, "the remove command must not run")
		assert.Contains(t, err.Error(), p)
		assert.Contains(t, err.Error(), "not a directory")
		msg := strings.ReplaceAll(err.Error(), runtimesDir, "<runtimesDir>")
		assert.Regexp(t, `(?i)inspect`, msg)
		assert.NotRegexp(t, deletionAdvice, msg, "never recommends deleting")
	})

	t.Run("an unresolvable version path: inspect and repair, no deletion advice", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		p := filepath.Join(runtimesDir, "mock", "stable")
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0755))
		require.NoError(t, os.Symlink("stable", p)) // a symlink loop

		err := installer.Remove(context.Background(), newState("stable"), "mock")
		require.Error(t, err)
		require.ErrorIs(t, err, syscall.ELOOP, "H6: the hop-limit error wraps ELOOP")
		assert.Empty(t, runner.executeWithEnvCalls, "the remove command must not run")
		assert.Contains(t, err.Error(), p)
		msg := strings.ReplaceAll(err.Error(), runtimesDir, "<runtimesDir>")
		assert.Regexp(t, `(?i)inspect and repair`, msg)
		assert.NotRegexp(t, deletionAdvice, msg, "never recommends deleting")
	})
}
