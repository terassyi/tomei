package aqua

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchVersionConstraint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		constraint string
		version    string
		want       bool
	}{
		// "true" always matches
		{name: "true with v prefix", constraint: "true", version: "v1.0.0", want: true},
		{name: "true with v2.5.0", constraint: "true", version: "v2.5.0", want: true},
		{name: "true without v prefix", constraint: "true", version: "0.1.0", want: true},

		// empty string always matches
		{name: "empty with v prefix", constraint: "", version: "v1.0.0", want: true},
		{name: "empty with v2.5.0", constraint: "", version: "v2.5.0", want: true},
		{name: "empty without v prefix", constraint: "", version: "0.1.0", want: true},

		// semver("< X.Y.Z")
		{name: "less than - match v0.9.0", constraint: `semver("< 1.0.0")`, version: "v0.9.0", want: true},
		{name: "less than - match 0.5.0", constraint: `semver("< 1.0.0")`, version: "0.5.0", want: true},
		{name: "less than - no match v1.0.0", constraint: `semver("< 1.0.0")`, version: "v1.0.0", want: false},
		{name: "less than - no match v2.0.0", constraint: `semver("< 1.0.0")`, version: "v2.0.0", want: false},

		// semver(">= X.Y.Z")
		{name: "gte - match v2.0.0", constraint: `semver(">= 2.0.0")`, version: "v2.0.0", want: true},
		{name: "gte - match v3.0.0", constraint: `semver(">= 2.0.0")`, version: "v3.0.0", want: true},
		{name: "gte - no match v1.9.9", constraint: `semver(">= 2.0.0")`, version: "v1.9.9", want: false},

		// semver("<= X.Y.Z")
		{name: "lte - match v0.4.0", constraint: `semver("<= 0.4.0")`, version: "v0.4.0", want: true},
		{name: "lte - match v0.3.0", constraint: `semver("<= 0.4.0")`, version: "v0.3.0", want: true},
		{name: "lte - no match v0.5.0", constraint: `semver("<= 0.4.0")`, version: "v0.5.0", want: false},

		// semver range
		{name: "range - match v1.0.0", constraint: `semver(">= 1.0.0, < 2.0.0")`, version: "v1.0.0", want: true},
		{name: "range - match v1.5.0", constraint: `semver(">= 1.0.0, < 2.0.0")`, version: "v1.5.0", want: true},
		{name: "range - no match v0.9.9", constraint: `semver(">= 1.0.0, < 2.0.0")`, version: "v0.9.9", want: false},
		{name: "range - no match v2.0.0", constraint: `semver(">= 1.0.0, < 2.0.0")`, version: "v2.0.0", want: false},

		// invalid constraint format
		{name: "invalid constraint foo", constraint: "foo", version: "v1.0.0", want: false},
		{name: "invalid constraint text", constraint: "invalid", version: "v1.0.0", want: false},

		// invalid version
		{name: "invalid version text", constraint: `semver(">= 1.0.0")`, version: "invalid", want: false},
		{name: "invalid version empty", constraint: `semver(">= 1.0.0")`, version: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := matchVersionConstraint(tt.constraint, tt.version)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSelectVersion_Fields(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		info    *PackageInfo
		version string
		check   func(t *testing.T, result *PackageInfo)
	}{
		{
			name: "no overrides",
			info: &PackageInfo{
				Type:      "github_release",
				RepoOwner: "cli",
				RepoName:  "cli",
				Asset:     "gh_{{trimV .Version}}_{{.OS}}_{{.Arch}}.tar.gz",
				Format:    "tar.gz",
			},
			version: "v2.0.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "gh_{{trimV .Version}}_{{.OS}}_{{.Arch}}.tar.gz", result.Asset)
				assert.Equal(t, "tar.gz", result.Format)
			},
		},
		{
			name: "top-level constraint match skips overrides",
			info: &PackageInfo{
				Type:              "github_release",
				Asset:             "tool_{{.SemVer}}_{{.OS}}.tar.gz",
				Format:            "tar.gz",
				VersionConstraint: `semver(">= 5.0.0")`,
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver(">= 4.0.0")`,
						Asset:             "should_not_be_applied.zip",
						Format:            "zip",
					},
				},
			},
			version: "v5.8.1",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "tool_{{.SemVer}}_{{.OS}}.tar.gz", result.Asset, "top-level asset should be used")
				assert.Equal(t, "tar.gz", result.Format, "top-level format should be used")
			},
		},
		{
			name: "empty top-level constraint does not skip overrides",
			info: &PackageInfo{
				Type:   "github_release",
				Asset:  "base_{{.Version}}_{{.OS}}_{{.Arch}}.tar.gz",
				Format: "tar.gz",
				// VersionConstraint is empty (not set in registry YAML)
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver(">= 2.0.0")`,
						Asset:             "v2_{{.Version}}_{{.OS}}_{{.Arch}}.tar.gz",
					},
					{
						VersionConstraint: `semver("< 2.0.0")`,
						Asset:             "legacy_{{.Version}}.zip",
						Format:            "zip",
					},
				},
			},
			version: "v2.5.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "v2_{{.Version}}_{{.OS}}_{{.Arch}}.tar.gz", result.Asset, "override should be applied")
				assert.Equal(t, "tar.gz", result.Format, "format should remain from base")
			},
		},
		{
			name: "no match",
			info: &PackageInfo{
				Type:              "github_release",
				Asset:             "original.tar.gz",
				Format:            "tar.gz",
				VersionConstraint: `semver(">= 3.0.0")`,
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 1.0.0")`,
						Asset:             "old.zip",
						Format:            "zip",
					},
				},
			},
			version: "v2.0.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "original.tar.gz", result.Asset)
				assert.Equal(t, "tar.gz", result.Format)
			},
		},
		{
			name: "first match wins",
			info: &PackageInfo{
				Type:              "github_release",
				Asset:             "original.tar.gz",
				Format:            "tar.gz",
				VersionConstraint: `semver(">= 3.0.0")`,
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 2.0.0")`,
						Asset:             "first_match.zip",
						Format:            "zip",
					},
					{
						VersionConstraint: `semver("< 1.0.0")`,
						Asset:             "second_match.tar.gz",
						Format:            "tar.gz",
					},
				},
			},
			version: "v0.5.0",
			check: func(t *testing.T, result *PackageInfo) {
				// First matching override (< 2.0.0) should be applied
				assert.Equal(t, "first_match.zip", result.Asset)
				assert.Equal(t, "zip", result.Format)
			},
		},
		{
			name: "partial override",
			info: &PackageInfo{
				Type:              "github_release",
				Asset:             "original.tar.gz",
				Format:            "tar.gz",
				VersionConstraint: `semver(">= 3.0.0")`,
				Replacements: map[string]string{
					"amd64": "x86_64",
				},
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 2.0.0")`,
						Asset:             "new_asset.tar.gz",
						// Format and Replacements not specified
					},
				},
			},
			version: "v1.5.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "new_asset.tar.gz", result.Asset)
				assert.Equal(t, "tar.gz", result.Format)                // unchanged
				assert.Equal(t, "x86_64", result.Replacements["amd64"]) // unchanged
			},
		},
		{
			name: "checksum override",
			info: &PackageInfo{
				Type:              "github_release",
				Asset:             "original.tar.gz",
				Format:            "tar.gz",
				VersionConstraint: `semver(">= 3.0.0")`,
				Checksum: &ChecksumSpec{
					Type:      "github_release",
					Asset:     "checksums.txt",
					Algorithm: "sha256",
				},
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 2.0.0")`,
						Checksum: &ChecksumSpec{
							Type:      "github_release",
							Asset:     "SHA256SUMS",
							Algorithm: "sha256",
						},
					},
				},
			},
			version: "v1.5.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.NotNil(t, result.Checksum)
				assert.Equal(t, "SHA256SUMS", result.Checksum.Asset)
			},
		},
		{
			name: "replacements override",
			info: &PackageInfo{
				Type:              "github_release",
				Asset:             "original.tar.gz",
				Format:            "tar.gz",
				VersionConstraint: `semver(">= 3.0.0")`,
				Replacements: map[string]string{
					"amd64": "x86_64",
				},
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 2.0.0")`,
						Replacements: map[string]string{
							"amd64":  "amd64",
							"darwin": "macOS",
						},
					},
				},
			},
			version: "v1.5.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "amd64", result.Replacements["amd64"])
				assert.Equal(t, "macOS", result.Replacements["darwin"])
			},
		},
		{
			name: "overrides override",
			info: &PackageInfo{
				Type:              "github_release",
				Asset:             "original.tar.gz",
				Format:            "tar.gz",
				VersionConstraint: `semver(">= 3.0.0")`,
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 2.0.0")`,
						Overrides: []Override{
							{
								GOOS:   "windows",
								Format: "zip",
							},
						},
					},
				},
			},
			version: "v1.5.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Len(t, result.Overrides, 1)
				assert.Equal(t, "windows", result.Overrides[0].GOOS)
				assert.Equal(t, "zip", result.Overrides[0].Format)
			},
		},
		{
			name: "URL override (type: http)",
			info: &PackageInfo{
				Type:              "http",
				RepoOwner:         "kubernetes",
				RepoName:          "kubectl",
				VersionConstraint: `semver(">= 99.0.0")`,
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: "true",
						URL:               "https://dl.k8s.io/{{.Version}}/bin/{{.OS}}/{{.Arch}}/kubectl",
					},
				},
			},
			version: "v1.35.1",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "https://dl.k8s.io/{{.Version}}/bin/{{.OS}}/{{.Arch}}/kubectl", result.URL)
			},
		},
		{
			name: "files override",
			info: &PackageInfo{
				Type:              "http",
				URL:               "https://cdn.example.com/tool-{{.Version}}.tar.gz",
				VersionConstraint: `semver(">= 2.0.0")`,
				Files: []FileSpec{
					{Name: "tool", Src: "tool"},
				},
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 2.0.0")`,
						Files: []FileSpec{
							{Name: "tool", Src: "legacy/tool"},
						},
					},
				},
			},
			version: "v1.0.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, []FileSpec{{Name: "tool", Src: "legacy/tool"}}, result.Files)
			},
		},
		{
			name: "version_prefix override",
			info: &PackageInfo{
				Type:              "github_release",
				RepoOwner:         "kubernetes-sigs",
				RepoName:          "kustomize",
				Asset:             "kustomize_{{.SemVer}}_{{.OS}}_{{.Arch}}.tar.gz",
				VersionPrefix:     "kustomize/",
				VersionConstraint: `semver(">= 5.0.0")`,
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 4.0.0")`,
						VersionPrefix:     new(""),
					},
				},
			},
			version: "v3.5.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Empty(t, result.VersionPrefix, "version_prefix should be cleared by override")
			},
		},
		{
			name: "combined override (URL + VersionPrefix + Format)",
			info: &PackageInfo{
				Type:              "github_release",
				RepoOwner:         "example",
				RepoName:          "tool",
				Asset:             "tool_{{.SemVer}}_{{.OS}}_{{.Arch}}.tar.gz",
				Format:            "tar.gz",
				VersionPrefix:     "app/",
				VersionConstraint: `semver(">= 3.0.0")`,
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: `semver("< 2.0.0")`,
						URL:               "https://cdn.example.com/{{.Version}}/tool.zip",
						VersionPrefix:     new("legacy/"),
						Format:            "zip",
						Asset:             "tool_legacy.zip",
					},
				},
			},
			version: "v1.5.0",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "https://cdn.example.com/{{.Version}}/tool.zip", result.URL)
				assert.Equal(t, "legacy/", result.VersionPrefix)
				assert.Equal(t, "zip", result.Format)
				assert.Equal(t, "tool_legacy.zip", result.Asset)
			},
		},
		{
			name: "version_prefix not overridden when nil",
			info: &PackageInfo{
				Type:              "github_release",
				RepoOwner:         "kubernetes-sigs",
				RepoName:          "kustomize",
				Asset:             "kustomize_{{.SemVer}}_{{.OS}}_{{.Arch}}.tar.gz",
				VersionPrefix:     "kustomize/",
				VersionConstraint: `semver(">= 6.0.0")`,
				VersionOverrides: []VersionOverride{
					{
						VersionConstraint: "true",
						Asset:             "new_asset.tar.gz",
						// VersionPrefix not set (nil)
					},
				},
			},
			version: "v5.8.1",
			check: func(t *testing.T, result *PackageInfo) {
				assert.Equal(t, "kustomize/", result.VersionPrefix, "version_prefix should be preserved")
				assert.Equal(t, "new_asset.tar.gz", result.Asset)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result, _, _, err := selectVersion(tt.info, tt.version, false)
			require.NoError(t, err)
			tt.check(t, result)
		})
	}
}

// selectVersion returns the pair (Tag, SemVer) of the selected entry, accepts
// the version with or without the effective prefix, and fails for a tag-form
// version that fits no entry (#332).
func TestSelectVersion_Pair(t *testing.T) {
	t.Parallel()

	// Like kustomize: the old override resets version_prefix to "".
	kustomize := &PackageInfo{
		Asset:             "top",
		VersionPrefix:     "kustomize/",
		VersionConstraint: `semver(">= 5.0.0")`,
		VersionOverrides: []VersionOverride{
			{VersionConstraint: `semver(">= 3.0.0")`, Asset: "v3"},
			{VersionConstraint: `semver(">= 1.0.0")`, Asset: "v1", VersionPrefix: new("")},
		},
	}
	// Like linkerd2: no top-level prefix, overrides set their own.
	linkerd := &PackageInfo{
		Asset:             "top",
		VersionConstraint: "false",
		VersionOverrides: []VersionOverride{
			{VersionConstraint: `semver("<= 2.10.0")`, Asset: "stable", VersionPrefix: new("stable-")},
			{VersionConstraint: `semver("<= 20.7.5")`, Asset: "edge", VersionPrefix: new("edge-")},
		},
	}
	// Like cargo-nextest: every entry carries the top-level prefix.
	nextest := &PackageInfo{
		Asset:             "top",
		VersionPrefix:     "cargo-nextest-",
		VersionConstraint: "false",
		VersionOverrides: []VersionOverride{
			{VersionConstraint: "true", Asset: "all"},
		},
	}
	// No overrides at all.
	jq := &PackageInfo{Asset: "top", VersionPrefix: "jq-"}
	plain := &PackageInfo{Asset: "top"}

	tests := []struct {
		name       string
		info       *PackageInfo
		version    string
		isTag      bool
		wantAsset  string
		wantTag    string
		wantSemVer string
		wantErr    bool
	}{
		{name: "bare form, top level", info: kustomize, version: "v5.4.3", wantAsset: "top", wantTag: "kustomize/v5.4.3", wantSemVer: "v5.4.3"},
		{name: "tag form, top level", info: kustomize, version: "kustomize/v5.4.3", wantAsset: "top", wantTag: "kustomize/v5.4.3", wantSemVer: "v5.4.3"},
		{name: "latest tag, top level", info: kustomize, version: "kustomize/v5.4.3", isTag: true, wantAsset: "top", wantTag: "kustomize/v5.4.3", wantSemVer: "v5.4.3"},
		{name: "bare form, inherited prefix override", info: kustomize, version: "v3.5.0", wantAsset: "v3", wantTag: "kustomize/v3.5.0", wantSemVer: "v3.5.0"},
		{name: "bare form, empty prefix override", info: kustomize, version: "v2.0.3", wantAsset: "v1", wantTag: "v2.0.3", wantSemVer: "v2.0.3"},
		// A latest tag without the prefix is evaluated by the entries with an
		// empty prefix only (aqua HasPrefix rule).
		{name: "latest tag, empty prefix override", info: kustomize, version: "v2.0.3", isTag: true, wantAsset: "v1", wantTag: "v2.0.3", wantSemVer: "v2.0.3"},
		// The empty-prefix entry does not match and the top-level prefix does
		// not fit the tag: no entry fits.
		{name: "latest tag, no entry fits", info: kustomize, version: "v0.1.0", isTag: true, wantErr: true},
		// The tag fits the top-level prefix but no constraint matches: the
		// top-level fields are used (aqua).
		{name: "tag form, no constraint matches", info: kustomize, version: "kustomize/v0.1.0", wantAsset: "top", wantTag: "kustomize/v0.1.0", wantSemVer: "v0.1.0"},
		{name: "bare form, no constraint matches", info: kustomize, version: "v0.1.0", wantAsset: "top", wantTag: "kustomize/v0.1.0", wantSemVer: "v0.1.0"},

		{name: "linkerd bare form selects stable", info: linkerd, version: "2.8.1", wantAsset: "stable", wantTag: "stable-2.8.1", wantSemVer: "2.8.1"},
		{name: "linkerd stable tag", info: linkerd, version: "stable-2.8.1", wantAsset: "stable", wantTag: "stable-2.8.1", wantSemVer: "2.8.1"},
		// The edge entry is skipped for a stable tag and selected for an edge
		// tag, although the same number matches its constraint.
		{name: "linkerd edge tag", info: linkerd, version: "edge-2.8.1", wantAsset: "edge", wantTag: "edge-2.8.1", wantSemVer: "2.8.1"},
		// The top level has an empty prefix, so its fields are used for a tag
		// that fits no override (aqua).
		{name: "linkerd latest tag without known prefix", info: linkerd, version: "enterprise-2.8.1", isTag: true, wantAsset: "top", wantTag: "enterprise-2.8.1", wantSemVer: "enterprise-2.8.1"},

		{name: "nextest bare form", info: nextest, version: "0.9.100", wantAsset: "all", wantTag: "cargo-nextest-0.9.100", wantSemVer: "0.9.100"},
		{name: "nextest latest tag", info: nextest, version: "cargo-nextest-0.9.100", isTag: true, wantAsset: "all", wantTag: "cargo-nextest-0.9.100", wantSemVer: "0.9.100"},
		{name: "nextest latest tag of another crate", info: nextest, version: "nextest-runner-0.80.0", isTag: true, wantErr: true},

		{name: "no overrides, bare form", info: jq, version: "1.7.1", wantAsset: "top", wantTag: "jq-1.7.1", wantSemVer: "1.7.1"},
		{name: "no overrides, tag form", info: jq, version: "jq-1.7.1", wantAsset: "top", wantTag: "jq-1.7.1", wantSemVer: "1.7.1"},
		{name: "no overrides, latest tag without prefix", info: jq, version: "1.7.1", isTag: true, wantErr: true},
		{name: "no prefix, pinned", info: plain, version: "v1.2.3", wantAsset: "top", wantTag: "v1.2.3", wantSemVer: "v1.2.3"},
		{name: "no prefix, latest tag", info: plain, version: "v1.2.3", isTag: true, wantAsset: "top", wantTag: "v1.2.3", wantSemVer: "v1.2.3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, pair, _, err := selectVersion(tt.info, tt.version, tt.isTag)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.version)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantAsset, got.Asset)
			assert.Equal(t, versionPair{Tag: tt.wantTag, SemVer: tt.wantSemVer}, pair)
		})
	}
}

func TestUnavailableReason(t *testing.T) {
	t.Parallel()
	str := func(s string) *string { return &s }
	tests := []struct {
		name     string
		override *VersionOverride
		want     string
	}{
		{name: "nil override", override: nil, want: ""},
		{name: "no fields", override: &VersionOverride{}, want: ""},
		{name: "empty error_message", override: &VersionOverride{ErrorMessage: str("")}, want: ""},
		{
			name:     "no_asset wins over error_message",
			override: &VersionOverride{NoAsset: true, ErrorMessage: str("use another tool")},
			want:     "the aqua registry entry selected for this version marks it as having no asset (no_asset)",
		},
		{
			name:     "multi-line error_message is trimmed",
			override: &VersionOverride{ErrorMessage: str("no more binaries.\n\nhttps://example.com/60\n")},
			want:     "the aqua registry says: no more binaries.\n\nhttps://example.com/60",
		},
		{
			name:     "whitespace-only error_message still blocks",
			override: &VersionOverride{ErrorMessage: str(" \n")},
			want:     "the aqua registry sets error_message for this version",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, unavailableReason(tt.override))
		})
	}
}
