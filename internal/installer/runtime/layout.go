package runtime

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/terassyi/tomei/internal/resource"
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
//     resolveVersion and env as {{.InstallDir}}. A version that does not name
//     a directory strictly under root is rejected. tomei never creates it:
//     laying it out is the bootstrap command's job.
//   - The symlink source is the first of {primary, root/<version resolved
//     before bootstrap>} in which every binary that needs a link is found
//     (see source). The second step keeps runtimes written before
//     {{.InstallDir}} existed working. When neither holds them but every such
//     binary is already a valid managed link, the links are kept (see link).
type delegationLayout struct {
	root string
	// primary is empty for a layout made by delegationRoot (remove).
	primary string
}

// delegationRoot returns the layout of the delegation runtime name with only
// its root set: enough to tell managed links and to validate paths.
func (i *Installer) delegationRoot(name string) delegationLayout {
	return delegationLayout{root: filepath.Clean(filepath.Join(i.runtimesDir, name))}
}

// newDelegationLayout returns the layout of the delegation runtime name whose
// declared spec version is declaredVersion.
func (i *Installer) newDelegationLayout(name, declaredVersion string) (delegationLayout, error) {
	l := i.delegationRoot(name)
	primary, err := l.dir(declaredVersion)
	if err != nil {
		return delegationLayout{}, err
	}
	l.primary = primary
	return l, nil
}

// dir returns root/<version>. It fails when version does not name a directory
// strictly under root (e.g. "", ".", "..", "../x", "/x").
func (l delegationLayout) dir(version string) (string, error) {
	d := filepath.Join(l.root, version)
	if !filepath.IsLocal(version) || !l.contains(d) {
		return "", fmt.Errorf("version %q names a directory outside %s", version, l.root)
	}
	return d, nil
}

// contains reports whether p is lexically strictly under root.
func (l delegationLayout) contains(p string) bool {
	return strings.HasPrefix(filepath.Clean(p), l.root+string(filepath.Separator))
}

// tree returns the directory directly under root that p is in.
func (l delegationLayout) tree(p string) string {
	rel, err := filepath.Rel(l.root, filepath.Clean(p))
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return filepath.Join(l.root, first)
}

// managed reports whether linkPath is a symlink that points under root.
// The comparison is lexical (no symlink resolution), matching how tomei writes
// its links.
func (l delegationLayout) managed(linkPath string) bool {
	target, ok := symlinkTarget(linkPath)
	return ok && l.contains(target)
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
// a symlink outside root) belongs to the delegated tool and is left alone; a
// dangling one is only warned about. An Lstat error other than not-exist is
// returned.
func (l delegationLayout) linkTargets(binaries []string, binDir string) ([]string, error) {
	var out []string
	for _, binary := range binaries {
		linkPath := filepath.Join(binDir, binary)
		info, err := os.Lstat(linkPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				out = append(out, binary)
				continue
			}
			return nil, fmt.Errorf("failed to inspect %s: %w", linkPath, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if l.managed(linkPath) {
			out = append(out, binary)
			continue
		}
		if _, err := os.Stat(linkPath); err != nil {
			slog.Warn("leaving a dangling symlink in binDir that tomei does not manage",
				"path", linkPath, "error", err)
		}
	}
	return out, nil
}

// source selects the directory to link binaries from: primary, then the
// directory of fallbackVersion, whichever holds every binary (findBinary). It
// returns that directory and each binary's path in it. It warns when both
// qualify and differ, and fails with "binary not found" when neither does. A
// fallbackVersion that does not name a directory under root is not a
// candidate.
func (l delegationLayout) source(binaries []string, fallbackVersion string) (string, map[string]string, error) {
	candidates := []string{l.primary}
	if fallback, err := l.dir(fallbackVersion); err == nil && fallback != l.primary {
		candidates = append(candidates, fallback)
	}
	var found []string
	var foundPaths map[string]string
	var firstMissing string
	for _, dir := range candidates {
		paths := make(map[string]string, len(binaries))
		missing := ""
		for _, binary := range binaries {
			p := findBinary(dir, binary)
			if p == "" {
				missing = binary
				break
			}
			paths[binary] = p
		}
		if missing != "" {
			if firstMissing == "" {
				firstMissing = missing
			}
			continue
		}
		if foundPaths == nil {
			foundPaths = paths
		}
		found = append(found, dir)
	}
	if len(found) == 0 {
		return "", nil, fmt.Errorf("binary %q not found in %s", firstMissing, strings.Join(candidates, " or "))
	}
	if len(found) > 1 {
		slog.Warn("delegation runtime binaries found in both the declared-version and the resolved-version directory, linking the declared-version one",
			"use", found[0], "ignored", found[1])
	}
	return found[0], foundPaths, nil
}

// keptTree reports whether every binary is a valid (resolving) managed link
// in binDir, and returns the tree under root the first one points into.
func (l delegationLayout) keptTree(binaries []string, binDir string) (string, bool) {
	tree := ""
	for _, binary := range binaries {
		linkPath := filepath.Join(binDir, binary)
		target, ok := symlinkTarget(linkPath)
		if !ok || !l.contains(target) {
			return "", false
		}
		if _, err := os.Stat(linkPath); err != nil {
			return "", false
		}
		if tree == "" {
			tree = l.tree(target)
		}
	}
	return tree, tree != ""
}

// link makes binDir/<binary> a managed link for every binary that needs one
// (linkTargets) from the selected source, relinking only links whose target
// differs. It returns the directory the links point into, or "" when no binary
// needs a link (e.g. rustup, uv and pnpm install real files into binDir).
//
// When no candidate holds the binaries but every one of them is already a
// valid managed link (e.g. bootstrap updated the old tree in place, or the
// tool linked binDir into a libexec/ of its tree itself), the links are kept
// with a warning and the tree they point into is returned. A missing or
// dangling link without a source is an error.
func (l delegationLayout) link(binaries []string, binDir, fallbackVersion string) (string, error) {
	targets, err := l.linkTargets(binaries, binDir)
	if err != nil {
		return "", err
	}
	if len(targets) == 0 {
		return "", nil
	}
	src, paths, err := l.source(targets, fallbackVersion)
	if err != nil {
		if tree, ok := l.keptTree(targets, binDir); ok {
			slog.Warn("keeping the existing tomei-managed links: no candidate directory holds the binaries",
				"binDir", binDir, "tree", tree, "reason", err)
			return tree, nil
		}
		return "", err
	}
	if err := l.applyLinks(binDir, targets, paths); err != nil {
		return "", err
	}
	return src, nil
}

// applyLinks makes binDir/<binary> link to paths[binary] for every target.
func (l delegationLayout) applyLinks(binDir string, targets []string, paths map[string]string) error {
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return fmt.Errorf("failed to create bin directory: %w", err)
	}
	for _, binary := range targets {
		linkPath := filepath.Join(binDir, binary)
		if current, ok := symlinkTarget(linkPath); ok && current == paths[binary] {
			continue
		}
		if err := replaceSymlink(paths[binary], linkPath); err != nil {
			return err
		}
	}
	return nil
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

// declaredVersion returns the declared spec version recorded in st: its
// specVersion, or its version for a state written before specVersion existed.
func declaredVersion(st *resource.RuntimeState) string {
	if st.SpecVersion != "" {
		return st.SpecVersion
	}
	return st.Version
}

// installDirForRemove returns the {{.InstallDir}} given to the remove command:
// st.InstallPath when it is under root, else root/<declared version>. It fails
// when neither names a directory under root.
func (l delegationLayout) installDirForRemove(st *resource.RuntimeState) (string, error) {
	if st.InstallPath != "" && l.contains(st.InstallPath) {
		return filepath.Clean(st.InstallPath), nil
	}
	return l.dir(declaredVersion(st))
}
