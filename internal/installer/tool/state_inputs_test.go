package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/reconciler"
	"github.com/terassyi/tomei/internal/registry/aqua"
	"github.com/terassyi/tomei/internal/resource"
)

// Acceptance tests for #313: the state every install path records carries the
// declared install inputs, so reconciler.ToolInputsDiffer sees no diff for an
// unchanged manifest after the state is read back from state.json. In
// particular Args and RepositoryRef are persisted by every state constructor.

// siRoundTrip returns the state as it is read back from state.json.
func siRoundTrip(t *testing.T, s *resource.ToolState) *resource.ToolState {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	var out resource.ToolState
	require.NoError(t, json.Unmarshal(b, &out))
	return &out
}

func siTool(name string, spec resource.ToolSpec) *resource.Tool {
	return &resource.Tool{
		BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: name}},
		ToolSpec:     &spec,
	}
}

// siRegistryInstaller is an Installer whose aqua resolver reads package
// test/<name> from a local registry cache (no network).
func siRegistryInstaller(t *testing.T, name string) *Installer {
	t.Helper()
	cacheDir := t.TempDir()
	ref := aqua.RegistryRef("v4.465.0")
	registryYAML := `packages:
  - type: github_release
    repo_owner: test
    repo_name: ` + name + `
    asset: ` + name + `_{{trimV .Version}}_{{.OS}}_{{.Arch}}.tar.gz
    format: tar.gz
    checksum:
      type: github_release
      asset: ` + name + `_{{trimV .Version}}_{{.OS}}_{{.Arch}}.tar.gz.sha256
      algorithm: sha256
`
	cacheFile := filepath.Join(cacheDir, ref.String(), "pkgs", "test", name, "registry.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte(registryYAML), 0o644))

	dl := &mockDownloader{archiveData: createTarGzContent(t, name, []byte("#!/bin/sh\n"))}
	// The system bin dir is real: privileged installs symlink into it on disk.
	inst := NewInstallerWithRunner(dl, &mockPlacer{}, "/bin", t.TempDir(), &mockCommandRunner{checkResult: true})
	inst.SetResolver(aqua.NewResolver(cacheDir, nil), ref)
	return inst
}

// siDelegationInstaller is an Installer with a runtime "uv" and a delegation
// installer "helm", whose commands are recorded by a mock runner.
func siDelegationInstaller(t *testing.T) *Installer {
	t.Helper()
	inst := NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", &mockCommandRunner{checkResult: true})
	inst.RegisterRuntime("uv", &RuntimeInfo{
		ToolBinPath: t.TempDir(),
		Commands:    &resource.CommandsSpec{Install: []string{"uv tool install {{.Package}} {{.Args}}"}},
	})
	inst.RegisterInstaller("helm", &InstallerInfo{
		Type:     resource.InstallTypeDelegation,
		Commands: &resource.CommandsSpec{Install: []string{"helm install {{.Package}} {{.Args}}"}},
	})
	return inst
}

func siExpandToolSet(t *testing.T, ts *resource.ToolSet, name string) *resource.Tool {
	t.Helper()
	expanded, err := ts.Expand()
	require.NoError(t, err)
	for _, r := range expanded {
		if tool, ok := r.(*resource.Tool); ok && tool.Name() == name {
			return tool
		}
	}
	t.Fatalf("tool %s not expanded from the ToolSet", name)
	return nil
}

// TestInstall_StateHasNoInputDrift installs a tool through each install path
// (Install() dispatch) with the real state constructors, reads the state back
// as from state.json, and requires no input diff against the same spec. It
// also requires Args and RepositoryRef to be recorded as declared.
func TestInstall_StateHasNoInputDrift(t *testing.T) {
	t.Parallel()

	args := []string{"--with-executables-from", "ansible-core"}

	tests := []struct {
		name      string
		installer func(t *testing.T) *Installer
		tool      func(t *testing.T) *resource.Tool
	}{
		{
			name: "commands pattern",
			installer: func(_ *testing.T) *Installer {
				return NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", &mockCommandRunner{checkResult: true})
			},
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("mytool", resource.ToolSpec{
					Version: "1.0.0",
					Commands: &resource.ToolCommandSet{
						CommandSet: resource.CommandSet{
							Install: []string{"curl -fsSL https://example.com/install.sh | sh"},
							Check:   []string{"mytool --version"},
							Remove:  []string{"rm -f ~/.local/bin/mytool"},
						},
						Update: []string{"mytool self-update"},
					},
					Args: args,
				})
			},
		},
		{
			name: "commands pattern with empty check and update",
			installer: func(_ *testing.T) *Installer {
				return NewInstallerWithRunner(download.NewDownloader(), &mockPlacer{}, "/bin", "/system-bin", &mockCommandRunner{checkResult: true})
			},
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("mytool", resource.ToolSpec{
					Commands: &resource.ToolCommandSet{
						CommandSet: resource.CommandSet{Install: []string{"install-cmd"}, Check: []string{}},
						Update:     []string{},
					},
					Args: []string{},
				})
			},
		},
		{
			name:      "runtimeRef delegation",
			installer: siDelegationInstaller,
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("ansible", resource.ToolSpec{RuntimeRef: "uv", Package: &resource.Package{Name: "ansible"}, Args: args})
			},
		},
		{
			name:      "installer delegation with repositoryRef",
			installer: siDelegationInstaller,
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("nginx", resource.ToolSpec{InstallerRef: "helm", RepositoryRef: "bitnami", Package: &resource.Package{Name: "bitnami/nginx"}, Args: []string{"--devel"}})
			},
		},
		{
			name:      "aqua registry",
			installer: func(t *testing.T) *Installer { return siRegistryInstaller(t, "mytool") },
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("mytool", resource.ToolSpec{
					InstallerRef:  resource.InstallerNameAqua,
					RepositoryRef: "internal-mirror",
					Version:       "v1.0.0",
					Package:       &resource.Package{Owner: "test", Repo: "mytool"},
					Args:          []string{"--unused"},
				})
			},
		},
		{
			name: "explicit download",
			installer: func(t *testing.T) *Installer {
				dl := &mockDownloader{archiveData: createTarGzContent(t, "mytool", []byte("#!/bin/sh\n"))}
				return NewInstallerWithRunner(dl, &mockPlacer{}, "/bin", "/system-bin", &mockCommandRunner{checkResult: true})
			},
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("mytool", resource.ToolSpec{
					InstallerRef:  resource.InstallerNameDownload,
					RepositoryRef: "internal-mirror",
					Version:       "1.0.0",
					Source: &resource.DownloadSource{
						URL:         "https://example.com/mytool_1.0.0_linux_amd64.tar.gz",
						Checksum:    &resource.Checksum{Value: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
						ArchiveType: "tar.gz",
					},
					Args: []string{"--unused"},
				})
			},
		},
		{
			// privileged is an input of the tomei-managed download/registry
			// patterns (system bin dir routing); the constructors record it.
			name:      "aqua registry, privileged",
			installer: func(t *testing.T) *Installer { return siRegistryInstaller(t, "mytool") },
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("mytool", resource.ToolSpec{
					InstallerRef: resource.InstallerNameAqua,
					Version:      "v1.0.0",
					Package:      &resource.Package{Owner: "test", Repo: "mytool"},
					Privileged:   true,
				})
			},
		},
		{
			name: "explicit download, privileged",
			installer: func(t *testing.T) *Installer {
				dl := &mockDownloader{archiveData: createTarGzContent(t, "mytool", []byte("#!/bin/sh\n"))}
				return NewInstallerWithRunner(dl, &mockPlacer{}, "/bin", t.TempDir(), &mockCommandRunner{checkResult: true})
			},
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("mytool", resource.ToolSpec{
					InstallerRef: resource.InstallerNameDownload,
					Version:      "1.0.0",
					Source: &resource.DownloadSource{
						URL:         "https://example.com/mytool_1.0.0_linux_amd64.tar.gz",
						Checksum:    &resource.Checksum{Value: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
						ArchiveType: "tar.gz",
					},
					Privileged: true,
				})
			},
		},
		{
			// privileged is ignored for installer delegation (the installer
			// owns the destination) and buildDelegationState does not record
			// it: it must not read as drift.
			name:      "installer delegation, privileged (ignored)",
			installer: siDelegationInstaller,
			tool: func(_ *testing.T) *resource.Tool {
				return siTool("nginx", resource.ToolSpec{InstallerRef: "helm", Package: &resource.Package{Name: "bitnami/nginx"}, Privileged: true})
			},
		},
		{
			name:      "ToolSet-expanded runtimeRef tool",
			installer: siDelegationInstaller,
			tool: func(t *testing.T) *resource.Tool {
				ts := &resource.ToolSet{
					BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindToolSet, Metadata: resource.Metadata{Name: "py"}},
					ToolSetSpec: &resource.ToolSetSpec{
						RuntimeRef: "uv",
						Tools: map[string]resource.ToolItem{
							"ansible": {Package: &resource.Package{Name: "ansible"}, Args: args},
							"ruff":    {Package: &resource.Package{Name: "ruff"}},
						},
					},
				}
				return siExpandToolSet(t, ts, "ansible")
			},
		},
		{
			name:      "ToolSet-expanded installer tool with repositoryRef",
			installer: siDelegationInstaller,
			tool: func(t *testing.T) *resource.Tool {
				ts := &resource.ToolSet{
					BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindToolSet, Metadata: resource.Metadata{Name: "charts"}},
					ToolSetSpec: &resource.ToolSetSpec{
						InstallerRef:  "helm",
						RepositoryRef: "bitnami",
						Tools: map[string]resource.ToolItem{
							"nginx": {Package: &resource.Package{Name: "bitnami/nginx"}, Args: []string{"--devel"}},
						},
					},
				}
				return siExpandToolSet(t, ts, "nginx")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inst := tt.installer(t)
			tool := tt.tool(t)

			st, err := inst.Install(context.Background(), tool, tool.Name())
			require.NoError(t, err)
			require.NotNil(t, st)

			read := siRoundTrip(t, st)
			assert.Equal(t, tool.ToolSpec.RepositoryRef, read.RepositoryRef, "the state records repositoryRef")
			if len(tool.ToolSpec.Args) > 0 {
				assert.True(t, slices.Equal(tool.ToolSpec.Args, read.Args), "the state records args: want %q, got %q", tool.ToolSpec.Args, read.Args)
			} else {
				assert.Empty(t, read.Args)
			}

			if tool.ToolSpec.Source != nil || tool.ToolSpec.Package.IsRegistry() {
				assert.Equal(t, tool.ToolSpec.Privileged, read.Privileged, "the download/registry state records privileged")
			}

			differ, reason := reconciler.ToolInputsDiffer(tool, read)
			assert.False(t, differ, "an unchanged manifest must not differ from the state its install recorded: %s", reason)
		})
	}
}
