// Package aqua provides version override functionality for aqua-registry packages.
package aqua

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Masterminds/semver/v3"
)

// semverPattern matches semver constraint expressions like semver("< 1.0.0") or semver(">= 2.0.0").
var semverPattern = regexp.MustCompile(`^semver\("([^"]+)"\)$`)

// constraintAlwaysTrue is the literal aqua-registry constraint that matches every version.
const constraintAlwaysTrue = "true"

// matchVersionConstraint reports whether a version satisfies the aqua-registry
// constraint string. version is the SemVer form (the release tag without the
// effective version_prefix), which aqua's semver("...") checks.
// Returns true if:
//   - constraint is constraintAlwaysTrue or empty string
//   - constraint is semver("...") and version satisfies the constraint
//
// Other constraint expressions do not match.
func matchVersionConstraint(constraint, version string) bool {
	// "true" or empty always matches
	if constraint == constraintAlwaysTrue || constraint == "" {
		return true
	}

	// Check for semver("...") format
	matches := semverPattern.FindStringSubmatch(constraint)
	if len(matches) != 2 {
		// Unknown constraint format, don't match
		return false
	}

	// Parse semver constraint
	semverConstraint := matches[1]
	c, err := semver.NewConstraint(semverConstraint)
	if err != nil {
		return false
	}

	// Parse version (strip "v" prefix if present)
	versionStr := strings.TrimPrefix(version, "v")
	v, err := semver.NewVersion(versionStr)
	if err != nil {
		return false
	}

	return c.Check(v)
}

// versionPair is a package version in the two forms that aqua uses
// (aqua v2.66.1 pkg/config/registry/version_override.go, pkg/config/package.go).
type versionPair struct {
	// Tag is the full release tag, version_prefix included.
	// It is the {{.Version}} template variable.
	// Example: "jq-1.7.1", "kustomize/v5.4.3".
	Tag string
	// SemVer is Tag without the effective version_prefix.
	// It is the {{.SemVer}} template variable and the version that
	// semver("...") constraints check.
	// Example: "1.7.1", "v5.4.3".
	SemVer string
}

// selectVersion selects the registry entry for a version and returns the
// merged package info, the version pair of the selected entry, and the
// selected version_overrides entry (nil when the top level is selected).
//
// The entries are the top level, then version_overrides in order. The
// effective prefix of an entry is its own version_prefix if set, else the
// top-level version_prefix.
//
// The input has one of two forms:
//   - tag form: the input starts with one of the package's non-empty effective
//     prefixes, or isTag is true (the input is a GitHub release tag, as on the
//     latest path). An entry whose prefix is non-empty and does not start the
//     input is skipped. For the other entries, Tag = input.
//   - bare form: otherwise. For each entry, Tag = prefix + input.
//
// For each entry, SemVer = Tag without the prefix. The selection follows aqua
// SetVersion:
//  1. If the top-level version_constraint is set and matches, use the
//     top-level fields as they are.
//  2. Otherwise, apply the first matching version_overrides entry.
//  3. If no override matches, use a copy of the top-level fields.
//
// In tag form, step 3 needs the input to start with the top-level prefix (or
// the top-level prefix to be empty). If it does not, no entry fits the input
// and selectVersion returns an error that names the input, instead of building
// a URL from a guessed tag. An example is the latest release of a monorepo
// that belongs to another component.
//
// An empty top-level version_constraint means "not set": the top level is not
// selected in step 1, and step 2 runs.
func selectVersion(info *PackageInfo, input string, isTag bool) (*PackageInfo, versionPair, *VersionOverride, error) {
	tagForm := isTag || hasEffectivePrefix(info, input)

	pairFor := func(prefix string) (versionPair, bool) {
		if !tagForm {
			return versionPair{Tag: prefix + input, SemVer: input}, true
		}
		if prefix != "" && !strings.HasPrefix(input, prefix) {
			return versionPair{}, false
		}
		return versionPair{Tag: input, SemVer: strings.TrimPrefix(input, prefix)}, true
	}

	topPair, topFits := pairFor(info.VersionPrefix)

	if len(info.VersionOverrides) == 0 {
		if !topFits {
			return nil, versionPair{}, nil, noEntryError(info, input)
		}
		return info, topPair, nil, nil
	}

	if info.VersionConstraint != "" && topFits && matchVersionConstraint(info.VersionConstraint, topPair.SemVer) {
		return info, topPair, nil, nil
	}

	for i := range info.VersionOverrides {
		override := &info.VersionOverrides[i]
		prefix := info.VersionPrefix
		if override.VersionPrefix != nil {
			prefix = *override.VersionPrefix
		}
		pair, ok := pairFor(prefix)
		if !ok {
			continue
		}
		if !matchVersionConstraint(override.VersionConstraint, pair.SemVer) {
			continue
		}
		// Create a shallow copy and apply the first matching override.
		result := *info
		applyCommonOverrideFields(&result, override.Asset, override.URL, override.Format, override.Files)
		result.VersionPrefix = prefix
		if override.Checksum != nil {
			result.Checksum = override.Checksum
		}
		if override.Replacements != nil {
			result.Replacements = override.Replacements
		}
		if override.Overrides != nil {
			result.Overrides = override.Overrides
		}
		if override.SupportedEnvs != nil {
			result.SupportedEnvs = override.SupportedEnvs
		}
		return &result, pair, override, nil
	}

	if !topFits {
		return nil, versionPair{}, nil, noEntryError(info, input)
	}
	result := *info
	return &result, topPair, nil, nil
}

// hasEffectivePrefix reports whether version starts with one of the
// package's non-empty effective version_prefix values.
func hasEffectivePrefix(info *PackageInfo, version string) bool {
	if info.VersionPrefix != "" && strings.HasPrefix(version, info.VersionPrefix) {
		return true
	}
	for _, override := range info.VersionOverrides {
		if override.VersionPrefix != nil && *override.VersionPrefix != "" &&
			strings.HasPrefix(version, *override.VersionPrefix) {
			return true
		}
	}
	return false
}

// noEntryError reports a tag-form version that fits no registry entry.
func noEntryError(info *PackageInfo, version string) error {
	return fmt.Errorf("release tag %q matches no registry entry: it does not start with version_prefix %q, and no version_overrides entry matches",
		version, info.VersionPrefix)
}

// unavailableReason returns why the selected version_overrides entry says
// the version cannot be installed, or "" if it does not. Like aqua
// (v2.66.1 pkg/installpackage/validate.go), no_asset is checked before
// error_message.
func unavailableReason(override *VersionOverride) string {
	if override == nil {
		return ""
	}
	if override.NoAsset {
		return "the aqua registry entry selected for this version marks it as having no asset (no_asset)"
	}
	// Like aqua, any non-empty error_message blocks the install, even one
	// with only whitespace. Only the shown text is trimmed.
	if override.ErrorMessage != nil && *override.ErrorMessage != "" {
		if msg := strings.TrimSpace(*override.ErrorMessage); msg != "" {
			return "the aqua registry says: " + msg
		}
		return "the aqua registry sets error_message for this version"
	}
	return ""
}
