package aqua

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// releaseTagRef is the aqua-registry ref the fixtures under
// testdata/release-tag were trimmed from.
const releaseTagRef = RegistryRef("v4.596.0")

// newCachedReleaseTagResolver returns a real Resolver whose cache holds the
// fixtures in testdata/release-tag (laid out as <cacheDir>/<ref>/pkgs/...).
// The remote base URL points at a local server that answers 404 and counts
// requests, so the test never reaches the network and can check that a
// cached package is served from the cache.
func newCachedReleaseTagResolver(t *testing.T) (*Resolver, *atomic.Int64) {
	t.Helper()
	cacheDir := t.TempDir()
	require.NoError(t, os.CopyFS(filepath.Join(cacheDir, releaseTagRef.String()), os.DirFS("testdata/release-tag")))

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.NotFound(w, nil)
	}))
	t.Cleanup(srv.Close)

	return NewResolverWithBaseURL(cacheDir, srv.URL), &hits
}

// ReleaseTag must name the GitHub repository and tag that the download URL
// rule uses: repo_owner/repo_name from the registry and version_prefix +
// version, after version_overrides are applied (#306).
func TestResolver_ReleaseTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		pkg       string
		version   string
		wantOwner string
		wantRepo  string
		wantTag   string
	}{
		{
			name: "version_prefix jq-",
			pkg:  "jqlang/jq", version: "1.8.2",
			wantOwner: "jqlang", wantRepo: "jq", wantTag: "jq-1.8.2",
		},
		{
			name: "version_prefix with slash",
			pkg:  "kubernetes-sigs/kustomize", version: "v5.8.3",
			wantOwner: "kubernetes-sigs", wantRepo: "kustomize", wantTag: "kustomize/v5.8.3",
		},
		{
			name: "version_override keeps top-level version_prefix",
			pkg:  "kubernetes-sigs/kustomize", version: "v3.2.1",
			wantOwner: "kubernetes-sigs", wantRepo: "kustomize", wantTag: "kustomize/v3.2.1",
		},
		{
			name: "version_override resets version_prefix to empty",
			pkg:  "kubernetes-sigs/kustomize", version: "v2.0.3",
			wantOwner: "kubernetes-sigs", wantRepo: "kustomize", wantTag: "v2.0.3",
		},
		{
			name: "three-segment package name uses repo_owner/repo_name",
			pkg:  "protocolbuffers/protobuf/protoc", version: "v36.2",
			wantOwner: "protocolbuffers", wantRepo: "protobuf", wantTag: "v36.2",
		},
		{
			name: "http package with repo_owner/repo_name",
			pkg:  "kubernetes/kubernetes/kubectl", version: "v1.34.1",
			wantOwner: "kubernetes", wantRepo: "kubernetes", wantTag: "v1.34.1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, hits := newCachedReleaseTagResolver(t)

			owner, repo, tag, err := r.ReleaseTag(context.Background(), releaseTagRef, tt.pkg, tt.version)
			require.NoError(t, err)
			assert.Equal(t, tt.wantOwner, owner)
			assert.Equal(t, tt.wantRepo, repo)
			assert.Equal(t, tt.wantTag, tag)
			assert.Equal(t, int64(0), hits.Load(), "a cached package must be read from the cache")
		})
	}
}

// For a github_release package, the tag the release-age gate looks up must be
// the tag in the download URL that the installer uses for the same version.
// A divergence means the gate checks a different release than the one that
// gets installed.
func TestResolver_ReleaseTag_MatchesDownloadURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pkg     string
		version string
	}{
		{"jqlang/jq", "1.8.2"},
		{"jqlang/jq", "1.7.1"},                  // matched by the "< 1.8.0" override
		{"kubernetes-sigs/kustomize", "v5.8.3"}, // top-level version_constraint
		{"kubernetes-sigs/kustomize", "v5.2.0"}, // override without version_prefix
		{"kubernetes-sigs/kustomize", "v3.2.1"}, // override without version_prefix, raw asset
		{"kubernetes-sigs/kustomize", "v2.0.3"}, // override with version_prefix ""
		{"protocolbuffers/protobuf/protoc", "v36.2"},
	}
	platforms := [][2]string{{"linux", "amd64"}, {"darwin", "arm64"}}

	for _, tt := range tests {
		for _, p := range platforms {
			t.Run(fmt.Sprintf("%s@%s/%s_%s", tt.pkg, tt.version, p[0], p[1]), func(t *testing.T) {
				t.Parallel()
				r, _ := newCachedReleaseTagResolver(t)
				ctx := context.Background()

				resolved, err := r.ResolveWithOS(ctx, releaseTagRef, tt.pkg, tt.version, p[0], p[1])
				require.NoError(t, err)
				require.Empty(t, resolved.Errors)

				owner, repo, tag, err := r.ReleaseTag(ctx, releaseTagRef, tt.pkg, tt.version)
				require.NoError(t, err)

				prefix := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/", owner, repo, tag)
				require.True(t, strings.HasPrefix(resolved.URL, prefix),
					"download URL %q must start with %q", resolved.URL, prefix)
				// The rest is the asset file name only; otherwise the tag would
				// be a strict prefix of the real tag.
				assert.NotContains(t, strings.TrimPrefix(resolved.URL, prefix), "/",
					"download URL %q has a longer tag than %q", resolved.URL, tag)
			})
		}
	}
}

// A package without repo_owner/repo_name has no GitHub repository to look up.
func TestResolver_ReleaseTag_MissingRepo(t *testing.T) {
	t.Parallel()
	r, _ := newCachedReleaseTagResolver(t)

	_, _, _, err := r.ReleaseTag(context.Background(), releaseTagRef, "example/norepo", "v1.0.0")
	require.Error(t, err)
}

// A package that is neither cached nor in the registry is an error, not an
// empty tag.
func TestResolver_ReleaseTag_PackageNotFound(t *testing.T) {
	t.Parallel()
	r, hits := newCachedReleaseTagResolver(t)

	_, _, _, err := r.ReleaseTag(context.Background(), releaseTagRef, "nonexistent/pkg", "v1.0.0")
	require.Error(t, err)
	assert.Equal(t, int64(1), hits.Load(), "a cache miss must use the existing cache-first fetch")
}
