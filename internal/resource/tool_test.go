package resource

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToolSpec_Validate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		spec    *ToolSpec
		wantErr string
	}{
		{
			name: "valid download pattern with source",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
				Source: &DownloadSource{
					URL: "https://example.com/tool.tar.gz",
				},
			},
			wantErr: "",
		},
		{
			name: "valid registry pattern",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Version:      "2.86.0",
				Package:      &Package{Owner: "cli", Repo: "cli"},
			},
			wantErr: "",
		},
		{
			name: "valid registry pattern without version (latest)",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Package:      &Package{Owner: "cli", Repo: "cli"},
			},
			wantErr: "",
		},
		{
			name: "valid delegation pattern",
			spec: &ToolSpec{
				RuntimeRef: "go",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
			},
			wantErr: "",
		},
		{
			name: "valid delegation pattern with version",
			spec: &ToolSpec{
				RuntimeRef: "go",
				Version:    "v0.16.0",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
			},
			wantErr: "",
		},
		{
			name: "valid commands pattern",
			spec: &ToolSpec{
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Install: []string{"curl -fsSL https://example.com/install.sh | sh"}},
				},
			},
			wantErr: "",
		},
		{
			name: "valid commands pattern with version",
			spec: &ToolSpec{
				Version: "1.0.0",
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Install: []string{"cmd"}},
				},
			},
			wantErr: "",
		},
		{
			name: "commands + installerRef (mutually exclusive)",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Install: []string{"cmd"}},
				},
			},
			wantErr: "installerRef, runtimeRef, and commands are mutually exclusive",
		},
		{
			name: "commands + runtimeRef (mutually exclusive)",
			spec: &ToolSpec{
				RuntimeRef: "go",
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Install: []string{"cmd"}},
				},
			},
			wantErr: "installerRef, runtimeRef, and commands are mutually exclusive",
		},
		{
			name: "commands without install",
			spec: &ToolSpec{
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Check: []string{"tool --version"}},
				},
			},
			wantErr: "commands.install is required",
		},
		{
			name: "installerRef + runtimeRef (mutually exclusive)",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				RuntimeRef:   "go",
				Package:      &Package{Name: "golang.org/x/tools/gopls"},
			},
			wantErr: "installerRef, runtimeRef, and commands are mutually exclusive",
		},
		{
			name: "all three set (mutually exclusive)",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				RuntimeRef:   "go",
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Install: []string{"cmd"}},
				},
			},
			wantErr: "installerRef, runtimeRef, and commands are mutually exclusive",
		},
		{
			name: "commands with empty install slice",
			spec: &ToolSpec{
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Install: []string{}},
				},
			},
			wantErr: "commands.install is required",
		},
		{
			name:    "missing installerRef and runtimeRef and commands",
			spec:    &ToolSpec{Version: "1.0.0"},
			wantErr: "one of installerRef, runtimeRef, or commands is required",
		},
		{
			name: "missing version, source, and package",
			spec: &ToolSpec{
				InstallerRef: "aqua",
			},
			wantErr: "version, sha, source, or package is required",
		},
		{
			name: "runtimeRef without package",
			spec: &ToolSpec{
				RuntimeRef: "go",
				Version:    "1.0.0",
			},
			wantErr: "package is required when using runtimeRef",
		},
		{
			name: "runtimeRef with registry package (valid - uses Name for delegation)",
			spec: &ToolSpec{
				RuntimeRef: "go",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
				Version:    "v0.21.0",
			},
			wantErr: "",
		},
		{
			name: "source and package both specified",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
				Package:      &Package{Owner: "cli", Repo: "cli"},
				Source: &DownloadSource{
					URL: "https://example.com/tool.tar.gz",
				},
			},
			wantErr: "cannot specify both source and package",
		},
		{
			name: "registry package with non-aqua installer",
			spec: &ToolSpec{
				InstallerRef: "brew",
				Package:      &Package{Owner: "cli", Repo: "cli"},
			},
			wantErr: "package with owner/repo requires installerRef: aqua",
		},
		{
			name: "package missing repo when owner specified",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Package:      &Package{Owner: "cli"},
			},
			wantErr: "package.repo is required when owner is specified",
		},
		{
			name: "package missing owner when repo specified",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Package:      &Package{Repo: "cli"},
			},
			wantErr: "package.owner is required when repo is specified",
		},
		{
			name: "package with both registry and name (invalid)",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Package:      &Package{Owner: "cli", Repo: "cli", Name: "example"},
			},
			wantErr: "cannot specify both owner/repo and name",
		},
		{
			name: "privileged + runtimeRef rejected",
			spec: &ToolSpec{
				RuntimeRef: "go",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
				Privileged: true,
			},
			wantErr: "privileged: true is not supported with runtimeRef",
		},
		{
			name: "privileged + commands accepted",
			spec: &ToolSpec{
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Install: []string{"curl -fsSL https://example.com/install.sh | sudo sh"}},
				},
				Privileged: true,
			},
			wantErr: "",
		},
		{
			name: "privileged + download accepted",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
				Source:       &DownloadSource{URL: "https://example.com/tool.tar.gz"},
				Privileged:   true,
			},
			wantErr: "",
		},
		{
			name: "privileged + registry accepted",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Package:      &Package{Owner: "cli", Repo: "cli"},
				Privileged:   true,
			},
			wantErr: "",
		},
		{
			// Ordering pin (above): empty spec + Privileged=true must hit the
			// "one of installerRef..." error before the new privileged check.
			// Locks the privileged check below mutual-exclusivity.
			name: "privileged on empty spec hits install-method-required first",
			spec: &ToolSpec{
				Privileged: true,
			},
			wantErr: "one of installerRef, runtimeRef, or commands is required",
		},
		{
			// Ordering pin (below): privileged + runtimeRef without Package
			// must hit the new privileged error, not "package is required
			// when using runtimeRef". Locks the privileged check above the
			// runtime-requires-package check.
			name: "privileged + runtimeRef without package hits privileged error first",
			spec: &ToolSpec{
				RuntimeRef: "go",
				Privileged: true,
			},
			wantErr: "privileged: true is not supported with runtimeRef",
		},
		{
			name: "valid sha with go runtime",
			spec: &ToolSpec{
				RuntimeRef: "go",
				SHA:        "0123456789abcdef0123456789abcdef01234567",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
			},
			wantErr: "",
		},
		{
			// Ordering pin: privileged + runtimeRef + sha must hit the
			// privileged-vs-runtimeRef error first (existing rule wins over
			// the newer sha-only rule). Locks sha validation BELOW the
			// privileged check in Validate().
			name: "privileged + sha + runtimeRef hits privileged error first",
			spec: &ToolSpec{
				RuntimeRef: "go",
				SHA:        "0123456789abcdef0123456789abcdef01234567",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
				Privileged: true,
			},
			wantErr: "privileged: true is not supported with runtimeRef",
		},
		{
			name: "sha + version mutually exclusive",
			spec: &ToolSpec{
				RuntimeRef: "go",
				SHA:        "0123456789abcdef0123456789abcdef01234567",
				Version:    "v0.16.0",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
			},
			wantErr: "sha and version are mutually exclusive",
		},
		{
			name: "sha with non-go runtime rejected",
			spec: &ToolSpec{
				RuntimeRef: "cargo",
				SHA:        "0123456789abcdef0123456789abcdef01234567",
				Package:    &Package{Name: "ripgrep"},
			},
			wantErr: `sha is only supported with runtimeRef: go (got runtimeRef: "cargo")`,
		},
		{
			name: "sha with installerRef rejected",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				SHA:          "0123456789abcdef0123456789abcdef01234567",
				Package:      &Package{Owner: "cli", Repo: "cli"},
			},
			wantErr: `sha is only supported with runtimeRef: go (got runtimeRef: "")`,
		},
		{
			name: "sha short SHA rejected",
			spec: &ToolSpec{
				RuntimeRef: "go",
				SHA:        "0123456",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
			},
			wantErr: `sha must be a 40-character lowercase hex SHA-1 (got "0123456")`,
		},
		{
			name: "sha tag-like string rejected",
			spec: &ToolSpec{
				RuntimeRef: "go",
				SHA:        "v1.2.3",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
			},
			wantErr: `sha must be a 40-character lowercase hex SHA-1 (got "v1.2.3")`,
		},
		{
			name: "sha uppercase hex rejected",
			spec: &ToolSpec{
				RuntimeRef: "go",
				SHA:        "0123456789ABCDEF0123456789abcdef01234567",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
			},
			wantErr: `sha must be a 40-character lowercase hex SHA-1 (got "0123456789ABCDEF0123456789abcdef01234567")`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.spec.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			}
		})
	}
}

func TestTool_IsPrivileged(t *testing.T) {
	t.Parallel()
	commandsSpec := func(priv bool) *ToolSpec {
		return &ToolSpec{
			Commands:   &ToolCommandSet{CommandSet: CommandSet{Install: []string{"echo ok"}}},
			Privileged: priv,
		}
	}
	tests := []struct {
		name string
		tool *Tool
		want bool
	}{
		{
			name: "nil spec",
			tool: &Tool{},
			want: false,
		},
		{
			name: "privileged=false on commands",
			tool: &Tool{ToolSpec: commandsSpec(false)},
			want: false,
		},
		{
			name: "privileged=true on commands",
			tool: &Tool{ToolSpec: commandsSpec(true)},
			want: true,
		},
		{
			name: "privileged=true on download (installerRef + source + version)",
			tool: &Tool{ToolSpec: &ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
				Source:       &DownloadSource{URL: "https://example.com/tool.tar.gz"},
				Privileged:   true,
			}},
			want: true,
		},
		{
			name: "privileged=true on registry (installerRef=aqua + owner/repo)",
			tool: &Tool{ToolSpec: &ToolSpec{
				InstallerRef: "aqua",
				Package:      &Package{Owner: "cli", Repo: "cli"},
				Privileged:   true,
			}},
			want: true,
		},
		{
			// installerRef + version only (no Source, no registry Package) is
			// not a tomei-placed tool, so privileged is ignored.
			name: "privileged=true on installerRef + version only",
			tool: &Tool{ToolSpec: &ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
				Privileged:   true,
			}},
			want: false,
		},
		{
			name: "privileged=true on name-delegation (installerRef=go + package.name)",
			tool: &Tool{ToolSpec: &ToolSpec{
				InstallerRef: "go",
				Package:      &Package{Name: "golang.org/x/tools/gopls"},
				Privileged:   true,
			}},
			want: false,
		},
		{
			name: "privileged=true on runtimeRef (defensive — Validate rejects)",
			tool: &Tool{ToolSpec: &ToolSpec{
				RuntimeRef: "go",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
				Privileged: true,
			}},
			want: false,
		},
		{
			name: "privileged=true but no install method",
			tool: &Tool{ToolSpec: &ToolSpec{Privileged: true}},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.tool.IsPrivileged())
		})
	}
}

func TestTool_PrivilegedReason(t *testing.T) {
	t.Parallel()
	const cmdsReason = "requires sudo cache for shell commands"
	const placeReason = "places a symlink in the system bin directory requiring sudo"

	tests := []struct {
		name string
		tool *Tool
		want string
	}{
		{
			name: "nil spec returns empty",
			tool: &Tool{ToolSpec: nil},
			want: "",
		},
		{
			name: "non-privileged commands returns empty (short-circuit via IsPrivileged)",
			tool: &Tool{ToolSpec: &ToolSpec{
				Commands:   &ToolCommandSet{CommandSet: CommandSet{Install: []string{"x"}}},
				Privileged: false,
			}},
			want: "",
		},
		{
			name: "privileged commands",
			tool: &Tool{ToolSpec: &ToolSpec{
				Commands:   &ToolCommandSet{CommandSet: CommandSet{Install: []string{"x"}}},
				Privileged: true,
			}},
			want: cmdsReason,
		},
		{
			name: "privileged download (installerRef + source)",
			tool: &Tool{ToolSpec: &ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
				Source:       &DownloadSource{URL: "https://example.com/tool.tar.gz"},
				Privileged:   true,
			}},
			want: placeReason,
		},
		{
			name: "privileged registry (installerRef=aqua + owner/repo)",
			tool: &Tool{ToolSpec: &ToolSpec{
				InstallerRef: "aqua",
				Package:      &Package{Owner: "cli", Repo: "cli"},
				Privileged:   true,
			}},
			want: placeReason,
		},
		{
			name: "privileged runtime delegation returns empty (IsPrivileged is false)",
			tool: &Tool{ToolSpec: &ToolSpec{
				RuntimeRef: "go",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
				Privileged: true,
			}},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.tool.PrivilegedReason())
		})
	}
}

func TestToolState_PrivilegedRemovalReason(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		state *ToolState
		want  string
	}{
		{name: "nil receiver returns empty", state: nil, want: ""},
		{
			name:  "ambiguous privileged state (no Commands, BinDirKind=user) → generic fallback",
			state: &ToolState{}, // no Commands, BinDirKind empty (→ user); models the pre-SUB5 privileged download/registry state shape
			want:  PrivilegedRemovalReasonGeneric,
		},
		{
			name:  "Commands set → shell command removal",
			state: &ToolState{Commands: &ToolCommandSet{CommandSet: CommandSet{Install: []string{"echo"}}}},
			want:  PrivilegedRemovalReasonCommands,
		},
		{
			name:  "system BinDirKind without Commands → system bin directory cleanup",
			state: &ToolState{BinDirKind: BinDirKindSystem},
			want:  PrivilegedRemovalReasonSystemBinDir,
		},
		{
			name: "Commands takes precedence over system BinDirKind",
			state: &ToolState{
				Commands:   &ToolCommandSet{CommandSet: CommandSet{Install: []string{"echo"}}},
				BinDirKind: BinDirKindSystem,
			},
			want: PrivilegedRemovalReasonCommands,
		},
		{
			name:  "explicit BinDirKindUser without Commands → generic fallback (same as empty)",
			state: &ToolState{BinDirKind: BinDirKindUser},
			want:  PrivilegedRemovalReasonGeneric,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.state.PrivilegedRemovalReason())
		})
	}
}

func TestPackage_Validate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		pkg     *Package
		wantErr string
	}{
		{
			name:    "valid registry package",
			pkg:     &Package{Owner: "cli", Repo: "cli"},
			wantErr: "",
		},
		{
			name:    "valid name package",
			pkg:     &Package{Name: "golang.org/x/tools/gopls"},
			wantErr: "",
		},
		{
			name:    "nil package is valid",
			pkg:     nil,
			wantErr: "",
		},
		{
			name:    "empty package is valid",
			pkg:     &Package{},
			wantErr: "",
		},
		{
			name:    "owner without repo",
			pkg:     &Package{Owner: "cli"},
			wantErr: "package.repo is required when owner is specified",
		},
		{
			name:    "repo without owner",
			pkg:     &Package{Repo: "cli"},
			wantErr: "package.owner is required when repo is specified",
		},
		{
			name:    "both registry and name",
			pkg:     &Package{Owner: "cli", Repo: "cli", Name: "example"},
			wantErr: "cannot specify both owner/repo and name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.pkg.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			}
		})
	}
}

func TestPackage_String(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pkg  *Package
		want string
	}{
		{
			name: "registry package",
			pkg:  &Package{Owner: "cli", Repo: "cli"},
			want: "cli/cli",
		},
		{
			name: "name package",
			pkg:  &Package{Name: "golang.org/x/tools/gopls"},
			want: "golang.org/x/tools/gopls",
		},
		{
			name: "nil package",
			pkg:  nil,
			want: "",
		},
		{
			name: "empty package",
			pkg:  &Package{},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.pkg.String())
		})
	}
}

func TestPackage_IsEmpty(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pkg  *Package
		want bool
	}{
		{
			name: "nil is empty",
			pkg:  nil,
			want: true,
		},
		{
			name: "all fields empty is empty",
			pkg:  &Package{},
			want: true,
		},
		{
			name: "only owner is not empty",
			pkg:  &Package{Owner: "cli"},
			want: false,
		},
		{
			name: "only repo is not empty",
			pkg:  &Package{Repo: "cli"},
			want: false,
		},
		{
			name: "only name is not empty",
			pkg:  &Package{Name: "example"},
			want: false,
		},
		{
			name: "registry package is not empty",
			pkg:  &Package{Owner: "cli", Repo: "cli"},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.pkg.IsEmpty())
		})
	}
}

func TestPackage_IsRegistry(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pkg  *Package
		want bool
	}{
		{
			name: "registry package",
			pkg:  &Package{Owner: "cli", Repo: "cli"},
			want: true,
		},
		{
			name: "name package",
			pkg:  &Package{Name: "example"},
			want: false,
		},
		{
			name: "nil package",
			pkg:  nil,
			want: false,
		},
		{
			name: "empty package",
			pkg:  &Package{},
			want: false,
		},
		{
			name: "registry package with 3-segment repo",
			pkg:  &Package{Owner: "kubernetes", Repo: "kubernetes/kubectl"},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.pkg.IsRegistry())
		})
	}
}

func TestPackage_IsName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pkg  *Package
		want bool
	}{
		{
			name: "name package",
			pkg:  &Package{Name: "example"},
			want: true,
		},
		{
			name: "registry package",
			pkg:  &Package{Owner: "cli", Repo: "cli"},
			want: false,
		},
		{
			name: "nil package",
			pkg:  nil,
			want: false,
		},
		{
			name: "empty package",
			pkg:  &Package{},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.pkg.IsName())
		})
	}
}

func TestToolSpec_Dependencies(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		spec *ToolSpec
		want []Ref
	}{
		{
			name: "installerRef only",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
			},
			want: []Ref{{Kind: KindInstaller, Name: "aqua"}},
		},
		{
			name: "runtimeRef only",
			spec: &ToolSpec{
				RuntimeRef: "go",
				Package:    &Package{Name: "example.com/tool"},
			},
			want: []Ref{{Kind: KindRuntime, Name: "go"}},
		},
		{
			name: "both installerRef and runtimeRef",
			spec: &ToolSpec{
				InstallerRef: "aqua",
				RuntimeRef:   "go",
				Package:      &Package{Name: "example.com/tool"},
			},
			want: []Ref{
				{Kind: KindInstaller, Name: "aqua"},
				{Kind: KindRuntime, Name: "go"},
			},
		},
		{
			name: "with repositoryRef",
			spec: &ToolSpec{
				InstallerRef:  "helm",
				RepositoryRef: "bitnami",
				Package:       &Package{Name: "bitnami/nginx"},
			},
			want: []Ref{
				{Kind: KindInstaller, Name: "helm"},
				{Kind: KindInstallerRepository, Name: "bitnami"},
			},
		},
		{
			name: "installerRef and repositoryRef and runtimeRef",
			spec: &ToolSpec{
				InstallerRef:  "aqua",
				RepositoryRef: "custom-registry",
				RuntimeRef:    "go",
				Package:       &Package{Name: "example.com/tool"},
			},
			want: []Ref{
				{Kind: KindInstaller, Name: "aqua"},
				{Kind: KindInstallerRepository, Name: "custom-registry"},
				{Kind: KindRuntime, Name: "go"},
			},
		},
		{
			name: "commands pattern (no deps)",
			spec: &ToolSpec{
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{Install: []string{"cmd"}},
				},
			},
			want: nil,
		},
		{
			name: "neither (empty deps)",
			spec: &ToolSpec{
				Version: "1.0.0",
			},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.spec.Dependencies()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPackage_UnmarshalJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		json    string
		want    *Package
		wantErr bool
	}{
		// Registry format strings (owner/repo) - auto-parsed to Owner+Repo
		{
			name: "string owner/repo format - cli/cli",
			json: `"cli/cli"`,
			want: &Package{Owner: "cli", Repo: "cli"},
		},
		{
			name: "string owner/repo format - BurntSushi/ripgrep",
			json: `"BurntSushi/ripgrep"`,
			want: &Package{Owner: "BurntSushi", Repo: "ripgrep"},
		},
		{
			name: "string owner/repo format - sharkdp/fd",
			json: `"sharkdp/fd"`,
			want: &Package{Owner: "sharkdp", Repo: "fd"},
		},
		{
			name: "string owner/repo format - jqlang/jq",
			json: `"jqlang/jq"`,
			want: &Package{Owner: "jqlang", Repo: "jq"},
		},

		// Registry format strings with 3+ segments - auto-parsed to Owner+Repo
		{
			name: "string owner/repo/sub format - kubernetes/kubernetes/kubectl",
			json: `"kubernetes/kubernetes/kubectl"`,
			want: &Package{Owner: "kubernetes", Repo: "kubernetes/kubectl"},
		},
		{
			name: "string owner/repo/sub format - a/b/c",
			json: `"a/b/c"`,
			want: &Package{Owner: "a", Repo: "b/c"},
		},

		// Name format strings (with dots) - stored as Name
		{
			name: "string with go package path",
			json: `"golang.org/x/tools/gopls"`,
			want: &Package{Name: "golang.org/x/tools/gopls"},
		},
		{
			name: "string with domain",
			json: `"github.com/user/repo"`,
			want: &Package{Name: "github.com/user/repo"},
		},
		{
			name: "string with simple name (no slash)",
			json: `"ripgrep"`,
			want: &Package{Name: "ripgrep"},
		},
		{
			name: "string with @scope npm package",
			json: `"@biomejs/biome"`,
			want: &Package{Name: "@biomejs/biome"},
		},

		// Object format
		{
			name: "object with owner/repo",
			json: `{"owner": "BurntSushi", "repo": "ripgrep"}`,
			want: &Package{Owner: "BurntSushi", Repo: "ripgrep"},
		},
		{
			name: "object with name",
			json: `{"name": "golang.org/x/tools/gopls"}`,
			want: &Package{Name: "golang.org/x/tools/gopls"},
		},

		// Error cases
		{
			name:    "invalid json",
			json:    `{invalid}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got Package
			err := got.UnmarshalJSON([]byte(tt.json))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, &got)
		})
	}
}

func TestToolSetSpec_Dependencies(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		spec *ToolSetSpec
		want []Ref
	}{
		{
			name: "installerRef only",
			spec: &ToolSetSpec{
				InstallerRef: "aqua",
				Tools:        map[string]ToolItem{"rg": {Version: "14.0.0"}},
			},
			want: []Ref{{Kind: KindInstaller, Name: "aqua"}},
		},
		{
			name: "with repositoryRef",
			spec: &ToolSetSpec{
				InstallerRef:  "helm",
				RepositoryRef: "bitnami",
				Tools:         map[string]ToolItem{"nginx": {Version: "1.0.0"}},
			},
			want: []Ref{
				{Kind: KindInstaller, Name: "helm"},
				{Kind: KindInstallerRepository, Name: "bitnami"},
			},
		},
		{
			name: "runtimeRef only",
			spec: &ToolSetSpec{
				RuntimeRef: "go",
				Tools:      map[string]ToolItem{"gopls": {Version: "v0.17.1"}},
			},
			want: []Ref{{Kind: KindRuntime, Name: "go"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.spec.Dependencies()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestToolSet_Expand_CopiesArgs(t *testing.T) {
	t.Parallel()
	ts := &ToolSet{
		BaseResource: BaseResource{
			APIVersion:   GroupVersion,
			ResourceKind: KindToolSet,
			Metadata:     Metadata{Name: "uv-tools"},
		},
		ToolSetSpec: &ToolSetSpec{
			RuntimeRef: "uv",
			Tools: map[string]ToolItem{
				"ansible": {
					Package: &Package{Name: "ansible"},
					Version: "13.3.0",
					Args:    []string{"--with-executables-from", "ansible-core"},
				},
				"black": {
					Package: &Package{Name: "black"},
					Version: "24.10.0",
				},
			},
		},
	}

	resources, err := ts.Expand()
	require.NoError(t, err)
	require.Len(t, resources, 2)

	for _, r := range resources {
		tool := r.(*Tool)
		switch tool.Name() {
		case "ansible":
			assert.Equal(t, []string{"--with-executables-from", "ansible-core"}, tool.ToolSpec.Args)
		case "black":
			assert.Nil(t, tool.ToolSpec.Args)
		default:
			t.Errorf("unexpected tool: %s", tool.Name())
		}
	}
}

// Regression: ToolItem.SHA must propagate into the expanded Tool spec.
// Without this, a sha-pinned tool declared inside a ToolSet would silently
// lose the SHA at expansion time and resolve to @latest.
func TestToolSet_Expand_CopiesSHA(t *testing.T) {
	t.Parallel()
	const sha = "0123456789abcdef0123456789abcdef01234567"
	ts := &ToolSet{
		BaseResource: BaseResource{
			APIVersion:   GroupVersion,
			ResourceKind: KindToolSet,
			Metadata:     Metadata{Name: "go-tools"},
		},
		ToolSetSpec: &ToolSetSpec{
			RuntimeRef: "go",
			Tools: map[string]ToolItem{
				"gopls": {
					Package: &Package{Name: "golang.org/x/tools/gopls"},
					SHA:     sha,
				},
			},
		},
	}

	resources, err := ts.Expand()
	require.NoError(t, err)
	require.Len(t, resources, 1)
	tool := resources[0].(*Tool)
	assert.Equal(t, sha, tool.ToolSpec.SHA, "ToolItem.SHA must flow into expanded ToolSpec.SHA")
	assert.Empty(t, tool.ToolSpec.Version, "version stays empty when sha is set")
}

func TestToolSet_Expand_WithRepositoryRef(t *testing.T) {
	t.Parallel()
	ts := &ToolSet{
		BaseResource: BaseResource{
			APIVersion:   GroupVersion,
			ResourceKind: KindToolSet,
			Metadata:     Metadata{Name: "helm-tools"},
		},
		ToolSetSpec: &ToolSetSpec{
			InstallerRef:  "helm",
			RepositoryRef: "bitnami",
			Tools: map[string]ToolItem{
				"nginx": {
					Version: "1.0.0",
					Package: &Package{Name: "bitnami/nginx"},
				},
			},
		},
	}

	resources, err := ts.Expand()
	require.NoError(t, err)
	require.Len(t, resources, 1)

	tool := resources[0].(*Tool)
	assert.Equal(t, "nginx", tool.Name())
	assert.Equal(t, "helm", tool.ToolSpec.InstallerRef)
	assert.Equal(t, "bitnami", tool.ToolSpec.RepositoryRef)
	assert.Equal(t, "1.0.0", tool.ToolSpec.Version)
}

func TestIsRegistryFormat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		want  bool
	}{
		// Registry format (owner/repo)
		{"cli/cli", true},
		{"BurntSushi/ripgrep", true},
		{"sharkdp/fd", true},
		{"jqlang/jq", true},
		{"user/repo", true},

		// Not registry format - has dots before slash
		{"golang.org/x/tools/gopls", false},
		{"github.com/user/repo", false},
		{"example.com/pkg", false},

		// Registry format - multiple slashes (3+ segment aqua packages)
		{"a/b/c", true},
		{"org/repo/subpkg", true},
		{"kubernetes/kubernetes/kubectl", true},
		{"a/b/c/d", true},

		// Not registry format - no slash
		{"ripgrep", false},
		{"fd", false},
		{"", false},

		// Not registry format - starts with @
		{"@biomejs/biome", false},

		// Edge cases
		{"/repo", false},  // empty owner
		{"owner/", false}, // empty repo
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			got := isRegistryFormat(tt.input)
			assert.Equal(t, tt.want, got, "isRegistryFormat(%q)", tt.input)
		})
	}
}

func TestToolSpec_UnmarshalJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		json    string
		want    ToolSpec
		wantErr bool
	}{
		{
			name: "args as array",
			json: `{"installerRef":"uv","version":"2.0.0","package":{"name":"ansible"},"args":["--with-executables-from","ansible-core"]}`,
			want: ToolSpec{
				InstallerRef: "uv",
				Version:      "2.0.0",
				Package:      &Package{Name: "ansible"},
				Args:         []string{"--with-executables-from", "ansible-core"},
			},
		},
		{
			name: "args as bare string",
			json: `{"runtimeRef":"go","package":{"name":"golang.org/x/tools/gopls"},"args":"--tags=integration"}`,
			want: ToolSpec{
				RuntimeRef: "go",
				Package:    &Package{Name: "golang.org/x/tools/gopls"},
				Args:       []string{"--tags=integration"},
			},
		},
		{
			name: "no args",
			json: `{"installerRef":"aqua","version":"1.0.0"}`,
			want: ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
			},
		},
		{
			name:    "invalid JSON",
			json:    `{bad}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got ToolSpec
			err := got.UnmarshalJSON([]byte(tt.json))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestToolState_MarshalRoundtrip_Commands(t *testing.T) {
	t.Parallel()
	original := &ToolState{
		Version:     "1.0.34",
		VersionKind: VersionLatest,
		SpecVersion: "",
		Commands: &ToolCommandSet{
			CommandSet: CommandSet{
				Install: []string{"curl -fsSL https://example.com/install.sh | sh"},
				Check:   []string{"tool --version"},
				Remove:  []string{"tool uninstall"},
			},
			Update:         []string{"tool update"},
			ResolveVersion: []string{"tool --version | grep -Eo '[0-9]+\\.[0-9]+\\.[0-9]+' | head -n 1"},
		},
		UpdatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}

	data, err := json.Marshal(original)
	require.NoError(t, err)

	var got ToolState
	err = json.Unmarshal(data, &got)
	require.NoError(t, err)

	assert.Equal(t, original.Version, got.Version)
	assert.Equal(t, original.VersionKind, got.VersionKind)
	assert.Equal(t, original.SpecVersion, got.SpecVersion)
	require.NotNil(t, got.Commands)
	assert.Equal(t, original.Commands.Install, got.Commands.Install)
	assert.Equal(t, original.Commands.Update, got.Commands.Update)
	assert.Equal(t, original.Commands.Check, got.Commands.Check)
	assert.Equal(t, original.Commands.Remove, got.Commands.Remove)
	assert.Equal(t, original.Commands.ResolveVersion, got.Commands.ResolveVersion)
}

func TestToolState_MarshalRoundtrip_WithoutCommands(t *testing.T) {
	t.Parallel()
	original := &ToolState{
		InstallerRef: "aqua",
		Version:      "2.0.0",
		VersionKind:  VersionExact,
		SpecVersion:  "2.0.0",
		UpdatedAt:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}

	data, err := json.Marshal(original)
	require.NoError(t, err)

	var got ToolState
	err = json.Unmarshal(data, &got)
	require.NoError(t, err)

	assert.Equal(t, original.InstallerRef, got.InstallerRef)
	assert.Equal(t, original.Version, got.Version)
	assert.Nil(t, got.Commands)
}

// State entries without a SHA pin (the common case) must NOT serialize a
// spurious "sha":"" line — `json:"sha,omitempty"` on ToolState.SHA is what
// guarantees this. Locks the omitempty tag so a future contributor who
// drops it doesn't silently bloat every state.json entry.
func TestToolState_Marshal_OmitsEmptySHA(t *testing.T) {
	t.Parallel()
	st := &ToolState{
		InstallerRef: "go",
		Version:      "v0.16.0",
		VersionKind:  VersionExact,
		SpecVersion:  "v0.16.0",
		RuntimeRef:   "go",
		InstallPath:  "/home/u/go/bin/gopls",
		UpdatedAt:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}

	data, err := json.Marshal(st)
	require.NoError(t, err)
	// Unmarshal to a map and check key absence — substring matching is brittle
	// because another field's value (e.g. "sha256:..." in a checksum) could
	// contain the literal `"sha`.
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	_, present := fields["sha"]
	assert.False(t, present,
		"empty SHA must be omitted from the serialized state to keep non-sha-pinned entries unchanged")
}

// Round-trip a ToolState that has SHA set; confirm the SHA survives marshal+unmarshal
// and that Version stays empty (the exclusivity invariant from Validate).
func TestToolState_MarshalRoundtrip_WithSHA(t *testing.T) {
	t.Parallel()
	original := &ToolState{
		InstallerRef: "go",
		Version:      "",
		SHA:          "0123456789abcdef0123456789abcdef01234567",
		VersionKind:  VersionExact,
		RuntimeRef:   "go",
		UpdatedAt:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}

	data, err := json.Marshal(original)
	require.NoError(t, err)

	var got ToolState
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, original.SHA, got.SHA)
	assert.Empty(t, got.Version)
}

func TestToolSpec_UnmarshalJSON_Commands(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		json    string
		want    ToolSpec
		wantErr bool
	}{
		{
			name: "commands as object with bare strings",
			json: `{"commands":{"install":"curl -fsSL https://example.com/install.sh | sh","update":"tool update","check":"tool --version","remove":"tool uninstall","resolveVersion":"tool --version"}}`,
			want: ToolSpec{
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{
						Install: []string{"curl -fsSL https://example.com/install.sh | sh"},
						Check:   []string{"tool --version"},
						Remove:  []string{"tool uninstall"},
					},
					Update:         []string{"tool update"},
					ResolveVersion: []string{"tool --version"},
				},
			},
		},
		{
			name: "commands as object with arrays",
			json: `{"commands":{"install":["cmd1","cmd2"],"check":["chk"]}}`,
			want: ToolSpec{
				Commands: &ToolCommandSet{
					CommandSet: CommandSet{
						Install: []string{"cmd1", "cmd2"},
						Check:   []string{"chk"},
					},
				},
			},
		},
		{
			name: "no commands (existing pattern)",
			json: `{"installerRef":"aqua","version":"1.0.0"}`,
			want: ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got ToolSpec
			err := got.UnmarshalJSON([]byte(tt.json))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestToolItem_UnmarshalJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		json    string
		want    ToolItem
		wantErr bool
	}{
		{
			name: "args as array",
			json: `{"version":"1.0.0","args":["--flag1","--flag2"]}`,
			want: ToolItem{
				Version: "1.0.0",
				Args:    []string{"--flag1", "--flag2"},
			},
		},
		{
			name: "args as bare string",
			json: `{"version":"2.0.0","args":"--flag"}`,
			want: ToolItem{
				Version: "2.0.0",
				Args:    []string{"--flag"},
			},
		},
		{
			name: "no args",
			json: `{"version":"3.0.0"}`,
			want: ToolItem{
				Version: "3.0.0",
			},
		},
		{
			name: "with package",
			json: `{"version":"1.0.0","package":"BurntSushi/ripgrep","args":"--features=pcre2"}`,
			want: ToolItem{
				Version: "1.0.0",
				Package: &Package{Owner: "BurntSushi", Repo: "ripgrep"},
				Args:    []string{"--features=pcre2"},
			},
		},
		{
			name: "with binaryName",
			json: `{"version":"0.4.4","package":"kubernetes-sigs/krew","binaryName":"kubectl-krew"}`,
			want: ToolItem{
				Version:    "0.4.4",
				Package:    &Package{Owner: "kubernetes-sigs", Repo: "krew"},
				BinaryName: "kubectl-krew",
			},
		},
		{
			name:    "invalid JSON",
			json:    `{bad}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got ToolItem
			err := got.UnmarshalJSON([]byte(tt.json))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestToolSpec_BinaryName_JSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		json string
		want ToolSpec
	}{
		{
			name: "binaryName present",
			json: `{"installerRef":"aqua","version":"0.4.4","package":{"owner":"kubernetes-sigs","repo":"krew"},"binaryName":"kubectl-krew"}`,
			want: ToolSpec{
				InstallerRef: "aqua",
				Version:      "0.4.4",
				Package:      &Package{Owner: "kubernetes-sigs", Repo: "krew"},
				BinaryName:   "kubectl-krew",
			},
		},
		{
			name: "binaryName absent",
			json: `{"installerRef":"aqua","version":"1.0.0"}`,
			want: ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got ToolSpec
			err := got.UnmarshalJSON([]byte(tt.json))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestToolSpec_BinaryName_MarshalRoundtrip(t *testing.T) {
	t.Parallel()
	original := ToolSpec{
		InstallerRef: "aqua",
		Version:      "0.4.4",
		BinaryName:   "kubectl-krew",
	}

	data, err := json.Marshal(original)
	require.NoError(t, err)

	var got ToolSpec
	err = got.UnmarshalJSON(data)
	require.NoError(t, err)
	assert.Equal(t, original.BinaryName, got.BinaryName)
}

func TestToolSet_Expand_BinaryName(t *testing.T) {
	t.Parallel()
	ts := &ToolSet{
		BaseResource: BaseResource{
			APIVersion:   GroupVersion,
			ResourceKind: KindToolSet,
			Metadata:     Metadata{Name: "kube-tools"},
		},
		ToolSetSpec: &ToolSetSpec{
			InstallerRef: "aqua",
			Tools: map[string]ToolItem{
				"krew": {
					Version:    "0.4.4",
					Package:    &Package{Owner: "kubernetes-sigs", Repo: "krew"},
					BinaryName: "kubectl-krew",
				},
				"rg": {
					Version: "14.1.1",
					Package: &Package{Owner: "BurntSushi", Repo: "ripgrep"},
				},
			},
		},
	}

	resources, err := ts.Expand()
	require.NoError(t, err)
	require.Len(t, resources, 2)

	for _, r := range resources {
		tool := r.(*Tool)
		switch tool.Name() {
		case "krew":
			assert.Equal(t, "kubectl-krew", tool.ToolSpec.BinaryName)
		case "rg":
			assert.Empty(t, tool.ToolSpec.BinaryName)
		default:
			t.Errorf("unexpected tool: %s", tool.Name())
		}
	}
}

func TestToolState_GetBinPath(t *testing.T) {
	t.Parallel()
	state := &ToolState{BinPath: "/home/user/.local/bin/kubectl-krew"}
	assert.Equal(t, "/home/user/.local/bin/kubectl-krew", state.GetBinPath())

	emptyState := &ToolState{}
	assert.Empty(t, emptyState.GetBinPath())
}

func TestToolState_BinDirKindOrDefault(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		state *ToolState
		want  BinDirKind
	}{
		{name: "nil receiver defaults to user", state: nil, want: BinDirKindUser},
		{name: "empty field defaults to user", state: &ToolState{}, want: BinDirKindUser},
		{name: "explicit user", state: &ToolState{BinDirKind: BinDirKindUser}, want: BinDirKindUser},
		{name: "explicit system", state: &ToolState{BinDirKind: BinDirKindSystem}, want: BinDirKindSystem},
		{name: "unknown value passes through unchanged", state: &ToolState{BinDirKind: BinDirKind("bogus")}, want: BinDirKind("bogus")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.state.BinDirKindOrDefault())
		})
	}
}

func TestToolState_BinDirKind_JSON(t *testing.T) {
	t.Parallel()

	t.Run("pre-SUB6 state without binDirKind unmarshals to empty and defaults to user", func(t *testing.T) {
		t.Parallel()
		// A representative pre-SUB6 state JSON (no binDirKind key).
		blob := `{"installerRef":"aqua","version":"2.0.0","installPath":"/foo","binPath":"/home/user/.local/bin/foo","versionKind":"exact","updatedAt":"2025-01-01T00:00:00Z"}`
		var got ToolState
		require.NoError(t, json.Unmarshal([]byte(blob), &got))
		assert.Equal(t, BinDirKind(""), got.BinDirKind)
		assert.Equal(t, BinDirKindUser, got.BinDirKindOrDefault())
	})

	t.Run("explicit system unmarshals", func(t *testing.T) {
		t.Parallel()
		blob := `{"installerRef":"aqua","version":"2.0.0","installPath":"/foo","binPath":"/usr/local/bin/foo","versionKind":"exact","binDirKind":"system","updatedAt":"2025-01-01T00:00:00Z"}`
		var got ToolState
		require.NoError(t, json.Unmarshal([]byte(blob), &got))
		assert.Equal(t, BinDirKindSystem, got.BinDirKind)
		assert.Equal(t, BinDirKindSystem, got.BinDirKindOrDefault())
	})

	t.Run("empty BinDirKind is omitted on marshal", func(t *testing.T) {
		t.Parallel()
		st := &ToolState{
			InstallerRef: "aqua",
			Version:      "2.0.0",
			VersionKind:  VersionExact,
			UpdatedAt:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		data, err := json.Marshal(st)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "binDirKind")
	})

	t.Run("explicit BinDirKindSystem is present on marshal", func(t *testing.T) {
		t.Parallel()
		st := &ToolState{
			InstallerRef: "aqua",
			Version:      "2.0.0",
			VersionKind:  VersionExact,
			BinDirKind:   BinDirKindSystem,
			UpdatedAt:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		data, err := json.Marshal(st)
		require.NoError(t, err)
		assert.Contains(t, string(data), `"binDirKind":"system"`)
	})

	t.Run("round-trip preserves user and system", func(t *testing.T) {
		t.Parallel()
		for _, kind := range []BinDirKind{BinDirKindUser, BinDirKindSystem} {
			original := &ToolState{
				InstallerRef: "aqua",
				Version:      "2.0.0",
				VersionKind:  VersionExact,
				BinDirKind:   kind,
				UpdatedAt:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			}
			data, err := json.Marshal(original)
			require.NoError(t, err)
			var got ToolState
			require.NoError(t, json.Unmarshal(data, &got))
			assert.Equal(t, kind, got.BinDirKind)
		}
	})
}

func TestBuildToolFromSetItem(t *testing.T) {
	t.Parallel()

	ts := &ToolSet{
		BaseResource: BaseResource{Metadata: Metadata{Name: "go-tools"}},
		ToolSetSpec: &ToolSetSpec{
			InstallerRef:  "aqua",
			RepositoryRef: "custom-repo",
			RuntimeRef:    "go",
			Tools:         map[string]ToolItem{},
		},
	}

	item := ToolItem{
		Version:    "v0.21.0",
		Package:    &Package{Name: "golang.org/x/tools/gopls"},
		BinaryName: "gopls-bin",
		Args:       []string{"--flag"},
	}

	tool := buildToolFromSetItem(ts, "gopls", item)

	assert.Equal(t, KindTool, tool.Kind())
	assert.Equal(t, "gopls", tool.Name())
	assert.Equal(t, GroupVersion, tool.APIVersion)
	assert.Equal(t, "aqua", tool.ToolSpec.InstallerRef)
	assert.Equal(t, "custom-repo", tool.ToolSpec.RepositoryRef)
	assert.Equal(t, "go", tool.ToolSpec.RuntimeRef)
	assert.Equal(t, "v0.21.0", tool.ToolSpec.Version)
	assert.Equal(t, "golang.org/x/tools/gopls", tool.ToolSpec.Package.Name)
	assert.Equal(t, "gopls-bin", tool.ToolSpec.BinaryName)
	assert.Equal(t, []string{"--flag"}, tool.ToolSpec.Args)
}
