package tool

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/terassyi/tomei/internal/installer/command"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/executor"
	"github.com/terassyi/tomei/internal/installer/place"
	"github.com/terassyi/tomei/internal/installer/resolve"
	"github.com/terassyi/tomei/internal/registry/aqua"
	"github.com/terassyi/tomei/internal/resource"
)

func TestNewInstaller(t *testing.T) {
	t.Parallel()
	downloader := download.NewDownloader()
	placer := place.NewPlacer("/tools")

	installer := NewInstaller(downloader, placer, "/bin", "/system-bin")
	assert.NotNil(t, installer)
}

func TestToolInstaller_Install(t *testing.T) {
	t.Parallel()
	binaryContent := []byte("#!/bin/sh\necho hello")
	tarGzContent := createTarGzContent(t, "ripgrep", binaryContent)
	archiveHash := sha256Hash(tarGzContent)

	tests := []struct {
		name       string
		tool       *resource.Tool
		wantErr    bool
		errContain string
		// wantBinDirKind is the expected state.BinDirKind on a successful install.
		// For privileged download/registry installs SUB5 #228 routes the symlink
		// to systemBinDir and stamps BinDirKindSystem; otherwise user.
		wantBinDirKind resource.BinDirKind
	}{
		{
			name: "successful install",
			tool: &resource.Tool{
				BaseResource: resource.BaseResource{
					Metadata: resource.Metadata{Name: "ripgrep"},
				},
				ToolSpec: &resource.ToolSpec{
					InstallerRef: "download",
					Version:      "14.1.1",
					Source: &resource.DownloadSource{
						URL: "https://example.com/ripgrep.tar.gz",
						Checksum: &resource.Checksum{
							Value: "sha256:" + archiveHash,
						},
						ArchiveType: "tar.gz",
					},
				},
			},
			wantErr:        false,
			wantBinDirKind: resource.BinDirKindUser,
		},
		{
			name: "privileged download install routes through system bin dir",
			tool: &resource.Tool{
				BaseResource: resource.BaseResource{
					Metadata: resource.Metadata{Name: "ripgrep-priv"},
				},
				ToolSpec: &resource.ToolSpec{
					InstallerRef: "download",
					Version:      "14.1.1",
					Source: &resource.DownloadSource{
						URL: "https://example.com/ripgrep.tar.gz",
						Checksum: &resource.Checksum{
							Value: "sha256:" + archiveHash,
						},
						ArchiveType: "tar.gz",
					},
					Privileged: true,
				},
			},
			wantErr:        false,
			wantBinDirKind: resource.BinDirKindSystem,
		},
		{
			name: "missing source",
			tool: &resource.Tool{
				BaseResource: resource.BaseResource{
					Metadata: resource.Metadata{Name: "mytool"},
				},
				ToolSpec: &resource.ToolSpec{
					InstallerRef: "download",
					Version:      "1.0.0",
					Source:       nil,
				},
			},
			wantErr:    true,
			errContain: "source is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dl := &mockDownloader{archiveData: tarGzContent}
			// Privileged installs hit the real filesystem via place.InstallSymlink,
			// so the system bin dir must be an actual directory.
			userBinDir, systemBinDir := "/bin", t.TempDir()
			installer := NewInstaller(dl, &mockPlacer{}, userBinDir, systemBinDir)

			state, err := installer.Install(context.Background(), tt.tool, tt.tool.Name())

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContain != "" {
					assert.Contains(t, err.Error(), tt.errContain)
				}
				return
			}

			require.NoError(t, err)
			assert.NotNil(t, state)
			assert.Equal(t, tt.tool.ToolSpec.InstallerRef, state.InstallerRef)
			assert.Equal(t, tt.tool.ToolSpec.Version, state.Version)
			assert.NotEmpty(t, state.InstallPath)
			assert.NotEmpty(t, state.BinPath)
			assert.Equal(t, tt.wantBinDirKind, state.BinDirKind,
				"SUB5 #228: privileged → system; else user")
			assert.Equal(t, tt.tool.ToolSpec.Privileged, state.Privileged,
				"buildState should propagate spec.Privileged (SUB7 #230)")

			// Privileged installs must place the symlink under systemBinDir
			// (real filesystem); non-privileged go through mockPlacer.Symlink
			// which records the user dir but doesn't touch disk.
			if tt.tool.ToolSpec.Privileged {
				assert.True(t, strings.HasPrefix(state.BinPath, systemBinDir),
					"state.BinPath must be under systemBinDir for privileged installs; got %q", state.BinPath)
				_, lerr := os.Lstat(state.BinPath)
				assert.NoError(t, lerr, "system symlink should actually exist at state.BinPath")
			} else {
				assert.True(t, strings.HasPrefix(state.BinPath, userBinDir),
					"state.BinPath must be under userBinDir for non-privileged installs; got %q", state.BinPath)
			}
		})
	}
}

// TestToolInstaller_Install_GzFormat installs a bare gzipped single binary
// (issue #272). It uses a REAL place.Placer so the installer's gz subdir
// special-case (installByDownload, mirroring raw) is exercised end-to-end:
// the decompressed file is named after the tool so findBinary locates it.
// A mockPlacer would skip findBinary and hide a regression of that special-case.
func TestToolInstaller_Install_GzFormat(t *testing.T) {
	t.Parallel()
	binaryContent := []byte("#!/bin/sh\necho tree-sitter")
	gzContent := createGzipContent(t, binaryContent)
	archiveHash := sha256Hash(gzContent)

	tmpDir := t.TempDir()
	toolsDir := filepath.Join(tmpDir, "tools")
	userBinDir := filepath.Join(tmpDir, "bin")

	dl := &mockDownloader{archiveData: gzContent}
	installer := NewInstaller(dl, place.NewPlacer(toolsDir), userBinDir, "/system-bin")

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "tree-sitter"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "download",
			Version:      "0.26.9",
			Source: &resource.DownloadSource{
				URL: "https://example.com/tree-sitter-linux-x64.gz",
				Checksum: &resource.Checksum{
					Value: "sha256:" + archiveHash,
				},
				ArchiveType: "gz",
			},
		},
	}

	state, err := installer.Install(context.Background(), tool, tool.Name())
	require.NoError(t, err)
	require.NotNil(t, state)

	// The placed binary lives under tools/<name>/<version>/<name>: findBinary
	// matched the decompressed file because the gz subdir special-case named it
	// after the tool. Its content round-trips and the executable bit is set.
	binPath := filepath.Join(toolsDir, "tree-sitter", "0.26.9", "tree-sitter")
	got, err := os.ReadFile(binPath)
	require.NoError(t, err)
	assert.Equal(t, binaryContent, got)

	info, err := os.Stat(binPath)
	require.NoError(t, err)
	assert.NotEqual(t, os.FileMode(0), info.Mode()&0o111, "placed gz binary must be executable")

	// User (non-privileged) install: the symlink lands in userBinDir.
	assert.Equal(t, filepath.Join(userBinDir, "tree-sitter"), state.BinPath)
}

// TestToolInstaller_Install_GzFormat_FilesSrcMapping pins #281: a gz single-file
// package whose aqua registry maps files[].name != files[].src (the tree-sitter
// shape) must install. The decompressed file is named after SearchName()
// (SrcBinaryName = tree-sitter-<os>-<arch>), and place.Place must locate it by
// that search name and place it as BinaryName (tree-sitter). Before the fix the
// gz subdir was named after the resource, so findBinary searched the src name and
// failed with "binary not found".
func TestToolInstaller_Install_GzFormat_FilesSrcMapping(t *testing.T) {
	t.Parallel()
	binaryContent := []byte("#!/bin/sh\necho tree-sitter")
	gzContent := createGzipContent(t, binaryContent)

	tmpDir := t.TempDir()
	toolsDir := filepath.Join(tmpDir, "tools")
	userBinDir := filepath.Join(tmpDir, "bin")
	cacheDir := t.TempDir()
	ref := aqua.RegistryRef("v4.465.0")
	pkg := "tree-sitter/tree-sitter"

	registryYAML := `packages:
  - type: github_release
    repo_owner: tree-sitter
    repo_name: tree-sitter
    asset: tree-sitter-{{.OS}}-{{.Arch}}.gz
    format: gz
    files:
      - name: tree-sitter
        src: tree-sitter-{{.OS}}-{{.Arch}}
`
	cacheFile := filepath.Join(cacheDir, ref.String(), "pkgs", pkg, "registry.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte(registryYAML), 0o644))

	dl := &mockDownloader{archiveData: gzContent}
	inst := NewInstaller(dl, place.NewPlacer(toolsDir), userBinDir, "/system-bin")
	inst.SetResolver(aqua.NewResolver(cacheDir, nil), ref)

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "tree-sitter"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "aqua",
			Version:      "v0.26.9",
			Package: &resource.Package{
				Owner: "tree-sitter",
				Repo:  "tree-sitter",
			},
		},
	}

	state, err := inst.Install(context.Background(), tool, tool.Name())
	require.NoError(t, err)
	require.NotNil(t, state)

	// Placed as BinaryName (tree-sitter) despite the src being tree-sitter-<os>-<arch>.
	binPath := filepath.Join(toolsDir, "tree-sitter", "v0.26.9", "tree-sitter")
	got, err := os.ReadFile(binPath)
	require.NoError(t, err)
	assert.Equal(t, binaryContent, got)

	info, err := os.Stat(binPath)
	require.NoError(t, err)
	assert.NotEqual(t, os.FileMode(0), info.Mode()&0o111, "placed gz binary must be executable")
}

// TestToolInstaller_Install_GzFormat_SpecBinaryNameOverride pins the interaction
// between a user spec.BinaryName override and a registry files[].src mapping for a
// gz single-file package (the #281 path). The registry sets SrcBinaryName, so the
// override branch (installByDownload: spec.BinaryName != "") keeps the registry's
// SrcBinaryName for archive search via SearchName() and places the binary under the
// spec-overridden name. This exercises the override branch the FilesSrcMapping test
// does not reach.
func TestToolInstaller_Install_GzFormat_SpecBinaryNameOverride(t *testing.T) {
	t.Parallel()
	binaryContent := []byte("#!/bin/sh\necho custom")
	gzContent := createGzipContent(t, binaryContent)

	tmpDir := t.TempDir()
	toolsDir := filepath.Join(tmpDir, "tools")
	userBinDir := filepath.Join(tmpDir, "bin")
	cacheDir := t.TempDir()
	ref := aqua.RegistryRef("v4.465.0")
	pkg := "mytool/mytool"

	registryYAML := `packages:
  - type: github_release
    repo_owner: mytool
    repo_name: mytool
    asset: mytool-{{.OS}}-{{.Arch}}.gz
    format: gz
    files:
      - name: mytool
        src: mytool-{{.OS}}-{{.Arch}}
`
	cacheFile := filepath.Join(cacheDir, ref.String(), "pkgs", pkg, "registry.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte(registryYAML), 0o644))

	dl := &mockDownloader{archiveData: gzContent}
	inst := NewInstaller(dl, place.NewPlacer(toolsDir), userBinDir, "/system-bin")
	inst.SetResolver(aqua.NewResolver(cacheDir, nil), ref)

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "mytool"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "aqua",
			Version:      "v1.0.0",
			Package:      &resource.Package{Owner: "mytool", Repo: "mytool"},
			BinaryName:   "custom", // spec override differs from registry files[].name
		},
	}

	state, err := inst.Install(context.Background(), tool, tool.Name())
	require.NoError(t, err)
	require.NotNil(t, state)

	// Found via registry's SrcBinaryName (mytool-<os>-<arch>), placed as the override name.
	binPath := filepath.Join(toolsDir, "mytool", "v1.0.0", "custom")
	got, err := os.ReadFile(binPath)
	require.NoError(t, err)
	assert.Equal(t, binaryContent, got)

	info, err := os.Stat(binPath)
	require.NoError(t, err)
	assert.NotEqual(t, os.FileMode(0), info.Mode()&0o111, "placed gz binary must be executable")
}

// TestToolInstaller_Install_MultiFilePackage_SelectsMatchingBinary covers
// multi-binary packages (e.g. gravitational/teleport): one archive ships
// several binaries and the registry files[] entry matching the tool name must
// be selected (not files[0]) and extracted via its src basename.
func TestToolInstaller_Install_MultiFilePackage_SelectsMatchingBinary(t *testing.T) {
	t.Parallel()
	clientContent := []byte("#!/bin/sh\necho client")
	archive := createMultiFileTarGzContent(t, map[string][]byte{
		"multitool/agent":     []byte("#!/bin/sh\necho agent"),
		"multitool/server":    []byte("#!/bin/sh\necho server"),
		"multitool/multitool": []byte("#!/bin/sh\necho multitool"),
		"multitool/client":    clientContent,
	})

	tmpDir := t.TempDir()
	toolsDir := filepath.Join(tmpDir, "tools")
	userBinDir := filepath.Join(tmpDir, "bin")
	cacheDir := t.TempDir()
	ref := aqua.RegistryRef("v4.465.0")
	pkg := "example/multitool"

	registryYAML := `packages:
  - type: http
    repo_owner: example
    repo_name: multitool
    url: https://cdn.example.com/multitool-{{.Version}}-{{.OS}}-{{.Arch}}-bin.{{.Format}}
    format: tar.gz
    files:
      - name: agent
        src: multitool/agent
      - name: server
        src: multitool/server
      - name: multitool
        src: multitool/multitool
      - name: client
        src: multitool/client
`
	cacheFile := filepath.Join(cacheDir, ref.String(), "pkgs", pkg, "registry.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte(registryYAML), 0o644))

	dl := &mockDownloader{archiveData: archive}
	inst := NewInstaller(dl, place.NewPlacer(toolsDir), userBinDir, "/system-bin")
	inst.SetResolver(aqua.NewResolver(cacheDir, nil), ref)

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "client"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "aqua",
			Version:      "v1.0.0",
			Package: &resource.Package{
				Owner: "example",
				Repo:  "multitool",
			},
		},
	}

	state, err := inst.Install(context.Background(), tool, tool.Name())
	require.NoError(t, err)
	require.NotNil(t, state)

	// The client entry (not files[0] = agent) must be selected and placed.
	binPath := filepath.Join(toolsDir, "client", "v1.0.0", "client")
	got, err := os.ReadFile(binPath)
	require.NoError(t, err)
	assert.Equal(t, clientContent, got)

	info, err := os.Stat(binPath)
	require.NoError(t, err)
	assert.NotEqual(t, os.FileMode(0), info.Mode()&0o111, "placed binary must be executable")
}

// TestBuildResolvedTool_PreservesPrivileged pins SUB5 #228: the registry
// install path (installFromRegistry) hands a re-shaped Tool to installByDownload,
// and Privileged MUST flow through that re-shaping. Dropping it would route
// privileged registry installs to the user bin dir AND persist
// state.Privileged=false — silently breaking the SUB5 contract for registry
// tools (the download path was already covered by the install test, but the
// registry path's spec-massaging is the bug-prone seam).
func TestBuildResolvedTool_PreservesPrivileged(t *testing.T) {
	t.Parallel()
	for _, priv := range []bool{false, true} {
		t.Run(fmt.Sprintf("privileged=%v", priv), func(t *testing.T) {
			t.Parallel()
			orig := &resource.Tool{
				BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "tool"}},
				ToolSpec: &resource.ToolSpec{
					InstallerRef: "aqua",
					Package:      &resource.Package{Owner: "owner", Repo: "repo"},
					BinaryName:   "tool",
					Privileged:   priv,
				},
			}
			src := &resource.DownloadSource{URL: "https://example.com/x.tar.gz", ArchiveType: "tar.gz"}
			got := buildResolvedTool(orig, src, "1.2.3")
			assert.Equal(t, priv, got.ToolSpec.Privileged,
				"buildResolvedTool must preserve Privileged so registry priv tools route through createSymlink correctly")
			// Sanity: the re-shape preserves other identity fields too.
			assert.Equal(t, "aqua", got.ToolSpec.InstallerRef)
			assert.Equal(t, "1.2.3", got.ToolSpec.Version)
			assert.Same(t, src, got.ToolSpec.Source)
			assert.Same(t, orig.ToolSpec.Package, got.ToolSpec.Package)
		})
	}
}

// TestCleanupOldSymlink_TrailingSlashBinDir pins the SUB5 cleanup guard
// against bin-dir strings that carry a trailing slash (or are otherwise not
// filepath.Clean-canonical). filepath.Dir always returns a Cleaned path, so
// without normalizing the Installer's userBinDir/systemBinDir on the
// comparison side, the guard would reject equality and skip cleanup —
// leaving a stale symlink behind on every transition.
func TestCleanupOldSymlink_TrailingSlashBinDir(t *testing.T) {
	t.Parallel()
	binaryContent := []byte("#!/bin/sh\necho hello")
	tarGzContent := createTarGzContent(t, "tool", binaryContent)
	archiveHash := sha256Hash(tarGzContent)

	systemBinDir := t.TempDir()
	// Seed an old system-arm symlink and feed the Installer a trailing-slash
	// systemBinDir. The seeded link's parent (Cleaned) must match the
	// Installer's normalized expectedOldDir for cleanup to fire.
	target := filepath.Join(t.TempDir(), "old-binary")
	require.NoError(t, os.WriteFile(target, []byte("x"), 0o755))
	oldBinPath := filepath.Join(systemBinDir, "tool-old")
	require.NoError(t, os.Symlink(target, oldBinPath))

	mp := &mockPlacer{}
	dl := &mockDownloader{archiveData: tarGzContent}
	// Pass the system dir WITH a trailing slash — the dirty form that an
	// operator could supply via WithSystemBinDir from config.
	inst := NewInstaller(dl, mp, "/user-bin", systemBinDir+"/")

	toolRes := &resource.Tool{
		BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "tool"}},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "download",
			Version:      "1.0.0",
			Source: &resource.DownloadSource{
				URL:         "https://example.com/tool.tar.gz",
				Checksum:    &resource.Checksum{Value: "sha256:" + archiveHash},
				ArchiveType: "tar.gz",
			},
			Privileged: true, // system→system transition; old was system, new is system
		},
	}

	ctx := executor.WithOldBinPath(context.Background(), oldBinPath)
	ctx = executor.WithOldBinDirKind(ctx, resource.BinDirKindSystem)
	_, err := inst.Install(ctx, toolRes, toolRes.Name())
	require.NoError(t, err)

	_, lerr := os.Lstat(oldBinPath)
	assert.True(t, os.IsNotExist(lerr),
		"old system symlink must be removed even when systemBinDir has a trailing slash; lstat err: %v", lerr)
}

// TestToolInstaller_Install_SystemSymlinkErrorWrap verifies that when
// place.InstallSymlink fails on the privileged install path, the error is
// wrapped via createSymlink with the "create system symlink" prefix. Pins
// the production wrap string so future maintainers don't drift it.
//
// Setup: pre-plant a regular (non-symlink) file at the link location.
// place.InstallSymlink refuses to replace a non-symlink, surfacing an error
// through createSymlink.
func TestToolInstaller_Install_SystemSymlinkErrorWrap(t *testing.T) {
	t.Parallel()
	binaryContent := []byte("#!/bin/sh\necho hello")
	tarGzContent := createTarGzContent(t, "tool", binaryContent)
	archiveHash := sha256Hash(tarGzContent)

	sysBinDir := t.TempDir()
	// Pre-plant a regular file where the symlink would land.
	require.NoError(t, os.WriteFile(filepath.Join(sysBinDir, "tool"), []byte("blocker"), 0o644))

	dl := &mockDownloader{archiveData: tarGzContent}
	inst := NewInstaller(dl, &mockPlacer{}, "/user-bin", sysBinDir)

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "tool"}},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "download",
			Version:      "1.0.0",
			Source: &resource.DownloadSource{
				URL:         "https://example.com/tool.tar.gz",
				Checksum:    &resource.Checksum{Value: "sha256:" + archiveHash},
				ArchiveType: "tar.gz",
			},
			Privileged: true,
		},
	}

	state, err := inst.Install(context.Background(), tool, tool.Name())
	require.Error(t, err)
	assert.Nil(t, state)
	assert.Contains(t, err.Error(), "create system symlink",
		"createSymlink must wrap InstallSymlink errors with the system-arm prefix")
}

// TestToolInstaller_Update_BinDirKindTransition pins SUB5 #228's update-path
// cleanup routing: when an upgrade flips between user and system bin dirs
// (e.g., spec.Privileged toggled across applies), cleanupOldSymlink must
// pick the right remove helper for the OLD kind read from context.
//
// The matrix covers all four user/system × priv-true/false combinations.
// For "system" old kind we pre-seed a real symlink in t.TempDir() to verify
// place.RemoveSymlink actually removes it. For "user" old kind we assert
// mockPlacer.Cleanup recorded the path.
func TestToolInstaller_Update_BinDirKindTransition(t *testing.T) {
	t.Parallel()

	binaryContent := []byte("#!/bin/sh\necho hello")
	tarGzContent := createTarGzContent(t, "tool", binaryContent)
	archiveHash := sha256Hash(tarGzContent)

	tests := []struct {
		name           string
		oldKind        resource.BinDirKind
		newPrivileged  bool
		wantOldRemoved string // "placer" | "system" — which cleanup helper handled the old symlink
	}{
		{name: "user→user", oldKind: resource.BinDirKindUser, newPrivileged: false, wantOldRemoved: "placer"},
		{name: "user→system", oldKind: resource.BinDirKindUser, newPrivileged: true, wantOldRemoved: "placer"},
		{name: "system→user", oldKind: resource.BinDirKindSystem, newPrivileged: false, wantOldRemoved: "system"},
		{name: "system→system", oldKind: resource.BinDirKindSystem, newPrivileged: true, wantOldRemoved: "system"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			userBinDir, systemBinDir := "/user-bin", t.TempDir()

			// Seed an old symlink for the system arm so RemoveSymlink has
			// something to remove (else it's a silent no-op on missing paths).
			var oldBinPath string
			if tt.oldKind == resource.BinDirKindSystem {
				target := filepath.Join(t.TempDir(), "old-binary")
				require.NoError(t, os.WriteFile(target, []byte("x"), 0o755))
				oldBinPath = filepath.Join(systemBinDir, "tool-old-name")
				require.NoError(t, os.Symlink(target, oldBinPath))
			} else {
				oldBinPath = filepath.Join(userBinDir, "tool-old-name")
			}

			mp := &mockPlacer{}
			dl := &mockDownloader{archiveData: tarGzContent}
			inst := NewInstaller(dl, mp, userBinDir, systemBinDir)

			// Build a tool spec whose binaryName differs from oldBinPath so
			// cleanupOldSymlink's "old != new" check fires.
			toolRes := &resource.Tool{
				BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "tool"}},
				ToolSpec: &resource.ToolSpec{
					InstallerRef: "download",
					Version:      "1.0.0",
					Source: &resource.DownloadSource{
						URL:         "https://example.com/tool.tar.gz",
						Checksum:    &resource.Checksum{Value: "sha256:" + archiveHash},
						ArchiveType: "tar.gz",
					},
					Privileged: tt.newPrivileged,
				},
			}

			ctx := executor.WithOldBinPath(context.Background(), oldBinPath)
			ctx = executor.WithOldBinDirKind(ctx, tt.oldKind)

			_, err := inst.Install(ctx, toolRes, toolRes.Name())
			require.NoError(t, err)

			switch tt.wantOldRemoved {
			case "placer":
				assert.Contains(t, mp.gotCleanupPaths, oldBinPath,
					"user-kind old symlink should be removed via Placer.Cleanup")
			case "system":
				_, lerr := os.Lstat(oldBinPath)
				assert.True(t, os.IsNotExist(lerr),
					"system-kind old symlink should be removed via place.RemoveSymlink; lstat err: %v", lerr)
				assert.NotContains(t, mp.gotCleanupPaths, oldBinPath,
					"system-kind old symlink must NOT also be passed to Placer.Cleanup")
			}
		})
	}
}

// TestToolInstaller_Remove_NonSystemPath_NoSudoEscalation pins SUB5 #228's
// defense-in-depth gate on the sudo-capable removal helper: place.RemoveSymlink
// is invoked ONLY when state declares BinDirKindSystem AND state.BinPath is
// actually under the configured systemBinDir. Any other shape falls back to
// the unprivileged Placer.Cleanup — so a tampered state.json cannot persuade
// tomei to `sudo rm -f` an arbitrary symlink, and runtime-delegated tools
// (BinPath in ~/go/bin, no BinDirKind) clean up correctly without escalation.
func TestToolInstaller_Remove_NonSystemPath_NoSudoEscalation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		binDirKind resource.BinDirKind
		binPath    string
	}{
		{
			// Corrupted state: declares system, but path is elsewhere → MUST NOT
			// reach the sudo helper. Fallback to unprivileged Cleanup.
			name:       "system kind with off-dir BinPath falls back to unprivileged Cleanup",
			binDirKind: resource.BinDirKindSystem,
			binPath:    "/etc/some-other-link",
		},
		{
			// Runtime-delegated tools (e.g., gopls via `go install`) have
			// BinPath in the runtime's bin dir, not tomei's user bin. Empty
			// BinDirKind defaults to user; the fallback handles it cleanly.
			name:       "runtime-delegated BinPath (empty BinDirKind, ~/go/bin) uses Cleanup",
			binDirKind: "",
			binPath:    "/home/user/go/bin/gopls",
		},
		{
			// User kind under a different dir from configured userBinDir
			// (e.g., state from a different host config). Unprivileged
			// Cleanup is best-effort and bounded by the user's perms.
			name:       "user kind with off-dir BinPath uses Cleanup (already unprivileged)",
			binDirKind: resource.BinDirKindUser,
			binPath:    "/etc/some-other-link",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mp := &mockPlacer{}
			inst := NewInstaller(&mockDownloader{}, mp, "/user-bin", "/system-bin")

			st := &resource.ToolState{
				InstallPath: "/install/path",
				BinPath:     tt.binPath,
				BinDirKind:  tt.binDirKind,
			}
			require.NoError(t, inst.Remove(context.Background(), st, "tool"))

			// Every non-system-path case must reach Placer.Cleanup (unprivileged)
			// rather than the sudo-capable RemoveSymlink.
			assert.Contains(t, mp.gotCleanupPaths, tt.binPath,
				"non-system path must fall back to unprivileged Placer.Cleanup")
		})
	}
}

// TestToolInstaller_Remove_BinDirKind pins SUB5 #228's remove-path routing:
// the symlink cleanup helper is chosen by state.BinDirKindOrDefault — system
// state uses place.RemoveSymlink (sudo-capable, t.TempDir() exercises the
// direct path), user state uses Placer.Cleanup (existing behavior). Subtests
// run in parallel — each owns its own TempDir + mockPlacer, no shared state.
func TestToolInstaller_Remove_BinDirKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		binDirKind        resource.BinDirKind
		wantPlacerCleanup bool // whether mockPlacer.Cleanup should record st.BinPath
		wantSystemRemoval bool // whether the real symlink in t.TempDir() should be removed
	}{
		{
			name:              "user kind goes through Placer.Cleanup",
			binDirKind:        resource.BinDirKindUser,
			wantPlacerCleanup: true,
			wantSystemRemoval: false,
		},
		{
			name:              "empty kind defaults to user (pre-SUB6 backward-compat)",
			binDirKind:        "",
			wantPlacerCleanup: true,
			wantSystemRemoval: false,
		},
		{
			name:              "system kind goes through place.RemoveSymlink",
			binDirKind:        resource.BinDirKindSystem,
			wantPlacerCleanup: false,
			wantSystemRemoval: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sysBinDir := t.TempDir()
			mp := &mockPlacer{}
			inst := NewInstaller(&mockDownloader{}, mp, "/user-bin", sysBinDir)

			// Set up a real symlink in sysBinDir for the system case; otherwise
			// RemoveSymlink is a no-op (missing path → matches `rm -f` semantics).
			var binPath string
			if tt.binDirKind == resource.BinDirKindSystem {
				target := filepath.Join(t.TempDir(), "tool-binary")
				require.NoError(t, os.WriteFile(target, []byte("x"), 0o755))
				binPath = filepath.Join(sysBinDir, "tool")
				require.NoError(t, os.Symlink(target, binPath))
			} else {
				binPath = "/user-bin/tool"
			}

			st := &resource.ToolState{
				InstallPath: "/install/path",
				BinPath:     binPath,
				BinDirKind:  tt.binDirKind,
			}

			require.NoError(t, inst.Remove(context.Background(), st, "tool"))

			if tt.wantPlacerCleanup {
				assert.Contains(t, mp.gotCleanupPaths, binPath,
					"user/empty kind must call Placer.Cleanup on st.BinPath")
			} else {
				assert.NotContains(t, mp.gotCleanupPaths, binPath,
					"system kind must NOT call Placer.Cleanup on st.BinPath (RemoveSymlink handles it)")
			}
			if tt.wantSystemRemoval {
				_, err := os.Lstat(binPath)
				assert.True(t, os.IsNotExist(err), "system symlink should be removed; lstat err: %v", err)
			}
		})
	}
}

// TestToolInstaller_PassesUserBinDirToPlacer pins the wire that the Installer
// threads its userBinDir field into every binDir-taking Placer call. Without
// this, a copy-paste regression (passing "" or i.toolsDir at any of the 3
// callsites) would compile and other tests would still pass since mockPlacer
// previously ignored its args.
func TestToolInstaller_PassesUserBinDirToPlacer(t *testing.T) {
	t.Parallel()
	const sentinel = "/sentinel/bin"

	binaryContent := []byte("#!/bin/sh\necho hello")
	tarGzContent := createTarGzContent(t, "ripgrep", binaryContent)
	archiveHash := sha256Hash(tarGzContent)

	dl := &mockDownloader{archiveData: tarGzContent}
	mp := &mockPlacer{}
	installer := NewInstaller(dl, mp, sentinel, "/system-bin")

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "ripgrep"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "download",
			Version:      "14.1.1",
			Source: &resource.DownloadSource{
				URL:         "https://example.com/ripgrep.tar.gz",
				Checksum:    &resource.Checksum{Value: "sha256:" + archiveHash},
				ArchiveType: "tar.gz",
			},
		},
	}

	state, err := installer.Install(context.Background(), tool, tool.Name())
	require.NoError(t, err)
	require.NotNil(t, state)

	require.NotEmpty(t, mp.gotSymlinkBinDirs, "Symlink must be called during install")
	for _, got := range mp.gotSymlinkBinDirs {
		assert.Equal(t, sentinel, got, "Symlink must receive the installer's userBinDir")
	}
	assert.Equal(t, sentinel, mp.gotLinkPathBinDir, "LinkPath must receive the installer's userBinDir")
}

func TestToolInstaller_Install_Skip(t *testing.T) {
	t.Parallel()
	binaryContent := []byte("#!/bin/sh\necho hello")

	tmpDir := t.TempDir()
	toolsDir := filepath.Join(tmpDir, "tools")
	binDir := filepath.Join(tmpDir, "bin")

	// Pre-install the binary
	installDir := filepath.Join(toolsDir, "ripgrep", "14.1.1")
	err := os.MkdirAll(installDir, 0755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(installDir, "ripgrep"), binaryContent, 0755)
	require.NoError(t, err)

	downloader := download.NewDownloader()
	placer := place.NewPlacer(toolsDir)
	inst := NewInstaller(downloader, placer, binDir, "/system-bin")

	// No checksum - will skip if binary exists
	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "ripgrep"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "download",
			Version:      "14.1.1",
			Source: &resource.DownloadSource{
				URL:         "https://example.com/ripgrep.tar.gz",
				Checksum:    nil, // No checksum = existence check only
				ArchiveType: "tar.gz",
			},
		},
	}

	state, err := inst.Install(context.Background(), tool, "ripgrep")

	require.NoError(t, err)
	assert.NotNil(t, state)
	// Should still return valid state even if skipped
	assert.Equal(t, tool.ToolSpec.Version, state.Version)
}

// TestToolInstaller_Install_Skip_HealsNonExecutable pins issue #273: a binary placed
// non-executable (0644) by an older tomei is re-applied with a matching hash, so Validate
// returns ValidateActionSkip and Place is never called. The skip branch must still heal the
// executable bit so the tool is runnable.
func TestToolInstaller_Install_Skip_HealsNonExecutable(t *testing.T) {
	t.Parallel()
	binaryContent := []byte("#!/bin/sh\necho hello")

	tmpDir := t.TempDir()
	toolsDir := filepath.Join(tmpDir, "tools")
	binDir := filepath.Join(tmpDir, "bin")

	// Pre-install the binary as NON-executable (0644), as a zip-sourced install by an
	// older tomei would have left it.
	installDir := filepath.Join(toolsDir, "ripgrep", "14.1.1")
	require.NoError(t, os.MkdirAll(installDir, 0o755))
	binPath := filepath.Join(installDir, "ripgrep")
	require.NoError(t, os.WriteFile(binPath, binaryContent, 0o644))

	downloader := download.NewDownloader()
	placer := place.NewPlacer(toolsDir)
	inst := NewInstaller(downloader, placer, binDir, "/system-bin")

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "ripgrep"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "download",
			Version:      "14.1.1",
			Source: &resource.DownloadSource{
				URL:         "https://example.com/ripgrep.tar.gz",
				Checksum:    nil, // No checksum = existence check only → ValidateActionSkip
				ArchiveType: "tar.gz",
			},
		},
	}

	state, err := inst.Install(context.Background(), tool, "ripgrep")
	require.NoError(t, err)
	require.NotNil(t, state)

	// The skip branch healed the executable bit on the already-placed binary.
	info, err := os.Stat(binPath)
	require.NoError(t, err)
	assert.NotEqual(t, os.FileMode(0), info.Mode()&0o111, "skip path must ensure the binary is executable")
}

func TestToolInstaller_InstallFromRegistry_NoResolver(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	toolsDir := filepath.Join(tmpDir, "tools")
	binDir := filepath.Join(tmpDir, "bin")

	downloader := download.NewDownloader()
	placer := place.NewPlacer(toolsDir)
	installer := NewInstaller(downloader, placer, binDir, "/system-bin")

	// No resolver set - should fail

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "mytool"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "aqua",
			Version:      "1.0.0",
			Package: &resource.Package{
				Owner: "test",
				Repo:  "mytool",
			},
		},
	}

	_, err := installer.Install(context.Background(), tool, "mytool")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolver not configured")
}

func TestToolInstaller_InstallFromRegistry_NoRegistryRef(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	toolsDir := filepath.Join(tmpDir, "tools")
	binDir := filepath.Join(tmpDir, "bin")
	cacheDir := filepath.Join(tmpDir, "cache")

	downloader := download.NewDownloader()
	placer := place.NewPlacer(toolsDir)
	installer := NewInstaller(downloader, placer, binDir, "/system-bin")

	// Set resolver but no registry ref
	resolver := createMockResolver(t, cacheDir, "http://example.com")
	installer.SetResolver(resolver, "") // empty ref

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "mytool"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "aqua",
			Version:      "1.0.0",
			Package: &resource.Package{
				Owner: "test",
				Repo:  "mytool",
			},
		},
	}

	_, err := installer.Install(context.Background(), tool, "mytool")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ref not configured")
}

// Helper functions

func createTarGzContent(t *testing.T, binaryName string, content []byte) []byte {
	t.Helper()
	return createMultiFileTarGzContent(t, map[string][]byte{binaryName: content})
}

// createMultiFileTarGzContent builds a tar.gz archive containing multiple files,
// keyed by their in-archive path — the shape of multi-binary packages like
// gravitational/teleport (teleport/tbot, teleport/tsh, ...).
func createMultiFileTarGzContent(t *testing.T, files map[string][]byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	// Sort paths for deterministic archive layout.
	for _, p := range slices.Sorted(maps.Keys(files)) {
		content := files[p]
		hdr := &tar.Header{
			Name: p,
			Mode: 0755,
			Size: int64(len(content)),
		}
		require.NoError(t, tw.WriteHeader(hdr))
		_, err := tw.Write(content)
		require.NoError(t, err)
	}

	require.NoError(t, tw.Close())
	require.NoError(t, gw.Close())

	return buf.Bytes()
}

// createGzipContent builds a bare gzip stream (a single gzip-compressed file, NOT a
// tar.gz) wrapping content — the shape aqua's `format: gz` packages use.
func createGzipContent(t *testing.T, content []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write(content)
	require.NoError(t, err)
	require.NoError(t, gw.Close())

	return buf.Bytes()
}

func sha256Hash(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// createMockResolver creates a resolver with the given base URL for testing.
func createMockResolver(t *testing.T, cacheDir, baseURL string) *aqua.Resolver {
	t.Helper()
	return aqua.NewResolverWithBaseURL(cacheDir, baseURL)
}

// mockDownloader records whether a progress callback was passed to DownloadWithProgress.
// It writes a valid tar.gz archive to destPath so that subsequent extraction succeeds.
type mockDownloader struct {
	archiveData          []byte
	lastProgressCallback download.ProgressCallback
	lastVerifyChecksum   *resource.Checksum
}

func (m *mockDownloader) Download(_ context.Context, _, destPath string) (string, error) {
	if err := os.WriteFile(destPath, m.archiveData, 0644); err != nil {
		return "", err
	}
	return destPath, nil
}

func (m *mockDownloader) DownloadWithProgress(_ context.Context, _, destPath string, callback download.ProgressCallback) (string, error) {
	m.lastProgressCallback = callback
	if callback != nil {
		callback(100, 200) // trigger to verify which callback was called
	}
	if err := os.WriteFile(destPath, m.archiveData, 0644); err != nil {
		return "", err
	}
	return destPath, nil
}

func (m *mockDownloader) Verify(_ context.Context, _ string, cs *resource.Checksum) error {
	m.lastVerifyChecksum = cs
	return nil
}

// mockPlacer always returns install action and succeeds.
// Captures binDir args from Symlink / LinkPath for sentinel assertions.
type mockPlacer struct {
	gotSymlinkBinDirs []string
	gotLinkPathBinDir string
	gotCleanupPaths   []string // records Cleanup calls; SUB5 #228 remove-side assertions
}

func (m *mockPlacer) BinaryPath(target place.Target) string {
	return "/tools/" + target.Name + "/" + target.Version + "/" + target.BinaryName
}

func (m *mockPlacer) LinkPath(target place.Target, binDir string) string {
	m.gotLinkPathBinDir = binDir
	return binDir + "/" + target.BinaryName
}

func (m *mockPlacer) Validate(_ place.Target, _ string) (place.ValidateAction, error) {
	return place.ValidateActionInstall, nil
}

func (m *mockPlacer) Place(_ string, target place.Target) (*place.Result, error) {
	return &place.Result{
		BinaryPath: "/tools/" + target.Name + "/" + target.Version + "/" + target.BinaryName,
	}, nil
}

func (m *mockPlacer) Symlink(target place.Target, binDir string) (string, error) {
	m.gotSymlinkBinDirs = append(m.gotSymlinkBinDirs, binDir)
	return binDir + "/" + target.BinaryName, nil
}

func (m *mockPlacer) Cleanup(path string) error {
	m.gotCleanupPaths = append(m.gotCleanupPaths, path)
	return nil
}

func (m *mockPlacer) ToolsDir() string {
	return "/tools"
}

func TestToolInstaller_Install_Args(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		setup    func(inst *Installer, captureFile string)
		tool     func(captureFile string) *resource.Tool
		wantArgs string
	}{
		{
			name: "runtime delegation passes args",
			setup: func(inst *Installer, captureFile string) {
				inst.RegisterRuntime("uv", &RuntimeInfo{
					BinDir:      "/usr/local/bin",
					ToolBinPath: filepath.Dir(captureFile),
					Commands: &resource.CommandsSpec{
						Install: []string{"echo {{.Package}}=={{.Version}} {{.Args}} > " + captureFile},
					},
				})
			},
			tool: func(_ string) *resource.Tool {
				return &resource.Tool{
					BaseResource: resource.BaseResource{
						Metadata: resource.Metadata{Name: "ansible"},
					},
					ToolSpec: &resource.ToolSpec{
						RuntimeRef: "uv",
						Version:    "13.3.0",
						Package:    &resource.Package{Name: "ansible"},
						Args:       []string{"--with-executables-from", "ansible-core"},
					},
				}
			},
			wantArgs: "ansible==13.3.0 --with-executables-from ansible-core",
		},
		{
			name: "installer delegation passes args",
			setup: func(inst *Installer, captureFile string) {
				inst.RegisterInstaller("uv", &InstallerInfo{
					Type: resource.InstallTypeDelegation,
					Commands: &resource.CommandsSpec{
						Install: []string{"echo {{.Package}}=={{.Version}} {{.Args}} > " + captureFile},
					},
				})
			},
			tool: func(_ string) *resource.Tool {
				return &resource.Tool{
					BaseResource: resource.BaseResource{
						Metadata: resource.Metadata{Name: "ansible"},
					},
					ToolSpec: &resource.ToolSpec{
						InstallerRef: "uv",
						Version:      "13.3.0",
						Package:      &resource.Package{Name: "ansible"},
						Args:         []string{"--with-executables-from", "ansible-core"},
					},
				}
			},
			wantArgs: "ansible==13.3.0 --with-executables-from ansible-core",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()
			captureFile := filepath.Join(tmpDir, "captured_cmd.txt")

			inst := NewInstaller(download.NewDownloader(), place.NewPlacer(filepath.Join(tmpDir, "tools")), filepath.Join(tmpDir, "bin"), filepath.Join(tmpDir, "system-bin"))
			tt.setup(inst, captureFile)

			tool := tt.tool(captureFile)
			state, err := inst.Install(context.Background(), tool, tool.Name())
			require.NoError(t, err)
			require.NotNil(t, state)

			content, err := os.ReadFile(captureFile)
			require.NoError(t, err)
			assert.Equal(t, tt.wantArgs, strings.TrimSpace(string(content)))
		})
	}
}

// TestInstallByRuntime_MinimumReleaseAgeVarExposed verifies the runtime spec's
// MinimumReleaseAge is threaded into the delegation install command's Vars, so a
// preset can reference {{.MinimumReleaseAge}}. tomei does not enforce it here.
func TestInstallByRuntime_MinimumReleaseAgeVarExposed(t *testing.T) {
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
			inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)
			inst.RegisterRuntime("rt", &RuntimeInfo{
				ToolBinPath:       t.TempDir(),
				MinimumReleaseAge: tt.minAge,
				Commands: &resource.CommandsSpec{
					Install: []string{"echo {{.MinimumReleaseAge}}"},
				},
			})

			tool := &resource.Tool{
				BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "mytool"}},
				ToolSpec: &resource.ToolSpec{
					RuntimeRef: "rt",
					Version:    "1.0.0",
					Package:    &resource.Package{Name: "mytool"},
				},
			}

			_, err := inst.Install(context.Background(), tool, tool.Name())
			require.NoError(t, err)
			// Exactly one command (install); index [0] is unambiguous and a
			// future Check on this path would fail here rather than silently shift.
			require.Len(t, runner.executedVars, 1)
			assert.Equal(t, tt.want, runner.executedVars[0].MinimumReleaseAge)
		})
	}
}

// TestInstallByRuntime_Path pins the PATH a runtime's tool commands run with
// (#319). With InstallPath: InstallPath/bin, then the inherited PATH, then the
// runtime's BinDir (appended, so a same-named command in e.g. ~/go/bin never
// shadows the runtime or the system). Without InstallPath, BinDir alone is
// prepended as before.
func TestInstallByRuntime_Path(t *testing.T) {
	t.Parallel()
	sep := string(os.PathListSeparator)
	inherited := os.Getenv("PATH")
	join := func(parts ...string) string {
		var out []string
		for _, p := range parts {
			if p != "" {
				out = append(out, p)
			}
		}
		return strings.Join(out, sep)
	}

	tests := []struct {
		name        string
		installPath string
		binDir      string
		want        string
	}{
		{name: "installPath, inherited PATH, then binDir", installPath: "/rt/mock/stable", binDir: "/home/u/.mock/bin", want: join("/rt/mock/stable/bin", inherited, "/home/u/.mock/bin")},
		{name: "binDir only is prepended", binDir: "/home/u/.cargo/bin", want: join("/home/u/.cargo/bin", inherited)},
		{name: "installPath only", installPath: "/rt/go/1.25.1", want: join("/rt/go/1.25.1/bin", inherited)},
		{name: "binDir equal to installPath/bin is not repeated", installPath: "/rt/go/1.25.1", binDir: "/rt/go/1.25.1/bin", want: join("/rt/go/1.25.1/bin", inherited)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{checkResult: true}
			inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)
			inst.RegisterRuntime("rt", &RuntimeInfo{
				InstallPath: tt.installPath,
				BinDir:      tt.binDir,
				ToolBinPath: t.TempDir(),
				Commands:    &resource.CommandsSpec{Install: []string{"echo install"}},
			})

			tool := &resource.Tool{
				BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "mytool"}},
				ToolSpec: &resource.ToolSpec{
					RuntimeRef: "rt",
					Version:    "1.0.0",
					Package:    &resource.Package{Name: "mytool"},
				},
			}

			_, err := inst.Install(context.Background(), tool, tool.Name())
			require.NoError(t, err)
			require.Len(t, runner.executedEnv, 1)
			assert.Equal(t, tt.want, runner.executedEnv[0]["PATH"])
		})
	}
}

// TestInstallByInstaller_MinimumReleaseAgeVarExposed mirrors the runtime case for
// the installer-delegation path.
func TestInstallByInstaller_MinimumReleaseAgeVarExposed(t *testing.T) {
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
			inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)
			inst.RegisterInstaller("inst", &InstallerInfo{
				Type:              resource.InstallTypeDelegation,
				MinimumReleaseAge: tt.minAge,
				Commands: &resource.CommandsSpec{
					Install: []string{"echo {{.MinimumReleaseAge}}"},
				},
			})

			tool := &resource.Tool{
				BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "mytool"}},
				ToolSpec: &resource.ToolSpec{
					InstallerRef: "inst",
					Version:      "1.0.0",
					Package:      &resource.Package{Name: "mytool"},
				},
			}

			_, err := inst.Install(context.Background(), tool, tool.Name())
			require.NoError(t, err)
			// Exactly one command (install); index [0] is unambiguous and a
			// future Check on this path would fail here rather than silently shift.
			require.Len(t, runner.executedVars, 1)
			assert.Equal(t, tt.want, runner.executedVars[0].MinimumReleaseAge)
		})
	}
}

// TestToolInstaller_RuntimeRef_InstallDirIsAnError pins #319: a runtime's tool
// commands do not get {{.InstallDir}}, so referencing it fails before the
// shell runs, with an error that says where the variable is available.
func TestToolInstaller_RuntimeRef_InstallDirIsAnError(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	marker := filepath.Join(tmpDir, "ran")

	inst := NewInstaller(
		download.NewDownloader(),
		place.NewPlacer(filepath.Join(tmpDir, "tools")),
		filepath.Join(tmpDir, "bin"),
		filepath.Join(tmpDir, "system-bin"),
	)
	inst.RegisterRuntime("rt", &RuntimeInfo{
		InstallPath: filepath.Join(tmpDir, "runtimes", "rt", "1.0.0"),
		ToolBinPath: filepath.Join(tmpDir, "tool-bin"),
		Commands: &resource.CommandsSpec{
			Install: []string{"touch " + marker, "echo {{$v := .}}{{$v.InstallDir}}"},
		},
	})

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "mytool"}},
		ToolSpec: &resource.ToolSpec{
			RuntimeRef: "rt",
			Version:    "1.0.0",
			Package:    &resource.Package{Name: "mytool"},
		},
	}

	_, err := inst.Install(context.Background(), tool, tool.Name())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "{{.InstallDir}} is only available in a Runtime's bootstrap, env, resolveVersion and remove")
	assert.NoFileExists(t, marker, "the command must not reach the shell")
}

// TestToolInstaller_RuntimeRef_SubstitutesIntoVersion locks the install-time
// invariant: when ToolSpec.SHA is set, the SHA is substituted into the
// {{.Version}} template slot so the preset's "go install pkg@{{.Version}}"
// expands to "@<sha>". The persisted ToolState stores spec.SHA in state.SHA
// while state.Version remains empty (the exclusivity invariant from Validate).
func TestToolInstaller_RuntimeRef_SubstitutesIntoVersion(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	captureFile := filepath.Join(tmpDir, "captured_cmd.txt")

	inst := NewInstaller(
		download.NewDownloader(),
		place.NewPlacer(filepath.Join(tmpDir, "tools")),
		filepath.Join(tmpDir, "bin"),
		filepath.Join(tmpDir, "system-bin"),
	)
	inst.RegisterRuntime("go", &RuntimeInfo{
		BinDir:      "/usr/local/bin",
		ToolBinPath: filepath.Dir(captureFile),
		Commands: &resource.CommandsSpec{
			Install: []string{"echo {{.Package}}@{{.Version}} > " + captureFile},
		},
	})

	const sha = "0123456789abcdef0123456789abcdef01234567"
	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "gopls"},
		},
		ToolSpec: &resource.ToolSpec{
			RuntimeRef: "go",
			SHA:        sha,
			Package:    &resource.Package{Name: "golang.org/x/tools/gopls"},
		},
	}

	state, err := inst.Install(context.Background(), tool, tool.Name())
	require.NoError(t, err)
	require.NotNil(t, state)

	content, err := os.ReadFile(captureFile)
	require.NoError(t, err)
	assert.Equal(t, "golang.org/x/tools/gopls@"+sha, strings.TrimSpace(string(content)),
		"SHA must flow into {{.Version}} so go-install templates expand to @<sha>")

	assert.Equal(t, sha, state.SHA, "state.SHA records the pinned SHA")
	assert.Empty(t, state.Version, "state.Version stays empty when sha is set (exclusivity invariant)")
	// Regression (Copilot R1): sha-pinned tools must classify as VersionExact,
	// NOT VersionLatest. ClassifyVersion("") would return VersionLatest by
	// default and tomei's --sync / --update-tools modes (engine.applyUpdateTaints)
	// would then taint the tool, causing surprise reinstalls of a SHA pin.
	assert.Equal(t, resource.VersionExact, state.VersionKind,
		"sha-pinned tools must classify as VersionExact so --sync/--update-tools don't taint them")

	// spec must not be mutated — buildDelegationState reads it after install.
	assert.Empty(t, tool.ToolSpec.Version, "spec.Version untouched after install")
	assert.Equal(t, sha, tool.ToolSpec.SHA, "spec.SHA untouched after install")
}

func TestToolInstaller_ProgressCallback_Priority(t *testing.T) {
	t.Parallel()
	archiveData := createTarGzContent(t, "mytool", []byte("#!/bin/sh\necho hello"))

	makeTool := func() *resource.Tool {
		return &resource.Tool{
			BaseResource: resource.BaseResource{
				Metadata: resource.Metadata{Name: "mytool"},
			},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "download",
				Version:      "1.0.0",
				Source: &resource.DownloadSource{
					URL:         "https://example.com/mytool.tar.gz",
					Checksum:    &resource.Checksum{Value: "sha256:dummy"},
					ArchiveType: "tar.gz",
				},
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
			dl := &mockDownloader{archiveData: archiveData}
			installer := NewInstaller(dl, &mockPlacer{}, "/bin", "/system-bin")

			var fieldCalled, ctxCalled bool

			if tt.fieldCallback {
				installer.SetProgressCallback(func(_, _ int64) { fieldCalled = true })
			}

			ctx := context.Background()
			if tt.ctxCallback {
				ctx = download.WithCallback(ctx, download.ProgressCallback(func(_, _ int64) { ctxCalled = true }))
			}

			_, err := installer.Install(ctx, makeTool(), "mytool")
			require.NoError(t, err)

			assert.Equal(t, tt.wantField, fieldCalled, "field callback")
			assert.Equal(t, tt.wantCtx, ctxCalled, "context callback")

			if !tt.fieldCallback && !tt.ctxCallback {
				assert.Nil(t, dl.lastProgressCallback, "callback should be nil")
			}
		})
	}
}

// --- Commands pattern tests ---

// mockCommandRunner records commands executed for verification.
type mockCommandRunner struct {
	executedCmds [][]string
	executedVars []command.Vars
	executedEnv  []map[string]string // env map per delegation command (nil for Execute)
	methods      []string            // "Execute", "ExecuteWithEnv", "ExecuteWithOutput", "Check"
	checkedCmds  [][]string
	checkResult  bool
	executeErr   error
}

func (m *mockCommandRunner) Execute(_ context.Context, cmds []string, vars command.Vars) error {
	m.methods = append(m.methods, "Execute")
	m.executedCmds = append(m.executedCmds, cmds)
	m.executedVars = append(m.executedVars, vars)
	m.executedEnv = append(m.executedEnv, nil)
	return m.executeErr
}

func (m *mockCommandRunner) ExecuteWithEnv(_ context.Context, cmds []string, vars command.Vars, env map[string]string) error {
	m.methods = append(m.methods, "ExecuteWithEnv")
	m.executedCmds = append(m.executedCmds, cmds)
	m.executedVars = append(m.executedVars, vars)
	m.executedEnv = append(m.executedEnv, env)
	return m.executeErr
}

func (m *mockCommandRunner) ExecuteWithOutput(_ context.Context, cmds []string, vars command.Vars, env map[string]string, _ command.OutputCallback) error {
	m.methods = append(m.methods, "ExecuteWithOutput")
	m.executedCmds = append(m.executedCmds, cmds)
	m.executedVars = append(m.executedVars, vars)
	m.executedEnv = append(m.executedEnv, env)
	return m.executeErr
}

func (m *mockCommandRunner) Check(_ context.Context, cmds []string, vars command.Vars, env map[string]string) bool {
	m.methods = append(m.methods, "Check")
	m.checkedCmds = append(m.checkedCmds, cmds)
	m.executedVars = append(m.executedVars, vars)
	m.executedEnv = append(m.executedEnv, env)
	return m.checkResult
}

// mockCaptureRunner for resolve.Resolver
type mockCaptureRunner struct {
	result string
	err    error
	called bool
}

func (m *mockCaptureRunner) ExecuteCapture(_ context.Context, _ []string, _ command.Vars, _ map[string]string) (string, error) {
	m.called = true
	return m.result, m.err
}

func makeCommandsTool(cmds *resource.ToolCommandSet, version string) *resource.Tool {
	return &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "mytool"},
		},
		ToolSpec: &resource.ToolSpec{
			Version:  version,
			Commands: cmds,
		},
	}
}

func TestInstallByCommands(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		cmds               *resource.ToolCommandSet
		version            string
		action             resource.ActionType
		checkResult        bool
		executeErr         error
		resolver           *mockCaptureRunner // nil = no resolver
		wantErr            string
		wantCmds           [][]string // expected commands executed
		wantVersion        string
		wantVersionKind    resource.VersionKind
		wantSpecVersion    string
		wantCommands       bool  // state should contain Commands
		wantResolverCalled *bool // nil = don't check, non-nil = assert value
	}{
		{
			name: "fresh install",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"curl -fsSL https://example.com/install.sh | sh"},
					Check:   []string{"tool --version"},
				},
			},
			checkResult:     true,
			wantCmds:        [][]string{{"curl -fsSL https://example.com/install.sh | sh"}},
			wantVersionKind: resource.VersionLatest,
			wantCommands:    true,
		},
		{
			name: "upgrade with update command",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"curl -fsSL https://example.com/install.sh | sh"},
				},
				Update: []string{"tool update"},
			},
			action:          resource.ActionUpgrade,
			checkResult:     true,
			wantCmds:        [][]string{{"tool update"}},
			wantVersionKind: resource.VersionLatest,
			wantCommands:    true,
		},
		{
			name: "upgrade falls back to install when no update",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"curl -fsSL https://example.com/install.sh | sh"},
				},
			},
			action:          resource.ActionUpgrade,
			checkResult:     true,
			wantCmds:        [][]string{{"curl -fsSL https://example.com/install.sh | sh"}},
			wantVersionKind: resource.VersionLatest,
			wantCommands:    true,
		},
		{
			name: "reinstall uses update command",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"install-cmd"},
				},
				Update: []string{"update-cmd"},
			},
			action:          resource.ActionReinstall,
			checkResult:     true,
			wantCmds:        [][]string{{"update-cmd"}},
			wantVersionKind: resource.VersionLatest,
			wantCommands:    true,
		},
		{
			name: "install failure propagates",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"bad-cmd"},
				},
			},
			executeErr: fmt.Errorf("install failed"),
			wantErr:    "failed to execute command",
		},
		{
			name: "check after install succeeds",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"install-cmd"},
					Check:   []string{"check-cmd"},
				},
			},
			checkResult:     true,
			wantCmds:        [][]string{{"install-cmd"}},
			wantVersionKind: resource.VersionLatest,
			wantCommands:    true,
		},
		{
			name: "check failure after install",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"install-cmd"},
					Check:   []string{"check-cmd"},
				},
			},
			checkResult: false,
			wantErr:     "check command failed",
		},
		{
			name: "state contains all commands",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"install-cmd"},
					Check:   []string{"check-cmd"},
					Remove:  []string{"remove-cmd"},
				},
				Update:         []string{"update-cmd"},
				ResolveVersion: []string{"resolve-cmd"},
			},
			version:         "1.0.0",
			checkResult:     true,
			wantVersion:     "1.0.0",
			wantVersionKind: resource.VersionExact,
			wantSpecVersion: "1.0.0",
			wantCommands:    true,
		},
		{
			name: "resolveVersion populates state",
			cmds: &resource.ToolCommandSet{
				CommandSet:     resource.CommandSet{Install: []string{"install-cmd"}},
				ResolveVersion: []string{"tool --version"},
			},
			checkResult:     true,
			resolver:        &mockCaptureRunner{result: "1.0.34"},
			wantVersion:     "1.0.34",
			wantVersionKind: resource.VersionLatest,
			wantCommands:    true,
		},
		{
			name: "resolveVersion soft-fail",
			cmds: &resource.ToolCommandSet{
				CommandSet:     resource.CommandSet{Install: []string{"install-cmd"}},
				ResolveVersion: []string{"tool --version"},
			},
			checkResult:     true,
			resolver:        &mockCaptureRunner{err: fmt.Errorf("resolve failed")},
			wantVersionKind: resource.VersionLatest,
			wantCommands:    true,
		},
		{
			name: "exact version skips resolveVersion",
			cmds: &resource.ToolCommandSet{
				CommandSet:     resource.CommandSet{Install: []string{"install-cmd"}},
				ResolveVersion: []string{"tool --version"},
			},
			version:            "1.0.0",
			checkResult:        true,
			resolver:           &mockCaptureRunner{result: "should-not-be-called"},
			wantVersion:        "1.0.0",
			wantVersionKind:    resource.VersionExact,
			wantSpecVersion:    "1.0.0",
			wantCommands:       true,
			wantResolverCalled: new(bool),
		},
		{
			name: "empty version resolves to latest",
			cmds: &resource.ToolCommandSet{
				CommandSet:     resource.CommandSet{Install: []string{"install-cmd"}},
				ResolveVersion: []string{"tool --version"},
			},
			checkResult:     true,
			resolver:        &mockCaptureRunner{result: "2.0.0"},
			wantVersion:     "2.0.0",
			wantVersionKind: resource.VersionLatest,
			wantCommands:    true,
		},
		{
			name: "latest string resolves to VersionLatest",
			cmds: &resource.ToolCommandSet{
				CommandSet:     resource.CommandSet{Install: []string{"install-cmd"}},
				ResolveVersion: []string{"tool --version"},
			},
			version:         "latest",
			checkResult:     true,
			resolver:        &mockCaptureRunner{result: "4.0.0"},
			wantVersion:     "4.0.0",
			wantVersionKind: resource.VersionLatest,
			wantSpecVersion: "latest",
			wantCommands:    true,
		},
		{
			name: "latest string without resolver",
			cmds: &resource.ToolCommandSet{
				CommandSet: resource.CommandSet{
					Install: []string{"install-cmd"},
				},
			},
			version:         "latest",
			checkResult:     true,
			wantVersion:     "latest",
			wantVersionKind: resource.VersionLatest,
			wantSpecVersion: "latest",
			wantCommands:    true,
		},
		{
			name: "alias version resolves to VersionAlias",
			cmds: &resource.ToolCommandSet{
				CommandSet:     resource.CommandSet{Install: []string{"install-cmd"}},
				ResolveVersion: []string{"tool --version"},
			},
			version:         "stable",
			checkResult:     true,
			resolver:        &mockCaptureRunner{result: "3.2.1"},
			wantVersion:     "3.2.1",
			wantVersionKind: resource.VersionAlias,
			wantSpecVersion: "stable",
			wantCommands:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{checkResult: tt.checkResult, executeErr: tt.executeErr}
			inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)

			if tt.resolver != nil {
				inst.SetVersionResolver(resolve.NewResolver(tt.resolver, nil))
			}

			tool := makeCommandsTool(tt.cmds, tt.version)

			ctx := context.Background()
			if tt.action != "" {
				ctx = executor.WithAction(ctx, tt.action)
			}

			state, err := inst.Install(ctx, tool, "mytool")

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, state)

			if tt.wantCmds != nil {
				assert.Equal(t, tt.wantCmds, runner.executedCmds)
			}
			assert.Equal(t, tt.wantVersion, state.Version)
			assert.Equal(t, tt.wantVersionKind, state.VersionKind)
			assert.Equal(t, tt.wantSpecVersion, state.SpecVersion)
			if tt.wantCommands {
				assert.Equal(t, tt.cmds, state.Commands)
			}
			if tt.wantResolverCalled != nil && tt.resolver != nil {
				assert.Equal(t, *tt.wantResolverCalled, tt.resolver.called, "resolver.called")
			}
		})
	}
}

func TestRemoveByCommands(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		state      *resource.ToolState
		executeErr error
		wantErr    string
		wantCmds   [][]string
	}{
		{
			name: "remove with command",
			state: &resource.ToolState{
				Version: "1.0.0",
				Commands: &resource.ToolCommandSet{
					CommandSet: resource.CommandSet{
						Install: []string{"install-cmd"},
						Remove:  []string{"tool uninstall"},
					},
				},
			},
			wantCmds: [][]string{{"tool uninstall"}},
		},
		{
			name: "remove without command is no-op",
			state: &resource.ToolState{
				Version: "1.0.0",
				Commands: &resource.ToolCommandSet{
					CommandSet: resource.CommandSet{
						Install: []string{"install-cmd"},
					},
				},
			},
		},
		{
			name: "remove failure propagates",
			state: &resource.ToolState{
				Version: "1.0.0",
				Commands: &resource.ToolCommandSet{
					CommandSet: resource.CommandSet{
						Install: []string{"install-cmd"},
						Remove:  []string{"tool uninstall"},
					},
				},
			},
			executeErr: fmt.Errorf("uninstall failed"),
			wantErr:    "failed to execute remove command",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{checkResult: true, executeErr: tt.executeErr}
			inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)

			err := inst.Remove(context.Background(), tt.state, "mytool")

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)

			if tt.wantCmds != nil {
				assert.Equal(t, tt.wantCmds, runner.executedCmds)
			} else {
				assert.Empty(t, runner.executedCmds)
			}
		})
	}
}

func TestInstallFromRegistry_ChecksumAlgorithmPropagation(t *testing.T) {
	t.Parallel()

	binaryContent := []byte("#!/bin/sh\necho hello")
	tarGzContent := createTarGzContent(t, "mytool", binaryContent)

	// Setup aqua registry cache with checksum algorithm
	cacheDir := t.TempDir()
	ref := aqua.RegistryRef("v4.465.0")
	pkg := "test/mytool"

	registryYAML := `packages:
  - type: github_release
    repo_owner: test
    repo_name: mytool
    asset: mytool_{{trimV .Version}}_{{.OS}}_{{.Arch}}.tar.gz
    format: tar.gz
    checksum:
      type: github_release
      asset: mytool_{{trimV .Version}}_{{.OS}}_{{.Arch}}.tar.gz.sha256
      algorithm: sha256
`
	cacheFile := filepath.Join(cacheDir, ref.String(), "pkgs", pkg, "registry.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte(registryYAML), 0o644))

	dl := &mockDownloader{archiveData: tarGzContent}
	inst := NewInstaller(dl, &mockPlacer{}, "/bin", "/system-bin")

	resolver := aqua.NewResolver(cacheDir, nil)
	inst.SetResolver(resolver, ref)

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "mytool"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "aqua",
			Version:      "v1.0.0",
			Package: &resource.Package{
				Owner: "test",
				Repo:  "mytool",
			},
		},
	}

	state, err := inst.Install(context.Background(), tool, "mytool")
	require.NoError(t, err)
	require.NotNil(t, state)

	// Verify ChecksumAlgorithm was propagated to the checksum passed to Verify
	require.NotNil(t, dl.lastVerifyChecksum, "Verify should have been called with a checksum")
	assert.Equal(t, "sha256", string(dl.lastVerifyChecksum.Algorithm), "algorithm should be propagated from aqua resolver")
	assert.NotEmpty(t, dl.lastVerifyChecksum.URL, "checksum URL should be set")
}

func TestExtractBinaryMapping(t *testing.T) {
	t.Parallel()
	// Multi-binary package shape (e.g. gravitational/teleport ships
	// tbot/tctl/teleport/tsh in one archive).
	multiToolFiles := []aqua.FileSpec{
		{Name: "agent", Src: "multitool/agent"},
		{Name: "server", Src: "multitool/server"},
		{Name: "multitool", Src: "multitool/multitool"},
		{Name: "client", Src: "multitool/client"},
	}

	tests := []struct {
		name              string
		desiredName       string
		files             []aqua.FileSpec
		wantBinaryName    string
		wantSrcBinaryName string
		wantErr           bool
	}{
		{
			name:              "empty files uses desired name",
			desiredName:       "mytool",
			files:             nil,
			wantBinaryName:    "mytool",
			wantSrcBinaryName: "",
		},
		{
			name:        "files[].name overrides binary name",
			desiredName: "krew",
			files: []aqua.FileSpec{
				{Name: "krew", Src: "krew-linux_arm64"},
			},
			wantBinaryName:    "krew",
			wantSrcBinaryName: "krew-linux_arm64",
		},
		{
			name:        "files[].src with path prefix extracts base name",
			desiredName: "helm",
			files: []aqua.FileSpec{
				{Name: "helm", Src: "linux-arm64/helm"},
			},
			wantBinaryName:    "helm",
			wantSrcBinaryName: "helm",
		},
		{
			name:        "files[].src with deep path extracts base name",
			desiredName: "gh",
			files: []aqua.FileSpec{
				{Name: "gh", Src: "gh_2.86.0_linux_amd64/bin/gh"},
			},
			wantBinaryName:    "gh",
			wantSrcBinaryName: "gh",
		},
		{
			name:        "single unmatched file keeps registry name mapping",
			desiredName: "cli",
			files: []aqua.FileSpec{
				{Name: "gh"},
			},
			wantBinaryName:    "gh",
			wantSrcBinaryName: "",
		},
		{
			// Installing files[0] would silently place the wrong binary.
			name:        "multiple files without match is an error",
			desiredName: "multi",
			files: []aqua.FileSpec{
				{Name: "first", Src: "first-bin"},
				{Name: "second", Src: "second-bin"},
			},
			wantErr: true,
		},
		{
			// The entry matching the desired name must be selected, not files[0].
			name:              "multiple files selects entry matching desired name",
			desiredName:       "client",
			files:             multiToolFiles,
			wantBinaryName:    "client",
			wantSrcBinaryName: "client",
		},
		{
			name:              "multiple files selects non-first match",
			desiredName:       "server",
			files:             multiToolFiles,
			wantBinaryName:    "server",
			wantSrcBinaryName: "server",
		},
		{
			name:        "multiple files match without src",
			desiredName: "client",
			files: []aqua.FileSpec{
				{Name: "agent"},
				{Name: "server"},
				{Name: "client"},
			},
			wantBinaryName:    "client",
			wantSrcBinaryName: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := extractBinaryMapping(tt.desiredName, tt.files)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "binaryName")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantBinaryName, cfg.BinaryName)
			assert.Equal(t, tt.wantSrcBinaryName, cfg.SrcBinaryName)
		})
	}
}

// TestToolInstaller_Install_RejectsUnsafeSrcBinaryName pins the #281 defense-in-depth:
// SrcBinaryName (from untrusted registry files[].src) is now used as a path component
// via Target.SearchName(), and path.Base does not neutralize "..". A registry mapping
// whose src basename is path-unsafe must be rejected before any download/extraction.
func TestToolInstaller_Install_RejectsUnsafeSrcBinaryName(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cacheDir := t.TempDir()
	ref := aqua.RegistryRef("v4.465.0")
	pkg := "evil/evil"

	// src renders to ".."; path.Base("..") == ".." → must be rejected.
	registryYAML := `packages:
  - type: github_release
    repo_owner: evil
    repo_name: evil
    asset: evil-{{.OS}}-{{.Arch}}.gz
    format: gz
    files:
      - name: evil
        src: ".."
`
	cacheFile := filepath.Join(cacheDir, ref.String(), "pkgs", pkg, "registry.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte(registryYAML), 0o644))

	inst := NewInstaller(&mockDownloader{}, place.NewPlacer(filepath.Join(tmpDir, "tools")), filepath.Join(tmpDir, "bin"), "/system-bin")
	inst.SetResolver(aqua.NewResolver(cacheDir, nil), ref)

	tool := &resource.Tool{
		BaseResource: resource.BaseResource{
			Metadata: resource.Metadata{Name: "evil"},
		},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "aqua",
			Version:      "v1.0.0",
			Package:      &resource.Package{Owner: "evil", Repo: "evil"},
		},
	}

	_, err := inst.Install(context.Background(), tool, tool.Name())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "srcBinaryName")
}

// TestInstallByInstaller_PrependsBinDirToPath pins #269: a delegation installer's
// own binDir is prepended to the PATH used to run its commands, so a bare command
// (e.g. `brew install`) resolves even when the binary isn't otherwise on PATH.
func TestInstallByInstaller_PrependsBinDirToPath(t *testing.T) {
	t.Parallel()
	sep := string(os.PathListSeparator)

	newTool := func() *resource.Tool {
		return &resource.Tool{
			BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "mytool"}},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "inst",
				Version:      "1.0.0",
				Package:      &resource.Package{Name: "mytool"},
			},
		}
	}
	registerWithBinDir := func(inst *Installer) {
		inst.RegisterInstaller("inst", &InstallerInfo{
			Type:     resource.InstallTypeDelegation,
			BinDir:   "/opt/homebrew/bin",
			Commands: &resource.CommandsSpec{Install: []string{"faketool install {{.Package}}"}},
		})
	}

	t.Run("binDir prepended to PATH", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)
		registerWithBinDir(inst)

		_, err := inst.Install(context.Background(), newTool(), "mytool")
		require.NoError(t, err)
		require.Len(t, runner.executedEnv, 1)
		// Assert on the first component (not a trailing separator): an empty
		// inherited $PATH legitimately yields exactly "/opt/homebrew/bin".
		parts := strings.Split(runner.executedEnv[0]["PATH"], sep)
		assert.Equal(t, "/opt/homebrew/bin", parts[0],
			"installer binDir must be the first PATH component; got %q", runner.executedEnv[0]["PATH"])
	})

	t.Run("binDir precedes toolRef binDir", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)
		registerWithBinDir(inst)
		inst.SetToolBinPaths(map[string]string{"inst": "/tool/bin"})

		_, err := inst.Install(context.Background(), newTool(), "mytool")
		require.NoError(t, err)
		require.Len(t, runner.executedEnv, 1)
		parts := strings.Split(runner.executedEnv[0]["PATH"], sep)
		require.GreaterOrEqual(t, len(parts), 2)
		assert.Equal(t, "/opt/homebrew/bin", parts[0], "installer binDir must come first")
		assert.Equal(t, "/tool/bin", parts[1], "toolRef binDir must come second")
	})

	t.Run("no binDir and no toolRef -> no PATH override", func(t *testing.T) {
		t.Parallel()
		runner := &mockCommandRunner{checkResult: true}
		inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)
		inst.RegisterInstaller("inst", &InstallerInfo{
			Type:     resource.InstallTypeDelegation,
			Commands: &resource.CommandsSpec{Install: []string{"faketool install {{.Package}}"}},
		})

		_, err := inst.Install(context.Background(), newTool(), "mytool")
		require.NoError(t, err)
		require.Len(t, runner.executedEnv, 1)
		_, hasPath := runner.executedEnv[0]["PATH"]
		assert.False(t, hasPath, "no binDir/toolRef should leave PATH unset (inherited): %v", runner.executedEnv[0])
	})
}

// TestCheckInstalled pins the affirmation a commands-pattern refresh failure
// needs to be soft (#313 A1): CheckInstalled runs the tool's commands.check
// (with the tool's name and spec version) and reports whether it passed.
// Without commands or without a check nothing can be affirmed: false, and no
// command runs.
func TestCheckInstalled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		cmds        *resource.ToolCommandSet
		checkResult bool
		want        bool
		wantChecked bool
	}{
		{
			name:        "check passes",
			cmds:        &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"install-cmd"}, Check: []string{"check-cmd"}}},
			checkResult: true,
			want:        true,
			wantChecked: true,
		},
		{
			name:        "check fails",
			cmds:        &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"install-cmd"}, Check: []string{"check-cmd"}}},
			checkResult: false,
			want:        false,
			wantChecked: true,
		},
		{
			name:        "no check",
			cmds:        &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"install-cmd"}}},
			checkResult: true,
			want:        false,
		},
		{
			name:        "not a commands tool",
			cmds:        nil,
			checkResult: true,
			want:        false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &mockCommandRunner{checkResult: tt.checkResult}
			inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", runner)
			tool := &resource.Tool{
				BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "mytool"}},
				ToolSpec:     &resource.ToolSpec{Version: "1.0.0", Commands: tt.cmds},
			}
			if tt.cmds == nil {
				tool.ToolSpec.InstallerRef = resource.InstallerNameAqua
				tool.ToolSpec.Package = &resource.Package{Owner: "o", Repo: "mytool"}
			}

			assert.Equal(t, tt.want, inst.CheckInstalled(context.Background(), tool, "mytool"))
			if tt.wantChecked {
				require.Equal(t, [][]string{{"check-cmd"}}, runner.checkedCmds)
				require.Len(t, runner.executedVars, 1)
				assert.Equal(t, "mytool", runner.executedVars[0].Name)
				assert.Equal(t, "1.0.0", runner.executedVars[0].Version)
			} else {
				assert.Empty(t, runner.methods, "nothing runs without a check")
			}
		})
	}
}
