package resource

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// InstallerSpec defines a user-level installer that can install tools.
// Installers come in two patterns:
//   - Download: tomei directly downloads and places binaries (e.g., aqua for GitHub releases)
//   - Delegation: tomei delegates to external package managers (e.g., brew, cargo binstall)
//
// Note: For tools installed via a Runtime (e.g., go install, cargo install),
// use Tool.RuntimeRef directly instead of creating an Installer.
// Installers are only needed for:
//   - Tools without a Runtime (aqua, brew)
//   - Installers that depend on a Runtime (go installer depends on go runtime)
//   - Installers that depend on a Tool (binstall depends on cargo-binstall)
type InstallerSpec struct {
	// Type specifies how this installer installs tools.
	// Must be either "download" or "delegation".
	Type InstallType `json:"type"`

	// RuntimeRef references a Runtime resource that this installer depends on.
	// Used when the installer requires a runtime to function (e.g., go installer needs go runtime).
	// The referenced runtime must be installed before this installer can be used.
	// Cannot be specified together with ToolRef.
	RuntimeRef string `json:"runtimeRef,omitempty"`

	// ToolRef references a Tool resource that this installer depends on.
	// Enables tool-as-installer chains (e.g., cargo-binstall tool -> binstall installer -> ripgrep tool).
	// The referenced tool must be installed before this installer can be used.
	// Cannot be specified together with RuntimeRef.
	ToolRef string `json:"toolRef,omitempty"`

	// DependsOn declares additional tool dependencies for DAG ordering only.
	// Unlike ToolRef, these tools are NOT added to PATH during delegation commands.
	// Used when an installer requires multiple tools to function (e.g., krew needs both kubectl and krew).
	DependsOn []string `json:"dependsOn,omitempty"`

	// Bootstrap configures how to install the installer itself (self-installation).
	// Used for installers that are not provided by a runtime or tool.
	// Example: Homebrew installs itself via a shell script.
	Bootstrap *BootstrapSpec `json:"bootstrap,omitempty"`

	// Commands defines the shell commands for delegation pattern installers.
	// Required when Pattern is "delegation".
	// Supports template variables: {{.Package}}, {{.Version}}, {{.Name}}, {{.BinPath}}.
	Commands *CommandsSpec `json:"commands,omitempty"`

	// BinDir specifies a directory where delegation installers place their binaries.
	// Used by `tomei env` to include the directory in PATH.
	// Must start with "~/" (home-relative) or "/" (absolute). Only meaningful for delegation type.
	BinDir string `json:"binDir,omitempty"`

	// MinimumReleaseAge gates install of releases younger than this duration.
	// Format: Go duration string (e.g. "168h" for 1 week). Empty = disabled.
	// Parsed and validated by `ParsedMinimumReleaseAge()`.
	//
	// Enforcement is performed at apply time by the installer engine
	// (see issue #257); the field on its own has no behavioral effect until
	// that gate lands.
	MinimumReleaseAge string `json:"minimumReleaseAge,omitempty"`
}

// UnmarshalJSON handles CUE's MarshalJSON quirk where single-element lists
// are serialized as bare strings.
func (s *InstallerSpec) UnmarshalJSON(data []byte) error {
	type Alias InstallerSpec
	var raw struct {
		Alias
		DependsOn json.RawMessage `json:"dependsOn,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = InstallerSpec(raw.Alias)
	return unmarshalStringFields([]stringField{
		{"dependsOn", raw.DependsOn, &s.DependsOn},
	})
}

// Validate validates the InstallerSpec.
func (s *InstallerSpec) Validate() error {
	// Type is required
	if s.Type == "" {
		return fmt.Errorf("type is required")
	}

	// Type must be valid
	if !s.Type.IsDownload() && !s.Type.IsDelegation() {
		return fmt.Errorf("type must be 'download' or 'delegation', got %q", s.Type)
	}

	// RuntimeRef and ToolRef are mutually exclusive
	if s.RuntimeRef != "" && s.ToolRef != "" {
		return fmt.Errorf("cannot specify both runtimeRef and toolRef")
	}

	// Delegation type requires Commands
	if s.Type.IsDelegation() && s.Commands == nil {
		return fmt.Errorf("commands is required for delegation type")
	}

	// BinDir is only meaningful for delegation type
	if s.BinDir != "" {
		if s.Type.IsDownload() {
			return fmt.Errorf("binDir is not supported for download type")
		}
		if !strings.HasPrefix(s.BinDir, "~/") && !strings.HasPrefix(s.BinDir, "/") {
			return fmt.Errorf("binDir must start with \"~/\" or \"/\", got %q", s.BinDir)
		}
	}

	// Validate dependsOn entries
	seen := make(map[string]struct{}, len(s.DependsOn))
	for _, dep := range s.DependsOn {
		if dep == "" {
			return fmt.Errorf("dependsOn must not contain empty strings")
		}
		if _, ok := seen[dep]; ok {
			return fmt.Errorf("dependsOn contains duplicate entry %q", dep)
		}
		seen[dep] = struct{}{}
	}

	if err := s.Commands.rejectInstallDir("commands"); err != nil {
		return err
	}

	// Validate minimumReleaseAge format / sign.
	if _, err := s.ParsedMinimumReleaseAge(); err != nil {
		return err
	}

	return nil
}

// ParsedMinimumReleaseAge parses MinimumReleaseAge as a Go duration.
// See parseMinimumReleaseAge in types.go for parsing semantics
// (empty/negative rules, no upper bound).
func (s *InstallerSpec) ParsedMinimumReleaseAge() (time.Duration, error) {
	return parseMinimumReleaseAge(s.MinimumReleaseAge)
}

// builtinInstallerTypes pins the InstallType each AppendBuiltinInstallers
// override target must declare. Read-only after init.
//
// Iteration uses the hard-coded ordered list builtinInstallerOrder below
// (not these map keys) so error messages are deterministic when a
// manifest violates both overrides at once.
var builtinInstallerTypes = map[string]InstallType{
	InstallerNameAqua:     InstallTypeDownload,
	InstallerNameDownload: InstallTypeDownload,
}

// builtinInstallerOrder pins iteration order for ValidateBuiltinInstallerOverrides.
// Must contain exactly the keys of builtinInstallerTypes (enforced by
// TestBuiltinInstallerInvariants).
var builtinInstallerOrder = []string{InstallerNameAqua, InstallerNameDownload}

// ValidateBuiltinInstallerOverrides rejects user declarations of
// Installer/aqua or Installer/download whose spec.type differs from the
// builtin's hard-coded type, or whose InstallerSpec is missing entirely.
// See engine.AppendBuiltinInstallers for the override-by-name semantics
// this guards: a user-declared Installer with one of these reserved
// names silently shadows the builtin, so allowing a mismatched (or
// absent) spec would swap the install mechanism without warning.
//
// Every occurrence of a reserved name is checked — duplicates are not
// deduplicated by name, because if two manifests both declare
// Installer/aqua and one is valid while the other is not, the invalid
// one must still surface.
//
// Scope is intentionally narrow: only spec.type (and spec presence) is
// checked. Broader override-shape hardening (rejecting non-nil
// Bootstrap/Commands/etc on builtin overrides) is deferred to a
// follow-up issue alongside #254.
func ValidateBuiltinInstallerOverrides(resources []Resource) error {
	// Collect every occurrence of each reserved builtin name. Using a
	// slice (not a map keyed by name) so duplicate declarations are all
	// validated rather than overwriting each other.
	byName := make(map[string][]*Installer)
	for _, res := range resources {
		if res == nil || res.Kind() != KindInstaller {
			continue
		}
		inst, ok := res.(*Installer)
		if !ok {
			continue
		}
		if _, isReserved := builtinInstallerTypes[inst.Name()]; !isReserved {
			continue
		}
		byName[inst.Name()] = append(byName[inst.Name()], inst)
	}
	for _, name := range builtinInstallerOrder {
		requiredType := builtinInstallerTypes[name]
		for _, inst := range byName[name] {
			if inst.InstallerSpec == nil {
				return fmt.Errorf("installer %q overrides builtin and must declare a spec (type %q)",
					name, requiredType)
			}
			if inst.InstallerSpec.Type != requiredType {
				return fmt.Errorf("installer %q overrides builtin and must use type %q, got %q",
					name, requiredType, inst.InstallerSpec.Type)
			}
		}
	}
	return nil
}

// Dependencies returns the resources this installer depends on.
func (s *InstallerSpec) Dependencies() []Ref {
	var deps []Ref
	if s.RuntimeRef != "" {
		deps = append(deps, Ref{Kind: KindRuntime, Name: s.RuntimeRef})
	}
	if s.ToolRef != "" {
		deps = append(deps, Ref{Kind: KindTool, Name: s.ToolRef})
	}
	for _, dep := range s.DependsOn {
		// Skip if already covered by toolRef (redundant but tolerated)
		if dep == s.ToolRef {
			continue
		}
		deps = append(deps, Ref{Kind: KindTool, Name: dep})
	}
	return deps
}

// Installer is a concrete resource type for user-level installers.
type Installer struct {
	BaseResource
	InstallerSpec *InstallerSpec `json:"spec"`
}

// Kind returns the resource kind (can be called on nil).
func (*Installer) Kind() Kind { return KindInstaller }

// Spec returns the spec as Spec interface.
func (i *Installer) Spec() Spec { return i.InstallerSpec }

// BootstrapSpec defines how to install the installer itself (self-installation).
// This is used for installers like Homebrew that need to be installed before they can install tools.
//
// Example for Homebrew:
//   - Install: "/bin/bash -c \"$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)\""
//   - Check: "command -v brew"
//   - Remove: "/bin/bash -c \"$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/uninstall.sh)\""
type BootstrapSpec = CommandSet

// CommandsSpec defines the shell commands for a delegation type installer.
// Commands support Go template variables for dynamic substitution:
//   - {{.Package}}: The package identifier (e.g., "golang.org/x/tools/gopls")
//   - {{.Version}}: The version to install (e.g., "v0.17.1")
//   - {{.Name}}: The tool name (e.g., "gopls")
//   - {{.BinPath}}: The expected binary path after installation
//
// Example for go install:
//   - Install: "go install {{.Package}}@{{.Version}}"
//   - Check: "go version -m {{.BinPath}}"
//   - Remove: "rm {{.BinPath}}"
type CommandsSpec = CommandSet

// InstallerState represents the persisted state of an installer.
type InstallerState struct {
	// Version tracks the installer version (if applicable).
	Version string `json:"version"`

	// ToolRef is the tool this installer delegates to (if any).
	// Used to resolve tool binary paths for delegation commands during removal.
	ToolRef string `json:"toolRef,omitempty"`

	// BinDir is the expanded absolute path where this installer places binaries.
	// Used by `tomei env` to include the directory in PATH.
	BinDir string `json:"binDir,omitempty"`

	// UpdatedAt is the timestamp when this installer was last configured.
	UpdatedAt time.Time `json:"updatedAt"`
}

func (*InstallerState) isState() {}
