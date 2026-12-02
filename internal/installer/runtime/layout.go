package runtime

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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
//     a directory under root is rejected. tomei never creates it: laying it
//     out is the bootstrap command's job.
//   - The symlink source is the first of {primary, root/<version resolved
//     before bootstrap>} in which every binary that needs a link is found
//     (see source). The second step keeps runtimes written before
//     {{.InstallDir}} existed working. When neither holds them but every such
//     binary is already a valid managed link, the links are kept (see link).
//
// Paths are compared on real paths: the existing components of root, of a
// link's parent directory and of a candidate directory are resolved with
// filepath.EvalSymlinks; a suffix that does not exist yet (a version
// directory bootstrap has not laid out, a dangling link's target) is kept as
// written. A link itself is never followed when deciding who owns it.
type delegationLayout struct {
	root     string // runtimesDir/<name> as configured
	realRoot string // root with its existing components resolved
	// primary is empty for a layout made by delegationRoot (remove).
	primary string
}

// delegationRoot returns the layout of the delegation runtime name with only
// its root set: enough to tell managed links and to validate paths.
func (i *Installer) delegationRoot(name string) (delegationLayout, error) {
	root := filepath.Clean(filepath.Join(i.runtimesDir, name))
	realRoot, err := realPath(root)
	if err != nil {
		return delegationLayout{}, fmt.Errorf("failed to resolve %s: %w", root, err)
	}
	return delegationLayout{root: root, realRoot: realRoot}, nil
}

// newDelegationLayout returns the layout of the delegation runtime name whose
// declared spec version is declaredVersion.
func (i *Installer) newDelegationLayout(name, declaredVersion string) (delegationLayout, error) {
	l, err := i.delegationRoot(name)
	if err != nil {
		return delegationLayout{}, err
	}
	primary, err := l.dir(declaredVersion)
	if err != nil {
		return delegationLayout{}, err
	}
	l.primary = primary
	return l, nil
}

// dir returns root/<version>. It fails when version does not name a directory
// under root (e.g. "", ".", "../x", "/x"), when an existing component of it is
// a symlink leading out of root, and when version has a ".." element at all:
// commands get {{.Version}} as written, and ".." after a symlink can lead
// elsewhere than the cleaned path checked here. The directory itself need not
// exist.
func (l delegationLayout) dir(version string) (string, error) {
	if hasDotDot(version) {
		return "", fmt.Errorf("version %q may name a directory outside %s: it must not contain a \"..\" path element", version, l.root)
	}
	d := filepath.Join(l.root, version)
	if !filepath.IsLocal(version) || !l.containsDir(d) {
		return "", fmt.Errorf("version %q names a directory outside %s", version, l.root)
	}
	return d, nil
}

// containsDir reports whether the directory p, existing components resolved,
// is strictly under root.
func (l delegationLayout) containsDir(p string) bool {
	rp, err := realPath(p)
	return err == nil && isUnder(rp, l.realRoot)
}

// managed reports whether linkPath is a symlink whose target (the target
// entry, not followed) is under root.
func (l delegationLayout) managed(linkPath string) bool {
	target, ok := linkEntry(linkPath)
	return ok && isUnder(target, l.realRoot)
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

// candidates returns the source directories in order: primary, then the
// directory of fallbackVersion when it is valid and differs.
func (l delegationLayout) candidates(fallbackVersion string) []string {
	out := []string{l.primary}
	if fallback, err := l.dir(fallbackVersion); err == nil && fallback != l.primary {
		out = append(out, fallback)
	}
	return out
}

// source selects the directory to link binaries from: the first candidate
// that holds every binary (findBinary) without any of them resolving through
// the binDir entry it would replace (a cycle). It returns that directory and
// each binary's path in it. A path that is the binDir entry itself (binDir
// reached through a symlink into the tree) counts as found; applyLinks leaves
// it alone. It warns when two candidates qualify.
func (l delegationLayout) source(binaries []string, binDir string, candidates []string) (string, map[string]string, error) {
	var found []string
	var foundPaths map[string]string
	var firstErr error
	for _, dir := range candidates {
		paths := make(map[string]string, len(binaries))
		var candErr error
		for _, binary := range binaries {
			p := findBinary(dir, binary)
			if p == "" {
				candErr = fmt.Errorf("binary %q not found in %s", binary, dir)
				break
			}
			linkPath := filepath.Join(binDir, binary)
			if !sameEntry(p, linkPath) && reachesEntry(p, linkPath) {
				candErr = fmt.Errorf("binary %q in %s resolves through %s", binary, dir, linkPath)
				break
			}
			paths[binary] = p
		}
		if candErr != nil {
			if firstErr == nil {
				firstErr = candErr
			}
			continue
		}
		if foundPaths == nil {
			foundPaths = paths
		}
		found = append(found, dir)
	}
	if len(found) == 0 {
		return "", nil, fmt.Errorf("no usable source in %s: %w", strings.Join(candidates, " or "), firstErr)
	}
	if len(found) > 1 {
		slog.Warn("delegation runtime binaries found in both the declared-version and the resolved-version directory, linking the declared-version one",
			"use", found[0], "ignored", found[1])
	}
	return found[0], foundPaths, nil
}

// keptDir reports whether every binary is a valid (resolving) managed link in
// binDir. dir is the candidate directory they all point under, or "" when
// that is not known (e.g. they point into another version's tree).
func (l delegationLayout) keptDir(binaries []string, binDir string, candidates []string) (dir string, kept bool) {
	targets := make([]string, 0, len(binaries))
	for _, binary := range binaries {
		linkPath := filepath.Join(binDir, binary)
		target, ok := linkEntry(linkPath)
		if !ok || !isUnder(target, l.realRoot) {
			return "", false
		}
		if _, err := os.Stat(linkPath); err != nil {
			return "", false
		}
		targets = append(targets, target)
	}
	for _, c := range candidates {
		rc, err := realPath(c)
		if err != nil {
			continue
		}
		all := true
		for _, target := range targets {
			if !isUnder(target, rc) {
				all = false
				break
			}
		}
		if all {
			return c, true
		}
	}
	return "", true
}

// link makes binDir/<binary> a managed link for every binary that needs one
// (linkTargets) from the selected source, relinking only links whose target
// differs. It returns the directory the links point into, or "" when no binary
// needs a link (e.g. rustup, uv and pnpm install real files into binDir).
//
// When no candidate holds the binaries but every one of them is already a
// valid managed link (e.g. bootstrap updated the old tree in place, or the
// tool linked binDir into a libexec/ of its tree itself), the links are kept
// with a warning, and the candidate directory they point under is returned
// ("" when none: the full version directory is not known). A missing or
// dangling link without a source is an error.
//
// Callers serialize link and removeManagedLinks on a shared binDir
// (Installer.linkMu).
func (l delegationLayout) link(binaries []string, binDir, fallbackVersion string) (string, error) {
	targets, err := l.linkTargets(binaries, binDir)
	if err != nil {
		return "", err
	}
	if len(targets) == 0 {
		return "", nil
	}
	candidates := l.candidates(fallbackVersion)
	src, paths, err := l.source(targets, binDir, candidates)
	if err != nil {
		if dir, ok := l.keptDir(targets, binDir, candidates); ok {
			slog.Warn("keeping the existing tomei-managed links: no candidate directory holds the binaries",
				"binDir", binDir, "installPath", dir, "reason", err)
			return dir, nil
		}
		return "", err
	}
	if err := l.applyLinks(binDir, targets, paths); err != nil {
		return "", err
	}
	return src, nil
}

// applyLinks makes binDir/<binary> link to paths[binary] for every target,
// re-checking ownership at the time of writing: a missing entry is created
// without overwriting one that appeared meanwhile, and an entry that is no
// longer a managed link is left to its new owner.
func (l delegationLayout) applyLinks(binDir string, targets []string, paths map[string]string) error {
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return fmt.Errorf("failed to create bin directory: %w", err)
	}
	for _, binary := range targets {
		linkPath := filepath.Join(binDir, binary)
		want := paths[binary]
		if sameEntry(want, linkPath) {
			continue
		}
		_, err := os.Lstat(linkPath)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			err := os.Symlink(want, linkPath)
			if err == nil {
				slog.Debug("created symlink", "link", linkPath, "target", want)
				continue
			}
			if !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("failed to create symlink %s: %w", linkPath, err)
			}
			// Created by someone else since the plan: judge it again below.
		case err != nil:
			return fmt.Errorf("failed to inspect %s: %w", linkPath, err)
		}
		if !l.managed(linkPath) {
			slog.Warn("leaving a binDir entry that is no longer tomei-managed", "path", linkPath)
			continue
		}
		if current, ok := linkEntry(linkPath); ok {
			if w, err := entryPath(want); err == nil && current == w {
				continue
			}
		}
		if err := replaceSymlink(want, linkPath); err != nil {
			return err
		}
	}
	return nil
}

// removeManagedLinks removes the managed links among binaries in binDir.
// Callers serialize it with link (Installer.linkMu).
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

// installDirForRemove validates the declared version recorded in st and
// returns the {{.InstallDir}} given to the remove command: st.InstallPath
// when it is under root, else root/<declared version>. It fails when the
// declared version does not name a directory under root.
func (l delegationLayout) installDirForRemove(st *resource.RuntimeState) (string, error) {
	primary, err := l.dir(declaredVersion(st))
	if err != nil {
		return "", err
	}
	if st.InstallPath != "" && l.containsDir(st.InstallPath) {
		return filepath.Clean(st.InstallPath), nil
	}
	return primary, nil
}

// hasDotDot reports whether p, split at "/" and the OS separator before any
// cleaning, has a ".." element.
func hasDotDot(p string) bool {
	return slices.Contains(strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == filepath.Separator
	}), "..")
}

// isUnder reports whether the cleaned path p is strictly under dir.
func isUnder(p, dir string) bool {
	return strings.HasPrefix(p, dir+string(filepath.Separator))
}

// realPath returns the absolute p with the symlinks of its existing
// components resolved (the last one included). A suffix that does not exist
// is appended as written; ".." in it applies to the resolved parent.
func realPath(p string) (string, error) {
	if !filepath.IsAbs(p) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		p = abs
	}
	r, err := filepath.EvalSymlinks(p)
	if err == nil {
		return r, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	parent, base := splitLast(p)
	if parent == p {
		return filepath.Clean(p), nil
	}
	rp, err := realPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(rp, base), nil
}

// entryPath names the directory entry p: its parent resolved with realPath,
// joined with its last element, which is not followed.
func entryPath(p string) (string, error) {
	parent, base := splitLast(p)
	if parent == p {
		return realPath(p)
	}
	rp, err := realPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(rp, base), nil
}

// splitLast splits p at its last separator without cleaning it, so that ".."
// keeps its meaning for the resolved parent. For the root it returns p.
func splitLast(p string) (parent, base string) {
	sep := string(filepath.Separator)
	trimmed := strings.TrimRight(p, sep)
	if trimmed == "" {
		return p, ""
	}
	i := strings.LastIndex(trimmed, sep)
	if i < 0 {
		return ".", trimmed
	}
	if i == 0 {
		return sep, trimmed[1:]
	}
	return trimmed[:i], trimmed[i+1:]
}

// linkEntry returns the entry the symlink linkPath points to (see
// entryPath), resolving a relative target from the real directory that holds
// the link. ok is false when linkPath is not a symlink or cannot be resolved.
func linkEntry(linkPath string) (string, bool) {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		dir, err := realPath(filepath.Dir(linkPath))
		if err != nil {
			return "", false
		}
		target = dir + string(filepath.Separator) + target
	}
	e, err := entryPath(target)
	if err != nil {
		return "", false
	}
	return e, true
}

// sameEntry reports whether a and b name the same directory entry.
func sameEntry(a, b string) bool {
	ea, err := entryPath(a)
	if err != nil {
		return false
	}
	eb, err := entryPath(b)
	return err == nil && ea == eb
}

// maxLinkHops bounds the symlink chain reachesEntry follows, like the
// kernel's ELOOP limit.
const maxLinkHops = 40

// reachesEntry reports whether following the symlink chain from src passes
// through the entry dest (or does not end within maxLinkHops).
func reachesEntry(src, dest string) bool {
	d, err := entryPath(dest)
	if err != nil {
		return false
	}
	cur, err := entryPath(src)
	if err != nil {
		return false
	}
	for range maxLinkHops {
		if cur == d {
			return true
		}
		next, ok := linkEntry(cur)
		if !ok {
			return false
		}
		cur = next
	}
	return true
}
