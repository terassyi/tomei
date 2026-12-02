package runtime

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// delegationLayout is the single place that decides where a delegation
// runtime's files live under runtimesDir (#319). The symlink source, state
// installPath and the {{.InstallDir}} given to the runtime's commands all come
// from it.
//
// Contract:
//   - root is runtimesDir/<name>. A symlink in binDir that points under root
//     is tomei-managed (see managed).
//   - primary is root/<declared spec version>, given to bootstrap, check,
//     resolveVersion and env as {{.InstallDir}}. tomei never creates it:
//     laying it out is the bootstrap command's job.
//   - The symlink source is the first of {primary, root/<version resolved
//     before bootstrap>} in which every binary that needs a link is found
//     (see source). The second step keeps runtimes written before
//     {{.InstallDir}} existed working.
type delegationLayout struct {
	root    string
	primary string
}

// newDelegationLayout returns the layout of the delegation runtime name whose
// declared spec version is declaredVersion.
func (i *Installer) newDelegationLayout(name, declaredVersion string) delegationLayout {
	root := filepath.Clean(filepath.Join(i.runtimesDir, name))
	return delegationLayout{root: root, primary: filepath.Join(root, declaredVersion)}
}

// dir returns root/<version>.
func (l delegationLayout) dir(version string) string {
	return filepath.Join(l.root, version)
}

// managed reports whether linkPath is a symlink that points under root.
// The comparison is lexical (no symlink resolution), matching how tomei writes
// its links.
func (l delegationLayout) managed(linkPath string) bool {
	target, ok := symlinkTarget(linkPath)
	return ok && strings.HasPrefix(target, l.root+string(filepath.Separator))
}

// symlinkTarget returns the cleaned absolute target of the symlink linkPath,
// resolving a relative target against the link's directory. ok is false when
// linkPath is not a symlink.
func symlinkTarget(linkPath string) (string, bool) {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(linkPath), target)
	}
	return filepath.Clean(target), true
}

// linkTargets returns the binaries in binDir that tomei must link: those that
// are missing and those that are managed links. Anything else (a regular file,
// a symlink outside root) belongs to the delegated tool and is left alone.
func (l delegationLayout) linkTargets(binaries []string, binDir string) []string {
	var out []string
	for _, binary := range binaries {
		linkPath := filepath.Join(binDir, binary)
		if _, err := os.Lstat(linkPath); err != nil {
			if os.IsNotExist(err) {
				out = append(out, binary)
			}
			continue
		}
		if l.managed(linkPath) {
			out = append(out, binary)
		}
	}
	return out
}

// source selects the directory to link binaries from: primary, then
// fallbackDir, whichever holds every binary (findBinary). It warns when both
// qualify and differ, and fails with "binary not found" when neither does.
func (l delegationLayout) source(binaries []string, fallbackDir string) (string, error) {
	candidates := []string{l.primary}
	if fallbackDir != l.primary {
		candidates = append(candidates, fallbackDir)
	}
	var found []string
	var firstMissing string
	for _, dir := range candidates {
		missing := ""
		for _, binary := range binaries {
			if findBinary(dir, binary) == "" {
				missing = binary
				break
			}
		}
		if missing == "" {
			found = append(found, dir)
		} else if firstMissing == "" {
			firstMissing = missing
		}
	}
	if len(found) == 0 {
		return "", fmt.Errorf("binary %q not found in %s", firstMissing, strings.Join(candidates, " or "))
	}
	if len(found) > 1 {
		slog.Warn("delegation runtime binaries found in both the declared-version and the resolved-version directory, linking the declared-version one",
			"use", found[0], "ignored", found[1])
	}
	return found[0], nil
}

// link makes binDir/<binary> a managed link for every binary that needs one
// (linkTargets) from the selected source, relinking only links whose target
// differs. It returns the source directory, or "" when no binary needs a link
// (e.g. rustup, uv and pnpm install real files into binDir).
func (l delegationLayout) link(binaries []string, binDir, fallbackDir string) (string, error) {
	targets := l.linkTargets(binaries, binDir)
	if len(targets) == 0 {
		return "", nil
	}
	src, err := l.source(targets, fallbackDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create bin directory: %w", err)
	}
	for _, binary := range targets {
		linkPath := filepath.Join(binDir, binary)
		if current, ok := symlinkTarget(linkPath); ok && current == filepath.Clean(findBinary(src, binary)) {
			continue
		}
		if err := linkBinary(src, binary, binDir); err != nil {
			return "", err
		}
	}
	return src, nil
}

// removeManagedLinks removes the managed links among binaries in binDir.
func (l delegationLayout) removeManagedLinks(binaries []string, binDir string) {
	if binDir == "" {
		return
	}
	for _, binary := range binaries {
		linkPath := filepath.Join(binDir, binary)
		if !l.managed(linkPath) {
			continue
		}
		if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
			slog.Debug("failed to remove symlink", "path", linkPath, "error", err)
		}
	}
}
