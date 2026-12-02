package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/terassyi/tomei/internal/checksum"
	"github.com/terassyi/tomei/internal/installer/command"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/executor"
	"github.com/terassyi/tomei/internal/installer/resolve"
	"github.com/terassyi/tomei/internal/resource"
)

func TestNewInstaller(t *testing.T) {
	t.Parallel()
	downloader := download.NewDownloader()
	installer := NewInstaller(downloader, "/runtimes")

	assert.NotNil(t, installer)
	assert.Equal(t, "/runtimes", installer.runtimesDir)
}

func TestInstaller_Install(t *testing.T) {
	t.Parallel()
	// Create a mock runtime tarball with a top-level directory
	binContent := []byte("#!/bin/sh\necho 'mock runtime'\n")
	tarGzContent := createRuntimeTarGz(t, "myruntime", []mockBinary{
		{name: "mybin", content: binContent},
		{name: "mybin2", content: binContent},
	})
	archiveHash := sha256sum(tarGzContent)

	t.Run("successful install with BinDir", func(t *testing.T) {
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstaller(dl, runtimesDir)

		runtime := &resource.Runtime{
			BaseResource: resource.BaseResource{
				APIVersion:   resource.GroupVersion,
				ResourceKind: resource.KindRuntime,
				Metadata:     resource.Metadata{Name: "myruntime"},
			},
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "1.0.0",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.0.0.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:    []string{"mybin", "mybin2"},
				BinDir:      binDir, // Explicit BinDir
				ToolBinPath: "~/myruntime/bin",
				Env: map[string]string{
					"MY_RUNTIME_HOME": "~/.local/share/tomei/runtimes/myruntime/1.0.0",
				},
			},
		}

		state, err := installer.Install(context.Background(), runtime, "myruntime")
		require.NoError(t, err)

		// Verify state
		assert.Equal(t, resource.InstallTypeDownload, state.Type)
		assert.Equal(t, "1.0.0", state.Version)
		assert.Equal(t, checksum.Digest(archiveHash), state.Digest)
		assert.Contains(t, state.InstallPath, "myruntime/1.0.0")
		assert.Equal(t, []string{"mybin", "mybin2"}, state.Binaries)
		assert.Equal(t, binDir, state.BinDir)
		// ToolBinPath and Env values should have ~ expanded
		home, _ := os.UserHomeDir()
		assert.Equal(t, filepath.Join(home, "myruntime/bin"), state.ToolBinPath)
		assert.Equal(t, filepath.Join(home, ".local/share/tomei/runtimes/myruntime/1.0.0"), state.Env["MY_RUNTIME_HOME"])

		// Verify install directory exists
		assert.DirExists(t, state.InstallPath)

		// Verify binaries exist
		assert.FileExists(t, filepath.Join(state.InstallPath, "bin", "mybin"))
		assert.FileExists(t, filepath.Join(state.InstallPath, "bin", "mybin2"))

		// Verify symlinks in BinDir
		link1, err := os.Readlink(filepath.Join(binDir, "mybin"))
		require.NoError(t, err)
		assert.Contains(t, link1, "mybin")

		link2, err := os.Readlink(filepath.Join(binDir, "mybin2"))
		require.NoError(t, err)
		assert.Contains(t, link2, "mybin2")
	})

	t.Run("successful install with ToolBinPath as default BinDir", func(t *testing.T) {
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		toolBinDir := filepath.Join(tmpDir, "toolbin")

		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstaller(dl, runtimesDir)

		runtime := &resource.Runtime{
			BaseResource: resource.BaseResource{
				APIVersion:   resource.GroupVersion,
				ResourceKind: resource.KindRuntime,
				Metadata:     resource.Metadata{Name: "myruntime"},
			},
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "1.0.0",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.0.0.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:    []string{"mybin", "mybin2"},
				ToolBinPath: toolBinDir, // No BinDir, should use ToolBinPath
			},
		}

		state, err := installer.Install(context.Background(), runtime, "myruntime")
		require.NoError(t, err)

		// BinDir should be ToolBinPath
		assert.Equal(t, toolBinDir, state.BinDir)

		// Verify symlinks in ToolBinPath
		link1, err := os.Readlink(filepath.Join(toolBinDir, "mybin"))
		require.NoError(t, err)
		assert.Contains(t, link1, "mybin")
	})

	t.Run("already installed", func(t *testing.T) {
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")

		// Pre-create the install directory with a fake binary
		installPath := filepath.Join(runtimesDir, "myruntime", "1.0.0")
		require.NoError(t, os.MkdirAll(filepath.Join(installPath, "bin"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installPath, "bin", "mybin"), []byte("v1.0.0"), 0755))

		binDir := filepath.Join(tmpDir, "bin")

		installer := NewInstaller(download.NewDownloader(), runtimesDir)

		runtime := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "1.0.0",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.0.0.tar.gz",
				},
				Binaries: []string{"mybin"},
				BinDir:   binDir,
			},
		}

		state, err := installer.Install(context.Background(), runtime, "myruntime")
		require.NoError(t, err)
		assert.Equal(t, installPath, state.InstallPath)

		// Verify symlink was created even though download was skipped
		linkPath := filepath.Join(binDir, "mybin")
		target, err := os.Readlink(linkPath)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(installPath, "bin", "mybin"), target)
	})

	t.Run("already installed rebuilds symlinks on version switch", func(t *testing.T) {
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		// Pre-create two version directories with fake binaries
		for _, ver := range []string{"1.0.0", "2.0.0"} {
			installPath := filepath.Join(runtimesDir, "myruntime", ver)
			require.NoError(t, os.MkdirAll(filepath.Join(installPath, "bin"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(installPath, "bin", "mybin"), []byte("v"+ver), 0755))
		}

		// Create initial symlink pointing to 2.0.0
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(
			filepath.Join(runtimesDir, "myruntime", "2.0.0", "bin", "mybin"),
			filepath.Join(binDir, "mybin"),
		))

		installer := NewInstaller(download.NewDownloader(), runtimesDir)

		// Install (downgrade) to 1.0.0 — directory already exists
		runtime := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "1.0.0",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.0.0.tar.gz",
				},
				Binaries: []string{"mybin"},
				BinDir:   binDir,
			},
		}

		state, err := installer.Install(context.Background(), runtime, "myruntime")
		require.NoError(t, err)
		assert.Equal(t, "1.0.0", state.Version)

		// Verify symlink now points to 1.0.0
		linkPath := filepath.Join(binDir, "mybin")
		target, err := os.Readlink(linkPath)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(runtimesDir, "myruntime", "1.0.0", "bin", "mybin"), target)
	})

	t.Run("delegation basic", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Commands = &resource.CommandsSpec{
				Install: []string{"tool-install {{.Name}}"},
			}
		})

		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, resource.InstallTypeDelegation, state.Type)
		assert.Equal(t, "1.0.0", state.Version)
		assert.Equal(t, resource.VersionExact, state.VersionKind)
		assert.Equal(t, "1.0.0", state.SpecVersion)
		assert.Equal(t, binDir, state.ToolBinPath)
		assert.Equal(t, []string{"remove-cmd"}, state.RemoveCommand)
		assert.NotNil(t, state.Commands)

		// Verify install command was called
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, []string{"install-cmd {{.Version}}"}, runner.executeWithEnvCalls[0].cmds)
		assert.Equal(t, "1.0.0", runner.executeWithEnvCalls[0].vars.Version)

		// Verify check command was called with version
		require.Len(t, runner.checkCalls, 1)
		assert.Equal(t, []string{"check-cmd"}, runner.checkCalls[0].cmds)
		assert.Equal(t, "1.0.0", runner.checkCalls[0].vars.Version)
	})

	t.Run("delegation with ResolveVersion", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{captureResult: "1.83.0", checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "1.83.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "stable", state.SpecVersion)

		// Verify resolve was called before bootstrap and again after it (#308)
		require.Len(t, runner.captureCalls, 2)
		assert.Equal(t, []string{"resolve-cmd"}, runner.captureCalls[0].cmds)
		assert.Equal(t, []string{"resolve-cmd"}, runner.captureCalls[1].cmds)

		// Bootstrap receives the declared alias/channel, not the resolved concrete
		// version — so delegation tools that manage their own channels update the
		// channel rather than pin to a frozen version.
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, "stable", runner.executeWithEnvCalls[0].vars.Version)

		// Check likewise operates on the declared version.
		require.Len(t, runner.checkCalls, 1)
		assert.Equal(t, "stable", runner.checkCalls[0].vars.Version)
	})

	t.Run("delegation install calls resolveVersion", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{captureResult: "1.83.0", checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		// resolveVersion is called regardless of action (including first install)
		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "1.83.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "stable", state.SpecVersion)

		// resolveVersion IS called on install, before and after bootstrap (#308)
		require.Len(t, runner.captureCalls, 2)
		assert.Equal(t, []string{"resolve-cmd"}, runner.captureCalls[0].cmds)
		assert.Equal(t, []string{"resolve-cmd"}, runner.captureCalls[1].cmds)

		// install command receives the declared alias/channel, not the resolved version
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, "stable", runner.executeWithEnvCalls[0].vars.Version)
	})

	t.Run("delegation upgrade calls resolveVersion", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{captureResult: "1.83.0", checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "1.83.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)

		// resolveVersion IS called on upgrade, before and after bootstrap (#308)
		require.Len(t, runner.captureCalls, 2)
		assert.Equal(t, []string{"resolve-cmd"}, runner.captureCalls[0].cmds)
		assert.Equal(t, []string{"resolve-cmd"}, runner.captureCalls[1].cmds)
	})

	t.Run("delegation records the version resolved after bootstrap", func(t *testing.T) {
		t.Parallel()
		// The resolver reports the pre-update version before bootstrap and the
		// version the update moved to afterwards (e.g. rustup update stable:
		// 1.0.0 -> 2.0.0). State must record the post-bootstrap value so the
		// engine sees a version change and taintOnUpgrade fires (#308).
		runner := &mockCommandRunner{
			captureSeq:  []captureResponse{{out: "1.0.0"}, {out: "2.0.0"}},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Env = map[string]string{"MOCK_TOOLCHAIN": "/opt/mock/{{.Version}}"}
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "2.0.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "stable", state.SpecVersion)
		require.Len(t, runner.captureCalls, 2)

		// The update itself still receives the declared alias (#291), and its
		// env is expanded with the version known before bootstrap.
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, []string{"update-cmd {{.Version}}"}, runner.executeWithEnvCalls[0].cmds)
		assert.Equal(t, "stable", runner.executeWithEnvCalls[0].vars.Version)
		assert.Equal(t, "/opt/mock/1.0.0", runner.executeWithEnvCalls[0].env["MOCK_TOOLCHAIN"])

		// The env recorded in state (used by later tool commands) follows the
		// installed version.
		assert.Equal(t, "/opt/mock/2.0.0", state.Env["MOCK_TOOLCHAIN"])
	})

	t.Run("delegation keeps the pre-bootstrap version when re-resolution fails", func(t *testing.T) {
		t.Parallel()
		// A failed post-bootstrap resolution must not fail an update that
		// otherwise succeeded: warn and record what was known before bootstrap.
		runner := &mockCommandRunner{
			captureSeq: []captureResponse{
				{out: "1.0.0"},
				{err: fmt.Errorf("resolve failed after update")},
			},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		require.Len(t, runner.captureCalls, 2)
		assert.Equal(t, "1.0.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "stable", state.SpecVersion)
	})

	t.Run("delegation first install records the version resolved after bootstrap", func(t *testing.T) {
		t.Parallel()
		// Clean machine: the resolver fails before bootstrap (no binary yet) and
		// succeeds afterwards. State records the installed version as alias.
		runner := &mockCommandRunner{
			captureSeq: []captureResponse{
				{err: fmt.Errorf("command not found")},
				{out: "1.0.0"},
			},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionInstall)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		require.Len(t, runner.captureCalls, 2)
		assert.Equal(t, "1.0.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "stable", state.SpecVersion)

		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, "stable", runner.executeWithEnvCalls[0].vars.Version)
	})

	t.Run("delegation check fails", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: false}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Bootstrap.Install = []string{"install-cmd"}
			s.Bootstrap.Remove = nil
		})

		_, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bootstrap check failed")
	})

	t.Run("delegation check receives Version template variable", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "1.22.0"
			s.Bootstrap.Check = []string{"myruntime --version | grep {{.Version}}"}
			s.Bootstrap.Remove = nil
		})

		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)
		assert.Equal(t, "1.22.0", state.Version)

		// Verify check command receives version in vars
		require.Len(t, runner.checkCalls, 1)
		assert.Equal(t, []string{"myruntime --version | grep {{.Version}}"}, runner.checkCalls[0].cmds)
		assert.Equal(t, "1.22.0", runner.checkCalls[0].vars.Version)
	})

	t.Run("delegation upgrade falls back to spec version when resolve fails before bootstrap", func(t *testing.T) {
		t.Parallel()
		// The resolver fails both before and after bootstrap (e.g. a GNU-only
		// `grep -oP` resolver on macOS). The update must still run with the
		// declared alias instead of failing before bootstrap; the version is
		// resolved again after bootstrap anyway.
		runner := &mockCommandRunner{captureErr: fmt.Errorf("command failed: exit 1"), checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, []string{"update-cmd {{.Version}}"}, runner.executeWithEnvCalls[0].cmds)
		assert.Equal(t, "stable", runner.executeWithEnvCalls[0].vars.Version)

		assert.Equal(t, "stable", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "stable", state.SpecVersion)
	})

	t.Run("delegation upgrade records the post-bootstrap version when only the pre-bootstrap resolve fails", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{
			captureSeq: []captureResponse{
				{err: fmt.Errorf("command failed: exit 1")},
				{out: "2.0.0"},
			},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, "stable", runner.executeWithEnvCalls[0].vars.Version)
		assert.Equal(t, "2.0.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
	})

	t.Run("delegation install falls back to spec version when resolve fails", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{captureErr: fmt.Errorf("command not found"), checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.Bootstrap.ResolveVersion = []string{"binary --version"}
			s.Bootstrap.Remove = nil
		})

		// On first install, resolveVersion failure (before and after bootstrap)
		// falls back to spec.Version. A non-numeric, non-latest spec version is
		// an alias, so it is recorded as such and stays selectable by
		// --update-runtimes (#309).
		ctx := executor.WithAction(context.Background(), resource.ActionInstall)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "stable", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "stable", state.SpecVersion)

		// install command receives spec version directly
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, "stable", runner.executeWithEnvCalls[0].vars.Version)
	})

	t.Run("delegation install falls back to latest when resolve fails for latest", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{captureErr: fmt.Errorf("command not found"), checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "latest"
			s.Bootstrap.ResolveVersion = []string{"binary --version"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionInstall)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "latest", state.Version)
		assert.Equal(t, resource.VersionLatest, state.VersionKind)
	})

	t.Run("delegation install command fails", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{executeErr: fmt.Errorf("command failed: install error")}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Bootstrap.Install = []string{"install-cmd"}
			s.Bootstrap.Remove = nil
		})

		_, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bootstrap install failed")
	})

	t.Run("delegation with http-text resolveVersion", func(t *testing.T) {
		t.Parallel()

		// Start a mock HTTP server that returns a version string. A second
		// request would see a newer upstream release.
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if hits.Add(1) == 1 {
				fmt.Fprintln(w, "latest: v1.42.0")
				return
			}
			fmt.Fprintln(w, "latest: v1.43.0")
		}))
		defer srv.Close()

		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		installer.SetHTTPClient(srv.Client())
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "latest"
			s.Bootstrap.ResolveVersion = []string{fmt.Sprintf("http-text:%s:v([0-9.]+)", srv.URL)}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "1.42.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "latest", state.SpecVersion)

		// Bootstrap receives the declared alias ("latest"), not the resolved version;
		// state still records the resolved concrete version above.
		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, "latest", runner.executeWithEnvCalls[0].vars.Version)

		// Verify no shell capture was called (resolved via http-text, not ExecuteCapture)
		assert.Empty(t, runner.captureCalls, "http-text resolver should not use ExecuteCapture")

		// A network resolver reports upstream, not what bootstrap installed, so
		// it is not queried again after bootstrap.
		assert.Equal(t, int32(1), hits.Load(), "http-text resolver must be queried once")
	})

	t.Run("delegation with github-release resolveVersion is not re-resolved after bootstrap", func(t *testing.T) {
		t.Parallel()

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			tag := "v1.42.0"
			if hits.Add(1) > 1 {
				tag = "v1.43.0"
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"tag_name":%q}`, tag)
		}))
		defer srv.Close()

		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		installer.resolver = resolve.NewResolver(runner, srv.Client(), resolve.WithGitHubBaseURL(srv.URL))
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "latest"
			s.Bootstrap.ResolveVersion = []string{"github-release:example/mock:v"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "1.42.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, int32(1), hits.Load(), "github-release resolver must be queried once")
	})

	t.Run("delegation missing bootstrap", func(t *testing.T) {
		t.Parallel()
		installer, runtimesDir := newTestInstaller(t, &mockCommandRunner{})
		binDir := filepath.Join(runtimesDir, "bin")

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:        resource.InstallTypeDelegation,
				Version:     "1.0.0",
				ToolBinPath: binDir,
			},
		}

		_, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bootstrap is required")
	})

	t.Run("missing source URL", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		installer := NewInstaller(download.NewDownloader(), tmpDir)

		runtime := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:        resource.InstallTypeDownload,
				Version:     "1.0.0",
				Source:      &resource.DownloadSource{},
				ToolBinPath: "~/bin",
			},
		}

		_, err := installer.Install(context.Background(), runtime, "myruntime")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "source.url is required")
	})
}

func TestInstaller_DelegationUpdateCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		update   []string
		action   resource.ActionType
		wantCmds []string
	}{
		{
			name:     "ActionInstall uses install even with update configured",
			update:   []string{"update-cmd {{.Version}}"},
			action:   resource.ActionInstall,
			wantCmds: []string{"install-cmd {{.Version}}"},
		},
		{
			name:     "ActionUpgrade uses update when configured",
			update:   []string{"update-cmd {{.Version}}"},
			action:   resource.ActionUpgrade,
			wantCmds: []string{"update-cmd {{.Version}}"},
		},
		{
			name:     "ActionReinstall uses update when configured",
			update:   []string{"update-cmd {{.Version}}"},
			action:   resource.ActionReinstall,
			wantCmds: []string{"update-cmd {{.Version}}"},
		},
		{
			name:     "ActionUpgrade falls back to install without update",
			update:   nil,
			action:   resource.ActionUpgrade,
			wantCmds: []string{"install-cmd {{.Version}}"},
		},
		{
			name:     "zero-value action defaults to install",
			update:   []string{"update-cmd {{.Version}}"},
			action:   "",
			wantCmds: []string{"install-cmd {{.Version}}"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{checkResult: true}
			installer, runtimesDir := newTestInstaller(t, runner)
			binDir := filepath.Join(runtimesDir, "bin")

			rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
				s.Bootstrap.Update = tt.update
				s.Bootstrap.Remove = nil
			})

			ctx := context.Background()
			if tt.action != "" {
				ctx = executor.WithAction(ctx, tt.action)
			}

			state, err := installer.Install(ctx, rt, "mock")
			require.NoError(t, err)

			assert.Equal(t, resource.InstallTypeDelegation, state.Type)
			assert.Equal(t, "1.0.0", state.Version)

			// Verify the correct command was executed
			require.Len(t, runner.executeWithEnvCalls, 1)
			assert.Equal(t, tt.wantCmds, runner.executeWithEnvCalls[0].cmds)
		})
	}
}

func TestInstaller_DelegationUpdateCommand_ErrorMessage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		update    []string
		action    resource.ActionType
		wantError string
	}{
		{
			name:      "install error says bootstrap install",
			action:    resource.ActionInstall,
			wantError: "bootstrap install failed",
		},
		{
			name:      "update error says bootstrap update",
			update:    []string{"update-cmd"},
			action:    resource.ActionUpgrade,
			wantError: "bootstrap update failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{executeErr: fmt.Errorf("command failed")}
			installer, runtimesDir := newTestInstaller(t, runner)
			binDir := filepath.Join(runtimesDir, "bin")

			rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
				s.Bootstrap.Install = []string{"install-cmd"}
				s.Bootstrap.Update = tt.update
				s.Bootstrap.Remove = nil
			})

			ctx := executor.WithAction(context.Background(), tt.action)
			_, err := installer.Install(ctx, rt, "mock")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestInstaller_Remove(t *testing.T) {
	t.Parallel()
	t.Run("successful remove with BinDir", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		// Create mock runtime installation
		installPath := filepath.Join(runtimesDir, "myruntime", "1.0.0")
		require.NoError(t, os.MkdirAll(filepath.Join(installPath, "bin"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installPath, "bin", "mybin"), []byte("binary"), 0755))

		// Create symlink
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(installPath, "bin", "mybin"), filepath.Join(binDir, "mybin")))

		installer := NewInstaller(download.NewDownloader(), runtimesDir)

		state := &resource.RuntimeState{
			Version:     "1.0.0",
			InstallPath: installPath,
			Binaries:    []string{"mybin"},
			BinDir:      binDir,
		}

		err := installer.Remove(context.Background(), state, "myruntime")
		require.NoError(t, err)

		// Verify removal
		assert.NoDirExists(t, installPath)
		assert.NoFileExists(t, filepath.Join(binDir, "mybin"))
	})

	t.Run("delegation remove with command", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, _ := newTestInstaller(t, runner)

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			RemoveCommand: []string{"remove-cmd"},
			Env:           map[string]string{"KEY": "val"},
		}

		err := installer.Remove(context.Background(), st, "mock")
		require.NoError(t, err)

		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, []string{"remove-cmd"}, runner.executeWithEnvCalls[0].cmds)
		assert.Equal(t, map[string]string{"KEY": "val"}, runner.executeWithEnvCalls[0].env)
	})

	t.Run("delegation remove without command", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, _ := newTestInstaller(t, runner)

		st := &resource.RuntimeState{
			Type:    resource.InstallTypeDelegation,
			Version: "1.0.0",
		}

		err := installer.Remove(context.Background(), st, "mock")
		require.NoError(t, err)
		assert.Empty(t, runner.executeWithEnvCalls) // No command executed
	})

	t.Run("delegation remove command fails", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{executeErr: fmt.Errorf("remove failed")}
		installer, _ := newTestInstaller(t, runner)

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			RemoveCommand: []string{"remove-cmd"},
		}

		err := installer.Remove(context.Background(), st, "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bootstrap remove failed")
	})

	t.Run("successful remove without BinDir", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")

		// Create mock runtime installation
		installPath := filepath.Join(runtimesDir, "myruntime", "1.0.0")
		require.NoError(t, os.MkdirAll(filepath.Join(installPath, "bin"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installPath, "bin", "mybin"), []byte("binary"), 0755))

		installer := NewInstaller(download.NewDownloader(), runtimesDir)

		state := &resource.RuntimeState{
			Version:     "1.0.0",
			InstallPath: installPath,
			Binaries:    []string{"mybin"},
			BinDir:      "", // No symlinks were created
		}

		err := installer.Remove(context.Background(), state, "myruntime")
		require.NoError(t, err)

		// Verify removal of install path
		assert.NoDirExists(t, installPath)
	})
}

func TestInstaller_DelegationSymlinks(t *testing.T) {
	t.Parallel()

	t.Run("creates symlinks when binaries missing from binDir", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "ext-bin")

		// Create binaries in runtimesDir/mock/1.0.0/bin/ (simulating bootstrap output)
		binContent := []byte("#!/bin/sh\necho mock\n")
		installBinDir := filepath.Join(runtimesDir, "mock", "1.0.0", "bin")
		require.NoError(t, os.MkdirAll(installBinDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installBinDir, "lua"), binContent, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installBinDir, "luac"), binContent, 0755))

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"lua", "luac"}
			s.Bootstrap.Install = []string{"install-cmd"}
			s.Bootstrap.Remove = nil
		})

		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)

		// Verify state has installPath set
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "1.0.0"), state.InstallPath)
		assert.Equal(t, binDir, state.BinDir)

		// Verify symlinks were created
		for _, binary := range []string{"lua", "luac"} {
			linkPath := filepath.Join(binDir, binary)
			info, err := os.Lstat(linkPath)
			require.NoError(t, err)
			assert.NotZero(t, info.Mode()&os.ModeSymlink, "expected %s to be a symlink", binary)

			target, err := os.Readlink(linkPath)
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(installBinDir, binary), target)
		}
	})

	t.Run("symlinks point at the version resolved after bootstrap", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{
			captureSeq:  []captureResponse{{out: "1.0.0"}, {out: "2.0.0"}},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "ext-bin")

		// The update produced the 2.0.0 tree; nothing exists for 1.0.0.
		installBinDir := filepath.Join(runtimesDir, "mock", "2.0.0", "bin")
		require.NoError(t, os.MkdirAll(installBinDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installBinDir, "lua"), []byte("#!/bin/sh\n"), 0755))

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"lua"}
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "2.0.0", state.Version)
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "2.0.0"), state.InstallPath)
		target, err := os.Readlink(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(installBinDir, "lua"), target)
	})

	t.Run("symlinks fall back to the pre-bootstrap version directory", func(t *testing.T) {
		t.Parallel()
		// Alias first install of a custom runtime: resolution fails before
		// bootstrap, so bootstrap ran with (and laid out) the "stable" tree;
		// after bootstrap the version resolves to 1.0.0, for which no
		// directory exists. Symlinks must use the directory that exists.
		runner := &mockCommandRunner{
			captureSeq: []captureResponse{
				{err: fmt.Errorf("command not found")},
				{out: "1.0.0"},
			},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "ext-bin")

		installBinDir := filepath.Join(runtimesDir, "mock", "stable", "bin")
		require.NoError(t, os.MkdirAll(installBinDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installBinDir, "lua"), []byte("#!/bin/sh\n"), 0755))

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"lua"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionInstall)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "1.0.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "stable"), state.InstallPath)
		target, err := os.Readlink(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(installBinDir, "lua"), target)
	})

	t.Run("symlinks prefer the declared version directory over the pre-bootstrap version", func(t *testing.T) {
		t.Parallel()
		// Pre-bootstrap resolution succeeds (1.0.0), bootstrap lays out the
		// declared alias tree (mock/stable), and post-bootstrap resolution
		// returns 2.0.0. Neither resolved version has a directory; the
		// declared version's directory is used.
		runner := &mockCommandRunner{
			captureSeq:  []captureResponse{{out: "1.0.0"}, {out: "2.0.0"}},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "ext-bin")

		installBinDir := filepath.Join(runtimesDir, "mock", "stable", "bin")
		require.NoError(t, os.MkdirAll(installBinDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installBinDir, "lua"), []byte("#!/bin/sh\n"), 0755))

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"lua"}
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "2.0.0", state.Version)
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "stable"), state.InstallPath)
		target, err := os.Readlink(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(installBinDir, "lua"), target)
	})

	t.Run("upgrade relinks tomei-managed symlinks to the new version", func(t *testing.T) {
		t.Parallel()
		// binDir/lua is a symlink tomei created for 1.0.0, and its target
		// still exists. After an upgrade to 2.0.0 it must point at 2.0.0;
		// otherwise binDir keeps running the old runtime.
		runner := &mockCommandRunner{
			captureSeq:  []captureResponse{{out: "1.0.0"}, {out: "2.0.0"}},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "ext-bin")

		for _, ver := range []string{"1.0.0", "2.0.0"} {
			dir := filepath.Join(runtimesDir, "mock", ver, "bin")
			require.NoError(t, os.MkdirAll(dir, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "lua"), []byte("#!/bin/sh\necho "+ver+"\n"), 0755))
		}
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(runtimesDir, "mock", "1.0.0", "bin", "lua"), filepath.Join(binDir, "lua")))

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"lua"}
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Equal(t, "2.0.0", state.Version)
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "2.0.0"), state.InstallPath)
		target, err := os.Readlink(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(runtimesDir, "mock", "2.0.0", "bin", "lua"), target)
	})

	t.Run("upgrade leaves symlinks pointing outside runtimesDir untouched", func(t *testing.T) {
		t.Parallel()
		// A symlink that tomei did not create (it points outside
		// runtimesDir/<name>) is the tool's own layout and is kept.
		runner := &mockCommandRunner{
			captureSeq:  []captureResponse{{out: "1.0.0"}, {out: "2.0.0"}},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "ext-bin")

		external := filepath.Join(t.TempDir(), "toolchains", "lua")
		require.NoError(t, os.MkdirAll(filepath.Dir(external), 0755))
		require.NoError(t, os.WriteFile(external, []byte("#!/bin/sh\n"), 0755))
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(external, filepath.Join(binDir, "lua")))
		dir := filepath.Join(runtimesDir, "mock", "2.0.0", "bin")
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "lua"), []byte("#!/bin/sh\n"), 0755))

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"lua"}
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Empty(t, state.InstallPath)
		target, err := os.Readlink(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.Equal(t, external, target)
	})

	t.Run("upgrade leaves regular files in binDir untouched", func(t *testing.T) {
		t.Parallel()
		// e.g. rustup's ~/.cargo/bin/rustc: a real file placed by the tool.
		runner := &mockCommandRunner{
			captureSeq:  []captureResponse{{out: "1.0.0"}, {out: "2.0.0"}},
			checkResult: true,
		}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "ext-bin")

		require.NoError(t, os.MkdirAll(binDir, 0755))
		content := []byte("#!/bin/sh\necho proxy\n")
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "lua"), content, 0755))
		dir := filepath.Join(runtimesDir, "mock", "2.0.0", "bin")
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "lua"), []byte("#!/bin/sh\n"), 0755))

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "stable"
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"lua"}
			s.Bootstrap.Update = []string{"update-cmd {{.Version}}"}
			s.Bootstrap.ResolveVersion = []string{"resolve-cmd"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		state, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		assert.Empty(t, state.InstallPath)
		info, err := os.Lstat(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.Zero(t, info.Mode()&os.ModeSymlink, "regular file must not be replaced by a symlink")
		got, err := os.ReadFile(filepath.Join(binDir, "lua"))
		require.NoError(t, err)
		assert.Equal(t, content, got)
	})

	t.Run("skips symlinks when binaries already in binDir", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "cargo-bin")

		// Create binaries directly in binDir (Rust pattern: binDir = ~/.cargo/bin/)
		require.NoError(t, os.MkdirAll(binDir, 0755))
		binContent := []byte("#!/bin/sh\necho mock\n")
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "rustc"), binContent, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "cargo"), binContent, 0755))

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.Version = "1.83.0"
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"rustc", "cargo"}
			s.Bootstrap.Install = []string{"install-cmd"}
			s.Bootstrap.Remove = nil
		})

		state, err := installer.Install(context.Background(), rt, "rust")
		require.NoError(t, err)

		// Verify state has empty installPath (no symlinks created)
		assert.Empty(t, state.InstallPath)

		// Verify binDir files are still regular files (not symlinks)
		for _, binary := range []string{"rustc", "cargo"} {
			info, err := os.Lstat(filepath.Join(binDir, binary))
			require.NoError(t, err)
			assert.Zero(t, info.Mode()&os.ModeSymlink, "expected %s to be a regular file", binary)
		}
	})

	t.Run("skips symlinks when binaries list is empty", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.ToolBinPath = ""
			s.BinDir = binDir
			// Binaries intentionally nil
			s.Bootstrap.Install = []string{"install-cmd"}
			s.Bootstrap.Remove = nil
		})

		state, err := installer.Install(context.Background(), rt, "mock")
		require.NoError(t, err)
		assert.Empty(t, state.InstallPath)
	})

	t.Run("fails when binaries missing from both binDir and runtimesDir", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.ToolBinPath = ""
			s.BinDir = binDir
			s.Binaries = []string{"lua"}
			s.Bootstrap.Install = []string{"install-cmd"}
			s.Bootstrap.Remove = nil
		})

		_, err := installer.Install(context.Background(), rt, "mock")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
}

func TestInstaller_DelegationRemoveSymlinks(t *testing.T) {
	t.Parallel()

	t.Run("cleans up symlinks", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		// Create a real file to be the symlink target
		installBinDir := filepath.Join(runtimesDir, "mock", "1.0.0", "bin")
		require.NoError(t, os.MkdirAll(installBinDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installBinDir, "lua"), []byte("binary"), 0755))

		// Create symlink in binDir
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.Symlink(filepath.Join(installBinDir, "lua"), filepath.Join(binDir, "lua")))

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			Binaries:      []string{"lua"},
			BinDir:        binDir,
			RemoveCommand: []string{"remove-cmd"},
		}

		err := installer.Remove(context.Background(), st, "mock")
		require.NoError(t, err)

		// Verify symlink was removed
		assert.NoFileExists(t, filepath.Join(binDir, "lua"))
	})

	t.Run("preserves regular files", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		// Create regular file in binDir (like Rust's ~/.cargo/bin/rustc)
		require.NoError(t, os.MkdirAll(binDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "rustc"), []byte("binary"), 0755))

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.83.0",
			Binaries:      []string{"rustc"},
			BinDir:        binDir,
			RemoveCommand: []string{"remove-cmd"},
		}

		err := installer.Remove(context.Background(), st, "rust")
		require.NoError(t, err)

		// Regular file should still exist (not removed)
		assert.FileExists(t, filepath.Join(binDir, "rustc"))
	})

	t.Run("tolerates missing files", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		st := &resource.RuntimeState{
			Type:          resource.InstallTypeDelegation,
			Version:       "1.0.0",
			Binaries:      []string{"missing-binary"},
			BinDir:        binDir,
			RemoveCommand: []string{"remove-cmd"},
		}

		err := installer.Remove(context.Background(), st, "mock")
		require.NoError(t, err)
	})
}

func TestCreateSymlinks_SamePathGuard(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	// Set up installPath such that installPath/bin/binary == binDir/binary
	binDir := filepath.Join(tmpDir, "bin")
	installPath := tmpDir

	// Create the binary at installPath/bin/binary (which is the same as binDir/binary)
	require.NoError(t, os.MkdirAll(binDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "mybin"), []byte("binary"), 0755))

	installer := NewInstaller(download.NewDownloader(), tmpDir)

	err := installer.createSymlinks(installPath, []string{"mybin"}, binDir)
	require.NoError(t, err)

	// Binary should still be a regular file (not deleted or replaced with symlink)
	info, err := os.Lstat(filepath.Join(binDir, "mybin"))
	require.NoError(t, err)
	assert.Zero(t, info.Mode()&os.ModeSymlink, "expected binary to remain a regular file")
}

func TestFindExtractedRoot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		dirs      []string // directories to create
		files     []string // files to create
		wantIsDir bool     // true = expect a subdirectory, false = expect extractDir
		wantName  string   // expected subdirectory name (when wantIsDir is true)
	}{
		{
			name:      "single directory (Go pattern)",
			dirs:      []string{"go"},
			wantIsDir: true,
			wantName:  "go",
		},
		{
			name:  "flat binary (Deno pattern)",
			files: []string{"deno"},
		},
		{
			name:      "macOS ZIP (Bun pattern)",
			dirs:      []string{"bun-darwin-aarch64", "__MACOSX"},
			wantIsDir: true,
			wantName:  "bun-darwin-aarch64",
		},
		{
			name:      "sharkdp-style (bat pattern)",
			dirs:      []string{"bat-v0.26.0-x86_64"},
			files:     []string{"LICENSE", "README"},
			wantIsDir: true,
			wantName:  "bat-v0.26.0-x86_64",
		},
		{
			name:      "macOS ZIP + files",
			dirs:      []string{"myruntime", "__MACOSX"},
			files:     []string{"LICENSE"},
			wantIsDir: true,
			wantName:  "myruntime",
		},
		{
			name: "multiple real dirs",
			dirs: []string{"bin", "lib"},
		},
		{
			name:  "multiple dirs + files",
			dirs:  []string{"bin", "lib"},
			files: []string{"LICENSE"},
		},
		{
			name: "empty directory",
		},
		{
			name:      "hidden dir + real dir",
			dirs:      []string{".git", "myruntime"},
			wantIsDir: true,
			wantName:  "myruntime",
		},
		{
			name:  "files only",
			files: []string{"binary", "LICENSE"},
		},
		{
			name: "__MACOSX only",
			dirs: []string{"__MACOSX"},
		},
		{
			name:      "hidden file + real dir (existing regression)",
			dirs:      []string{"myruntime"},
			files:     []string{".hidden"},
			wantIsDir: true,
			wantName:  "myruntime",
		},
		{
			name: "multiple dirs (existing regression)",
			dirs: []string{"dir1", "dir2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()

			for _, d := range tt.dirs {
				require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, d), 0755))
			}
			for _, f := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, f), []byte{}, 0644))
			}

			root, err := findExtractedRoot(tmpDir)
			require.NoError(t, err)

			if tt.wantIsDir {
				assert.Equal(t, filepath.Join(tmpDir, tt.wantName), root)
			} else {
				assert.Equal(t, tmpDir, root)
			}
		})
	}
}

func TestIsOSMetadata(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "__MACOSX", input: "__MACOSX", want: true},
		{name: "regular name", input: "myruntime", want: false},
		{name: "lowercase __macosx", input: "__macosx", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, isOSMetadata(tt.input))
		})
	}
}

func TestFindBinary(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	// Create bin/mybin
	binDir := filepath.Join(tmpDir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "mybin"), []byte("binary"), 0755))

	// Create root-level binary
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "rootbin"), []byte("binary"), 0755))

	t.Run("find in bin directory", func(t *testing.T) {
		t.Parallel()
		path := findBinary(tmpDir, "mybin")
		assert.Equal(t, filepath.Join(tmpDir, "bin", "mybin"), path)
	})

	t.Run("find in root directory", func(t *testing.T) {
		t.Parallel()
		path := findBinary(tmpDir, "rootbin")
		assert.Equal(t, filepath.Join(tmpDir, "rootbin"), path)
	})

	t.Run("not found", func(t *testing.T) {
		t.Parallel()
		path := findBinary(tmpDir, "notexist")
		assert.Empty(t, path)
	})
}

func TestInstaller_Download_ResolveVersion(t *testing.T) {
	t.Parallel()
	binContent := []byte("#!/bin/sh\necho 'mock runtime'\n")
	tarGzContent := createRuntimeTarGz(t, "myruntime", []mockBinary{
		{name: "mybin", content: binContent},
	})
	archiveHash := sha256sum(tarGzContent)

	t.Run("download with resolveVersion success", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		runner := &mockCommandRunner{
			captureResult: "1.25.6",
		}
		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstallerWithRunner(dl, runtimesDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "latest",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.25.6.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:       []string{"mybin"},
				BinDir:         binDir,
				ToolBinPath:    "~/myruntime/bin",
				ResolveVersion: []string{"echo 1.25.6"},
			},
		}

		state, err := installer.Install(context.Background(), rt, "myruntime")
		require.NoError(t, err)

		assert.Equal(t, "1.25.6", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "latest", state.SpecVersion)
		assert.Contains(t, state.InstallPath, "myruntime/1.25.6")

		// Verify resolve was called
		require.Len(t, runner.captureCalls, 1)
		assert.Equal(t, []string{"echo 1.25.6"}, runner.captureCalls[0].cmds)
	})

	t.Run("download with resolveVersion failure", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()

		runner := &mockCommandRunner{
			captureErr: fmt.Errorf("command not found"),
		}
		installer := NewInstallerWithRunner(download.NewDownloader(), tmpDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "latest",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.0.0.tar.gz",
				},
				ToolBinPath:    "~/bin",
				ResolveVersion: []string{"bad-cmd"},
			},
		}

		_, err := installer.Install(context.Background(), rt, "myruntime")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to resolve version")
	})

	t.Run("download with resolveVersion returns empty", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()

		runner := &mockCommandRunner{
			captureResult: "",
		}
		installer := NewInstallerWithRunner(download.NewDownloader(), tmpDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "latest",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.0.0.tar.gz",
				},
				ToolBinPath:    "~/bin",
				ResolveVersion: []string{"echo ''"},
			},
		}

		_, err := installer.Install(context.Background(), rt, "myruntime")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty result")
	})

	t.Run("download with resolveVersion already installed", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		// Pre-create installed directory
		installPath := filepath.Join(runtimesDir, "myruntime", "1.25.6")
		require.NoError(t, os.MkdirAll(filepath.Join(installPath, "bin"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(installPath, "bin", "mybin"), binContent, 0755))

		runner := &mockCommandRunner{
			captureResult: "1.25.6",
		}
		installer := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "latest",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.25.6.tar.gz",
				},
				Binaries:       []string{"mybin"},
				BinDir:         binDir,
				ToolBinPath:    "~/myruntime/bin",
				ResolveVersion: []string{"echo 1.25.6"},
			},
		}

		state, err := installer.Install(context.Background(), rt, "myruntime")
		require.NoError(t, err)

		// Should skip download but still return correct state
		assert.Equal(t, "1.25.6", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, installPath, state.InstallPath)

		// Verify symlink was created
		linkPath := filepath.Join(binDir, "mybin")
		target, err := os.Readlink(linkPath)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(installPath, "bin", "mybin"), target)
	})

	t.Run("download with env template expansion", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		runner := &mockCommandRunner{
			captureResult: "1.25.6",
		}
		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstallerWithRunner(dl, runtimesDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "latest",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.25.6.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:       []string{"mybin"},
				BinDir:         binDir,
				ToolBinPath:    "~/myruntime/bin",
				ResolveVersion: []string{"echo 1.25.6"},
				Env: map[string]string{
					"MY_RUNTIME_HOME": "~/.local/share/tomei/runtimes/myruntime/{{.Version}}",
				},
			},
		}

		state, err := installer.Install(context.Background(), rt, "myruntime")
		require.NoError(t, err)

		// Env should have {{.Version}} expanded to resolved version, then ~ expanded
		home, _ := os.UserHomeDir()
		assert.Equal(t, filepath.Join(home, ".local/share/tomei/runtimes/myruntime/1.25.6"), state.Env["MY_RUNTIME_HOME"])
	})

	t.Run("download with github-release resolver", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		// Mock GitHub API via pure roundTripFunc (no httptest server)
		ghClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/repos/oven-sh/bun/releases/latest" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"tag_name":"bun-v1.2.3"}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}),
		}

		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstallerWithRunner(dl, runtimesDir, &mockCommandRunner{})
		installer.httpClient = ghClient

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "latest",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.2.3.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:       []string{"mybin"},
				BinDir:         binDir,
				ToolBinPath:    "~/bun/bin",
				ResolveVersion: []string{"github-release:oven-sh/bun:bun-v"},
			},
		}

		state, err := installer.Install(context.Background(), rt, "bun")
		require.NoError(t, err)

		assert.Equal(t, "1.2.3", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "latest", state.SpecVersion)
	})

	t.Run("download without resolveVersion uses spec version directly", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstaller(dl, runtimesDir)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "1.0.0",
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.0.0.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:    []string{"mybin"},
				BinDir:      binDir,
				ToolBinPath: "~/myruntime/bin",
				// No ResolveVersion — existing behavior
			},
		}

		state, err := installer.Install(context.Background(), rt, "myruntime")
		require.NoError(t, err)

		assert.Equal(t, "1.0.0", state.Version)
		assert.Equal(t, resource.VersionExact, state.VersionKind)
		assert.Equal(t, "1.0.0", state.SpecVersion)
	})
}

// TestInstaller_ResolveGitHubRelease tests GitHub release resolution through resolveVersion.
// The underlying logic is in the resolve package; this tests the integration path.
func TestInstaller_ResolveGitHubRelease(t *testing.T) {
	t.Parallel()

	t.Run("valid owner/repo with tagPrefix", func(t *testing.T) {
		t.Parallel()
		installer := NewInstallerWithRunner(download.NewDownloader(), t.TempDir(), &mockCommandRunner{})
		installer.httpClient = &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"tag_name": "bun-v1.2.3"}`)),
				}, nil
			}),
		}

		version, kind, err := installer.resolveVersion(context.Background(), "latest", []string{"github-release:oven-sh/bun:bun-v"})
		require.NoError(t, err)
		assert.Equal(t, "1.2.3", version)
		assert.Equal(t, resource.VersionAlias, kind)
	})

	t.Run("missing slash in owner/repo", func(t *testing.T) {
		t.Parallel()
		installer := NewInstallerWithRunner(download.NewDownloader(), t.TempDir(), &mockCommandRunner{})

		_, _, err := installer.resolveVersion(context.Background(), "latest", []string{"github-release:no-slash"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid github-release format")
	})
}

// TestInstaller_ResolveHTTPText tests HTTP text resolution through resolveVersion.
func TestInstaller_ResolveHTTPText(t *testing.T) {
	t.Parallel()

	t.Run("missing scheme separator", func(t *testing.T) {
		t.Parallel()
		installer := NewInstallerWithRunner(download.NewDownloader(), t.TempDir(), &mockCommandRunner{})

		_, _, err := installer.resolveVersion(context.Background(), "latest", []string{"http-text:not-a-url"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing ://")
	})

	t.Run("URL without regex part", func(t *testing.T) {
		t.Parallel()
		installer := NewInstallerWithRunner(download.NewDownloader(), t.TempDir(), &mockCommandRunner{})

		_, _, err := installer.resolveVersion(context.Background(), "latest", []string{"http-text:https://example.com/version"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected http-text:<URL>:<regex>")
	})
}

// TestResolveVersion tests the resolveVersion dispatch logic directly.
func TestResolveVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		version       string
		cmds          []string
		captureResult string
		captureErr    error
		wantVersion   string
		wantKind      resource.VersionKind
		wantErr       bool
		wantErrMsg    string
		wantNoCalls   bool
	}{
		{
			name:        "no resolveVersion returns spec version as-is",
			version:     "1.26.0",
			cmds:        nil,
			wantVersion: "1.26.0",
			wantKind:    resource.VersionExact,
		},
		{
			name:        "no resolveVersion with empty version returns VersionLatest",
			version:     "",
			cmds:        nil,
			wantVersion: "",
			wantKind:    resource.VersionLatest,
		},
		{
			name:          "exact version skips shell resolver",
			version:       "1.26.0",
			cmds:          []string{"echo should-not-run"},
			captureResult: "should-not-be-called",
			wantVersion:   "1.26.0",
			wantKind:      resource.VersionExact,
			wantNoCalls:   true,
		},
		{
			name:          "v-prefixed exact version skips resolver",
			version:       "v2.1.4",
			cmds:          []string{"echo should-not-run"},
			captureResult: "should-not-be-called",
			wantVersion:   "v2.1.4",
			wantKind:      resource.VersionExact,
			wantNoCalls:   true,
		},
		{
			name:        "exact version skips http-text resolver",
			version:     "2.6.10",
			cmds:        []string{"http-text:https://example.com/version:^v(.+)"},
			wantVersion: "2.6.10",
			wantKind:    resource.VersionExact,
		},
		{
			name:        "exact version skips github-release resolver",
			version:     "1.2.21",
			cmds:        []string{"github-release:oven-sh/bun:bun-v"},
			wantVersion: "1.2.21",
			wantKind:    resource.VersionExact,
		},
		{
			name:          "latest triggers shell resolver",
			version:       "latest",
			cmds:          []string{"echo 1.26.0"},
			captureResult: "1.26.0",
			wantVersion:   "1.26.0",
			wantKind:      resource.VersionAlias,
		},
		{
			name:          "stable triggers shell resolver",
			version:       "stable",
			cmds:          []string{"resolve-stable"},
			captureResult: "1.83.0",
			wantVersion:   "1.83.0",
			wantKind:      resource.VersionAlias,
		},
		{
			name:          "shell resolver returns empty error",
			version:       "latest",
			cmds:          []string{"echo ''"},
			captureResult: "",
			wantErr:       true,
			wantErrMsg:    "empty result",
		},
		{
			name:       "shell resolver command fails",
			version:    "latest",
			cmds:       []string{"bad-cmd"},
			captureErr: fmt.Errorf("command not found"),
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{
				captureResult: tt.captureResult,
				captureErr:    tt.captureErr,
			}
			installer := NewInstallerWithRunner(download.NewDownloader(), t.TempDir(), runner)

			version, kind, err := installer.resolveVersion(context.Background(), tt.version, tt.cmds)
			if tt.wantErr {
				require.Error(t, err)
				if tt.wantErrMsg != "" {
					assert.Contains(t, err.Error(), tt.wantErrMsg)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantVersion, version)
			assert.Equal(t, tt.wantKind, kind)
			if tt.wantNoCalls {
				assert.Empty(t, runner.captureCalls, "shell command should not be called for exact version")
			}
		})
	}
}

// TestInstaller_ResolveVersion_ExactSkip tests exact version skip via the full Install path.
func TestInstaller_ResolveVersion_ExactSkip(t *testing.T) {
	t.Parallel()

	binContent := []byte("#!/bin/sh\necho 'mock'\n")

	t.Run("exact version skips resolution even with resolveVersion configured", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		tarGzContent := createRuntimeTarGz(t, "myruntime", []mockBinary{
			{name: "mybin", content: binContent},
		})
		archiveHash := sha256sum(tarGzContent)

		// Runner should NOT be called for version resolution
		runner := &mockCommandRunner{
			captureResult: "should-not-be-called",
		}
		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstallerWithRunner(dl, runtimesDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "1.26.0", // exact version
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-{{.Version}}.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:       []string{"mybin"},
				BinDir:         binDir,
				ToolBinPath:    "~/myruntime/bin",
				ResolveVersion: []string{"echo should-not-run"},
			},
		}

		state, err := installer.Install(context.Background(), rt, "myruntime")
		require.NoError(t, err)

		// Version should be used as-is without resolution
		assert.Equal(t, "1.26.0", state.Version)
		assert.Equal(t, resource.VersionExact, state.VersionKind)
		assert.Equal(t, "1.26.0", state.SpecVersion)
		// Resolve command should NOT have been called
		assert.Empty(t, runner.captureCalls, "resolve command should not be called for exact versions")
	})

	t.Run("v-prefixed exact version skips resolution via Install", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		tarGzContent := createRuntimeTarGz(t, "exact-vrt", []mockBinary{
			{name: "mybin", content: binContent},
		})
		archiveHash := sha256sum(tarGzContent)

		runner := &mockCommandRunner{captureResult: "should-not-be-called"}
		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstallerWithRunner(dl, runtimesDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "v2.1.4", // v-prefixed exact
				Source: &resource.DownloadSource{
					URL: "https://example.com/rt-{{.Version}}.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:       []string{"mybin"},
				BinDir:         binDir,
				ToolBinPath:    "~/rt/bin",
				ResolveVersion: []string{"http-text:https://example.com/v:^v(.+)"},
			},
		}

		state, err := installer.Install(context.Background(), rt, "vrt")
		require.NoError(t, err)
		assert.Equal(t, "v2.1.4", state.Version)
		assert.Equal(t, resource.VersionExact, state.VersionKind)
		assert.Empty(t, runner.captureCalls)
	})

	t.Run("exact version with env template expansion", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		tarGzContent := createRuntimeTarGz(t, "envrt", []mockBinary{
			{name: "mybin", content: binContent},
		})
		archiveHash := sha256sum(tarGzContent)

		runner := &mockCommandRunner{}
		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstallerWithRunner(dl, runtimesDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "1.26.0", // exact
				Source: &resource.DownloadSource{
					URL: "https://example.com/rt-{{.Version}}.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:       []string{"mybin"},
				BinDir:         binDir,
				ToolBinPath:    "~/rt/bin",
				ResolveVersion: []string{"echo should-not-run"},
				Env: map[string]string{
					"MY_HOME": "~/.local/share/runtimes/{{.Version}}",
				},
			},
		}

		state, err := installer.Install(context.Background(), rt, "envrt")
		require.NoError(t, err)

		// Env {{.Version}} should expand to exact version
		home, _ := os.UserHomeDir()
		assert.Equal(t, filepath.Join(home, ".local/share/runtimes/1.26.0"), state.Env["MY_HOME"])
		assert.Empty(t, runner.captureCalls, "resolver should not be called")
	})

	t.Run("alias version triggers resolution", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		runtimesDir := filepath.Join(tmpDir, "runtimes")
		binDir := filepath.Join(tmpDir, "bin")

		tarGzContent := createRuntimeTarGz(t, "myruntime", []mockBinary{
			{name: "mybin", content: binContent},
		})
		archiveHash := sha256sum(tarGzContent)

		runner := &mockCommandRunner{
			captureResult: "1.26.0",
		}
		dl := &mockRuntimeDownloader{archiveData: tarGzContent}
		installer := NewInstallerWithRunner(dl, runtimesDir, runner)

		rt := &resource.Runtime{
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "latest", // alias version
				Source: &resource.DownloadSource{
					URL: "https://example.com/myruntime-1.26.0.tar.gz",
					Checksum: &resource.Checksum{
						Value: "sha256:" + archiveHash,
					},
				},
				Binaries:       []string{"mybin"},
				BinDir:         binDir,
				ToolBinPath:    "~/myruntime/bin",
				ResolveVersion: []string{"echo 1.26.0"},
			},
		}

		state, err := installer.Install(context.Background(), rt, "myruntime")
		require.NoError(t, err)

		assert.Equal(t, "1.26.0", state.Version)
		assert.Equal(t, resource.VersionAlias, state.VersionKind)
		assert.Equal(t, "latest", state.SpecVersion)
		// Resolve command SHOULD have been called
		require.Len(t, runner.captureCalls, 1, "resolve command should be called for alias versions")
	})
}

func TestExpandVersionTemplate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		tmpl    string
		version string
		want    string
		wantErr bool
	}{
		{
			name:    "no template markers",
			tmpl:    "https://example.com/download/v1.0.0.tar.gz",
			version: "2.0.0",
			want:    "https://example.com/download/v1.0.0.tar.gz",
		},
		{
			name:    "with Version template",
			tmpl:    "https://go.dev/dl/go{{.Version}}.linux-amd64.tar.gz",
			version: "1.25.6",
			want:    "https://go.dev/dl/go1.25.6.linux-amd64.tar.gz",
		},
		{
			name:    "multiple Version references",
			tmpl:    "https://example.com/{{.Version}}/download-{{.Version}}.tar.gz",
			version: "1.0.0",
			want:    "https://example.com/1.0.0/download-1.0.0.tar.gz",
		},
		{
			name:    "empty version",
			tmpl:    "https://example.com/{{.Version}}/file.tar.gz",
			version: "",
			want:    "https://example.com//file.tar.gz",
		},
		{
			name:    "env template",
			tmpl:    "~/.local/share/tomei/runtimes/go/{{.Version}}",
			version: "1.25.6",
			want:    "~/.local/share/tomei/runtimes/go/1.25.6",
		},
		{
			name:    "invalid template",
			tmpl:    "{{.Invalid",
			version: "1.0.0",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := expandVersionTemplate(tt.tmpl, tt.version)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// roundTripFunc is a helper for mocking http.RoundTripper in tests.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRuntimeInstaller_ProgressCallback_Priority(t *testing.T) {
	t.Parallel()
	binContent := []byte("#!/bin/sh\necho 'mock runtime'\n")
	archiveData := createRuntimeTarGz(t, "myruntime", []mockBinary{
		{name: "mybin", content: binContent},
	})

	makeRuntime := func() *resource.Runtime {
		return &resource.Runtime{
			BaseResource: resource.BaseResource{
				APIVersion:   resource.GroupVersion,
				ResourceKind: resource.KindRuntime,
				Metadata:     resource.Metadata{Name: "myruntime"},
			},
			RuntimeSpec: &resource.RuntimeSpec{
				Type:    resource.InstallTypeDownload,
				Version: "1.0.0",
				Source: &resource.DownloadSource{
					URL:      "https://example.com/myruntime-1.0.0.tar.gz",
					Checksum: &resource.Checksum{Value: "sha256:dummy"},
				},
				Binaries: []string{"mybin"},
			},
		}
	}

	tests := []struct {
		name          string
		fieldCallback bool
		ctxCallback   bool
		wantField     bool
		wantCtx       bool
	}{
		{
			name:          "context callback preferred over field",
			fieldCallback: true,
			ctxCallback:   true,
			wantField:     false,
			wantCtx:       true,
		},
		{
			name:          "field callback used when no context callback",
			fieldCallback: true,
			ctxCallback:   false,
			wantField:     true,
			wantCtx:       false,
		},
		{
			name:          "no callback - nil passed to downloader",
			fieldCallback: false,
			ctxCallback:   false,
			wantField:     false,
			wantCtx:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()
			runtimesDir := filepath.Join(tmpDir, "runtimes")

			dl := &mockRuntimeDownloader{archiveData: archiveData}
			installer := NewInstaller(dl, runtimesDir)

			var fieldCalled, ctxCalled bool

			if tt.fieldCallback {
				installer.SetProgressCallback(func(_, _ int64) { fieldCalled = true })
			}

			ctx := context.Background()
			if tt.ctxCallback {
				ctx = download.WithCallback(ctx, download.ProgressCallback(func(_, _ int64) { ctxCalled = true }))
			}

			_, err := installer.Install(ctx, makeRuntime(), "myruntime")
			require.NoError(t, err)

			assert.Equal(t, tt.wantField, fieldCalled, "field callback")
			assert.Equal(t, tt.wantCtx, ctxCalled, "context callback")

			if !tt.fieldCallback && !tt.ctxCallback {
				assert.Nil(t, dl.lastProgressCallback, "callback should be nil")
			}
		})
	}
}

// --- test helpers for delegation tests ---

// TestInstallDelegation_MinimumReleaseAgeVarExposed verifies the runtime spec's
// MinimumReleaseAge is threaded into the bootstrap install AND check command Vars
// (a single Vars feeds both), so {{.MinimumReleaseAge}} resolves. This is the
// runtime's own self-install; tomei does not enforce the value here.
func TestInstallDelegation_MinimumReleaseAgeVarExposed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		minAge string
		want   string
	}{
		{name: "set", minAge: "168h", want: "168h"},
		{name: "unset", minAge: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{checkResult: true}
			installer, runtimesDir := newTestInstaller(t, runner)
			binDir := filepath.Join(runtimesDir, "bin")

			rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
				s.MinimumReleaseAge = tt.minAge
				s.Bootstrap.Remove = nil
			})

			_, err := installer.Install(context.Background(), rt, "mock")
			require.NoError(t, err)

			require.Len(t, runner.executeWithEnvCalls, 1)
			assert.Equal(t, tt.want, runner.executeWithEnvCalls[0].vars.MinimumReleaseAge)
			require.Len(t, runner.checkCalls, 1)
			assert.Equal(t, tt.want, runner.checkCalls[0].vars.MinimumReleaseAge)
		})
	}

	t.Run("upgrade update branch", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		installer, runtimesDir := newTestInstaller(t, runner)
		binDir := filepath.Join(runtimesDir, "bin")

		rt := newDelegationSpec(binDir, func(s *resource.RuntimeSpec) {
			s.MinimumReleaseAge = "168h"
			s.Bootstrap.Update = []string{"update-cmd {{.MinimumReleaseAge}}"}
			s.Bootstrap.Remove = nil
		})

		ctx := executor.WithAction(context.Background(), resource.ActionUpgrade)
		_, err := installer.Install(ctx, rt, "mock")
		require.NoError(t, err)

		require.Len(t, runner.executeWithEnvCalls, 1)
		assert.Equal(t, []string{"update-cmd {{.MinimumReleaseAge}}"}, runner.executeWithEnvCalls[0].cmds)
		assert.Equal(t, "168h", runner.executeWithEnvCalls[0].vars.MinimumReleaseAge)
	})
}

// newDelegationSpec creates a base delegation Runtime with functional options for customization.
// Default spec: Type=Delegation, Version="1.0.0", ToolBinPath=<binDir>,
// Bootstrap={Install: ["install-cmd {{.Version}}"], Check: ["check-cmd"], Remove: ["remove-cmd"]}.
func newDelegationSpec(binDir string, opts ...func(*resource.RuntimeSpec)) *resource.Runtime {
	spec := &resource.RuntimeSpec{
		Type:        resource.InstallTypeDelegation,
		Version:     "1.0.0",
		ToolBinPath: binDir,
		Bootstrap: &resource.RuntimeBootstrapSpec{
			CommandSet: resource.CommandSet{
				Install: []string{"install-cmd {{.Version}}"},
				Check:   []string{"check-cmd"},
				Remove:  []string{"remove-cmd"},
			},
		},
	}
	for _, opt := range opts {
		opt(spec)
	}
	return &resource.Runtime{RuntimeSpec: spec}
}

// newTestInstaller creates a test Installer with a mockCommandRunner and returns (installer, runtimesDir).
func newTestInstaller(t *testing.T, runner *mockCommandRunner) (*Installer, string) {
	t.Helper()
	runtimesDir := t.TempDir()
	installer := NewInstallerWithRunner(download.NewDownloader(), runtimesDir, runner)
	return installer, runtimesDir
}

// --- mockCommandRunner ---

type cmdCall struct {
	cmds []string
	vars command.Vars
	env  map[string]string
}

// captureResponse is one scripted ExecuteCapture result.
type captureResponse struct {
	out string
	err error
}

type mockCommandRunner struct {
	executeErr           error
	executeWithOutputErr error
	captureResult        string
	captureErr           error
	// captureSeq, when non-empty, scripts ExecuteCapture per call: the n-th call
	// returns captureSeq[n], and calls past the end repeat the last entry. It
	// takes precedence over captureResult/captureErr. Used to model a resolver
	// whose answer changes after bootstrap (e.g. "1.0.0" before, "2.0.0" after).
	captureSeq             []captureResponse
	checkResult            bool
	executeWithEnvCalls    []cmdCall
	executeWithOutputCalls []cmdCall
	captureCalls           []cmdCall
	checkCalls             []cmdCall
}

func (m *mockCommandRunner) ExecuteWithEnv(_ context.Context, cmds []string, vars command.Vars, env map[string]string) error {
	m.executeWithEnvCalls = append(m.executeWithEnvCalls, cmdCall{cmds: cmds, vars: vars, env: env})
	return m.executeErr
}

func (m *mockCommandRunner) ExecuteWithOutput(_ context.Context, cmds []string, vars command.Vars, env map[string]string, callback command.OutputCallback) error {
	m.executeWithOutputCalls = append(m.executeWithOutputCalls, cmdCall{cmds: cmds, vars: vars, env: env})
	if callback != nil {
		callback("mock output line")
	}
	if m.executeWithOutputErr != nil {
		return m.executeWithOutputErr
	}
	return m.executeErr
}

func (m *mockCommandRunner) ExecuteCapture(_ context.Context, cmds []string, vars command.Vars, env map[string]string) (string, error) {
	m.captureCalls = append(m.captureCalls, cmdCall{cmds: cmds, vars: vars, env: env})
	if len(m.captureSeq) > 0 {
		idx := min(len(m.captureCalls)-1, len(m.captureSeq)-1)
		return m.captureSeq[idx].out, m.captureSeq[idx].err
	}
	return m.captureResult, m.captureErr
}

func (m *mockCommandRunner) Check(_ context.Context, cmds []string, vars command.Vars, env map[string]string) bool {
	m.checkCalls = append(m.checkCalls, cmdCall{cmds: cmds, vars: vars, env: env})
	return m.checkResult
}

// Helper types and functions

type mockBinary struct {
	name    string
	content []byte
}

// createRuntimeTarGz creates a tar.gz archive with a top-level directory containing binaries.
func createRuntimeTarGz(t *testing.T, name string, binaries []mockBinary) []byte {
	t.Helper()

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	// Create top-level directory
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     name + "/",
		Mode:     0755,
		Typeflag: tar.TypeDir,
	}))

	// Create bin directory
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     name + "/bin/",
		Mode:     0755,
		Typeflag: tar.TypeDir,
	}))

	// Create binaries
	for _, bin := range binaries {
		hdr := &tar.Header{
			Name: name + "/bin/" + bin.name,
			Mode: 0755,
			Size: int64(len(bin.content)),
		}
		require.NoError(t, tw.WriteHeader(hdr))
		_, err := tw.Write(bin.content)
		require.NoError(t, err)
	}

	require.NoError(t, tw.Close())
	require.NoError(t, gw.Close())

	return buf.Bytes()
}

func sha256sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// mockRuntimeDownloader records whether a progress callback was passed.
type mockRuntimeDownloader struct {
	archiveData          []byte
	lastProgressCallback download.ProgressCallback
}

func (m *mockRuntimeDownloader) Download(_ context.Context, _, destPath string) (string, error) {
	if err := os.WriteFile(destPath, m.archiveData, 0644); err != nil {
		return "", err
	}
	return destPath, nil
}

func (m *mockRuntimeDownloader) DownloadWithProgress(_ context.Context, _, destPath string, callback download.ProgressCallback) (string, error) {
	m.lastProgressCallback = callback
	if callback != nil {
		callback(100, 200)
	}
	if err := os.WriteFile(destPath, m.archiveData, 0644); err != nil {
		return "", err
	}
	return destPath, nil
}

func (m *mockRuntimeDownloader) Verify(_ context.Context, _ string, _ *resource.Checksum) error {
	return nil
}
