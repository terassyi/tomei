package aqua

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// For a package with a version_prefix, aqua keeps two values: Version is the
// full release tag (prefix included) and SemVer is Version without the
// prefix (aqua v2.66.1 pkg/config/registry/version_override.go SetVersion,
// pkg/config/package.go). tomei accepts the version in both forms, with or
// without the prefix, and both forms must select the same entry and build the
// same URLs (#332).

// prefixCase is one package version on linux/amd64 and what it must resolve to.
type prefixCase struct {
	name         string
	pkg          string
	versions     []string // every form must give the same result
	wantTag      string
	wantURL      string
	wantChecksum string // empty when the selected entry has no checksum
}

func prefixCases() []prefixCase {
	return []prefixCase{
		{
			name:         "jq 1.7.1",
			pkg:          "jqlang/jq",
			versions:     []string{"1.7.1", "jq-1.7.1"},
			wantTag:      "jq-1.7.1",
			wantURL:      "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-amd64",
			wantChecksum: "https://github.com/jqlang/jq/releases/download/jq-1.7.1/sha256sum.txt",
		},
		{
			name:     "jq 1.6 selects the <= 1.6 override",
			pkg:      "jqlang/jq",
			versions: []string{"1.6", "jq-1.6"},
			wantTag:  "jq-1.6",
			wantURL:  "https://github.com/jqlang/jq/releases/download/jq-1.6/jq-linux64",
		},
		{
			name:         "jq latest-style tag",
			pkg:          "jqlang/jq",
			versions:     []string{"jq-1.8.2", "1.8.2"},
			wantTag:      "jq-1.8.2",
			wantURL:      "https://github.com/jqlang/jq/releases/download/jq-1.8.2/jq-linux-amd64",
			wantChecksum: "https://github.com/jqlang/jq/releases/download/jq-1.8.2/sha256sum.txt",
		},
		{
			name:     "kustomize v5.4.3 top level, SemVer without prefix",
			pkg:      "kubernetes-sigs/kustomize",
			versions: []string{"v5.4.3", "kustomize/v5.4.3"},
			wantTag:  "kustomize/v5.4.3",
			wantURL:  "https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize/v5.4.3/kustomize_v5.4.3_linux_amd64.tar.gz",
		},
		{
			name:     "kustomize latest-style tag",
			pkg:      "kubernetes-sigs/kustomize",
			versions: []string{"kustomize/v5.8.3", "v5.8.3"},
			wantTag:  "kustomize/v5.8.3",
			wantURL:  "https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize/v5.8.3/kustomize_v5.8.3_linux_amd64.tar.gz",
		},
		{
			name:     "kustomize v2.0.3 selects the override with version_prefix \"\"",
			pkg:      "kubernetes-sigs/kustomize",
			versions: []string{"v2.0.3"},
			wantTag:  "v2.0.3",
			wantURL:  "https://github.com/kubernetes-sigs/kustomize/releases/download/v2.0.3/kustomize_2.0.3_linux_amd64",
		},
		{
			// The top level has no version_prefix; the semver("<= 2.8.1")
			// override sets "stable-", so {{.Version}} is the full tag.
			name:         "linkerd2 2.8.1 override with version_prefix stable-",
			pkg:          "linkerd/linkerd2",
			versions:     []string{"2.8.1", "stable-2.8.1"},
			wantTag:      "stable-2.8.1",
			wantURL:      "https://github.com/linkerd/linkerd2/releases/download/stable-2.8.1/linkerd2-cli-stable-2.8.1-linux",
			wantChecksum: "https://github.com/linkerd/linkerd2/releases/download/stable-2.8.1/linkerd2-cli-stable-2.8.1-linux.sha256",
		},
		{
			name:         "linkerd2 2.10.0 override with version_prefix stable- and an OS override",
			pkg:          "linkerd/linkerd2",
			versions:     []string{"2.10.0", "stable-2.10.0"},
			wantTag:      "stable-2.10.0",
			wantURL:      "https://github.com/linkerd/linkerd2/releases/download/stable-2.10.0/linkerd2-cli-stable-2.10.0-linux-amd64",
			wantChecksum: "https://github.com/linkerd/linkerd2/releases/download/stable-2.10.0/linkerd2-cli-stable-2.10.0-linux-amd64.sha256",
		},
		// Recent linkerd2 stable releases (stable-2.11.0 and later) are
		// selected by `Version startsWith "stable-"`, an expr constraint that
		// #332 PR2 adds. They are not tested here.
		{
			name:         "cargo-nextest fallback entry, {{.Version}} is the full tag",
			pkg:          "nextest-rs/nextest/cargo-nextest",
			versions:     []string{"0.9.100", "cargo-nextest-0.9.100"},
			wantTag:      "cargo-nextest-0.9.100",
			wantURL:      "https://github.com/nextest-rs/nextest/releases/download/cargo-nextest-0.9.100/cargo-nextest-0.9.100-x86_64-unknown-linux-musl.tar.gz",
			wantChecksum: "https://github.com/nextest-rs/nextest/releases/download/cargo-nextest-0.9.100/cargo-nextest-0.9.100-x86_64-unknown-linux-musl.sha256",
		},
		{
			name:     "cargo-nextest semver entry, {{.Version}} is the full tag",
			pkg:      "nextest-rs/nextest/cargo-nextest",
			versions: []string{"0.9.80", "cargo-nextest-0.9.80"},
			wantTag:  "cargo-nextest-0.9.80",
			wantURL:  "https://github.com/nextest-rs/nextest/releases/download/cargo-nextest-0.9.80/cargo-nextest-0.9.80-x86_64-unknown-linux-musl.tar.gz",
		},
	}
}

// Both version forms resolve to the same download URL and checksum URL, and
// the URL uses the tag exactly once.
func TestResolver_ResolveWithOS_VersionPrefixForms(t *testing.T) {
	t.Parallel()

	for _, tc := range prefixCases() {
		for _, v := range tc.versions {
			t.Run(tc.name+"/"+v, func(t *testing.T) {
				t.Parallel()
				r, hits := newCachedReleaseTagResolver(t)

				resolved, err := r.ResolveWithOS(context.Background(), releaseTagRef, tc.pkg, v, "linux", "amd64")
				require.NoError(t, err)
				require.Empty(t, resolved.Errors)
				assert.Equal(t, tc.wantURL, resolved.URL)
				assert.Equal(t, tc.wantChecksum, resolved.ChecksumURL)
				assert.Equal(t, int64(0), hits.Load(), "a cached package must be read from the cache")
			})
		}
	}
}

// ReleaseTag returns the full tag for both version forms, never a doubled
// prefix such as "jq-jq-1.7.1" or "kustomize/kustomize/v5.4.3".
func TestResolver_ReleaseTag_VersionPrefixForms(t *testing.T) {
	t.Parallel()

	for _, tc := range prefixCases() {
		for _, v := range tc.versions {
			t.Run(tc.name+"/"+v, func(t *testing.T) {
				t.Parallel()
				r, _ := newCachedReleaseTagResolver(t)

				_, _, tag, err := r.ReleaseTag(context.Background(), releaseTagRef, tc.pkg, v)
				require.NoError(t, err)
				assert.Equal(t, tc.wantTag, tag)
			})
		}
	}
}

// The {{.Version}} and {{.SemVer}} template variables follow aqua: Version is
// the full tag and SemVer is the tag without the effective prefix. kustomize
// renders {{.SemVer}} in the top-level asset; cargo-nextest and linkerd2
// render {{.Version}}.
func TestResolver_ResolveWithOS_TemplateVersionIsFullTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pkg       string
		version   string
		wantAsset string
	}{
		{"kubernetes-sigs/kustomize", "kustomize/v5.4.3", "kustomize_v5.4.3_linux_amd64.tar.gz"},
		{"nextest-rs/nextest/cargo-nextest", "0.9.100", "cargo-nextest-0.9.100-x86_64-unknown-linux-musl.tar.gz"},
		{"linkerd/linkerd2", "2.8.1", "linkerd2-cli-stable-2.8.1-linux"},
	}
	for _, tt := range tests {
		t.Run(tt.pkg+"@"+tt.version, func(t *testing.T) {
			t.Parallel()
			r, _ := newCachedReleaseTagResolver(t)

			resolved, err := r.ResolveWithOS(context.Background(), releaseTagRef, tt.pkg, tt.version, "linux", "amd64")
			require.NoError(t, err)
			require.Empty(t, resolved.Errors)
			assert.True(t, strings.HasSuffix(resolved.URL, "/"+tt.wantAsset),
				"download URL %q must end with asset %q", resolved.URL, tt.wantAsset)
		})
	}
}
