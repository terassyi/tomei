package tool

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/registry/aqua"
	"github.com/terassyi/tomei/internal/resource"
)

// --- latest path: the GitHub tag_name already carries version_prefix (#332) ---

// Trimmed from aqua-registry v4.596.0 pkgs/jqlang/jq/registry.yaml.
// All jq releases are tagged "jq-<version>".
const latestJqRegistryYAML = `packages:
  - type: github_release
    repo_owner: jqlang
    repo_name: jq
    version_constraint: "false"
    version_prefix: jq-
    version_overrides:
      - version_constraint: semver("< 1.8.0")
        asset: jq-{{.OS}}-{{.Arch}}
        format: raw
        replacements:
          darwin: macos
      - version_constraint: "true"
        asset: jq-{{.OS}}-{{.Arch}}
        format: raw
        replacements:
          darwin: macos
`

// Trimmed from aqua-registry v4.596.0
// pkgs/nextest-rs/nextest/cargo-nextest/registry.yaml.
// nextest-rs/nextest is a monorepo: its latest GitHub release can belong to
// another crate (for example "nextest-runner-0.80.0"), whose tag does not
// start with "cargo-nextest-". Every entry carries that prefix.
const latestNextestRegistryYAML = `packages:
  - name: nextest-rs/nextest/cargo-nextest
    type: github_release
    repo_owner: nextest-rs
    repo_name: nextest
    version_prefix: "cargo-nextest-"
    version_constraint: "false"
    version_overrides:
      - version_constraint: "true"
        asset: "{{.Version}}-{{.Arch}}-{{.OS}}.{{.Format}}"
        format: tar.gz
`

// latestReleaseTransport answers GitHub "releases/latest" requests with a
// fixed tag_name per repository and fails every other request, so the test
// never reaches the network.
type latestReleaseTransport struct {
	tags map[string]string // "owner/repo" -> tag_name
}

func (rt *latestReleaseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.github.com" {
		p := strings.TrimPrefix(req.URL.Path, "/repos/")
		if repo, ok := strings.CutSuffix(p, "/releases/latest"); ok {
			if tag, ok := rt.tags[repo]; ok {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"tag_name":"` + tag + `"}`)),
					Request:    req,
				}, nil
			}
		}
	}
	return &http.Response{
		StatusCode: http.StatusNotFound,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

// urlRecordingDownloader writes fixed content and records every URL it was
// asked to download.
type urlRecordingDownloader struct {
	content []byte
	mu      sync.Mutex
	urls    []string
}

func (d *urlRecordingDownloader) record(url string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.urls = append(d.urls, url)
}

func (d *urlRecordingDownloader) downloaded() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.urls)
}

func (d *urlRecordingDownloader) Download(_ context.Context, url, destPath string) (string, error) {
	d.record(url)
	return destPath, os.WriteFile(destPath, d.content, 0o644)
}

func (d *urlRecordingDownloader) DownloadWithProgress(ctx context.Context, url, destPath string, _ download.ProgressCallback) (string, error) {
	return d.Download(ctx, url, destPath)
}

func (d *urlRecordingDownloader) Verify(context.Context, string, *resource.Checksum) error {
	return nil
}

// newLatestRegistryInstaller returns an Installer whose aqua resolver reads
// pkg's registry.yaml from a cache and gets latest tags from tags.
func newLatestRegistryInstaller(t *testing.T, pkg, registryYAML string, tags map[string]string, dl download.Downloader) *Installer {
	t.Helper()
	cacheDir := t.TempDir()
	ref := aqua.RegistryRef("v4.596.0")
	cacheFile := filepath.Join(cacheDir, ref.String(), "pkgs", pkg, "registry.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte(registryYAML), 0o644))

	inst := NewInstaller(dl, &mockPlacer{}, "/bin", "/system-bin")
	client := &http.Client{Transport: &latestReleaseTransport{tags: tags}}
	inst.SetResolver(aqua.NewResolver(cacheDir, client), ref)
	return inst
}

func latestRegistryTool(name string, pkg *resource.Package) *resource.Tool {
	return &resource.Tool{
		BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: name}},
		ToolSpec: &resource.ToolSpec{
			InstallerRef: "aqua",
			Version:      "", // latest
			Package:      pkg,
		},
	}
}

// The installer passes the GitHub tag_name ("jq-1.8.2") to the resolver. The
// tag already carries version_prefix, so the download URL must use it once,
// not "jq-jq-1.8.2".
func TestInstallFromRegistry_Latest_TagWithVersionPrefix(t *testing.T) {
	t.Parallel()

	dl := &urlRecordingDownloader{content: []byte("#!/bin/sh\necho jq-1.8.2")}
	inst := newLatestRegistryInstaller(t, "jqlang/jq", latestJqRegistryYAML,
		map[string]string{"jqlang/jq": "jq-1.8.2"}, dl)

	state, err := inst.Install(context.Background(),
		latestRegistryTool("jq", &resource.Package{Owner: "jqlang", Repo: "jq"}), "jq")
	require.NoError(t, err)
	require.NotNil(t, state)

	osName := runtime.GOOS
	if osName == "darwin" {
		osName = "macos"
	}
	wantURL := "https://github.com/jqlang/jq/releases/download/jq-1.8.2/jq-" + osName + "-" + runtime.GOARCH
	assert.Equal(t, []string{wantURL}, dl.downloaded())
	require.NotNil(t, state.Source)
	assert.Equal(t, wantURL, state.Source.URL)
	// The latest path records the GitHub tag_name as the installed version.
	assert.Equal(t, "jq-1.8.2", state.Version)
	assert.Equal(t, resource.VersionLatest, state.VersionKind)
}

// When the latest GitHub release of a monorepo belongs to another component,
// its tag matches no entry's version_prefix. The install must fail with an
// error that names the tag, and must not download a guessed URL such as
// ".../download/cargo-nextest-nextest-runner-0.80.0/...".
func TestInstallFromRegistry_Latest_TagWithoutAnyVersionPrefix(t *testing.T) {
	t.Parallel()

	dl := &urlRecordingDownloader{content: createTarGzContent(t, "cargo-nextest", []byte("#!/bin/sh\n"))}
	inst := newLatestRegistryInstaller(t, "nextest-rs/nextest/cargo-nextest", latestNextestRegistryYAML,
		map[string]string{"nextest-rs/nextest": "nextest-runner-0.80.0"}, dl)

	_, err := inst.Install(context.Background(),
		latestRegistryTool("cargo-nextest", &resource.Package{Owner: "nextest-rs", Repo: "nextest/cargo-nextest"}), "cargo-nextest")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nextest-runner-0.80.0")
	assert.Empty(t, dl.downloaded(), "no URL may be guessed for a tag that matches no version_prefix")
}
