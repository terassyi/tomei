package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// I-3 (#319 design r4): a managed link is replaced atomically: a temporary
// link binDir/.<b>.tomei-<random> is created and renamed over binDir/<b>; on
// failure the old link stays and no temporary entry is left.
//
// symlinkFunc is the seam through which the delegation layout creates
// symlinks (os.Symlink in production). This test swaps it, so it is not
// parallel; parallel tests of this package only start after it has finished.
func TestDelegationLayout_AtomicRelink(t *testing.T) {
	runner := &mockCommandRunner{checkResult: true}
	installer, runtimesDir := newTestInstaller(t, runner)
	binDir := filepath.Join(runtimesDir, "bin")
	oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
	writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")
	require.NoError(t, os.MkdirAll(binDir, 0755))
	require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))

	injected := errors.New("injected symlink failure")
	orig := symlinkFunc
	symlinkFunc = func(string, string) error { return injected }
	t.Cleanup(func() { symlinkFunc = orig })

	state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
	require.Error(t, err)
	require.ErrorIs(t, err, injected, "the relink must create the new link through symlinkFunc")
	assert.Nil(t, state)

	assert.Equal(t, oldBin, readLink(t, filepath.Join(binDir, "lua")), "the old link must stay")
	content, err := os.ReadFile(filepath.Join(binDir, "lua"))
	require.NoError(t, err, "binDir/lua must still resolve")
	assert.Equal(t, "1.0.0", string(content))

	entries, err := os.ReadDir(binDir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".lua.tomei-"), "temporary entry %s must not be left", e.Name())
	}
}

// TestDelegationLayout_AtomicRelink_RenameFails swaps renameFunc (the seam
// through which the relink renames the temporary link over binDir/<b>,
// os.Rename in production), so it is not parallel.
func TestDelegationLayout_AtomicRelink_RenameFails(t *testing.T) {
	runner := &mockCommandRunner{checkResult: true}
	installer, runtimesDir := newTestInstaller(t, runner)
	binDir := filepath.Join(runtimesDir, "bin")
	oldBin := writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "1.0.0"), "lua", "1.0.0")
	writeLayoutBin(t, filepath.Join(runtimesDir, "mock", "2.0.0"), "lua", "2.0.0")
	require.NoError(t, os.MkdirAll(binDir, 0755))
	require.NoError(t, os.Symlink(oldBin, filepath.Join(binDir, "lua")))

	injected := errors.New("injected rename failure")
	orig := renameFunc
	renameFunc = func(string, string) error { return injected }
	t.Cleanup(func() { renameFunc = orig })

	state, err := installer.Install(context.Background(), newLayoutSpec(binDir, "2.0.0", []string{"lua"}), "mock")
	require.Error(t, err)
	require.ErrorIs(t, err, injected, "the relink must rename the temporary link through renameFunc")
	assert.Nil(t, state)

	assert.Equal(t, oldBin, readLink(t, filepath.Join(binDir, "lua")), "the old link must stay")
	content, err := os.ReadFile(filepath.Join(binDir, "lua"))
	require.NoError(t, err, "binDir/lua must still resolve")
	assert.Equal(t, "1.0.0", string(content))

	entries, err := os.ReadDir(binDir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".lua.tomei-"), "temporary entry %s must not be left", e.Name())
	}
}
