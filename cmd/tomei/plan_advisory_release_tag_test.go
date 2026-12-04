package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/age"
	"github.com/terassyi/tomei/internal/graph"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/engine"
	"github.com/terassyi/tomei/internal/installer/tool"
	"github.com/terassyi/tomei/internal/registry/aqua"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// --- minimumReleaseAge advisory: the aqua key comes from the registry (#306) ---

const advisoryRegistryRef = aqua.RegistryRef("v4.596.0")

type advisoryRelease struct {
	owner, repo, prefix string
}

// fakeReleaseTagResolver maps a package name to a GitHub repository and a
// version_prefix, and counts calls.
type fakeReleaseTagResolver struct {
	releases map[string]advisoryRelease
	errs     map[string]error
	calls    atomic.Int64
}

func (f *fakeReleaseTagResolver) ReleaseTag(_ context.Context, _ aqua.RegistryRef, pkg, version string) (string, string, string, error) {
	f.calls.Add(1)
	if err, ok := f.errs[pkg]; ok {
		return "", "", "", err
	}
	r, ok := f.releases[pkg]
	if !ok {
		return "", "", "", errors.New("package not found: " + pkg)
	}
	return r.owner, r.repo, r.prefix + version, nil
}

// cliReleaseTagResolver resolves cli/cli with no version_prefix, which keeps
// the older cli/cli advisory tests on their original keys.
func cliReleaseTagResolver() *fakeReleaseTagResolver {
	return &fakeReleaseTagResolver{releases: map[string]advisoryRelease{
		"cli/cli": {owner: "cli", repo: "cli"},
	}}
}

// keyRecordingFetcher wraps fakeFetcher and records the keys it was asked for.
type keyRecordingFetcher struct {
	fakeFetcher
	mu   sync.Mutex
	keys []age.Key
}

func (f *keyRecordingFetcher) Fetch(ctx context.Context, k age.Key) (time.Time, bool, error) {
	f.mu.Lock()
	f.keys = append(f.keys, k)
	f.mu.Unlock()
	return f.fakeFetcher.Fetch(ctx, k)
}

func (f *keyRecordingFetcher) fetchedKeys() []age.Key {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]age.Key(nil), f.keys...)
}

func registryTool(name string, pkg resource.Package, version string) *resource.Tool {
	return &resource.Tool{
		BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: name}},
		ToolSpec:     &resource.ToolSpec{InstallerRef: resource.InstallerNameAqua, Version: version, Package: &pkg},
	}
}

func installInfo(names ...string) map[graph.NodeID]graph.ResourceInfo {
	info := make(map[graph.NodeID]graph.ResourceInfo, len(names))
	for _, n := range names {
		info[graph.NewNodeID(resource.KindTool, n)] = graph.ResourceInfo{Kind: resource.KindTool, Name: n, Action: resource.ActionInstall}
	}
	return info
}

func TestAnnotateAdvisory_UsesRegistryTag(t *testing.T) {
	t.Parallel()
	jqKey := age.Key{Source: age.SourceAquaGitHubReleases, Owner: "jqlang", Repo: "jq", Tag: "jq-1.8.2"}
	kubectlKey := age.Key{Source: age.SourceAquaGitHubReleases, Owner: "kubernetes", Repo: "kubernetes", Tag: "v1.34.1"}
	f := &keyRecordingFetcher{fakeFetcher: fakeFetcher{times: map[age.Key]time.Time{
		jqKey:      time.Now().Add(-24 * time.Hour),
		kubectlKey: time.Now().Add(-1000 * time.Hour),
	}}}
	r := &fakeReleaseTagResolver{releases: map[string]advisoryRelease{
		"jqlang/jq":                     {owner: "jqlang", repo: "jq", prefix: "jq-"},
		"kubernetes/kubernetes/kubectl": {owner: "kubernetes", repo: "kubernetes"},
	}}
	resources := []resource.Resource{
		aquaOverride(),
		registryTool("jq", resource.Package{Owner: "jqlang", Repo: "jq"}, "1.8.2"),
		registryTool("kubectl", resource.Package{Owner: "kubernetes", Repo: "kubernetes/kubectl"}, "v1.34.1"),
	}
	info := installInfo("jq", "kubectl")
	var errW bytes.Buffer

	annotateReleaseAgeAdvisoryWith(context.Background(), &errW, resources, info, f, r, advisoryRegistryRef)

	assert.ElementsMatch(t, []age.Key{jqKey, kubectlKey}, f.fetchedKeys())
	assert.Contains(t, info[graph.NewNodeID(resource.KindTool, "jq")].Note, "requires 168h0m0s", "young jq release gets a note")
	assert.Empty(t, info[graph.NewNodeID(resource.KindTool, "kubectl")].Note, "old kubectl release gets no note")
	assert.NotContains(t, errW.String(), "could not be computed", "both tools were evaluated")
}

// A nil resolver cannot compute the tag: the tool counts as unverified, with
// no note, no GitHub lookup and no panic.
func TestAnnotateAdvisory_NilResolver_Unverified(t *testing.T) {
	t.Parallel()
	f := &fakeFetcher{}
	resources := []resource.Resource{aquaOverride(), registryTool("jq", resource.Package{Owner: "jqlang", Repo: "jq"}, "1.8.2")}
	info := installInfo("jq")
	var errW bytes.Buffer

	require.NotPanics(t, func() {
		annotateReleaseAgeAdvisoryWith(context.Background(), &errW, resources, info, f, nil, advisoryRegistryRef)
	})

	assert.Empty(t, info[graph.NewNodeID(resource.KindTool, "jq")].Note)
	assert.Contains(t, errW.String(), "could not be computed for 1 tool(s)")
	assert.Equal(t, int64(0), f.calls.Load(), "no GitHub lookup without a resolved tag")
}

// A resolver error makes that tool unverified; other tools are still
// evaluated.
func TestAnnotateAdvisory_ResolverError_Unverified(t *testing.T) {
	t.Parallel()
	ghKey := age.Key{Source: age.SourceAquaGitHubReleases, Owner: "cli", Repo: "cli", Tag: "v2.0.0"}
	f := &keyRecordingFetcher{fakeFetcher: fakeFetcher{times: map[age.Key]time.Time{ghKey: time.Now().Add(-24 * time.Hour)}}}
	r := cliReleaseTagResolver()
	r.errs = map[string]error{"jqlang/jq": errors.New("package not found: jqlang/jq")}
	resources := []resource.Resource{
		aquaOverride(),
		registryTool("jq", resource.Package{Owner: "jqlang", Repo: "jq"}, "1.8.2"),
		aquaTool("gh", "v2.0.0"),
	}
	info := installInfo("jq", "gh")
	var errW bytes.Buffer

	require.NotPanics(t, func() {
		annotateReleaseAgeAdvisoryWith(context.Background(), &errW, resources, info, f, r, advisoryRegistryRef)
	})

	assert.Empty(t, info[graph.NewNodeID(resource.KindTool, "jq")].Note)
	assert.NotEmpty(t, info[graph.NewNodeID(resource.KindTool, "gh")].Note, "other tools are still evaluated")
	assert.Contains(t, errW.String(), "could not be computed for 1 tool(s)")
	assert.Equal(t, []age.Key{ghKey}, f.fetchedKeys(), "the failed tool must not be looked up with a guessed key")
}

// --- apply / plan parity through the real resolver ---

// Trimmed from aqua-registry v4.596.0.
const (
	advisoryJqRegistryYAML = `packages:
  - type: github_release
    repo_owner: jqlang
    repo_name: jq
    version_constraint: "false"
    version_prefix: jq-
    version_overrides:
      - version_constraint: "true"
        asset: jq-{{.OS}}-{{.Arch}}
        format: raw
`
	advisoryKustomizeRegistryYAML = `packages:
  - type: github_release
    repo_owner: kubernetes-sigs
    repo_name: kustomize
    asset: kustomize_{{.SemVer}}_{{.OS}}_{{.Arch}}.{{.Format}}
    format: tar.gz
    version_prefix: kustomize/
    version_constraint: semver(">= 5.2.1")
    version_overrides:
      - version_constraint: semver(">= 1.0.1")
        asset: kustomize_{{trimV .Version}}_{{.OS}}_{{.Arch}}
        format: raw
        version_prefix: ""
`
	advisoryProtocRegistryYAML = `packages:
  - type: github_release
    name: protocolbuffers/protobuf/protoc
    repo_owner: protocolbuffers
    repo_name: protobuf
    asset: protoc-{{trimV .Version}}-{{.OS}}-{{.Arch}}.{{.Format}}
    format: zip
`
)

// newCachedAdvisoryResolver returns a real aqua.Resolver whose cache holds
// the given registry.yaml files. The remote base URL is a local server that
// answers 404, so nothing reaches the network.
func newCachedAdvisoryResolver(t *testing.T, pkgs map[string]string) *aqua.Resolver {
	t.Helper()
	cacheDir := t.TempDir()
	for pkg, content := range pkgs {
		p := filepath.Join(cacheDir, advisoryRegistryRef.String(), "pkgs", pkg, "registry.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	return aqua.NewResolverWithBaseURL(cacheDir, srv.URL)
}

// Minimal engine installers for the parity test. The engine package's mocks
// are unexported, so these are local copies of the parts Apply needs.
type parityToolInstaller struct{}

func (parityToolInstaller) Install(_ context.Context, res *resource.Tool, name string) (*resource.ToolState, error) {
	return &resource.ToolState{InstallerRef: res.ToolSpec.InstallerRef, Version: res.ToolSpec.Version, InstallPath: "/tools/" + name, BinPath: "/bin/" + name}, nil
}
func (parityToolInstaller) Remove(context.Context, *resource.ToolState, string) error { return nil }
func (parityToolInstaller) CheckInstalled(context.Context, *resource.Tool, string) bool {
	return false
}
func (parityToolInstaller) RegisterRuntime(string, *tool.RuntimeInfo)     {}
func (parityToolInstaller) RegisterInstaller(string, *tool.InstallerInfo) {}
func (parityToolInstaller) SetToolBinPaths(map[string]string)             {}
func (parityToolInstaller) SetProgressCallback(download.ProgressCallback) {}
func (parityToolInstaller) SetOutputCallback(download.OutputCallback)     {}

type parityRuntimeInstaller struct{}

func (parityRuntimeInstaller) Install(context.Context, *resource.Runtime, string) (*resource.RuntimeState, error) {
	return &resource.RuntimeState{}, nil
}
func (parityRuntimeInstaller) Remove(context.Context, *resource.RuntimeState, string) error {
	return nil
}
func (parityRuntimeInstaller) SetProgressCallback(download.ProgressCallback) {}
func (parityRuntimeInstaller) ToolInstallPath(string, *resource.RuntimeState) string {
	return ""
}

type parityRepoInstaller struct{}

func (parityRepoInstaller) Install(context.Context, *resource.InstallerRepository, string) (*resource.InstallerRepositoryState, error) {
	return &resource.InstallerRepositoryState{}, nil
}
func (parityRepoInstaller) Remove(context.Context, *resource.InstallerRepositoryState, string) error {
	return nil
}
func (parityRepoInstaller) SetToolBinPaths(map[string]string) {}

// plan and apply must look up the same release for the same tool, and that
// release must be the one the registry names.
func TestAnnotateAdvisory_SameKeyAsApply_RealResolver(t *testing.T) {
	t.Parallel()
	resolver := newCachedAdvisoryResolver(t, map[string]string{
		"jqlang/jq":                       advisoryJqRegistryYAML,
		"kubernetes-sigs/kustomize":       advisoryKustomizeRegistryYAML,
		"protocolbuffers/protobuf/protoc": advisoryProtocRegistryYAML,
	})
	resources := []resource.Resource{
		aquaOverride(),
		registryTool("jq", resource.Package{Owner: "jqlang", Repo: "jq"}, "1.8.2"),
		registryTool("kustomize", resource.Package{Owner: "kubernetes-sigs", Repo: "kustomize"}, "v5.8.3"),
		registryTool("kustomize-old", resource.Package{Owner: "kubernetes-sigs", Repo: "kustomize"}, "v2.0.3"),
		registryTool("protoc", resource.Package{Owner: "protocolbuffers", Repo: "protobuf/protoc"}, "v36.2"),
	}
	want := []age.Key{
		{Source: age.SourceAquaGitHubReleases, Owner: "jqlang", Repo: "jq", Tag: "jq-1.8.2"},
		{Source: age.SourceAquaGitHubReleases, Owner: "kubernetes-sigs", Repo: "kustomize", Tag: "kustomize/v5.8.3"},
		{Source: age.SourceAquaGitHubReleases, Owner: "kubernetes-sigs", Repo: "kustomize", Tag: "v2.0.3"},
		{Source: age.SourceAquaGitHubReleases, Owner: "protocolbuffers", Repo: "protobuf", Tag: "v36.2"},
	}

	// plan
	planFetcher := &keyRecordingFetcher{}
	annotateReleaseAgeAdvisoryWith(context.Background(), io.Discard, resources, installInfo("jq", "kustomize", "kustomize-old", "protoc"), planFetcher, resolver, advisoryRegistryRef)

	// apply
	store, err := state.NewStore[state.UserState](t.TempDir())
	require.NoError(t, err)
	eng := engine.NewEngine(parityToolInstaller{}, parityRuntimeInstaller{}, parityRepoInstaller{}, store)
	applyFetcher := &keyRecordingFetcher{}
	eng.SetAgeFetcher(applyFetcher)
	eng.SetReleaseTagResolver(resolver, advisoryRegistryRef)
	require.NoError(t, eng.Apply(context.Background(), resources))

	assert.ElementsMatch(t, want, planFetcher.fetchedKeys(), "plan keys")
	assert.ElementsMatch(t, want, applyFetcher.fetchedKeys(), "apply keys")
}
