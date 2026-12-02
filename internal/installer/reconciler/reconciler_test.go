package reconciler

import (
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/terassyi/tomei/internal/resource"
)

func TestNew(t *testing.T) {
	t.Parallel()
	r := NewToolReconciler()
	assert.NotNil(t, r)
}

func TestReconciler_Reconcile_Install(t *testing.T) {
	t.Parallel()
	// Tool exists in spec but not in state -> Install
	tools := []*resource.Tool{
		{
			BaseResource: resource.BaseResource{
				APIVersion:   "tomei.terassyi.net/v1beta1",
				ResourceKind: resource.KindTool,
				Metadata:     resource.Metadata{Name: "ripgrep"},
			},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "download",
				Version:      "14.1.1",
			},
		},
	}

	states := make(map[string]*resource.ToolState)

	r := NewToolReconciler()
	actions := r.Reconcile(tools, states)

	require.Len(t, actions, 1)

	assert.Equal(t, resource.ActionInstall, actions[0].Type)
	assert.Equal(t, "ripgrep", actions[0].Name)
}

func TestReconciler_Reconcile_Upgrade(t *testing.T) {
	t.Parallel()
	// Tool exists in both but version differs -> Upgrade
	tools := []*resource.Tool{
		{
			BaseResource: resource.BaseResource{
				APIVersion:   "tomei.terassyi.net/v1beta1",
				ResourceKind: resource.KindTool,
				Metadata:     resource.Metadata{Name: "ripgrep"},
			},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "download",
				Version:      "14.2.0", // New version
			},
		},
	}

	states := map[string]*resource.ToolState{
		"ripgrep": {
			InstallerRef: "download",
			Version:      "14.1.1", // Old version
			VersionKind:  resource.VersionExact,
			SpecVersion:  "14.1.1",
			InstallPath:  "/path/to/rg",
			BinPath:      "/bin/rg",
			UpdatedAt:    time.Now(),
		},
	}

	r := NewToolReconciler()
	actions := r.Reconcile(tools, states)

	require.Len(t, actions, 1)

	assert.Equal(t, resource.ActionUpgrade, actions[0].Type)
	assert.Equal(t, "ripgrep", actions[0].Name)
}

func TestReconciler_Reconcile_Skip(t *testing.T) {
	t.Parallel()
	// Tool exists in both with same version -> Skip (no action)
	tools := []*resource.Tool{
		{
			BaseResource: resource.BaseResource{
				APIVersion:   "tomei.terassyi.net/v1beta1",
				ResourceKind: resource.KindTool,
				Metadata:     resource.Metadata{Name: "ripgrep"},
			},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "download",
				Version:      "14.1.1",
			},
		},
	}

	states := map[string]*resource.ToolState{
		"ripgrep": {
			InstallerRef: "download",
			Version:      "14.1.1", // Same version
			VersionKind:  resource.VersionExact,
			SpecVersion:  "14.1.1",
			InstallPath:  "/path/to/rg",
			BinPath:      "/bin/rg",
			UpdatedAt:    time.Now(),
		},
	}

	r := NewToolReconciler()
	actions := r.Reconcile(tools, states)

	assert.Empty(t, actions) // No actions needed
}

func TestReconciler_Reconcile_Remove(t *testing.T) {
	t.Parallel()
	// Tool exists in state but not in spec -> Remove
	tools := []*resource.Tool{} // Empty spec

	states := map[string]*resource.ToolState{
		"ripgrep": {
			InstallerRef: "download",
			Version:      "14.1.1",
			VersionKind:  resource.VersionExact,
			SpecVersion:  "14.1.1",
			InstallPath:  "/path/to/rg",
			BinPath:      "/bin/rg",
			UpdatedAt:    time.Now(),
		},
	}

	r := NewToolReconciler()
	actions := r.Reconcile(tools, states)

	require.Len(t, actions, 1)

	assert.Equal(t, resource.ActionRemove, actions[0].Type)
	assert.Equal(t, "ripgrep", actions[0].Name)
}

func TestReconciler_Reconcile_MultipleTools(t *testing.T) {
	t.Parallel()
	// Multiple tools with different actions
	tools := []*resource.Tool{
		{
			BaseResource: resource.BaseResource{
				APIVersion:   "tomei.terassyi.net/v1beta1",
				ResourceKind: resource.KindTool,
				Metadata:     resource.Metadata{Name: "ripgrep"},
			},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "download",
				Version:      "14.2.0", // Upgrade
			},
		},
		{
			BaseResource: resource.BaseResource{
				APIVersion:   "tomei.terassyi.net/v1beta1",
				ResourceKind: resource.KindTool,
				Metadata:     resource.Metadata{Name: "fd"},
			},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "download",
				Version:      "9.0.0", // New install
			},
		},
	}

	states := map[string]*resource.ToolState{
		"ripgrep": {
			InstallerRef: "download",
			Version:      "14.1.1",
			VersionKind:  resource.VersionExact,
			SpecVersion:  "14.1.1",
			InstallPath:  "/path/to/rg",
			BinPath:      "/bin/rg",
			UpdatedAt:    time.Now(),
		},
		"bat": {
			InstallerRef: "download",
			Version:      "0.24.0",
			VersionKind:  resource.VersionExact,
			SpecVersion:  "0.24.0",
			InstallPath:  "/path/to/bat",
			BinPath:      "/bin/bat",
			UpdatedAt:    time.Now(),
		},
	}

	r := NewToolReconciler()
	actions := r.Reconcile(tools, states)

	require.Len(t, actions, 3) // Upgrade ripgrep, Install fd, Remove bat

	// Find actions by name
	actionMap := make(map[string]*Action[*resource.Tool, *resource.ToolState])
	for i := range actions {
		actionMap[actions[i].Name] = &actions[i]
	}

	assert.Equal(t, resource.ActionUpgrade, actionMap["ripgrep"].Type)
	assert.Equal(t, resource.ActionInstall, actionMap["fd"].Type)
	assert.Equal(t, resource.ActionRemove, actionMap["bat"].Type)
}

func TestReconciler_Reconcile_Tainted(t *testing.T) {
	t.Parallel()
	// Tool is tainted -> Reinstall (upgrade action)
	tools := []*resource.Tool{
		{
			BaseResource: resource.BaseResource{
				APIVersion:   "tomei.terassyi.net/v1beta1",
				ResourceKind: resource.KindTool,
				Metadata:     resource.Metadata{Name: "ripgrep"},
			},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "download",
				Version:      "14.1.1",
			},
		},
	}

	states := map[string]*resource.ToolState{
		"ripgrep": {
			InstallerRef: "download",
			Version:      "14.1.1", // Same version
			VersionKind:  resource.VersionExact,
			SpecVersion:  "14.1.1",
			InstallPath:  "/path/to/rg",
			BinPath:      "/bin/rg",
			TaintReason:  resource.TaintReasonRuntimeUpgraded,
			UpdatedAt:    time.Now(),
		},
	}

	r := NewToolReconciler()
	actions := r.Reconcile(tools, states)

	require.Len(t, actions, 1)

	assert.Equal(t, resource.ActionUpgrade, actions[0].Type)
	assert.Equal(t, "ripgrep", actions[0].Name)
	assert.Contains(t, actions[0].Reason, "tainted")
}

// --- specVersionChanged unit tests ---

func TestSpecVersionChanged(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		specVersion      string
		stateVersionKind resource.VersionKind
		stateVersion     string
		stateSpecVersion string
		want             bool
	}{
		// VersionExact cases
		{
			name:             "exact: same version",
			specVersion:      "14.1.1",
			stateVersionKind: resource.VersionExact,
			stateVersion:     "14.1.1",
			stateSpecVersion: "14.1.1",
			want:             false,
		},
		{
			name:             "exact: version changed",
			specVersion:      "14.2.0",
			stateVersionKind: resource.VersionExact,
			stateVersion:     "14.1.1",
			stateSpecVersion: "14.1.1",
			want:             true,
		},
		{
			name:             "exact: spec changed to empty (latest)",
			specVersion:      "",
			stateVersionKind: resource.VersionExact,
			stateVersion:     "14.1.1",
			stateSpecVersion: "14.1.1",
			want:             true,
		},

		// VersionLatest cases
		{
			name:             "latest: spec still empty - no change",
			specVersion:      "",
			stateVersionKind: resource.VersionLatest,
			stateVersion:     "2.86.0",
			stateSpecVersion: "",
			want:             false,
		},
		{
			name:             "latest: spec changed to explicit version",
			specVersion:      "2.87.0",
			stateVersionKind: resource.VersionLatest,
			stateVersion:     "2.86.0",
			stateSpecVersion: "",
			want:             true,
		},
		{
			name:             "latest: spec is literal latest - no change",
			specVersion:      "latest",
			stateVersionKind: resource.VersionLatest,
			stateVersion:     "2.86.0",
			stateSpecVersion: "",
			want:             false,
		},
		{
			name:             "latest: spec is literal latest with latest stateSpecVersion - no change",
			specVersion:      "latest",
			stateVersionKind: resource.VersionLatest,
			stateVersion:     "2.86.0",
			stateSpecVersion: "latest",
			want:             false,
		},
		{
			name:             "latest: spec changed to alias",
			specVersion:      "stable",
			stateVersionKind: resource.VersionLatest,
			stateVersion:     "2.86.0",
			stateSpecVersion: "",
			want:             true,
		},

		// VersionAlias cases
		{
			name:             "alias: same alias - no change",
			specVersion:      "stable",
			stateVersionKind: resource.VersionAlias,
			stateVersion:     "1.83.0",
			stateSpecVersion: "stable",
			want:             false,
		},
		{
			name:             "alias: changed to explicit version",
			specVersion:      "1.84.0",
			stateVersionKind: resource.VersionAlias,
			stateVersion:     "1.83.0",
			stateSpecVersion: "stable",
			want:             true,
		},
		{
			name:             "alias: changed to different alias",
			specVersion:      "nightly",
			stateVersionKind: resource.VersionAlias,
			stateVersion:     "1.83.0",
			stateSpecVersion: "stable",
			want:             true,
		},
		{
			name:             "alias: changed to empty (latest)",
			specVersion:      "",
			stateVersionKind: resource.VersionAlias,
			stateVersion:     "1.83.0",
			stateSpecVersion: "stable",
			want:             true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := specVersionChanged(tt.specVersion, tt.stateVersionKind, tt.stateVersion, tt.stateSpecVersion)
			assert.Equal(t, tt.want, got)
		})
	}
}

// --- ToolComparator tests with VersionKind ---

func TestToolComparator_VersionKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		specVersion string
		stateVer    string
		versionKind resource.VersionKind
		specVer     string
		tainted     bool
		wantUpdate  bool
		wantReason  string
	}{
		{
			name:        "exact: same version - no change",
			specVersion: "14.1.1",
			stateVer:    "14.1.1",
			versionKind: resource.VersionExact,
			specVer:     "14.1.1",
			wantUpdate:  false,
		},
		{
			name:        "exact: version changed",
			specVersion: "14.2.0",
			stateVer:    "14.1.1",
			versionKind: resource.VersionExact,
			specVer:     "14.1.1",
			wantUpdate:  true,
			wantReason:  "version changed",
		},
		{
			name:        "exact: tainted triggers update",
			specVersion: "14.1.1",
			stateVer:    "14.1.1",
			versionKind: resource.VersionExact,
			specVer:     "14.1.1",
			tainted:     true,
			wantUpdate:  true,
			wantReason:  "tainted",
		},
		{
			name:        "latest: spec still empty - no change",
			specVersion: "",
			stateVer:    "2.86.0",
			versionKind: resource.VersionLatest,
			specVer:     "",
			wantUpdate:  false,
		},
		{
			name:        "latest: spec is literal latest - no change",
			specVersion: "latest",
			stateVer:    "2.86.0",
			versionKind: resource.VersionLatest,
			specVer:     "",
			wantUpdate:  false,
		},
		{
			name:        "latest: tainted triggers update",
			specVersion: "",
			stateVer:    "2.86.0",
			versionKind: resource.VersionLatest,
			specVer:     "",
			tainted:     true,
			wantUpdate:  true,
			wantReason:  "tainted",
		},
		{
			name:        "latest: spec changed to explicit",
			specVersion: "2.87.0",
			stateVer:    "2.86.0",
			versionKind: resource.VersionLatest,
			specVer:     "",
			wantUpdate:  true,
			wantReason:  "version changed",
		},
		{
			name:        "alias: same alias - no change",
			specVersion: "stable",
			stateVer:    "1.83.0",
			versionKind: resource.VersionAlias,
			specVer:     "stable",
			wantUpdate:  false,
		},
		{
			name:        "alias: changed to explicit",
			specVersion: "1.84.0",
			stateVer:    "1.83.0",
			versionKind: resource.VersionAlias,
			specVer:     "stable",
			wantUpdate:  true,
			wantReason:  "version changed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			comparator := ToolComparator()

			res := &resource.Tool{
				BaseResource: resource.BaseResource{
					Metadata: resource.Metadata{Name: "test"},
				},
				ToolSpec: &resource.ToolSpec{
					InstallerRef: "aqua",
					Version:      tt.specVersion,
				},
			}

			state := &resource.ToolState{
				Version:     tt.stateVer,
				VersionKind: tt.versionKind,
				SpecVersion: tt.specVer,
			}
			if tt.tainted {
				state.TaintReason = resource.TaintReasonSyncUpdate
			}

			needsUpdate, reason := comparator(res, state)
			assert.Equal(t, tt.wantUpdate, needsUpdate)
			if tt.wantReason != "" {
				assert.Contains(t, reason, tt.wantReason)
			}
		})
	}
}

// --- ToolComparator binaryName change tests ---

func TestToolComparator_BinaryNameChanged(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		specBinaryName  string
		stateBinaryName string
		wantUpdate      bool
		wantReason      string
	}{
		{
			name:            "binaryName set where previously unset",
			specBinaryName:  "kubectl-krew",
			stateBinaryName: "",
			wantUpdate:      true,
			wantReason:      "binaryName changed",
		},
		{
			name:            "binaryName unchanged",
			specBinaryName:  "kubectl-krew",
			stateBinaryName: "kubectl-krew",
			wantUpdate:      false,
		},
		{
			name:            "binaryName unset where previously set",
			specBinaryName:  "",
			stateBinaryName: "kubectl-krew",
			wantUpdate:      true,
			wantReason:      "binaryName changed",
		},
		{
			name:            "both empty - no change",
			specBinaryName:  "",
			stateBinaryName: "",
			wantUpdate:      false,
		},
		{
			name:            "binaryName changed to different value",
			specBinaryName:  "new-name",
			stateBinaryName: "old-name",
			wantUpdate:      true,
			wantReason:      "binaryName changed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			comparator := ToolComparator()

			res := &resource.Tool{
				BaseResource: resource.BaseResource{
					Metadata: resource.Metadata{Name: "krew"},
				},
				ToolSpec: &resource.ToolSpec{
					InstallerRef: "aqua",
					Version:      "0.4.4",
					BinaryName:   tt.specBinaryName,
				},
			}

			state := &resource.ToolState{
				Version:     "0.4.4",
				VersionKind: resource.VersionExact,
				SpecVersion: "0.4.4",
				BinaryName:  tt.stateBinaryName,
			}

			needsUpdate, reason := comparator(res, state)
			assert.Equal(t, tt.wantUpdate, needsUpdate)
			if tt.wantReason != "" {
				assert.Contains(t, reason, tt.wantReason)
			}
		})
	}
}

// --- ToolComparator privileged change tests ---

func TestToolComparator_PrivilegedChanged(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		specPrivileged  bool
		statePrivileged bool
		wantUpdate      bool
	}{
		{
			name:            "no change (both false)",
			specPrivileged:  false,
			statePrivileged: false,
			wantUpdate:      false,
		},
		{
			name:            "no change (both true)",
			specPrivileged:  true,
			statePrivileged: true,
			wantUpdate:      false,
		},
		{
			name:            "changed to privileged",
			specPrivileged:  true,
			statePrivileged: false,
			wantUpdate:      true,
		},
		{
			name:            "changed from privileged",
			specPrivileged:  false,
			statePrivileged: true,
			wantUpdate:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			comparator := ToolComparator()

			res := &resource.Tool{
				BaseResource: resource.BaseResource{
					Metadata: resource.Metadata{Name: "homebrew"},
				},
				ToolSpec: &resource.ToolSpec{
					Version:    "4.0.0",
					Privileged: tt.specPrivileged,
					Commands:   &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"echo install"}}},
				},
			}

			state := &resource.ToolState{
				Version:     "4.0.0",
				VersionKind: resource.VersionExact,
				SpecVersion: "4.0.0",
				Privileged:  tt.statePrivileged,
			}

			needsUpdate, reason := comparator(res, state)
			assert.Equal(t, tt.wantUpdate, needsUpdate)
			if tt.wantUpdate {
				assert.Contains(t, reason, "privileged changed")
			}
		})
	}
}

// --- ToolComparator sha (SHA pin) tests ---

// Fixed SHA pair shared by all SHA-comparator tests. Defined once so future
// cases reuse the same "old vs new" identities.
const (
	oldSHA = "0123456789abcdef0123456789abcdef01234567"
	newSHA = "fedcba9876543210fedcba9876543210fedcba98"
)

func TestToolComparator_SHAChanged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		specSHA    string
		stateSHA   string
		wantUpdate bool
		wantReason string
	}{
		{
			name:       "sha unchanged - no update",
			specSHA:    oldSHA,
			stateSHA:   oldSHA,
			wantUpdate: false,
		},
		{
			name:       "sha rotated to new value",
			specSHA:    newSHA,
			stateSHA:   oldSHA,
			wantUpdate: true,
			wantReason: "sha changed: " + oldSHA + " -> " + newSHA,
		},
		{
			// state was sha-pinned, spec clears it — comparator must still
			// surface "sha changed:" so the caller knows the pin is gone
			// (whether or not a version replaces it). The trailing space
			// after "-> " is intentional: spec.SHA is empty.
			name:       "sha cleared (was sha-pinned, spec empty)",
			specSHA:    "",
			stateSHA:   oldSHA,
			wantUpdate: true,
			wantReason: "sha changed: " + oldSHA + " -> ",
		},
		{
			name:       "sha newly set (was version-pinned)",
			specSHA:    newSHA,
			stateSHA:   "",
			wantUpdate: true,
			wantReason: "sha changed:  -> " + newSHA,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			comparator := ToolComparator()

			res := &resource.Tool{
				BaseResource: resource.BaseResource{
					Metadata: resource.Metadata{Name: "gopls"},
				},
				ToolSpec: &resource.ToolSpec{
					RuntimeRef: "go",
					SHA:        tt.specSHA,
					Package:    &resource.Package{Name: "golang.org/x/tools/gopls"},
				},
			}

			state := &resource.ToolState{
				RuntimeRef:  "go",
				SHA:         tt.stateSHA,
				Version:     "",
				VersionKind: resource.VersionExact,
				SpecVersion: "",
			}

			needsUpdate, reason := comparator(res, state)
			assert.Equal(t, tt.wantUpdate, needsUpdate)
			if tt.wantReason != "" {
				assert.Equal(t, tt.wantReason, reason)
			}
		})
	}
}

// TestToolComparator_SHAOrdering pins the precedence of the new SHA branch
// against the existing Version and taint branches. The SHA check runs first;
// when sha differs the reason must be "sha changed:" even if version or taint
// would also fire on their own.
func TestToolComparator_SHAOrdering(t *testing.T) {
	t.Parallel()

	t.Run("sha change wins over version change", func(t *testing.T) {
		t.Parallel()
		comparator := ToolComparator()
		res := &resource.Tool{
			BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "gopls"}},
			ToolSpec: &resource.ToolSpec{
				RuntimeRef: "go",
				SHA:        newSHA,
				Package:    &resource.Package{Name: "golang.org/x/tools/gopls"},
			},
		}
		state := &resource.ToolState{
			RuntimeRef:  "go",
			SHA:         oldSHA,
			Version:     "v0.16.0",
			VersionKind: resource.VersionExact,
			SpecVersion: "v0.16.0",
		}
		needsUpdate, reason := comparator(res, state)
		assert.True(t, needsUpdate)
		assert.True(t, strings.HasPrefix(reason, "sha changed:"),
			"sha branch must short-circuit version branch (got %q)", reason)
	})

	t.Run("sha change wins over taint", func(t *testing.T) {
		t.Parallel()
		comparator := ToolComparator()
		res := &resource.Tool{
			BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: "gopls"}},
			ToolSpec: &resource.ToolSpec{
				RuntimeRef: "go",
				SHA:        newSHA,
				Package:    &resource.Package{Name: "golang.org/x/tools/gopls"},
			},
		}
		state := &resource.ToolState{
			RuntimeRef:  "go",
			SHA:         oldSHA,
			VersionKind: resource.VersionExact,
			TaintReason: resource.TaintReasonRuntimeUpgraded,
		}
		needsUpdate, reason := comparator(res, state)
		assert.True(t, needsUpdate)
		assert.True(t, strings.HasPrefix(reason, "sha changed:"),
			"sha branch must short-circuit taint branch (got %q)", reason)
	})
}

// --- RuntimeComparator tests with VersionKind ---

func TestRuntimeComparator_VersionKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		specVersion string
		stateVer    string
		versionKind resource.VersionKind
		specVer     string
		tainted     bool
		wantUpdate  bool
		wantReason  string
	}{
		{
			name:        "exact: same version - no change",
			specVersion: "1.25.6",
			stateVer:    "1.25.6",
			versionKind: resource.VersionExact,
			specVer:     "1.25.6",
			wantUpdate:  false,
		},
		{
			name:        "exact: version changed",
			specVersion: "1.25.7",
			stateVer:    "1.25.6",
			versionKind: resource.VersionExact,
			specVer:     "1.25.6",
			wantUpdate:  true,
			wantReason:  "version changed",
		},
		{
			name:        "exact: tainted triggers update",
			specVersion: "1.25.6",
			stateVer:    "1.25.6",
			versionKind: resource.VersionExact,
			specVer:     "1.25.6",
			tainted:     true,
			wantUpdate:  true,
			wantReason:  "tainted",
		},
		{
			name:        "alias: same alias - no change",
			specVersion: "stable",
			stateVer:    "1.83.0",
			versionKind: resource.VersionAlias,
			specVer:     "stable",
			wantUpdate:  false,
		},
		{
			name:        "alias: changed to explicit version",
			specVersion: "1.84.0",
			stateVer:    "1.83.0",
			versionKind: resource.VersionAlias,
			specVer:     "stable",
			wantUpdate:  true,
			wantReason:  "version changed",
		},
		{
			name:        "alias: changed to different alias",
			specVersion: "nightly",
			stateVer:    "1.83.0",
			versionKind: resource.VersionAlias,
			specVer:     "stable",
			wantUpdate:  true,
			wantReason:  "version changed",
		},
		{
			name:        "alias: tainted triggers update",
			specVersion: "stable",
			stateVer:    "1.83.0",
			versionKind: resource.VersionAlias,
			specVer:     "stable",
			tainted:     true,
			wantUpdate:  true,
			wantReason:  "tainted",
		},
		// Legacy fake-exact states (#309): the first-install fallback recorded
		// an alias as exact. They are compared as alias against specVersion.
		{
			name:        "fake-exact: same alias - no change",
			specVersion: "stable",
			stateVer:    "stable",
			versionKind: resource.VersionExact,
			specVer:     "stable",
			wantUpdate:  false,
		},
		{
			name:        "fake-exact: changed to different alias",
			specVersion: "nightly",
			stateVer:    "stable",
			versionKind: resource.VersionExact,
			specVer:     "stable",
			wantUpdate:  true,
			wantReason:  "version changed",
		},
		{
			name:        "fake-exact: changed to explicit version",
			specVersion: "1.84.0",
			stateVer:    "stable",
			versionKind: resource.VersionExact,
			specVer:     "stable",
			wantUpdate:  true,
			wantReason:  "version changed",
		},
		{
			// Without a recorded specVersion there is nothing to compare an
			// alias against, so the recorded exact kind is kept (no spurious
			// upgrade).
			name:        "fake-exact without specVersion: same version - no change",
			specVersion: "stable",
			stateVer:    "stable",
			versionKind: resource.VersionExact,
			specVer:     "",
			wantUpdate:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			comparator := RuntimeComparator()

			res := &resource.Runtime{
				BaseResource: resource.BaseResource{
					Metadata: resource.Metadata{Name: "test"},
				},
				// A delegation runtime with resolveVersion: the only kind whose
				// legacy fake-exact state is read as alias (#309).
				RuntimeSpec: &resource.RuntimeSpec{
					Type:    resource.InstallTypeDelegation,
					Version: tt.specVersion,
					Bootstrap: &resource.RuntimeBootstrapSpec{
						ResolveVersion: []string{"rt --version"},
					},
				},
			}

			state := &resource.RuntimeState{
				Type:        resource.InstallTypeDelegation,
				Version:     tt.stateVer,
				VersionKind: tt.versionKind,
				SpecVersion: tt.specVer,
			}
			if tt.tainted {
				state.Taint(resource.TaintReasonUpdateRequested)
			}

			needsUpdate, reason := comparator(res, state)
			assert.Equal(t, tt.wantUpdate, needsUpdate)
			if tt.wantReason != "" {
				assert.Contains(t, reason, tt.wantReason)
			}
		})
	}
}

// --- Property tests for specVersionChanged ---

// Property: VersionExact with same spec and state version → always false
func TestSpecVersionChanged_Property_ExactSameVersion(t *testing.T) {
	t.Parallel()
	f := func(version string) bool {
		if resource.IsLatestVersion(version) {
			return true // skip: latest is VersionLatest, not VersionExact
		}
		return !specVersionChanged(version, resource.VersionExact, version, version)
	}
	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}

// Property: VersionExact with different spec and state version → always true
func TestSpecVersionChanged_Property_ExactDifferentVersion(t *testing.T) {
	t.Parallel()
	f := func(specVersion, stateVersion string) bool {
		if specVersion == stateVersion {
			return true // skip: same version
		}
		return specVersionChanged(specVersion, resource.VersionExact, stateVersion, stateVersion)
	}
	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}

// Property: VersionLatest with empty or "latest" spec → always false (updates driven by --sync)
func TestSpecVersionChanged_Property_LatestStaysEmpty(t *testing.T) {
	t.Parallel()
	f := func(stateVersion string) bool {
		// Both "" and "latest" should be treated as no change
		return !specVersionChanged("", resource.VersionLatest, stateVersion, "") &&
			!specVersionChanged("latest", resource.VersionLatest, stateVersion, "")
	}
	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}

// Property: VersionLatest with non-empty spec → always true (spec changed from latest to explicit)
func TestSpecVersionChanged_Property_LatestToExplicit(t *testing.T) {
	t.Parallel()
	f := func(specVersion, stateVersion string) bool {
		if resource.IsLatestVersion(specVersion) {
			return true // skip: still latest
		}
		return specVersionChanged(specVersion, resource.VersionLatest, stateVersion, "")
	}
	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}

// Property: VersionAlias with same alias → always false
func TestSpecVersionChanged_Property_AliasSameAlias(t *testing.T) {
	t.Parallel()
	f := func(alias, resolvedVersion string) bool {
		if alias == "" {
			return true // skip: empty alias is meaningless
		}
		return !specVersionChanged(alias, resource.VersionAlias, resolvedVersion, alias)
	}
	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}

// Property: VersionAlias with different spec → always true
func TestSpecVersionChanged_Property_AliasDifferentSpec(t *testing.T) {
	t.Parallel()
	f := func(specVersion, stateSpecVersion, stateVersion string) bool {
		if specVersion == stateSpecVersion {
			return true // skip: same alias
		}
		return specVersionChanged(specVersion, resource.VersionAlias, stateVersion, stateSpecVersion)
	}
	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}
