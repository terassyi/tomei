package runtime

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/terassyi/tomei/internal/resource"
)

// delegationLayout is the single place that decides where a delegation
// runtime's files live under runtimesDir (#319). The symlink source, state
// installPath and the {{.InstallDir}} given to the runtime's commands all come
// from it.
//
// Contract:
//   - root is runtimesDir/<name>. A symlink in binDir that points under root
//     is tomei-managed (see managed): its target as written has no ".."
//     element and is lexically under root, or its entry resolved leniently is
//     under ownRoot. A managed link is the exact string tomei writes: one
//     spelled otherwise (relative, through an alias directory) is relinked.
//   - primary is root/<declared spec version>, given to bootstrap, check,
//     resolveVersion and env as {{.InstallDir}}. A version that does not name
//     a directory under root is rejected. tomei never creates it: laying it
//     out is the bootstrap command's job.
//   - The symlink source is the first of {primary, root/<version resolved
//     before bootstrap>} in which every binary that needs a link is found
//     (see source). The second step keeps runtimes written before
//     {{.InstallDir}} existed working. When the binaries are absent from both
//     but every such binary is already a valid managed link, the links are
//     kept (see link).
//
// Invariants:
//   - I-1 checked directory. Every directory the layout hands out (the
//     {{.InstallDir}} of commands, a link source, state installPath, the
//     remove target) passes checkDir, which is run again where the directory
//     is used: before the commands (dir), after bootstrap before check gets
//     it, and after check before anything is linked or recorded (reresolve:
//     realRoot and ownRoot are resolved again, since bootstrap or check may
//     create or move runtimesDir/<name>, while root and primary keep the
//     strings handed out; a primary that no longer passes is an install error
//     even when the fallback would), and on remove (installDirForRemove: a
//     saved installPath that fails is warned about and the primary is used; a
//     primary that fails is an error with a recovery hint by reason,
//     withHint).
//     checkDir accepts an absolute path with no ".." element as written that,
//     resolved strictly (resolveDir), is strictly under realRoot and, when it
//     exists, is a directory. Without "..", lexical cleaning cannot change
//     the entry a path names, so the value checked and the value used agree.
//     root is absolute and has no ".." either (delegationRoot).
//     A directory handed out as a link source or as the installPath tools
//     get on PATH (ToolInstallPath) is a checked pair (checkCandidate): it
//     passes checkDir and its bin/, when it exists, resolves under realRoot
//     too (checkBin). The commands' {{.InstallDir}} and the remove target are
//     not handed out with bin/, so a runtime that links nothing is never
//     blocked by its bin/.
//   - I-2 usable binary location. A binary's source is the first usable
//     location among binaryLocations (dir/bin/<b>, dir/<b>) of a checked
//     pair: it exists and is not a directory, following it does not pass
//     through binDir/<b> unless it is that entry, and its entry (parent
//     resolved strictly) is under realRoot, so tomei only writes links it
//     recognizes as managed (a binary name with a separator can still leave
//     dir/bin).
//   - I-3 atomic relink. A managed link is replaced by renaming a temporary
//     link binDir/.<b>.tomei-<random> over it; on failure the old link stays.
//     This is atomic per link, not across binaries: a failure partway leaves
//     the earlier binaries relinked, and the next apply converges.
//   - I-4 a rejection is never silently turned into something else. A
//     candidate whose bin/ leads outside realRoot (this includes a cycle
//     through bin -> a binDir outside root) or cannot be inspected is
//     rejected as a whole: dir/<b> is not used instead. A binary is rejected
//     when none of its locations is usable and one of them is outside
//     realRoot or fails Stat other than not-exist. A rejection in the primary
//     is an error even with a usable fallback. A fallback dropped by dir or
//     checkBin is reported when no candidate is usable. A location that
//     cycles through binDir/<b> itself (the tree defers to binDir) is no
//     source and counts as absent, like a missing one; existing valid managed
//     links are kept only when the binaries are absent from every candidate
//     and nothing was rejected.
//
// Two resolvers, two roots:
//   - resolveDir (strict) decides containment of the directories tomei hands
//     out or reads binaries from, against realRoot: every existing component
//     is resolved, and a dangling symlink component is followed through its
//     target, so only a genuinely absent suffix (a version directory
//     bootstrap has not laid out) is kept as written.
//   - realPath/entryPath (lenient) identify a link entry for ownership
//     (managed, linkTargets, keptDir), against ownRoot = realPath(root): the
//     link itself and a target that does not exist yet are not followed, so a
//     dangling managed link (even under a dangling root) is still recognized
//     and can be relinked or removed.
type delegationLayout struct {
	root     string // runtimesDir/<name>: absolute, no ".." element
	realRoot string // root resolved with resolveDir, for containment
	ownRoot  string // root resolved with realPath, for ownership
	// primary is empty for a layout made by delegationRoot (remove).
	primary string
}

// delegationRoot returns the layout of the delegation runtime name with only
// its root set: enough to tell managed links and to validate paths. root keeps
// the configured spelling made absolute, unless runtimesDir has a ".." element:
// then it is the real path of runtimesDir joined with name, since ".." after a
// symlink is not what cleaning makes of it. name itself is not followed, so a
// bootstrap that makes runtimesDir/<name> a symlink does not change the root
// spelling on the next apply.
func (i *Installer) delegationRoot(name string) (delegationLayout, error) {
	sep := string(filepath.Separator)
	runtimesDir := i.runtimesDir
	if !filepath.IsAbs(runtimesDir) {
		wd, err := os.Getwd()
		if err != nil {
			return delegationLayout{}, fmt.Errorf("failed to resolve %s: %w", runtimesDir, err)
		}
		runtimesDir = wd + sep + runtimesDir
	}
	root := filepath.Clean(runtimesDir + sep + name)
	if resource.HasDotDot(runtimesDir) {
		rd, err := resolveDir(runtimesDir)
		if err != nil {
			return delegationLayout{}, fmt.Errorf("failed to resolve %s: %w", runtimesDir, err)
		}
		root = rd + sep + name
	}
	realRoot, err := resolveDir(root)
	if err != nil {
		return delegationLayout{}, fmt.Errorf("failed to resolve %s: %w", root, err)
	}
	ownRoot, err := realPath(root)
	if err != nil {
		return delegationLayout{}, fmt.Errorf("failed to resolve %s: %w", root, err)
	}
	return delegationLayout{root: root, realRoot: realRoot, ownRoot: ownRoot}, nil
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
		if resource.ValidateDelegationVersion(declaredVersion) == nil {
			err = l.withHint(filepath.Join(l.root, declaredVersion), err)
		}
		return delegationLayout{}, err
	}
	l.primary = primary
	return l, nil
}

// reresolve returns l with realRoot and ownRoot resolved again from root and
// primary checked against them (I-1), for use after bootstrap and after
// check, which may have created or replaced runtimesDir/<name>. root and
// primary keep the strings used before: those are what the commands and env
// received, so the value checked and recorded stays the value handed out. A
// primary that fails carries a recovery hint by reason (withHint).
func (l delegationLayout) reresolve() (delegationLayout, error) {
	realRoot, err := resolveDir(l.root)
	if err != nil {
		return delegationLayout{}, fmt.Errorf("failed to resolve %s: %w", l.root, err)
	}
	ownRoot, err := realPath(l.root)
	if err != nil {
		return delegationLayout{}, fmt.Errorf("failed to resolve %s: %w", l.root, err)
	}
	l.realRoot, l.ownRoot = realRoot, ownRoot
	if _, err := l.checkDir(l.primary); err != nil {
		return delegationLayout{}, l.withHint(l.primary, err)
	}
	return l, nil
}

// dir returns root/<version>. It fails when version does not name a directory
// under root (e.g. "", ".", "../x", "/x"), when an existing component of it is
// a symlink leading out of root (checkDir), and when version has a ".."
// element at all: commands get {{.Version}} as written, and ".." after a
// symlink can lead elsewhere than the cleaned path checked here. The directory
// itself need not exist.
func (l delegationLayout) dir(version string) (string, error) {
	if err := resource.ValidateDelegationVersion(version); err != nil {
		return "", fmt.Errorf("%w (in %s)", err, l.root)
	}
	d, err := l.checkDir(filepath.Join(l.root, version))
	if err != nil {
		return "", fmt.Errorf("version %q: %w", version, err)
	}
	return d, nil
}

// checkDir returns p, as written, when it is a directory the layout may hand
// out (I-1): absolute, without a ".." element, strictly under root as written
// (cleaned), and strictly under realRoot once resolved with resolveDir. p
// itself need not exist, but when it does it must be a directory (symlinks
// followed).
func (l delegationLayout) checkDir(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%s is not an absolute path", p)
	}
	if resource.HasDotDot(p) {
		return "", fmt.Errorf("%s must not contain a \"..\" path element", p)
	}
	if !isUnder(filepath.Clean(p), l.root) {
		return "", fmt.Errorf("%s is not spelled under %s", p, l.root)
	}
	rp, err := resolveDir(p)
	if err != nil {
		return "", fmt.Errorf("failed to resolve %s: %w", p, err)
	}
	if !isUnder(rp, l.realRoot) {
		return "", l.outsideErr(p, rp)
	}
	info, err := os.Stat(rp)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", fmt.Errorf("cannot inspect %s: %w", p, err)
	case !info.IsDir():
		return "", fmt.Errorf("%s is %w", p, errNotDir)
	}
	return p, nil
}

// errNotDir marks an existing path that checkDir rejects for not being a
// directory.
var errNotDir = errors.New("not a directory")

// checkCandidate reports why d may not be handed out as a source of binaries
// or as the installPath tools get (I-1): d fails checkDir or checkBin.
func (l delegationLayout) checkCandidate(d string) error {
	if _, err := l.checkDir(d); err != nil {
		return err
	}
	return l.checkBin(d)
}

// checkBin reports why d/bin, of whatever type, rejects the checked directory
// d as a candidate: it exists (Lstat) and does not resolve (resolveDir) under
// realRoot, or it cannot be inspected or resolved. A regular file named bin
// resolves under root and passes (it is no bin directory: locations under it
// are absent).
func (l delegationLayout) checkBin(d string) error {
	bin := filepath.Join(d, "bin")
	if _, err := os.Lstat(bin); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("cannot inspect %s: %w", bin, err)
	}
	rp, err := resolveDir(bin)
	if err != nil {
		return fmt.Errorf("failed to resolve %s: %w", bin, err)
	}
	if !isUnder(rp, l.realRoot) {
		return l.outsideErr(bin, rp)
	}
	return nil
}

// withHint returns err, why the path p under root (root/<version>, or its
// bin/) is not usable, with a recovery hint picked by the reason of err: for
// an outside-root rejection, the entry of p that leads outside root
// (escapingEntry) is named so that the link itself, not what it points to, is
// removed or repaired; a path that is not a directory or cannot be resolved is
// only to be inspected (and repaired), never recommended for removal.
func (l delegationLayout) withHint(p string, err error) error {
	if errors.Is(err, errOutside) {
		if e := l.escapingEntry(p); e != "" {
			return fmt.Errorf("%w; inspect %s, a symlink leading outside %s, and remove or "+
				"repair the link itself (not what it points to) manually, then retry", err, e, l.root)
		}
	}
	if errors.Is(err, errNotDir) {
		return fmt.Errorf("%w; inspect %s, it is not a directory", err, p)
	}
	return fmt.Errorf("%w; inspect and repair %s", err, p)
}

// escapingEntry returns the first of root/c1, root/c1/c2, ..., p (the
// components of the path p under root) that resolves (resolveDir) outside
// realRoot, or "" when none does or one cannot be resolved. Its parent
// resolves under root, so it is a symlink entry in the tree.
func (l delegationLayout) escapingEntry(p string) string {
	if !isUnder(p, l.root) {
		return ""
	}
	e := l.root
	for _, elem := range pathElems(strings.TrimPrefix(p, l.root)) {
		e = filepath.Join(e, elem)
		rp, err := resolveDir(e)
		if err != nil {
			return ""
		}
		if !isUnder(rp, l.realRoot) {
			return e
		}
	}
	return ""
}

// errOutside marks a path rejected for resolving outside root.
var errOutside = errors.New("outside")

// outsideErr is the error for the path p that resolves to rp outside root. It
// wraps errOutside.
func (l delegationLayout) outsideErr(p, rp string) error {
	if l.realRoot != l.root {
		return fmt.Errorf("%s resolves to %s, %w %s (resolved to %s)", p, rp, errOutside, l.root, l.realRoot)
	}
	return fmt.Errorf("%s resolves to %s, %w %s", p, rp, errOutside, l.root)
}

// managed reports whether linkPath is a symlink whose target (the target
// entry, not followed) is under root: either the target as written has no
// ".." element and, cleaned lexically, is under root (the absolute targets
// tomei writes, even when a component of the target later resolves outside
// root; without "..", cleaning cannot change the entry, see I-1), or its
// lenient entry (linkEntry) is under ownRoot. A relative target is made
// absolute against the real directory holding the link, as the kernel does,
// not against linkPath as spelled (binDir may be a symlink). Relinking and
// removing touch only linkPath itself.
func (l delegationLayout) managed(linkPath string) bool {
	written, err := os.Readlink(linkPath)
	if err != nil {
		return false
	}
	if !resource.HasDotDot(written) {
		if !filepath.IsAbs(written) {
			dir, err := realPath(filepath.Dir(linkPath))
			if err != nil {
				return false
			}
			written = filepath.Join(dir, written)
		}
		if isUnder(filepath.Clean(written), l.root) {
			return true
		}
	}
	target, ok := linkEntry(linkPath)
	return ok && isUnder(target, l.ownRoot)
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
			slog.Warn("leaving a dangling symlink in binDir that tomei does not manage; "+
				"remove it and apply again to let tomei link the binary",
				"path", linkPath, "error", err)
		}
	}
	return out, nil
}

// candidates returns the source directories in order: primary, then the
// directory of fallbackVersion when it differs. Each one is a checked pair
// (checkCandidate): the directory and its bin/. A primary that fails is an
// error (err) with a recovery hint by reason (withHint); dropped is why the
// fallback was not a candidate (dir or checkBin failed), or nil.
func (l delegationLayout) candidates(fallbackVersion string) (out []string, dropped, err error) {
	if _, err := l.checkDir(l.primary); err != nil {
		return nil, nil, fmt.Errorf("unusable %s: %w", l.primary, l.withHint(l.primary, err))
	}
	if err := l.checkBin(l.primary); err != nil {
		bin := filepath.Join(l.primary, "bin")
		return nil, nil, fmt.Errorf("unusable %s: %w", l.primary, l.withHint(bin, err))
	}
	out = []string{l.primary}
	fallback, err := l.dir(fallbackVersion)
	if err == nil && fallback != l.primary {
		err = l.checkBin(fallback)
	}
	switch {
	case err != nil:
		dropped = fmt.Errorf("fallback not used: %w", err)
	case fallback != l.primary:
		out = append(out, fallback)
	}
	return out, dropped, nil
}

// source selects the directory to link binaries from: the first candidate in
// which every binary has a usable location (I-2, usableLocation). It returns
// that directory and each binary's location in it. A location that is the
// binDir entry itself (binDir reached through a symlink into the tree) is
// usable; applyLinks leaves it alone. It warns when two candidates that are
// different directories (compared by real path) qualify.
//
// A binary rejected in the primary (candidates[0]) is an error even when the
// fallback would qualify, as for a primary that fails checkDir after
// bootstrap; a rejection in the fallback while the primary qualifies is not.
// When no candidate qualifies, the error lists why each was not usable, and
// dropped (see candidates) too. absent is true only when nothing was rejected
// (I-4): no candidate was dropped, and in every candidate some binary is at
// none of its locations while none is rejected. Only then may link keep the
// existing links.
func (l delegationLayout) source(
	binaries []string, binDir string, candidates []string, dropped error,
) (src string, paths map[string]string, absent bool, err error) {
	var found []string
	var reasons []string
	rejected := dropped != nil
	for i, dir := range candidates {
		candPaths := make(map[string]string, len(binaries))
		var candReasons []string
		candRejected := false
		for _, binary := range binaries {
			p, err := l.usableLocation(dir, binary, filepath.Join(binDir, binary))
			switch {
			case err == nil:
				candPaths[binary] = p
			case errors.Is(err, errAbsent):
				candReasons = append(candReasons, err.Error())
			default:
				candRejected = true
				candReasons = append(candReasons, err.Error())
			}
		}
		if candRejected && i == 0 {
			return "", nil, false, fmt.Errorf("unusable %s: %s", dir, strings.Join(candReasons, ", "))
		}
		rejected = rejected || candRejected
		if len(candReasons) > 0 {
			reasons = append(reasons, dir+": "+strings.Join(candReasons, ", "))
			continue
		}
		if paths == nil {
			paths = candPaths
		}
		found = append(found, dir)
	}
	if len(found) == 0 {
		if dropped != nil {
			reasons = append(reasons, dropped.Error())
		}
		return "", nil, !rejected, fmt.Errorf("no usable source: %s", strings.Join(reasons, "; "))
	}
	if len(found) > 1 && !sameDir(found[0], found[1]) {
		slog.Warn("delegation runtime binaries found in both the declared-version and "+
			"the resolved-version directory, linking the declared-version one",
			"use", found[0], "ignored", found[1])
	}
	return found[0], paths, false, nil
}

// sameDir reports whether the directories a and b resolve (resolveDir) to the
// same path.
func sameDir(a, b string) bool {
	ra, err := resolveDir(a)
	if err != nil {
		return false
	}
	rb, err := resolveDir(b)
	return err == nil && ra == rb
}

// errAbsent marks a binary that is at none of its locations.
var errAbsent = errors.New("not found")

// usableLocation returns the first location of binary in dir
// (binaryLocations) that is usable for linkPath = binDir/<binary>: it exists
// and is not a directory, following it does not pass through linkPath unless
// it is linkPath itself (a cycle), and its entry, the parent resolved with
// resolveDir, is under realRoot, so the link written to it is managed. An
// unusable location moves on to the next one. When none is usable, the
// binary is rejected with the reason of the first rejected location (outside
// root, or a Stat error other than not-exist), or, when every location is
// absent (does not exist, is a directory, or is a cycle: the tree defers to
// binDir, also when Stat fails, e.g. with ELOOP, on a location that reaches
// linkPath), the error wraps errAbsent.
func (l delegationLayout) usableLocation(dir, binary, linkPath string) (string, error) {
	var rejected error
	for _, loc := range binaryLocations(dir, binary) {
		info, err := os.Stat(loc)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			continue
		case err != nil:
			if !sameEntry(loc, linkPath) && reachesEntry(loc, linkPath) {
				// A location that reaches linkPath (e.g. ELOOP from two
				// links pointing at each other) is a cycle: absent, as
				// below, whatever Stat failed with.
				continue
			}
			err = fmt.Errorf("cannot inspect %s: %w", loc, err)
		case info.IsDir():
			continue
		default:
			if err = l.checkLocation(loc); err == nil {
				if !sameEntry(loc, linkPath) && reachesEntry(loc, linkPath) {
					// A cycle: the tree defers to binDir, so loc is no
					// source; it counts as absent (keptDir may apply).
					continue
				}
				return loc, nil
			}
		}
		if rejected == nil {
			rejected = fmt.Errorf("binary %q: %w", binary, err)
		}
	}
	if rejected != nil {
		return "", rejected
	}
	return "", fmt.Errorf("binary %q %w in %s", binary, errAbsent, dir)
}

// checkLocation reports why the existing location loc cannot be linked: its
// entry (parent resolved with resolveDir) is outside realRoot.
func (l delegationLayout) checkLocation(loc string) error {
	parent, base := splitLast(loc)
	rp, err := resolveDir(parent)
	if err != nil {
		return fmt.Errorf("failed to resolve %s: %w", loc, err)
	}
	if e := filepath.Join(rp, base); !isUnder(e, l.realRoot) {
		return l.outsideErr(loc, e)
	}
	return nil
}

// keptDir reports whether every binary is a valid (resolving) managed link in
// binDir. dir is the candidate directory they all point under, or "" when
// that is not known (e.g. they point into another version's tree).
func (l delegationLayout) keptDir(binaries []string, binDir string, candidates []string) (dir string, kept bool) {
	targets := make([]string, 0, len(binaries))
	for _, binary := range binaries {
		linkPath := filepath.Join(binDir, binary)
		target, ok := linkEntry(linkPath)
		if !ok || !isUnder(target, l.ownRoot) {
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
// as written differs. It returns the directory the links point into, or ""
// when no binary needs a link (e.g. rustup, uv and pnpm 10 install real files
// into binDir; pnpm 11+'s bootstrap links them into $PNPM_HOME/bin itself).
//
// When no candidate holds the binaries but every one of them is already a
// valid managed link (e.g. bootstrap updated the old tree in place, or the
// tool linked binDir into a libexec/ of its tree itself), the links are kept
// with a warning, and the candidate directory they point under is returned
// ("" when none: the full version directory is not known). This applies only
// when the binaries are absent from every candidate: a rejected location or a
// dropped fallback is an error, never turned into keeping the links (I-4). A
// missing or dangling link without a source is an error.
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
	candidates, dropped, err := l.candidates(fallbackVersion)
	if err != nil {
		return "", err
	}
	src, paths, absent, err := l.source(targets, binDir, candidates, dropped)
	if err != nil {
		if !absent {
			return "", err
		}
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
// longer a managed link is left to its new owner. Each link is replaced
// atomically (relink), but not the set: when one fails, the binaries before it
// are already relinked and the error is returned; the next apply converges.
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
		// A link's identity is the string tomei writes: another spelling of
		// the same entry (relative, or through an alias such as stable/) is
		// relinked, so that managed recognizes it lexically from then on. A
		// tool that rewrites its own link back is relinked on each apply
		// (atomic, harmless).
		if current, err := os.Readlink(linkPath); err == nil && current == want {
			continue
		}
		if err := relink(want, linkPath); err != nil {
			return err
		}
	}
	return nil
}

// symlinkFunc and renameFunc are the os.Symlink and os.Rename relink uses
// (variables so that tests can make them fail).
var (
	symlinkFunc = os.Symlink
	renameFunc  = os.Rename
)

// relink atomically replaces the symlink linkPath with one to target (I-3):
// it creates the temporary link <dir>/.<base>.tomei-<random> and renames it
// over linkPath. On failure the temporary link is removed and linkPath is
// left as it was.
func relink(target, linkPath string) error {
	dir, base := filepath.Split(linkPath)
	tmp := filepath.Join(dir, "."+base+".tomei-"+rand.Text())
	if err := symlinkFunc(target, tmp); err != nil {
		return fmt.Errorf("failed to relink %s: %w", linkPath, err)
	}
	if err := renameFunc(tmp, linkPath); err != nil {
		if rmErr := os.Remove(tmp); rmErr != nil {
			slog.Debug("failed to remove temporary symlink", "path", tmp, "error", rmErr)
		}
		return fmt.Errorf("failed to relink %s: %w", linkPath, err)
	}
	slog.Debug("relinked symlink", "link", linkPath, "target", target)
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
// when it passes checkDir, else (with a warning) root/<declared version>. It
// fails when the declared version does not name a directory under root.
func (l delegationLayout) installDirForRemove(st *resource.RuntimeState) (string, error) {
	version := declaredVersion(st)
	primary, err := l.dir(version)
	if err != nil {
		if resource.ValidateDelegationVersion(version) == nil {
			// The version names a directory under root that resolves outside
			// it (e.g. a state from before the containment check), is not a
			// directory, or cannot be resolved.
			return "", l.withHint(filepath.Join(l.root, version), err)
		}
		// The recorded version cannot name a directory at all (e.g. a state
		// from before versions were validated): only the state can be fixed.
		return "", fmt.Errorf("%w; the recorded version cannot be removed by tomei: remove "+
			"what bootstrap installed and this runtime's entry in the tomei state manually", err)
	}
	if st.InstallPath != "" {
		d, err := l.checkDir(st.InstallPath)
		if err == nil {
			// Cleaning cannot change the entry: d has no ".." element.
			return filepath.Clean(d), nil
		}
		slog.Warn("not giving the recorded installPath to the remove command, "+
			"using the declared-version directory",
			"installPath", st.InstallPath, "use", primary, "reason", err)
	}
	return primary, nil
}

// pathElems splits p at "/" and the OS separator without cleaning it.
func pathElems(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == filepath.Separator
	})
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

// resolveDir returns the absolute path p with every existing component
// resolved: the strict resolver of I-1. A symlink component, dangling or not,
// is followed through its target (".." in a target applies to the resolved
// directory, as for the kernel), at most maxLinkHops times. Only the suffix
// from the first component that does not exist (per Lstat) is appended as
// written; a ".." in that suffix is an error. Any other Lstat or Readlink
// error (e.g. a component that is not a directory) is returned.
func resolveDir(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%s is not an absolute path", p)
	}
	sep := string(filepath.Separator)
	cur, rest := sep, pathElems(p)
	hops := 0
	for len(rest) > 0 {
		elem := rest[0]
		rest = rest[1:]
		switch elem {
		case ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, elem)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			// ".." after an absent component has no directory to apply to.
			if slices.Contains(rest, "..") {
				return "", fmt.Errorf("%s: \"..\" after the absent %s", p, next)
			}
			return filepath.Join(append([]string{next}, rest...)...), nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > maxLinkHops {
			return "", fmt.Errorf("%s: %w", p, syscall.ELOOP)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			cur = sep
		}
		rest = append(pathElems(target), rest...)
	}
	return cur, nil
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

// maxLinkHops bounds the symlink chain reachesEntry and resolveDir follow,
// like the kernel's ELOOP limit.
const maxLinkHops = 40

// reachesEntry reports whether following the symlink chain from src passes
// through the entry dest within maxLinkHops. A chain that loops without
// passing dest (e.g. a link to itself) does not reach it.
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
	return false
}
