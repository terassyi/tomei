package runtime

import (
	"context"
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

// Tests for #320 implementation review round 1 (#319 design r5, H1-H6).
//
// Test and subtest names avoid the words "remove" and "delete": t.TempDir
// paths contain the test name, and messages are checked for deletion advice
// (runtimesDir is masked as well).

// deletionAdvice matches a recovery hint that recommends deleting something.
var deletionAdvice = regexp.MustCompile(`(?i)\b(remove|delete)\b`)

// assertEscapeHint asserts that err carries the recovery hint for an entry
// leading outside the root (E4 / F6): it names entry after "inspect", says to
// remove or repair the link itself, and that this is done manually.
func assertEscapeHint(t *testing.T, err error, entry string) {
	t.Helper()
	require.Error(t, err)
	msg := err.Error()
	assert.Regexp(t, `(?i)inspect `+regexp.QuoteMeta(entry)+`($|[^/])`, msg, "the hint names the escaping entry")
	assert.Regexp(t, `(?i)remove or repair`, msg)
	assert.Regexp(t, `(?i)link itself`, msg, "says to act on the link, not what it points to")
	assert.Regexp(t, `(?i)manually`, msg, "says the repair is manual")
}

// assertInspectHint asserts that err carries a hint to inspect (not to
// delete), with runtimesDir masked so that the temporary path does not match.
func assertInspectHint(t *testing.T, err error, runtimesDir, want string) {
	t.Helper()
	require.Error(t, err)
	msg := strings.ReplaceAll(err.Error(), runtimesDir, "<runtimesDir>")
	assert.Regexp(t, want, msg)
	assert.NotRegexp(t, deletionAdvice, msg, "never recommends deleting")
}

// H1: withHint picks the hint by the reason of the error first. An escaping
// prefix of the version path is named only when the error is an outside-root
// rejection: a path that resolves back under the root to a non-directory, or
// that cannot be resolved, gets the inspect hints even when a prefix of it
// leads outside the root.
func TestDelegationLayout_HintByReasonFirst(t *testing.T) {
	t.Parallel()

	// throughOutside lays out root/a -> outside and returns root and outside.
	throughOutside := func(t *testing.T, runtimesDir string) (root, outside string) {
		t.Helper()
		root = filepath.Join(runtimesDir, "mock")
		outside = t.TempDir()
		require.NoError(t, os.MkdirAll(root, 0755))
		require.NoError(t, os.Symlink(outside, filepath.Join(root, "a")))
		return root, outside
	}
	newState := func(specVersion string) *resource.RuntimeState {
		return &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			SpecVersion:   specVersion,
			RemoveCommand: []string{"cleanup-cmd {{.InstallDir}}"},
		}
	}

	t.Run("a/v resolving back to a regular file under the root: inspect, not a directory", func(t *testing.T) {
		t.Parallel()
		// root/a -> outside, outside/v -> root/file: root/a/v resolves under
		// the root, to a file. The reason is "not a directory", not an escape.
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		root, outside := throughOutside(t, runtimesDir)
		file := writeFile(t, filepath.Join(root, "file"), "x")
		require.NoError(t, os.Symlink(file, filepath.Join(outside, "v")))

		err := installer.Remove(context.Background(), newState("a/v"), "mock")
		require.Error(t, err)
		assert.Empty(t, runner.executeWithEnvCalls, "the command must not run")
		assert.Contains(t, err.Error(), "not a directory")
		assertInspectHint(t, err, runtimesDir, `(?i)inspect <runtimesDir>/mock/a/v, it is not a directory`)

		state, err := installer.Install(context.Background(),
			newLayoutSpec(filepath.Join(runtimesDir, "bin"), "a/v", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Empty(t, runner.executeWithEnvCalls, "bootstrap must not run")
		assert.Contains(t, err.Error(), "not a directory")
		assertInspectHint(t, err, runtimesDir, `(?i)inspect <runtimesDir>/mock/a/v, it is not a directory`)
	})

	t.Run("a/v unresolvable behind an outside prefix: inspect and repair", func(t *testing.T) {
		t.Parallel()
		// root/a -> outside, outside/v -> outside/v (a loop): the reason is
		// "cannot be resolved", not an escape.
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		_, outside := throughOutside(t, runtimesDir)
		require.NoError(t, os.Symlink("v", filepath.Join(outside, "v")))

		err := installer.Remove(context.Background(), newState("a/v"), "mock")
		require.Error(t, err)
		assert.Empty(t, runner.executeWithEnvCalls, "the command must not run")
		assertInspectHint(t, err, runtimesDir, `(?i)inspect and repair <runtimesDir>/mock/a/v`)
	})
}

// H2 (C-a refinement): a location whose Stat fails with ELOOP because it
// cycles through binDir/<b> (root/stable/bin/lua -> binDir/lua ->
// root/stable/bin/lua) is a cycle, hence absent, not a rejection: the usable
// fallback is linked.
func TestDelegationLayout_TwoLinkLoopFallsBack(t *testing.T) {
	t.Parallel()
	runner := &mockCommandRunner{checkResult: true, captureResult: "1.2.0"}
	installer, runtimesDir := newTestInstaller(t, runner)
	binDir := filepath.Join(runtimesDir, "bin")
	root := filepath.Join(runtimesDir, "mock")
	stableLua := filepath.Join(root, "stable", "bin", "lua")
	require.NoError(t, os.MkdirAll(filepath.Dir(stableLua), 0755))
	want := writeLayoutBin(t, filepath.Join(root, "1.2.0"), "lua", "1.2.0")
	require.NoError(t, os.MkdirAll(binDir, 0755))
	require.NoError(t, os.Symlink(stableLua, filepath.Join(binDir, "lua")))
	require.NoError(t, os.Symlink(filepath.Join(binDir, "lua"), stableLua))
	_, err := os.Stat(stableLua)
	require.ErrorIs(t, err, syscall.ELOOP, "precondition: the two links form a loop")

	rt := newLayoutSpec(binDir, "stable", []string{"lua"}, func(s *resource.RuntimeSpec) {
		s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
	})
	state, err := installer.Install(context.Background(), rt, "mock")
	require.NoError(t, err, "a cycle through binDir/lua is absent; the fallback holds lua")
	assert.Equal(t, want, readLink(t, filepath.Join(binDir, "lua")), "linked from the fallback")
	assert.Equal(t, filepath.Join(root, "1.2.0"), state.InstallPath)
}

// H4: a primary rejected after bootstrap, after check, or by checkBin in
// candidates carries the same reason-specific hint as one rejected before
// the commands (escaping entry named; otherwise inspect).
func TestDelegationLayout_HintsAfterCommands(t *testing.T) {
	t.Parallel()

	// escapeChannels makes root/channels a symlink to outside, which holds
	// stable/bin/lua, so root/channels/stable leaves the root through
	// root/channels.
	escapeChannels := func(t *testing.T, root string) {
		t.Helper()
		outside := t.TempDir()
		writeLayoutBin(t, filepath.Join(outside, "stable"), "lua", "evil")
		require.NoError(t, os.MkdirAll(root, 0755))
		require.NoError(t, os.Symlink(outside, filepath.Join(root, "channels")))
	}

	t.Run("bootstrap making a parent of the primary escape: the hint names that parent", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		root := filepath.Join(runtimesDir, "mock")
		runner.onExecute = func([]string, command.Vars) { escapeChannels(t, root) }

		state, err := installer.Install(context.Background(),
			newLayoutSpec(filepath.Join(runtimesDir, "bin"), "channels/stable", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Empty(t, runner.checkCalls, "check must not run")
		assert.Contains(t, err.Error(), "after bootstrap")
		assertEscapeHint(t, err, filepath.Join(root, "channels"))
	})

	t.Run("bootstrap making the primary a regular file: inspect, not a directory", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		runner.onExecute = func(_ []string, vars command.Vars) {
			writeFile(t, command.InstallDirOf(vars), "a file")
		}

		state, err := installer.Install(context.Background(),
			newLayoutSpec(filepath.Join(runtimesDir, "bin"), "1.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Empty(t, runner.checkCalls, "check must not run")
		assert.Contains(t, err.Error(), "after bootstrap")
		assertInspectHint(t, err, runtimesDir, `(?i)inspect <runtimesDir>/mock/1\.0\.0, it is not a directory`)
	})

	t.Run("check making a parent of the primary escape: the hint names that parent", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		root := filepath.Join(runtimesDir, "mock")
		runner.onCheck = func([]string, command.Vars) { escapeChannels(t, root) }

		state, err := installer.Install(context.Background(),
			newLayoutSpec(binDir, "channels/stable", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		require.Len(t, runner.checkCalls, 1, "check ran")
		assert.Contains(t, err.Error(), "after check")
		assertEscapeHint(t, err, filepath.Join(root, "channels"))
		_, err = os.Lstat(filepath.Join(binDir, "lua"))
		assert.True(t, os.IsNotExist(err), "no link is written")
	})

	t.Run("primary whose bin/ leads outside the root: the hint names bin/", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")
		dir := filepath.Join(runtimesDir, "mock", "2.0.0")
		outside := t.TempDir()
		writeLayoutBin(t, outside, "lua", "evil")
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(outside, "bin"), filepath.Join(dir, "bin")))

		state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
		require.Error(t, err)
		assert.Nil(t, state)
		assertEscapeHint(t, err, filepath.Join(dir, "bin"))
		_, err = os.Lstat(filepath.Join(binDir, "lua"))
		assert.True(t, os.IsNotExist(err), "no link is written")
	})
}

// E3 / B3 pin: the reresolve after check is load-bearing. check replaces
// runtimesDir/<name> (a real directory after bootstrap) with a symlink to the
// runtime's own store: the root then resolves elsewhere, and only resolving it
// again after check lets the primary (in the store) be linked. Without that
// reresolve the stale realRoot rejects the primary when linking.
func TestDelegationLayout_RecheckAfterCheckFollowsMovedRoot(t *testing.T) {
	t.Parallel()
	runner := &mockCommandRunner{checkResult: true}
	installer, runtimesDir := newTestInstaller(t, runner)
	binDir := filepath.Join(runtimesDir, "bin")
	root := filepath.Join(runtimesDir, "mock")
	store := filepath.Join(t.TempDir(), "store")
	runner.onExecute = func(_ []string, vars command.Vars) {
		writeLayoutBin(t, command.InstallDirOf(vars), "lua", "1.0.0")
	}
	runner.onCheck = func([]string, command.Vars) {
		require.NoError(t, os.Rename(root, store))
		require.NoError(t, os.Symlink(store, root))
	}

	ctx := executor.WithAction(context.Background(), resource.ActionInstall)
	state, err := installer.Install(ctx, newLayoutSpec(binDir, "1.0.0", []string{"lua"}), "mock")
	require.Len(t, runner.checkCalls, 1, "check ran")
	if err != nil {
		// The design allows rejecting the moved layout, but then as the
		// recheck after check, not as a stale-root failure while linking.
		assert.Contains(t, err.Error(), "after check")
		return
	}
	assert.Equal(t, filepath.Join(root, "1.0.0", "bin", "lua"), readLink(t, filepath.Join(binDir, "lua")))
	assert.Equal(t, filepath.Join(root, "1.0.0"), state.InstallPath)
}

// H6: the hop-limit error of resolveDir wraps syscall.ELOOP, like the
// kernel's error for the same condition.
func TestResolveDir_HopLimitIsELOOP(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	require.NoError(t, os.Symlink(b, a))
	require.NoError(t, os.Symlink(a, b))

	_, err := resolveDir(filepath.Join(a, "x"))
	require.Error(t, err)
	assert.ErrorIs(t, err, syscall.ELOOP)
}
