package aqua

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A version override in the aqua registry can say that a version cannot be
// installed: `no_asset: true` (nothing was released for the version) or
// `error_message: "..."` (the registry explains why). aqua fails for such a
// version (aqua v2.66.1 pkg/config/registry/validate.go). tomei must fail the
// same way and report the reason in ResolvedSource.Errors, instead of building
// a download URL that does not exist or reporting a misleading reason (#338).
//
// The error text is checked loosely so that the wording can change: it must
// name the package and the version, and give the reason.

// unavailablePlatforms are the platforms checked for each unavailable
// version. no_asset and error_message do not depend on the platform.
var unavailablePlatforms = [][2]string{{"linux", "amd64"}, {"darwin", "arm64"}}

// requireUnavailable checks that resolved reports that pkg at version cannot
// be installed, with an error that contains every string in want.
func requireUnavailable(t *testing.T, resolved *ResolvedSource, pkg, version string, want ...string) {
	t.Helper()
	require.NotNil(t, resolved)
	require.NotEmpty(t, resolved.Errors, "an unavailable version must be reported in Errors")
	assert.Empty(t, resolved.URL, "an unavailable version must not get a download URL")

	msg := strings.Join(resolved.Errors, "\n")
	assert.Contains(t, msg, pkg, "the error must name the package")
	assert.Contains(t, msg, version, "the error must name the version")
	for _, w := range want {
		assert.Contains(t, msg, w)
	}
}

func TestResolver_ResolveWithOS_NoAssetOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pkg     string
		input   string // version as written in the manifest
		version string // the version that the error must name
	}{
		{
			// Today the top-level asset is used and a URL is returned.
			name: "efm-langserver semver(\"= 0.0.45\")",
			pkg:  "mattn/efm-langserver", input: "v0.0.45", version: "0.0.45",
		},
		{
			// An http package. Today the top-level url is used.
			name: "atlas http package semver(\"< 0.21.0\")",
			pkg:  "ariga/atlas", input: "v0.20.0", version: "0.20.0",
		},
		{
			// Today the override has no asset, so the error says "no
			// download source", which hides the real reason.
			name: "jq semver(\"<= 1.2\") bare form",
			pkg:  "jqlang/jq", input: "1.2", version: "1.2",
		},
		{
			name: "jq semver(\"<= 1.2\") tag form",
			pkg:  "jqlang/jq", input: "jq-1.2", version: "1.2",
		},
	}
	for _, tt := range tests {
		for _, p := range unavailablePlatforms {
			t.Run(fmt.Sprintf("%s/%s_%s", tt.name, p[0], p[1]), func(t *testing.T) {
				t.Parallel()
				r, _ := newCachedReleaseTagResolver(t)

				resolved, err := r.ResolveWithOS(context.Background(), releaseTagRef, tt.pkg, tt.input, p[0], p[1])
				require.NoError(t, err)
				requireUnavailable(t, resolved, tt.pkg, tt.version)

				msg := strings.ToLower(strings.Join(resolved.Errors, "\n"))
				assert.Contains(t, msg, "no asset", "the error must say that no asset is released")
				assert.NotContains(t, msg, "no download source",
					"the error must give the no_asset reason, not the missing-source reason")
			})
		}
	}
}

// The bare form and the tag form of a version select the same no_asset
// override, so both must fail for the same reason.
func TestResolver_ResolveWithOS_NoAssetOverride_BothVersionForms(t *testing.T) {
	t.Parallel()
	r, _ := newCachedReleaseTagResolver(t)
	ctx := context.Background()

	bare, err := r.ResolveWithOS(ctx, releaseTagRef, "jqlang/jq", "1.2", "linux", "amd64")
	require.NoError(t, err)
	tag, err := r.ResolveWithOS(ctx, releaseTagRef, "jqlang/jq", "jq-1.2", "linux", "amd64")
	require.NoError(t, err)

	require.NotEmpty(t, bare.Errors)
	require.NotEmpty(t, tag.Errors)
	assert.Len(t, tag.Errors, len(bare.Errors))
	assert.Equal(t, bare.URL, tag.URL)
	for _, res := range []*ResolvedSource{bare, tag} {
		assert.Contains(t, strings.ToLower(strings.Join(res.Errors, "\n")), "no asset")
	}
}

func TestResolver_ResolveWithOS_ErrorMessageOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pkg     string
		input   string
		version string
		wantMsg string // text from the registry's error_message
	}{
		{
			// The override inherits the top-level asset, so today a URL is
			// returned.
			name: "xk6 semver(\">= 0.9.0\")",
			pkg:  "grafana/xk6", input: "v0.10.0", version: "0.10.0",
			wantMsg: "From version xk6 v0.9.0 there are no more binaries published.",
		},
		{
			// The override has no asset, so today the error says "no
			// download source".
			name: "zarf semver(\"< 0.51.0\")",
			pkg:  "zarf-dev/zarf", input: "v0.40.1", version: "0.40.1",
			wantMsg: "Please use v0.51.0 or later",
		},
	}
	for _, tt := range tests {
		for _, p := range unavailablePlatforms {
			t.Run(fmt.Sprintf("%s/%s_%s", tt.name, p[0], p[1]), func(t *testing.T) {
				t.Parallel()
				r, _ := newCachedReleaseTagResolver(t)

				resolved, err := r.ResolveWithOS(context.Background(), releaseTagRef, tt.pkg, tt.input, p[0], p[1])
				require.NoError(t, err)
				requireUnavailable(t, resolved, tt.pkg, tt.version, tt.wantMsg)
			})
		}
	}
}

// ResolveTag (the latest-release path) selects the override for the tag in
// the same way, so it must fail in the same way. grafana/xk6 v1.5.1 is the
// latest xk6 release at the time of writing, and it falls in the
// error_message range.
func TestResolver_ResolveTag_UnavailableOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pkg     string
		tag     string
		version string
		want    string
	}{
		{"xk6 latest error_message", "grafana/xk6", "v1.5.1", "1.5.1", "From version xk6 v0.9.0 there are no more binaries published."},
		{"jq no_asset", "jqlang/jq", "jq-1.2", "1.2", "no asset"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, _ := newCachedReleaseTagResolver(t)

			resolved, err := r.ResolveTag(context.Background(), releaseTagRef, tt.pkg, tt.tag)
			require.NoError(t, err)
			require.NotNil(t, resolved)
			require.NotEmpty(t, resolved.Errors)
			assert.Empty(t, resolved.URL)

			msg := strings.Join(resolved.Errors, "\n")
			assert.Contains(t, msg, tt.pkg)
			assert.Contains(t, msg, tt.version)
			assert.Contains(t, strings.ToLower(msg), strings.ToLower(tt.want))
		})
	}
}

// Versions next to an unavailable range select an entry without no_asset or
// error_message, and must resolve exactly as before.
func TestResolver_ResolveWithOS_NeighbourOfUnavailableOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		pkg          string
		version      string
		wantURL      string
		wantChecksum string
		wantFiles    []FileSpec
	}{
		{
			name: "efm-langserver v0.0.44 top level",
			pkg:  "mattn/efm-langserver", version: "v0.0.44",
			wantURL: "https://github.com/mattn/efm-langserver/releases/download/v0.0.44/efm-langserver_v0.0.44_linux_amd64.tar.gz",
			wantFiles: []FileSpec{
				{Name: "efm-langserver", Src: "efm-langserver_v0.0.44_linux_amd64/efm-langserver"},
			},
		},
		{
			name: "efm-langserver v0.0.46 top level",
			pkg:  "mattn/efm-langserver", version: "v0.0.46",
			wantURL: "https://github.com/mattn/efm-langserver/releases/download/v0.0.46/efm-langserver_v0.0.46_linux_amd64.tar.gz",
			wantFiles: []FileSpec{
				{Name: "efm-langserver", Src: "efm-langserver_v0.0.46_linux_amd64/efm-langserver"},
			},
		},
		{
			name: "atlas v0.22.0 top level",
			pkg:  "ariga/atlas", version: "v0.22.0",
			wantURL: "https://release.ariga.io/atlas/atlas-linux-amd64-v0.22.0",
		},
		{
			name: "xk6 v0.8.1 top level",
			pkg:  "grafana/xk6", version: "v0.8.1",
			wantURL:      "https://github.com/grafana/xk6/releases/download/v0.8.1/xk6_0.8.1_linux_amd64.tar.gz",
			wantChecksum: "https://github.com/grafana/xk6/releases/download/v0.8.1/xk6_0.8.1_checksums.txt",
		},
		{
			name: "zarf v1.1.0 override \"true\"",
			pkg:  "zarf-dev/zarf", version: "v1.1.0",
			wantURL:      "https://github.com/zarf-dev/zarf/releases/download/v1.1.0/zarf_v1.1.0_Linux_amd64",
			wantChecksum: "https://github.com/zarf-dev/zarf/releases/download/v1.1.0/checksums.txt",
		},
		{
			name: "jq 1.6 override after the no_asset override",
			pkg:  "jqlang/jq", version: "1.6",
			wantURL: "https://github.com/jqlang/jq/releases/download/jq-1.6/jq-linux64",
		},
		{
			name: "jq 1.7.1",
			pkg:  "jqlang/jq", version: "1.7.1",
			wantURL:      "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-amd64",
			wantChecksum: "https://github.com/jqlang/jq/releases/download/jq-1.7.1/sha256sum.txt",
		},
		{
			name: "jq jq-1.8.1",
			pkg:  "jqlang/jq", version: "jq-1.8.1",
			wantURL:      "https://github.com/jqlang/jq/releases/download/jq-1.8.1/jq-linux-amd64",
			wantChecksum: "https://github.com/jqlang/jq/releases/download/jq-1.8.1/sha256sum.txt",
		},
		{
			// A fixture package without no_asset or error_message.
			name: "kustomize v5.4.3",
			pkg:  "kubernetes-sigs/kustomize", version: "v5.4.3",
			wantURL: "https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize/v5.4.3/kustomize_v5.4.3_linux_amd64.tar.gz",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, _ := newCachedReleaseTagResolver(t)

			resolved, err := r.ResolveWithOS(context.Background(), releaseTagRef, tt.pkg, tt.version, "linux", "amd64")
			require.NoError(t, err)
			require.Empty(t, resolved.Errors)
			assert.Equal(t, tt.wantURL, resolved.URL)
			assert.Equal(t, tt.wantChecksum, resolved.ChecksumURL)
			if tt.wantFiles != nil {
				assert.Equal(t, tt.wantFiles, resolved.Files)
			}
		})
	}
}

// The latest-release path for a tag outside the unavailable range must
// resolve as before.
func TestResolver_ResolveTag_NeighbourOfUnavailableOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pkg        string
		tag        string
		wantPrefix string
	}{
		{"zarf-dev/zarf", "v1.1.0", "https://github.com/zarf-dev/zarf/releases/download/v1.1.0/zarf_v1.1.0_"},
		{"grafana/xk6", "v0.8.1", "https://github.com/grafana/xk6/releases/download/v0.8.1/xk6_0.8.1_"},
	}
	for _, tt := range tests {
		t.Run(tt.pkg+"@"+tt.tag, func(t *testing.T) {
			t.Parallel()
			r, _ := newCachedReleaseTagResolver(t)

			resolved, err := r.ResolveTag(context.Background(), releaseTagRef, tt.pkg, tt.tag)
			require.NoError(t, err)
			require.Empty(t, resolved.Errors)
			assert.True(t, strings.HasPrefix(resolved.URL, tt.wantPrefix),
				"download URL %q must start with %q", resolved.URL, tt.wantPrefix)
		})
	}
}
