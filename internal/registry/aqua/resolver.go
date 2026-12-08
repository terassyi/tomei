// Package aqua provides a Resolver that resolves aqua-registry packages to download URLs.
package aqua

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"

	"github.com/terassyi/tomei/internal/checksum"
	"github.com/terassyi/tomei/internal/installer/extract"
)

// ResolvedSource contains the resolved download information for a package.
//
// Example output for cli/cli v2.86.0 on darwin/arm64:
//
//	ResolvedSource{
//	    URL:         "https://github.com/cli/cli/releases/download/v2.86.0/gh_2.86.0_macOS_arm64.tar.gz",
//	    ChecksumURL: "https://github.com/cli/cli/releases/download/v2.86.0/gh_2.86.0_checksums.txt",
//	    ChecksumAlgorithm: "sha256",
//	    Format:            "tar.gz",
//	    Files:       nil,
//	    Warnings:    [],
//	    Errors:      [],
//	}
type ResolvedSource struct {
	// URL is the download URL for the package asset.
	// Example: "https://github.com/cli/cli/releases/download/v2.86.0/gh_2.86.0_macOS_arm64.tar.gz"
	URL string

	// ChecksumURL is the URL of the checksum file (empty if not available).
	// Example: "https://github.com/cli/cli/releases/download/v2.86.0/gh_2.86.0_checksums.txt"
	ChecksumURL string

	// ChecksumAlgorithm is the checksum algorithm.
	// Defaults to checksum.AlgorithmSHA256 if not specified in the registry.
	ChecksumAlgorithm checksum.Algorithm

	// Format is the archive format (e.g., tar.gz, zip, raw).
	Format extract.ArchiveType

	// Files specifies which files to extract from the archive.
	// If empty, all files are extracted.
	Files []FileSpec

	// Warnings contains non-fatal issues detected during resolution.
	// These should be displayed to the user during `tomei plan`.
	// Example: "version v1.5.0 uses legacy asset format"
	Warnings []string

	// Errors contains fatal issues that prevent installation.
	// If non-empty, the package cannot be installed.
	// Example: "package example/tool does not support windows/amd64"
	Errors []string
}

// Resolver resolves aqua-registry packages to download URLs.
//
// It performs the following steps:
//  1. Fetch package definition (registry.yaml) from aqua-registry
//  2. Check if the current OS/Arch is supported (supported_envs)
//  3. Select the version entry (top level or version_overrides)
//  4. Apply OS-specific overrides (overrides)
//  5. Apply replacements (e.g., amd64 → x86_64, darwin → macOS)
//  6. Render asset template to build the final download URL
//
// Usage:
//
//	resolver := aqua.NewResolver(cacheDir)
//	result, err := resolver.Resolve(ctx, "v4.465.0", "cli/cli", "v2.86.0")
//	// result.URL: "https://github.com/cli/cli/releases/download/v2.86.0/gh_2.86.0_macOS_arm64.tar.gz"
type Resolver struct {
	fetcher       *fetcher
	versionClient *VersionClient
}

// NewResolver creates a new Resolver with the specified cache directory and HTTP client.
//
// The cache directory is used to store fetched registry.yaml files.
// Files are cached per registry ref (e.g., ~/.cache/tomei/registry/aqua/v4.465.0/pkgs/cli/cli/registry.yaml).
// If client is nil, a default HTTP client with timeout is used.
func NewResolver(cacheDir string, client *http.Client) *Resolver {
	f := newFetcher(cacheDir, client)
	return &Resolver{
		fetcher:       f,
		versionClient: NewVersionClient(client),
	}
}

// NewResolverWithBaseURL creates a new Resolver with a custom base URL.
// This is primarily for testing with mock HTTP servers.
func NewResolverWithBaseURL(cacheDir, baseURL string) *Resolver {
	f := newFetcher(cacheDir, nil).withBaseURL(baseURL)
	return &Resolver{
		fetcher:       f,
		versionClient: NewVersionClient(nil),
	}
}

// WithHTTPClient sets the HTTP client (for testing).
func (r *Resolver) WithHTTPClient(client *http.Client) *Resolver {
	r.fetcher = r.fetcher.withHTTPClient(client)
	r.versionClient = NewVersionClient(client)
	return r
}

// WithBaseURL sets the base URL for fetching registry files (for testing).
func (r *Resolver) WithBaseURL(url string) *Resolver {
	r.fetcher = r.fetcher.withBaseURL(url)
	return r
}

// VersionClient returns the VersionClient for fetching latest versions.
//
// Usage:
//
//	ref, _ := resolver.VersionClient().GetLatestRef(ctx)
//	version, _ := resolver.VersionClient().GetLatestToolVersion(ctx, "cli", "cli")
func (r *Resolver) VersionClient() *VersionClient {
	return r.versionClient
}

// FetchPackageInfo fetches package metadata from aqua-registry.
// This is useful for getting repo_owner/repo_name to query latest version.
//
// Parameters:
//   - ref: aqua-registry version (e.g., "v4.465.0")
//   - pkg: package name in "owner/repo" format (e.g., "cli/cli")
func (r *Resolver) FetchPackageInfo(ctx context.Context, ref RegistryRef, pkg string) (*PackageInfo, error) {
	return r.fetcher.fetch(ctx, string(ref), pkg)
}

// Resolve resolves a package to its download URL and metadata.
//
// Parameters:
//   - ref: aqua-registry version (e.g., "v4.465.0")
//   - pkg: package name in "owner/repo" format (e.g., "cli/cli")
//   - version: tool version as written in the manifest, with or without
//     version_prefix (e.g., "v2.86.0"; "1.7.1" or "jq-1.7.1" for jq)
//
// Returns ResolvedSource with the download URL and metadata.
// Check result.Errors before using the URL - if non-empty, installation is not possible.
func (r *Resolver) Resolve(ctx context.Context, ref RegistryRef, pkg, version string) (*ResolvedSource, error) {
	return r.resolve(ctx, ref, pkg, version, false, runtime.GOOS, runtime.GOARCH)
}

// ResolveTag resolves a package for a GitHub release tag, such as the
// tag_name of the latest release. The tag already carries version_prefix, so
// it is never prepended. A tag that fits no registry entry (for example the
// latest release of another component in a monorepo) is an error.
func (r *Resolver) ResolveTag(ctx context.Context, ref RegistryRef, pkg, tag string) (*ResolvedSource, error) {
	return r.resolve(ctx, ref, pkg, tag, true, runtime.GOOS, runtime.GOARCH)
}

// ResolveWithOS resolves a package with explicit OS and Arch.
// This is primarily for testing - use Resolve() for normal usage.
func (r *Resolver) ResolveWithOS(ctx context.Context, ref RegistryRef, pkg, version, goos, goarch string) (*ResolvedSource, error) {
	return r.resolve(ctx, ref, pkg, version, false, goos, goarch)
}

// resolve resolves a package for version on goos/goarch. isTag reports that
// version is a GitHub release tag (see selectVersion).
func (r *Resolver) resolve(ctx context.Context, ref RegistryRef, pkg, version string, isTag bool, goos, goarch string) (*ResolvedSource, error) {
	// 1. Fetch package info from aqua-registry (cache-first)
	info, err := r.fetcher.fetch(ctx, string(ref), pkg)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch package info: %w", err)
	}

	result := &ResolvedSource{
		Warnings: []string{},
		Errors:   []string{},
	}

	// 2. Check supported_envs - early return if current OS/Arch is not supported
	if len(info.SupportedEnvs) > 0 {
		env := fmt.Sprintf("%s/%s", goos, goarch)
		if !isSupportedEnv(info.SupportedEnvs, goos, goarch) {
			result.Errors = append(result.Errors,
				fmt.Sprintf("package %s does not support %s (supported: %s)",
					pkg, env, strings.Join(info.SupportedEnvs, ", ")))
			return result, nil
		}
	}

	// 3. Apply version overrides (e.g., old versions may have different asset format)
	originalAsset := info.Asset
	info, pair, override, err := selectVersion(info, version, isTag)
	if err != nil {
		return nil, fmt.Errorf("failed to select registry entry for %s: %w", pkg, err)
	}
	// The selected version override can mark the version as not installable
	// (no_asset or error_message). Report the registry's reason instead of a
	// broken URL or a misleading "no download source" error.
	if reason := unavailableReason(override); reason != "" {
		result.Errors = append(result.Errors,
			fmt.Sprintf("package %s version %s cannot be installed: %s", pkg, version, reason))
		return result, nil
	}
	if info.Asset != originalAsset {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("version %s uses legacy asset format", version))
	}

	// 4. Apply OS overrides (e.g., Windows uses .zip instead of .tar.gz)
	info = applyOSOverrides(info, goos, goarch)

	// A definition whose URL/asset lives only in fields tomei does not support
	// would otherwise resolve to a broken download URL and surface as a
	// confusing failure at download time.
	if missingDownloadSource(info) {
		result.Errors = append(result.Errors,
			fmt.Sprintf("package %s has no download source for %s/%s (the registry definition may use fields tomei does not support yet)",
				pkg, goos, goarch))
		return result, nil
	}

	// 5. Apply replacements (e.g., amd64 → x86_64, darwin → macOS)
	osName := applyReplacement(info.Replacements, goos)
	archName := applyReplacement(info.Replacements, goarch)

	// 6. Build template variables for asset name rendering (aqua spec):
	//    Version is the full release tag and SemVer is the tag without the
	//    effective version_prefix.
	//    Example: version_prefix "kustomize/", tag "kustomize/v5.8.1" → SemVer "v5.8.1".
	//    When version_prefix is empty, SemVer equals Version.
	vars := TemplateVars{
		Version: pair.Tag,
		SemVer:  pair.SemVer,
		OS:      osName,
		Arch:    archName,
		Format:  info.Format,
	}

	// 7. Render asset name first (needed for checksum templates like "{{.Asset}}.sha256")
	if info.Asset != "" {
		renderedAsset, err := RenderTemplate(info.Asset, vars)
		if err != nil {
			return nil, fmt.Errorf("failed to render asset template: %w", err)
		}
		vars.Asset = renderedAsset
		vars.AssetWithoutExt = TrimArchiveExtension(renderedAsset)
	}

	// 8. Build download URL from template
	url, err := r.buildURL(info, vars)
	if err != nil {
		return nil, fmt.Errorf("failed to build URL: %w", err)
	}
	result.URL = url

	// 9. Build checksum URL if available
	if info.Checksum != nil && info.Checksum.Asset != "" {
		checksumURL, err := r.buildChecksumURL(info, vars)
		if err != nil {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("failed to build checksum URL: %v", err))
		} else {
			result.ChecksumURL = checksumURL
			result.ChecksumAlgorithm = checksum.Algorithm(info.Checksum.Algorithm)
			if result.ChecksumAlgorithm == "" {
				result.ChecksumAlgorithm = checksum.AlgorithmSHA256
			}
		}
	}

	// 10. Render FileSpec.Src templates (e.g., "krew-{{.OS}}_{{.Arch}}" → "krew-linux_arm64")
	// Note: info is freshly allocated by fetch() on each call, so in-place mutation is safe.
	for idx := range info.Files {
		if info.Files[idx].Src != "" {
			rendered, err := RenderTemplate(info.Files[idx].Src, vars)
			if err != nil {
				return nil, fmt.Errorf("failed to render files[].src template: %w", err)
			}
			info.Files[idx].Src = rendered
		}
	}

	// 11. Set format and files
	result.Format = extract.NormalizeArchiveType(info.Format)
	if result.Format == "" && info.Asset != "" {
		// Auto-detect raw binary format when asset has no archive extension
		if !hasArchiveExtension(info.Asset) {
			result.Format = extract.ArchiveTypeRaw
		}
	}
	result.Files = info.Files

	return result, nil
}

// missingDownloadSource reports whether info lacks the source field its
// package type needs to build a download URL. Mirrors buildURL's type
// dispatch below — extend both together when adding a package type.
func missingDownloadSource(info *PackageInfo) bool {
	switch info.Type {
	case PackageTypeHTTP:
		return info.URL == ""
	case PackageTypeGitHubRelease:
		return info.Asset == ""
	default:
		return false
	}
}

// ReleaseTag returns the GitHub repository and release tag for a package
// version, as named by the registry: repo_owner, repo_name, and the same tag
// that the GitHub release download URL uses (see selectVersion). version is
// accepted with or without version_prefix, like Resolve. Any package type with
// repo_owner and repo_name works. It reads the package from the cache first,
// like Resolve.
func (r *Resolver) ReleaseTag(ctx context.Context, ref RegistryRef, pkg, version string) (owner, repo, tag string, err error) {
	info, err := r.fetcher.fetch(ctx, string(ref), pkg)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to fetch package info: %w", err)
	}
	info, pair, _, err := selectVersion(info, version, false)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to select registry entry for %s: %w", pkg, err)
	}
	if info.RepoOwner == "" || info.RepoName == "" {
		return "", "", "", fmt.Errorf("package %s has no repo_owner/repo_name in the registry", pkg)
	}
	return info.RepoOwner, info.RepoName, pair.Tag, nil
}

// buildURL constructs the download URL based on package type.
//
// Supported types:
//   - PackageTypeGitHubRelease: https://github.com/{owner}/{repo}/releases/download/{tag}/{asset}
//   - PackageTypeHTTP: arbitrary URL with template variables
func (r *Resolver) buildURL(info *PackageInfo, vars TemplateVars) (string, error) {
	switch info.Type {
	case PackageTypeGitHubRelease:
		asset, err := RenderTemplate(info.Asset, vars)
		if err != nil {
			return "", fmt.Errorf("failed to render asset template: %w", err)
		}
		return githubReleaseURL(info, vars.Version, asset), nil

	case PackageTypeHTTP:
		return RenderTemplate(info.URL, vars)

	default:
		return "", fmt.Errorf("unsupported package type: %s", info.Type)
	}
}

// buildChecksumURL constructs the checksum file URL.
func (r *Resolver) buildChecksumURL(info *PackageInfo, vars TemplateVars) (string, error) {
	if info.Checksum == nil {
		return "", nil
	}

	checksumAsset, err := RenderTemplate(info.Checksum.Asset, vars)
	if err != nil {
		return "", fmt.Errorf("failed to render checksum asset template: %w", err)
	}

	switch info.Checksum.Type {
	case PackageTypeGitHubRelease, "":
		return githubReleaseURL(info, vars.Version, checksumAsset), nil
	default:
		return "", fmt.Errorf("unsupported checksum type: %s", info.Checksum.Type)
	}
}

// githubReleaseURL builds a GitHub release download URL. tag is the full
// release tag (versionPair.Tag), version_prefix included.
func githubReleaseURL(info *PackageInfo, tag, asset string) string {
	return fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s",
		info.RepoOwner, info.RepoName, tag, asset)
}

// isSupportedEnv checks if the given OS/Arch is in the supported environments list.
//
// Supported formats in aqua-registry:
//   - SupportedEnvAll: matches any environment
//   - "linux", "darwin", "windows": matches any arch on the specified OS
//   - "linux/amd64", "darwin/arm64": matches specific OS/Arch combination
func isSupportedEnv(supportedEnvs []string, goos, goarch string) bool {
	env := fmt.Sprintf("%s/%s", goos, goarch)

	for _, supported := range supportedEnvs {
		if supported == SupportedEnvAll {
			return true
		}
		if supported == goos {
			return true
		}
		if supported == env {
			return true
		}
	}
	return false
}

// hasArchiveExtension checks if an asset template suggests an archive file.
func hasArchiveExtension(asset string) bool {
	return TrimArchiveExtension(asset) != asset
}
