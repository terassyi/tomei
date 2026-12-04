package reconciler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/terassyi/tomei/internal/resource"
)

// specVersionChanged is a thin alias for resource.SpecVersionDiffers, kept so the
// tool/runtime comparators (and their tests) read naturally. The version-change
// rules live in resource.SpecVersionDiffers — the single source of truth shared
// with `tomei plan` so the two agree on *version drift* specifically. (Plan and
// apply can still differ on other axes, e.g. plan labels a tainted resource
// ActionReinstall while the reconciler maps any change to ActionUpgrade.)
func specVersionChanged(specVersion string, stateVersionKind resource.VersionKind, stateVersion, stateSpecVersion string) bool {
	return resource.SpecVersionDiffers(specVersion, stateVersionKind, stateVersion, stateSpecVersion)
}

// ToolComparator returns a comparator for Tool resources.
//
// Branch ordering MUST match cmd/tomei/plan.go's toolAction switch (used by
// resourceInfoFromState) — otherwise plan output and the engine disagree on
// the reason surfaced when multiple signals fire at once.
func ToolComparator() Comparator[*resource.Tool, *resource.ToolState] {
	return func(res *resource.Tool, state *resource.ToolState) (bool, string) {
		// SHA pinning is checked first. sha→sha rotation, sha→version,
		// and version→sha switches are all surfaced by simple string equality
		// against state.SHA. Ordering note: a sha change short-circuits the
		// Version/taint branches below — taint will be cleared by the reinstall
		// regardless.
		if res.ToolSpec.SHA != state.SHA {
			return true, "sha changed: " + state.SHA + " -> " + res.ToolSpec.SHA
		}
		if specVersionChanged(res.ToolSpec.Version, state.VersionKind, state.Version, state.SpecVersion) {
			return true, "version changed: " + state.Version + " -> " + res.ToolSpec.Version
		}
		if state.IsTainted() {
			return true, "tainted: " + string(state.TaintReason)
		}
		// Detect binaryName change (both setting and unsetting)
		if res.ToolSpec.BinaryName != state.BinaryName {
			return true, "binaryName changed: " + state.BinaryName + " -> " + res.ToolSpec.BinaryName
		}
		// Detect privileged change only for commands-based tools.
		// Privileged is persisted on all install patterns that flow through
		// the user-visible apply path (#230: buildState also stamps it for
		// download/registry to pre-wire the state-driven removal-skip gate),
		// but the comparator only treats a privileged-flip as a *reinstall*
		// signal when Commands is involved — for download/registry the flag
		// itself does not change what gets installed (binary contents are
		// identical), and SUB5's BinDirKind routing will handle relocations
		// via the install/update path, not via this comparator.
		if (res.ToolSpec.Commands != nil || state.Commands != nil) && res.ToolSpec.Privileged != state.Privileged {
			return true, "privileged changed"
		}
		return false, ""
	}
}

// NewToolReconciler creates a new Reconciler for Tool resources.
func NewToolReconciler() *Reconciler[*resource.Tool, *resource.ToolState] {
	return New(ToolComparator())
}

// ToolInputsDiffer reports whether the declared install inputs of a tool
// differ from those recorded in its state, with a reason naming the field
// (#313). It is the single definition of "the inputs of a tool changed".
// Version, sha and taint are not inputs here: ToolComparator owns them.
//
// The comparison is strict (a field the state did not record differs from a
// declared one) and round-trip stable (nil and empty fold, values are
// compared, not pointers), per install pattern:
//   - installerRef, runtimeRef, args, repositoryRef: always;
//   - package: except for the commands pattern, where it is not an input;
//   - source: only when the spec declares one (explicit download); the
//     source the aqua path resolves and records is internal;
//   - commands: when either side has them;
//   - privileged: for the tomei-managed download (spec.Source set) and
//     registry (registry package) patterns, where it routes the symlink to
//     the system bin dir; for the commands pattern ToolComparator owns it,
//     and delegation installers ignore it.
func ToolInputsDiffer(spec *resource.Tool, state *resource.ToolState) (bool, string) {
	s := spec.ToolSpec
	switch {
	case s.InstallerRef != state.InstallerRef:
		return true, "installerRef changed: " + state.InstallerRef + " -> " + s.InstallerRef
	case s.RuntimeRef != state.RuntimeRef:
		return true, "runtimeRef changed: " + state.RuntimeRef + " -> " + s.RuntimeRef
	case s.Commands == nil && !jsonEqual(s.Package, state.Package):
		return true, "package changed: " + state.Package.String() + " -> " + s.Package.String()
	case s.Source != nil && !jsonEqual(s.Source, state.Source):
		return true, "source changed"
	case !jsonEqual(s.Commands, state.Commands):
		return true, "commands changed"
	case s.Commands == nil && state.Commands == nil && (s.Source != nil || s.Package.IsRegistry()) &&
		s.Privileged != state.Privileged:
		return true, fmt.Sprintf("privileged changed: %t -> %t", state.Privileged, s.Privileged)
	case !slices.Equal(s.Args, state.Args):
		return true, fmt.Sprintf("args changed: %q -> %q", state.Args, s.Args)
	case s.RepositoryRef != state.RepositoryRef:
		return true, "repositoryRef changed: " + state.RepositoryRef + " -> " + s.RepositoryRef
	}
	return false, ""
}

// jsonEqual reports whether a and b encode to the same JSON, i.e. whether
// they are equal as persisted in state.json (empty omitempty fields fold
// into nil).
func jsonEqual(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}
