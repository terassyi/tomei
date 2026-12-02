package resource

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"text/template/parse"
	"time"
)

// Kind represents the type of resource (K8s style).
type Kind string

const (
	// System privilege resources
	KindSystemInstaller         Kind = "SystemInstaller"
	KindSystemPackage           Kind = "SystemPackage"
	KindSystemPackageRepository Kind = "SystemPackageRepository"
	KindSystemPackageSet        Kind = "SystemPackageSet"

	// User privilege resources
	KindInstaller           Kind = "Installer"
	KindInstallerRepository Kind = "InstallerRepository"
	KindRuntime             Kind = "Runtime"
	KindTool                Kind = "Tool"
	KindToolSet             Kind = "ToolSet"
)

const (
	// ProjectName is the name of the project.
	ProjectName = "tomei"

	// APIGroup is the API group for tomei resources.
	APIGroup = "tomei.terassyi.net"

	// APIVersion is the API version.
	APIVersion = "v1beta1"

	// GroupVersion is the full group/version string.
	GroupVersion = APIGroup + "/" + APIVersion
)

// Ref represents a reference to another resource.
type Ref struct {
	Kind Kind
	Name string
}

// IsSystemKind reports whether the kind belongs to the system-privilege
// resource family (SystemInstaller, SystemPackage, SystemPackageRepository, SystemPackageSet).
func IsSystemKind(k Kind) bool {
	switch k {
	case KindSystemInstaller, KindSystemPackage, KindSystemPackageRepository, KindSystemPackageSet:
		return true
	default:
		return false
	}
}

// knownKinds maps lowercase kind strings to their canonical Kind constants.
var knownKinds map[string]Kind

func init() {
	kinds := []Kind{
		KindSystemInstaller, KindSystemPackage, KindSystemPackageRepository, KindSystemPackageSet,
		KindInstaller, KindInstallerRepository, KindRuntime,
		KindTool, KindToolSet,
	}
	knownKinds = make(map[string]Kind, len(kinds))
	for _, k := range kinds {
		knownKinds[strings.ToLower(string(k))] = k
	}
}

// NormalizeKind converts a case-insensitive kind string to its canonical PascalCase Kind.
// Returns the canonical Kind and true if found, or the zero Kind and false if unknown.
func NormalizeKind(s string) (Kind, bool) {
	k, ok := knownKinds[strings.ToLower(s)]
	return k, ok
}

// ParseRef parses a "kind/name" string into a Ref.
// The kind part is normalized to its canonical PascalCase form.
// Returns an error if the format is invalid or the kind is unknown.
func ParseRef(s string) (Ref, error) {
	kind, name, ok := strings.Cut(s, "/")
	if !ok || kind == "" || name == "" {
		return Ref{}, fmt.Errorf("invalid resource reference %q, expected format: kind/name", s)
	}
	normalized, known := NormalizeKind(kind)
	if !known {
		return Ref{}, fmt.Errorf("unknown resource kind %q", kind)
	}
	return Ref{Kind: normalized, Name: name}, nil
}

// ParseRefArgs parses 1 or 2 command-line arguments into a Ref.
// Accepted formats:
//   - 1 arg with slash: "kind/name" (delegates to ParseRef)
//   - 2 args: kind name (e.g., "tool" "ripgrep")
//
// Returns an error if zero or more than 2 args are given, or if the kind is unknown.
func ParseRefArgs(args []string) (Ref, error) {
	switch len(args) {
	case 1:
		return ParseRef(args[0])
	case 2:
		kind, ok := NormalizeKind(args[0])
		if !ok {
			return Ref{}, fmt.Errorf("unknown resource kind %q", args[0])
		}
		if args[1] == "" {
			return Ref{}, fmt.Errorf("resource name must not be empty")
		}
		return Ref{Kind: kind, Name: args[1]}, nil
	default:
		return Ref{}, fmt.Errorf("expected 1 or 2 arguments (kind/name or kind name), got %d", len(args))
	}
}

// Spec is the interface that all spec types must implement.
type Spec interface {
	Validate() error
	Dependencies() []Ref
}

// State is the interface that all state types must implement.
// Currently a marker interface for type constraints.
type State interface {
	isState()
}

// StateType is a union type constraint enumerating all concrete State types.
// Use this to constrain generic functions that operate on state values.
type StateType interface {
	ToolState | RuntimeState | InstallerState | InstallerRepositoryState |
		SystemInstallerState | SystemPackageRepositoryState | SystemPackageSetState
}

// Resource is the interface that all tomei resources must implement.
type Resource interface {
	Kind() Kind
	Name() string
	Labels() map[string]string
	Spec() Spec
}

// Expandable is a resource that can be expanded into multiple individual resources.
// Set-type resources (ToolSet, SystemPackageSet, etc.) implement this interface.
type Expandable interface {
	Resource
	// Expand returns the individual resources expanded from this set resource.
	// The set resource itself should not be included in the result.
	Expand() ([]Resource, error)
}

// Enableable is a resource whose inclusion can be toggled via an enabled flag.
// Resources implementing this interface with IsEnabled() returning false
// are excluded from processing by ExpandSets, regardless of whether they
// are standalone or Expandable.
type Enableable interface {
	IsEnabled() bool
}

// Metadata holds resource identification information.
type Metadata struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// InstallType represents the installation method for resources (Runtime, Installer).
type InstallType string

const (
	// InstallTypeDownload indicates direct binary download.
	// tomei handles downloading, extracting, and placing binaries.
	// Example: Go runtime from go.dev, aqua installer for GitHub releases.
	InstallTypeDownload InstallType = "download"

	// InstallTypeDelegation indicates delegation to external commands.
	// tomei executes configured install/check/remove commands.
	// Example: Rust via rustup, brew install, go install.
	InstallTypeDelegation InstallType = "delegation"
)

// IsDownload returns true if the type is download.
func (t InstallType) IsDownload() bool {
	return t == InstallTypeDownload
}

// IsDelegation returns true if the type is delegation.
func (t InstallType) IsDelegation() bool {
	return t == InstallTypeDelegation
}

// VersionKind classifies how a version was specified in the manifest.
// This enables correct reconciliation: the comparator can determine
// whether a spec change requires reinstallation based on the kind of
// version that was originally specified.
type VersionKind string

const (
	// VersionExact indicates a specific version string (e.g., "14.1.1", "2.86.0").
	// Reconciler compares spec.Version against state.Version directly.
	VersionExact VersionKind = "exact"

	// VersionLatest indicates the version was unspecified (empty string),
	// meaning "use the latest available". Updates are driven by --sync.
	// Reconciler treats this as unchanged unless the spec switches to
	// a non-empty (exact or alias) version.
	VersionLatest VersionKind = "latest"

	// VersionAlias indicates a named alias (e.g., "stable", "lts").
	// The actual version is resolved at install time and stored in state.Version,
	// while the alias is stored in state.SpecVersion.
	// Reconciler compares spec.Version against state.SpecVersion.
	VersionAlias VersionKind = "alias"
)

// IsLatestVersion returns true if the version string means "use latest".
// Both empty string and "latest" are treated as latest.
func IsLatestVersion(version string) bool {
	return version == "" || version == string(VersionLatest)
}

// SpecVersionDiffers reports whether a spec's version specification differs from
// what is recorded in state, honoring VersionKind. It is the single source of
// truth for the reconciler comparators and `tomei plan`; both MUST agree,
// otherwise plan and apply disagree (see #270/#271).
//
// Rules:
//   - VersionLatest: changed only if the spec switches to a non-empty/non-"latest"
//     version. A version-less tool whose resolveVersion populated stateVersion
//     therefore does NOT differ (no perpetual upgrade).
//   - VersionAlias: changed if the spec alias differs from the stored alias
//     (stateSpecVersion), since stateVersion holds the resolved value.
//   - VersionExact (and the zero value): changed if the spec version differs from
//     the installed version (stateVersion).
func SpecVersionDiffers(specVersion string, vk VersionKind, stateVersion, stateSpecVersion string) bool {
	switch vk {
	case VersionLatest:
		return !IsLatestVersion(specVersion)
	case VersionAlias:
		return specVersion != stateSpecVersion
	default: // VersionExact (and zero value "")
		return specVersion != stateVersion
	}
}

// ClassifyVersion determines the VersionKind for a given spec version string.
// Empty string or "latest" → VersionLatest, otherwise VersionExact.
// VersionAlias is only assigned by runtime installers that use ResolveVersion.
func ClassifyVersion(specVersion string) VersionKind {
	if IsLatestVersion(specVersion) {
		return VersionLatest
	}
	return VersionExact
}

// FallbackVersionKind classifies a spec version that is recorded as-is because
// it could not be resolved (e.g. a delegation runtime's resolveVersion fails on
// first install). Unlike ClassifyVersion, a value that is neither a version
// number nor latest (e.g. "stable", "lts", "nightly") is an alias, so it stays
// selectable by update flags (#309).
func FallbackVersionKind(specVersion string) VersionKind {
	if !IsExactVersion(specVersion) && !IsLatestVersion(specVersion) {
		return VersionAlias
	}
	return ClassifyVersion(specVersion)
}

// IsExactVersion returns true if the version string represents an exact version number
// (e.g., "1.26.0", "v2.1.4") rather than an alias (e.g., "latest", "stable") or empty string.
// It checks whether the version starts with a digit (after stripping an optional "v" prefix).
func IsExactVersion(version string) bool {
	if version == "" {
		return false
	}
	v := strings.TrimPrefix(version, "v")
	return len(v) > 0 && v[0] >= '0' && v[0] <= '9'
}

// TaintReason represents the reason a resource needs reinstallation.
type TaintReason string

const (
	// TaintReasonRuntimeUpgraded indicates the tool's runtime was upgraded.
	TaintReasonRuntimeUpgraded TaintReason = "runtime_upgraded"

	// TaintReasonSyncUpdate indicates the tool was tainted by --sync for latest-version update.
	TaintReasonSyncUpdate TaintReason = "sync_update"

	// TaintReasonUpdateRequested indicates the user requested an update via --update-tools/--update-runtimes.
	TaintReasonUpdateRequested TaintReason = "update_requested"
)

// BinDirKind classifies which bin directory a tool's symlink lives in.
// Persisted in ToolState so removal/reconciliation can locate the symlink
// even when the manifest is absent. Empty in pre-SUB6 state files; treated
// as BinDirKindUser via ToolState.BinDirKindOrDefault.
type BinDirKind string

const (
	// BinDirKindUser indicates the symlink lives in the user's bin directory
	// (e.g., ~/.local/bin). This is the default for tools that lack the field
	// in older state files.
	BinDirKindUser BinDirKind = "user"

	// BinDirKindSystem indicates the symlink lives in the system bin directory
	// (e.g., /usr/local/bin). Used by privileged download/registry tools.
	BinDirKindSystem BinDirKind = "system"
)

// CommandSet defines a set of shell commands for install/check/remove operations.
// This is the common type used by BootstrapSpec, CommandsSpec, and RuntimeBootstrapSpec.
// Each command is a string slice; multiple entries are joined with " && " at execution time.
// Commands may support Go template variables depending on the context.
type CommandSet struct {
	// Install is the shell command(s) to install/setup.
	Install []string `json:"install"`

	// Check is the shell command(s) to verify installation.
	// Should exit 0 if installed, non-zero otherwise.
	Check []string `json:"check,omitempty"`

	// Remove is the shell command(s) to uninstall/cleanup.
	Remove []string `json:"remove,omitempty"`
}

// installDirField is the template field set only for a Runtime's bootstrap,
// env and resolveVersion (#319).
const installDirField = "InstallDir"

// rejectInstallDirRef returns an error when any of cmds references
// {{.InstallDir}}. The variable is only set for a Runtime's bootstrap, env and
// resolveVersion (#319); tool-side commands would expand it to "".
func rejectInstallDirRef(field string, cmds []string) error {
	if slices.ContainsFunc(cmds, referencesInstallDir) {
		return fmt.Errorf("%s: {{.InstallDir}} is only available in a Runtime's bootstrap, env and resolveVersion", field)
	}
	return nil
}

// referencesInstallDir reports whether the Go template cmd reads the
// .InstallDir field ({{.InstallDir}}, {{$.InstallDir}}, {{(.).InstallDir}},
// also as an argument or a condition). Text that merely spells
// ".InstallDir", e.g. inside a string literal, is not a reference. A command
// that does not parse is left to the executor to report.
func referencesInstallDir(cmd string) bool {
	if !strings.Contains(cmd, installDirField) {
		return false
	}
	tree := parse.New("command")
	tree.Mode = parse.SkipFuncCheck
	if _, err := tree.Parse(cmd, "", "", map[string]*parse.Tree{}); err != nil {
		return false
	}
	return nodeReferencesInstallDir(tree.Root)
}

// nodeReferencesInstallDir walks a parsed template looking for a lookup of the
// InstallDir field on the top-level data (dot or $).
func nodeReferencesInstallDir(node parse.Node) bool {
	switch n := node.(type) {
	case nil:
		return false
	case *parse.ListNode:
		if n == nil {
			return false
		}
		return slices.ContainsFunc(n.Nodes, nodeReferencesInstallDir)
	case *parse.ActionNode:
		return nodeReferencesInstallDir(n.Pipe)
	case *parse.PipeNode:
		if n == nil {
			return false
		}
		for _, c := range n.Cmds {
			if nodeReferencesInstallDir(c) {
				return true
			}
		}
		return false
	case *parse.CommandNode:
		return slices.ContainsFunc(n.Args, nodeReferencesInstallDir)
	case *parse.FieldNode:
		return len(n.Ident) > 0 && n.Ident[0] == installDirField
	case *parse.VariableNode:
		return len(n.Ident) > 1 && n.Ident[0] == "$" && n.Ident[1] == installDirField
	case *parse.ChainNode:
		if len(n.Field) > 0 && n.Field[0] == installDirField && isTopLevelData(n.Node) {
			return true
		}
		return nodeReferencesInstallDir(n.Node)
	case *parse.IfNode:
		return nodeReferencesInstallDir(&n.BranchNode)
	case *parse.RangeNode:
		return nodeReferencesInstallDir(&n.BranchNode)
	case *parse.WithNode:
		return nodeReferencesInstallDir(&n.BranchNode)
	case *parse.BranchNode:
		return nodeReferencesInstallDir(n.Pipe) || nodeReferencesInstallDir(n.List) || nodeReferencesInstallDir(n.ElseList)
	case *parse.TemplateNode:
		return nodeReferencesInstallDir(n.Pipe)
	default:
		return false
	}
}

// isTopLevelData reports whether node evaluates to the top-level template
// data: dot, $, or a parenthesized pipeline of just one of them.
func isTopLevelData(node parse.Node) bool {
	switch n := node.(type) {
	case *parse.DotNode:
		return true
	case *parse.VariableNode:
		return len(n.Ident) == 1 && n.Ident[0] == "$"
	case *parse.PipeNode:
		return n != nil && len(n.Decl) == 0 && len(n.Cmds) == 1 && len(n.Cmds[0].Args) == 1 && isTopLevelData(n.Cmds[0].Args[0])
	default:
		return false
	}
}

// rejectInstallDir applies rejectInstallDirRef to install, check and remove,
// reported as <prefix>.<field>.
func (c *CommandSet) rejectInstallDir(prefix string) error {
	if c == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		cmds []string
	}{{"install", c.Install}, {"check", c.Check}, {"remove", c.Remove}} {
		if err := rejectInstallDirRef(prefix+"."+f.name, f.cmds); err != nil {
			return err
		}
	}
	return nil
}

// jsonFieldResolveVersion is the JSON tag used by the resolveVersion field
// on RuntimeSpec, RuntimeBootstrapSpec, and ToolCommandSet.
const jsonFieldResolveVersion = "resolveVersion"

// stringField describes a single []string field to be unmarshaled with
// unmarshalStringOrSlice.
type stringField struct {
	name   string
	raw    json.RawMessage
	target *[]string
}

// unmarshalStringOrSlice decodes a JSON value that may be either a string
// or an array of strings. CUE's MarshalJSON serializes single-element
// [...string] lists as bare strings.
func unmarshalStringOrSlice(data json.RawMessage) ([]string, error) {
	if len(data) == 0 || string(data) == "null" {
		return nil, nil
	}
	var slice []string
	if err := json.Unmarshal(data, &slice); err == nil {
		return slice, nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return []string{s}, nil
}

// parseMinimumReleaseAge parses a MinimumReleaseAge field value (shared
// across InstallerSpec and RuntimeSpec — colocated here with the other
// cross-spec helpers like unmarshalStringFields). Empty returns (0, nil)
// (disabled). Negative durations are rejected — "younger than now −
// negative" is semantically meaningless. There is no upper bound: setting
// a very large value (e.g., "87600h" / 10 years) is a user-policy
// concern, not a schema constraint.
func parseMinimumReleaseAge(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid minimumReleaseAge %q: %w", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("minimumReleaseAge must be non-negative, got %q", s)
	}
	return d, nil
}

// unmarshalStringFields applies unmarshalStringOrSlice to each field.
// Callers extract []string fields as json.RawMessage via the Alias pattern,
// then pass them here to handle CUE's single-element list serialization.
func unmarshalStringFields(fields []stringField) error {
	for _, f := range fields {
		if len(f.raw) == 0 {
			continue
		}
		val, err := unmarshalStringOrSlice(f.raw)
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		*f.target = val
	}
	return nil
}

// UnmarshalJSON handles CUE's MarshalJSON quirk where single-element lists
// are serialized as bare strings (e.g., ["cmd"] becomes "cmd").
func (c *CommandSet) UnmarshalJSON(data []byte) error {
	var r struct {
		Install json.RawMessage `json:"install"`
		Check   json.RawMessage `json:"check,omitempty"`
		Remove  json.RawMessage `json:"remove,omitempty"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	return unmarshalStringFields([]stringField{
		{"install", r.Install, &c.Install},
		{"check", r.Check, &c.Check},
		{"remove", r.Remove, &c.Remove},
	})
}

// ToolCommandSet extends CommandSet with update and version resolution for self-managed tools.
// Structurally identical to RuntimeBootstrapSpec — kept separate for semantic clarity
// (runtime bootstrap vs tool self-management) and future divergence.
type ToolCommandSet struct {
	CommandSet

	// Update is an optional command to update the tool in-place.
	// When set and the action is upgrade/reinstall, this command is used instead of Install.
	// Falls back to Install if not specified.
	Update []string `json:"update,omitempty"`

	// ResolveVersion is an optional command to capture the installed version after install/update.
	// Supports "github-release:owner/repo:tagPrefix", "http-text:URL:regex", and shell commands.
	// The resolved version is stored in state.json for display via "tomei get".
	ResolveVersion []string `json:"resolveVersion,omitempty"`
}

// rejectInstallDir applies rejectInstallDirRef to every command of the set.
func (t *ToolCommandSet) rejectInstallDir(prefix string) error {
	if t == nil {
		return nil
	}
	if err := t.CommandSet.rejectInstallDir(prefix); err != nil {
		return err
	}
	if err := rejectInstallDirRef(prefix+".update", t.Update); err != nil {
		return err
	}
	return rejectInstallDirRef(prefix+"."+jsonFieldResolveVersion, t.ResolveVersion)
}

// UnmarshalJSON handles CUE's MarshalJSON quirk where single-element lists
// are serialized as bare strings. Delegates Install/Check/Remove to CommandSet
// and handles Update and ResolveVersion separately.
func (t *ToolCommandSet) UnmarshalJSON(data []byte) error {
	// Decode the embedded CommandSet fields (Install, Check, Remove).
	if err := t.CommandSet.UnmarshalJSON(data); err != nil {
		return err
	}
	// Decode the additional Update and ResolveVersion fields.
	var extra struct {
		Update         json.RawMessage `json:"update,omitempty"`
		ResolveVersion json.RawMessage `json:"resolveVersion,omitempty"`
	}
	if err := json.Unmarshal(data, &extra); err != nil {
		return err
	}
	return unmarshalStringFields([]stringField{
		{"update", extra.Update, &t.Update},
		{jsonFieldResolveVersion, extra.ResolveVersion, &t.ResolveVersion},
	})
}

// BaseResource provides common fields for all resources.
// Embed this in concrete resource types.
type BaseResource struct {
	APIVersion   string   `json:"apiVersion"`
	ResourceKind Kind     `json:"kind"`
	Metadata     Metadata `json:"metadata"`
}

// Name returns the resource name.
func (r *BaseResource) Name() string {
	return r.Metadata.Name
}

// Labels returns the resource labels.
func (r *BaseResource) Labels() map[string]string {
	return r.Metadata.Labels
}
