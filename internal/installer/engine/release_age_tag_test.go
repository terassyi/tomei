package engine

import (
	"context"
	"errors"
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
	"github.com/terassyi/tomei/internal/registry/aqua"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

// --- minimumReleaseAge: the aqua key comes from the registry (#306) ---

// The real resolver must satisfy the engine's interface.
var _ ReleaseTagResolver = (*aqua.Resolver)(nil)

const gateRegistryRef = aqua.RegistryRef("v4.596.0")

// fakeRelease is the part of a registry entry that decides the GitHub tag.
type fakeRelease struct {
	owner, repo, prefix string
}

type releaseTagCall struct {
	ref          aqua.RegistryRef
	pkg, version string
}

// fakeReleaseTagResolver maps a package name to a GitHub repository and a
// version_prefix, and records every call. ReleaseTag runs on parallel node
// goroutines, so access is mutex-guarded.
type fakeReleaseTagResolver struct {
	releases map[string]fakeRelease
	errs     map[string]error

	mu    sync.Mutex
	calls []releaseTagCall
}

func (f *fakeReleaseTagResolver) ReleaseTag(_ context.Context, ref aqua.RegistryRef, pkg, version string) (string, string, string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, releaseTagCall{ref: ref, pkg: pkg, version: version})
	f.mu.Unlock()
	if err, ok := f.errs[pkg]; ok {
		return "", "", "", err
	}
	r, ok := f.releases[pkg]
	if !ok {
		return "", "", "", errors.New("package not found: " + pkg)
	}
	return r.owner, r.repo, r.prefix + version, nil
}

func (f *fakeReleaseTagResolver) recorded() []releaseTagCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]releaseTagCall(nil), f.calls...)
}

func (f *fakeFetcher) fetchedKeys() []age.Key {
	f.keysMu.Lock()
	defer f.keysMu.Unlock()
	return append([]age.Key(nil), f.keys...)
}

// cliReleaseTagResolver resolves cli/cli with no version_prefix, which keeps
// the older cli/cli gate tests on their original keys.
func cliReleaseTagResolver() *fakeReleaseTagResolver {
	return &fakeReleaseTagResolver{releases: map[string]fakeRelease{
		"cli/cli": {owner: "cli", repo: "cli"},
	}}
}

// registryReleases mirrors aqua-registry v4.596.0 for the packages in #306.
func registryReleases() map[string]fakeRelease {
	return map[string]fakeRelease{
		"cli/cli":                         {owner: "cli", repo: "cli"},
		"jqlang/jq":                       {owner: "jqlang", repo: "jq", prefix: "jq-"},
		"kubernetes-sigs/kustomize":       {owner: "kubernetes-sigs", repo: "kustomize", prefix: "kustomize/"},
		"kubernetes/kubernetes/kubectl":   {owner: "kubernetes", repo: "kubernetes"},
		"protocolbuffers/protobuf/protoc": {owner: "protocolbuffers", repo: "protobuf"},
	}
}

// newGateEngineWithResolver is newGateEngine with an explicit resolver; a nil
// resolver leaves the engine without one.
func newGateEngineWithResolver(t *testing.T, rec *installRecorder, fetcher age.Fetcher, r ReleaseTagResolver) *Engine {
	t.Helper()
	store, err := state.NewStore[state.UserState](t.TempDir())
	require.NoError(t, err)
	eng := NewEngine(rec.toolMock(), &mockRuntimeInstaller{}, &mockInstallerRepositoryInstaller{}, store)
	eng.SetAgeFetcher(fetcher)
	if r != nil {
		eng.SetReleaseTagResolver(r, gateRegistryRef)
	}
	return eng
}

// The gate must look up the release that the installer downloads: owner/repo
// from repo_owner/repo_name and the registry release tag (version_prefix +
// version for a version written without the prefix). The package
// name passed to the resolver is the manifest package name, including a
// third segment. Before #306 these tools were looked up as
// jqlang/jq@1.8.2, kubernetes-sigs/kustomize@v5.8.3,
// kubernetes/kubernetes/kubectl@v1.34.1 and
// protocolbuffers/protobuf/protoc@v36.2, which all 404.
func TestApply_ReleaseAgeGate_AquaKeyFromRegistry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		tool    *resource.Tool
		pkg     string
		wantKey age.Key
	}{
		{
			name:    "jq version_prefix",
			tool:    aquaToolResource("jq", "jqlang", "jq", "1.8.2"),
			pkg:     "jqlang/jq",
			wantKey: age.Key{Source: age.SourceAquaGitHubReleases, Owner: "jqlang", Repo: "jq", Tag: "jq-1.8.2"},
		},
		{
			name:    "kustomize version_prefix with slash",
			tool:    aquaToolResource("kustomize", "kubernetes-sigs", "kustomize", "v5.8.3"),
			pkg:     "kubernetes-sigs/kustomize",
			wantKey: age.Key{Source: age.SourceAquaGitHubReleases, Owner: "kubernetes-sigs", Repo: "kustomize", Tag: "kustomize/v5.8.3"},
		},
		{
			// "kubernetes/kubernetes/kubectl" parses as Owner "kubernetes",
			// Repo "kubernetes/kubectl".
			name:    "kubectl three-segment http package",
			tool:    aquaToolResource("kubectl", "kubernetes", "kubernetes/kubectl", "v1.34.1"),
			pkg:     "kubernetes/kubernetes/kubectl",
			wantKey: age.Key{Source: age.SourceAquaGitHubReleases, Owner: "kubernetes", Repo: "kubernetes", Tag: "v1.34.1"},
		},
		{
			name:    "protoc three-segment package",
			tool:    aquaToolResource("protoc", "protocolbuffers", "protobuf/protoc", "v36.2"),
			pkg:     "protocolbuffers/protobuf/protoc",
			wantKey: age.Key{Source: age.SourceAquaGitHubReleases, Owner: "protocolbuffers", Repo: "protobuf", Tag: "v36.2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, c := range []struct {
				name        string
				publishedAt time.Time
				wantInstall bool
			}{
				{"young release is skipped", time.Now().Add(-1 * time.Hour), false},
				{"old release is installed", time.Now().Add(-1000 * time.Hour), true},
			} {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					rec := &installRecorder{}
					fetcher := &fakeFetcher{times: map[age.Key]time.Time{tt.wantKey: c.publishedAt}}
					resolver := &fakeReleaseTagResolver{releases: registryReleases()}
					eng := newGateEngineWithResolver(t, rec, fetcher, resolver)

					require.NoError(t, eng.Apply(context.Background(), []resource.Resource{aquaInstallerOverride(), tt.tool}))

					assert.Equal(t, []age.Key{tt.wantKey}, fetcher.fetchedKeys())
					assert.Equal(t, []releaseTagCall{{ref: gateRegistryRef, pkg: tt.pkg, version: tt.tool.ToolSpec.Version}}, resolver.recorded())
					assert.Equal(t, c.wantInstall, rec.installed(tt.tool.Name()))
					assert.Empty(t, eng.UnverifiedReleaseAge(), "the corrected key must be evaluated, not fail open")
					if c.wantInstall {
						assert.Empty(t, eng.SkippedReleaseAge())
					} else {
						require.Len(t, eng.SkippedReleaseAge(), 1)
						assert.Equal(t, tt.tool.Name(), eng.SkippedReleaseAge()[0].Name)
						assert.Equal(t, age.SourceAquaGitHubReleases, eng.SkippedReleaseAge()[0].Source)
					}
				})
			}
		})
	}
}

// Without a ReleaseTagResolver the tag cannot be computed. The gate fails
// open with a visible reason and does not query GitHub with a guessed key.
func TestApply_ReleaseAgeGate_NoReleaseTagResolver_FailsOpen(t *testing.T) {
	t.Parallel()
	rec := &installRecorder{}
	fetcher := &fakeFetcher{}
	eng := newGateEngineWithResolver(t, rec, fetcher, nil)

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
		aquaInstallerOverride(), aquaToolResource("jq", "jqlang", "jq", "1.8.2"),
	}))

	assert.True(t, rec.installed("jq"), "the gate never fails the apply")
	assert.Empty(t, eng.SkippedReleaseAge())
	require.Len(t, eng.UnverifiedReleaseAge(), 1)
	u := eng.UnverifiedReleaseAge()[0]
	assert.Equal(t, "jq", u.Name)
	assert.Equal(t, age.SourceAquaGitHubReleases, u.Source)
	assert.Contains(t, u.Reason, "resolver", "the reason must say the registry resolver is missing")
	assert.Equal(t, int64(0), fetcher.calls.Load(), "no GitHub lookup without a resolved tag")
}

// A ReleaseTag error fails open for that tool only: it is installed and
// recorded as unverified with the error in the reason, and other gated tools
// are still evaluated.
func TestApply_ReleaseAgeGate_ReleaseTagError_FailsOpen(t *testing.T) {
	t.Parallel()
	rec := &installRecorder{}
	ghKey := age.Key{Source: age.SourceAquaGitHubReleases, Owner: "cli", Repo: "cli", Tag: "v2.0.0"}
	fetcher := &fakeFetcher{times: map[age.Key]time.Time{ghKey: time.Now().Add(-1000 * time.Hour)}}
	resolveErr := errors.New("package not found: jqlang/jq")
	resolver := &fakeReleaseTagResolver{
		releases: registryReleases(),
		errs:     map[string]error{"jqlang/jq": resolveErr},
	}
	eng := newGateEngineWithResolver(t, rec, fetcher, resolver)

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
		aquaInstallerOverride(),
		aquaToolResource("jq", "jqlang", "jq", "1.8.2"),
		aquaToolResource("gh", "cli", "cli", "v2.0.0"),
	}))

	assert.True(t, rec.installed("jq"), "the gate never fails the apply")
	assert.True(t, rec.installed("gh"), "other tools continue")
	assert.Empty(t, eng.SkippedReleaseAge())
	require.Len(t, eng.UnverifiedReleaseAge(), 1)
	u := eng.UnverifiedReleaseAge()[0]
	assert.Equal(t, "jq", u.Name)
	assert.Equal(t, age.SourceAquaGitHubReleases, u.Source)
	assert.Contains(t, u.Reason, resolveErr.Error())
	assert.Equal(t, []age.Key{ghKey}, fetcher.fetchedKeys(), "the failed tool must not be looked up with a guessed key")
}

// A non-exact version keeps the existing pre-flight: no registry lookup and
// no GitHub lookup.
func TestApply_ReleaseAgeGate_UnresolvedVersion_NoReleaseTagCall(t *testing.T) {
	t.Parallel()
	rec := &installRecorder{}
	fetcher := &fakeFetcher{}
	resolver := &fakeReleaseTagResolver{releases: registryReleases()}
	eng := newGateEngineWithResolver(t, rec, fetcher, resolver)

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
		aquaInstallerOverride(), aquaToolResource("jq", "jqlang", "jq", "latest"),
	}))

	assert.True(t, rec.installed("jq"))
	require.Len(t, eng.UnverifiedReleaseAge(), 1)
	assert.Contains(t, eng.UnverifiedReleaseAge()[0].Reason, "unresolved")
	assert.Empty(t, resolver.recorded(), "pre-flight must not call the resolver")
	assert.Equal(t, int64(0), fetcher.calls.Load(), "pre-flight must not call the fetcher")
}

// Last-Modified keys do not involve the registry.
func TestApply_ReleaseAgeGate_LastModified_NoReleaseTagCall(t *testing.T) {
	t.Parallel()
	rec := &installRecorder{}
	url := "https://example.com/tool.tar.gz"
	key := age.Key{Source: age.SourceLastModified, URL: url}
	fetcher := &fakeFetcher{times: map[age.Key]time.Time{key: time.Now().Add(-1 * time.Hour)}}
	resolver := &fakeReleaseTagResolver{releases: registryReleases()}
	eng := newGateEngineWithResolver(t, rec, fetcher, resolver)

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
		downloadInstallerResource(resource.InstallerNameDownload, "168h"),
		downloadToolResource("rg", resource.InstallerNameDownload, url, "14.0.0"),
	}))

	assert.False(t, rec.installed("rg"))
	assert.Equal(t, []age.Key{key}, fetcher.fetchedKeys())
	assert.Empty(t, resolver.recorded())
}

// Trimmed from aqua-registry v4.596.0.
const (
	jqRegistryYAML = `packages:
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
	kubectlRegistryYAML = `packages:
  - name: kubernetes/kubernetes/kubectl
    type: http
    repo_owner: kubernetes
    repo_name: kubernetes
    version_constraint: "false"
    version_overrides:
      - version_constraint: "true"
        url: https://dl.k8s.io/{{.Version}}/bin/{{.OS}}/{{.Arch}}/kubectl
        format: raw
`
)

// newCachedAquaResolver returns a real aqua.Resolver whose cache holds the
// given registry.yaml files (package name → content). The remote base URL is a
// local server that answers 404 and counts requests, so nothing reaches the
// network.
func newCachedAquaResolver(t *testing.T, ref aqua.RegistryRef, pkgs map[string]string) (*aqua.Resolver, *atomic.Int64) {
	t.Helper()
	cacheDir := t.TempDir()
	for pkg, content := range pkgs {
		p := filepath.Join(cacheDir, ref.String(), "pkgs", pkg, "registry.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.NotFound(w, nil)
	}))
	t.Cleanup(srv.Close)
	return aqua.NewResolverWithBaseURL(cacheDir, srv.URL), &hits
}

// End to end through the real resolver: the registry cache decides the key.
func TestApply_ReleaseAgeGate_RealResolver(t *testing.T) {
	t.Parallel()
	resolver, hits := newCachedAquaResolver(t, gateRegistryRef, map[string]string{
		"jqlang/jq":                     jqRegistryYAML,
		"kubernetes/kubernetes/kubectl": kubectlRegistryYAML,
	})
	jqKey := age.Key{Source: age.SourceAquaGitHubReleases, Owner: "jqlang", Repo: "jq", Tag: "jq-1.8.2"}
	kubectlKey := age.Key{Source: age.SourceAquaGitHubReleases, Owner: "kubernetes", Repo: "kubernetes", Tag: "v1.34.1"}
	fetcher := &fakeFetcher{times: map[age.Key]time.Time{
		jqKey:      time.Now().Add(-1 * time.Hour),
		kubectlKey: time.Now().Add(-1000 * time.Hour),
	}}
	rec := &installRecorder{}
	eng := newGateEngineWithResolver(t, rec, fetcher, resolver)

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
		aquaInstallerOverride(),
		aquaToolResource("jq", "jqlang", "jq", "1.8.2"),
		aquaToolResource("kubectl", "kubernetes", "kubernetes/kubectl", "v1.34.1"),
	}))

	assert.ElementsMatch(t, []age.Key{jqKey, kubectlKey}, fetcher.fetchedKeys())
	assert.False(t, rec.installed("jq"), "young jq release must be skipped")
	assert.True(t, rec.installed("kubectl"), "old kubectl release must install")
	require.Len(t, eng.SkippedReleaseAge(), 1)
	assert.Equal(t, "jq", eng.SkippedReleaseAge()[0].Name)
	assert.Empty(t, eng.UnverifiedReleaseAge())
	assert.Equal(t, int64(0), hits.Load(), "cached packages must not be fetched from the registry")
}

// The real resolver's error (package not in the registry) fails open.
func TestApply_ReleaseAgeGate_RealResolver_PackageNotFound(t *testing.T) {
	t.Parallel()
	resolver, _ := newCachedAquaResolver(t, gateRegistryRef, nil)
	fetcher := &fakeFetcher{}
	rec := &installRecorder{}
	eng := newGateEngineWithResolver(t, rec, fetcher, resolver)

	require.NoError(t, eng.Apply(context.Background(), []resource.Resource{
		aquaInstallerOverride(), aquaToolResource("jq", "jqlang", "jq", "1.8.2"),
	}))

	assert.True(t, rec.installed("jq"))
	require.Len(t, eng.UnverifiedReleaseAge(), 1)
	assert.Equal(t, "jq", eng.UnverifiedReleaseAge()[0].Name)
	assert.Contains(t, eng.UnverifiedReleaseAge()[0].Reason, "package not found", "the reason must carry the registry error")
	assert.Equal(t, int64(0), fetcher.calls.Load())
}
