package reconciler

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/internal/resource"
)

// Acceptance tests for ToolInputsDiffer (#313): the single definition of "the
// declared install inputs of a tool changed". It compares installerRef,
// runtimeRef, package (not for the commands pattern), source (explicit
// download only), commands (when either side has them), args and
// repositoryRef, strictly (a field the state did not record compares as
// changed), with nil and empty folding as they do after a JSON round-trip of
// the state. The reason names the field that differs.
//
// The no-drift counterpart built from the real state constructors lives in
// internal/installer/tool (state_inputs_test.go).

func tiTool(spec resource.ToolSpec) *resource.Tool {
	return &resource.Tool{
		BaseResource: resource.BaseResource{APIVersion: resource.GroupVersion, ResourceKind: resource.KindTool, Metadata: resource.Metadata{Name: "t"}},
		ToolSpec:     &spec,
	}
}

// tiRoundTrip returns the state as it is read back from state.json.
func tiRoundTrip(t *testing.T, s *resource.ToolState) *resource.ToolState {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	var out resource.ToolState
	require.NoError(t, json.Unmarshal(b, &out))
	return &out
}

func tiCommands() *resource.ToolCommandSet {
	return &resource.ToolCommandSet{
		CommandSet: resource.CommandSet{
			Install: []string{"curl -fsSL https://example.com/install.sh | sh"},
			Check:   []string{"mytool --version"},
			Remove:  []string{"rm -f ~/.local/bin/mytool"},
		},
		Update:         []string{"mytool self-update"},
		ResolveVersion: []string{"mytool --version"},
	}
}

func tiDownloadSource() *resource.DownloadSource {
	return &resource.DownloadSource{
		URL:         "https://example.com/mytool_1.0.0_linux_amd64.tar.gz",
		Checksum:    &resource.Checksum{Value: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		ArchiveType: "tar.gz",
	}
}

// tiResolvedSource is what the aqua path records as state.Source: resolved
// internally, never declared in the manifest.
func tiResolvedSource() *resource.DownloadSource {
	return &resource.DownloadSource{
		URL:         "https://github.com/cli/cli/releases/download/v2.0.0/gh_2.0.0_linux_amd64.tar.gz",
		ArchiveType: "tar.gz",
		Checksum:    &resource.Checksum{URL: "https://github.com/cli/cli/releases/download/v2.0.0/gh_2.0.0_checksums.txt", Algorithm: "sha256"},
	}
}

// tiPair is a spec and the state its install records, per install pattern.
type tiPair struct {
	spec  resource.ToolSpec
	state resource.ToolState
}

func tiCommandsPair() tiPair {
	return tiPair{
		spec:  resource.ToolSpec{Version: "1.0.0", Commands: tiCommands()},
		state: resource.ToolState{Version: "1.0.0", VersionKind: resource.VersionExact, SpecVersion: "1.0.0", Commands: tiCommands()},
	}
}

func tiRuntimePair() tiPair {
	return tiPair{
		spec:  resource.ToolSpec{RuntimeRef: "uv", Package: &resource.Package{Name: "ansible"}, Args: []string{"--with-executables-from", "ansible-core"}},
		state: resource.ToolState{RuntimeRef: "uv", Package: &resource.Package{Name: "ansible"}, Args: []string{"--with-executables-from", "ansible-core"}, VersionKind: resource.VersionLatest},
	}
}

func tiInstallerPair() tiPair {
	return tiPair{
		spec:  resource.ToolSpec{InstallerRef: "helm", RepositoryRef: "bitnami", Package: &resource.Package{Name: "bitnami/nginx"}, Args: []string{"--devel"}},
		state: resource.ToolState{InstallerRef: "helm", RepositoryRef: "bitnami", Package: &resource.Package{Name: "bitnami/nginx"}, Args: []string{"--devel"}, VersionKind: resource.VersionLatest},
	}
}

func tiAquaPair() tiPair {
	return tiPair{
		spec:  resource.ToolSpec{InstallerRef: resource.InstallerNameAqua, Package: &resource.Package{Owner: "cli", Repo: "cli"}},
		state: resource.ToolState{InstallerRef: resource.InstallerNameAqua, Package: &resource.Package{Owner: "cli", Repo: "cli"}, Source: tiResolvedSource(), Version: "v2.0.0", VersionKind: resource.VersionLatest},
	}
}

func tiDownloadPair() tiPair {
	return tiPair{
		spec:  resource.ToolSpec{InstallerRef: resource.InstallerNameDownload, Version: "1.0.0", Source: tiDownloadSource()},
		state: resource.ToolState{InstallerRef: resource.InstallerNameDownload, Version: "1.0.0", VersionKind: resource.VersionExact, SpecVersion: "1.0.0", Source: tiDownloadSource()},
	}
}

// TestToolInputsDiffer_NoDiffWhenUnchanged: an unchanged manifest never
// differs from the state its install recorded, after a JSON round-trip.
func TestToolInputsDiffer_NoDiffWhenUnchanged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pair func() tiPair
	}{
		{name: "commands", pair: tiCommandsPair},
		{name: "runtimeRef delegation", pair: tiRuntimePair},
		{name: "installer delegation with repositoryRef", pair: tiInstallerPair},
		{name: "aqua (state.Source resolved, spec.Source nil)", pair: tiAquaPair},
		{name: "explicit download", pair: tiDownloadPair},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := tt.pair()
			differ, reason := ToolInputsDiffer(tiTool(p.spec), tiRoundTrip(t, &p.state))
			assert.False(t, differ, "unexpected diff: %s", reason)
			assert.Empty(t, reason)
		})
	}
}

// TestToolInputsDiffer_IgnoresVersionAndTaint: version, sha and taint are
// ToolComparator's, not inputs.
func TestToolInputsDiffer_IgnoresVersionAndTaint(t *testing.T) {
	t.Parallel()
	p := tiAquaPair()
	p.spec.Version = "v3.0.0"
	p.state.Taint(resource.TaintReasonSyncUpdate)
	differ, reason := ToolInputsDiffer(tiTool(p.spec), tiRoundTrip(t, &p.state))
	assert.False(t, differ, "unexpected diff: %s", reason)
}

// TestToolInputsDiffer_FieldDiffers: each declared input that differs from the
// state is a diff whose reason names the field.
func TestToolInputsDiffer_FieldDiffers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pair func() tiPair
		// mutate changes the spec and/or the state of the pair.
		mutate func(p *tiPair)
		// field must appear in the reason.
		field string
	}{
		// installerRef
		{name: "installerRef changed", pair: tiAquaPair, mutate: func(p *tiPair) { p.state.InstallerRef = "aqua-legacy" }, field: "installerRef"},
		{name: "installerRef set, state unrecorded", pair: tiInstallerPair, mutate: func(p *tiPair) { p.state.InstallerRef = "" }, field: "installerRef"},
		{name: "installerRef unset (switch to runtimeRef)", pair: tiRuntimePair, mutate: func(p *tiPair) { p.state.InstallerRef = "uv-installer" }, field: "installerRef"},

		// runtimeRef
		{name: "runtimeRef changed", pair: tiRuntimePair, mutate: func(p *tiPair) { p.state.RuntimeRef = "uv-legacy" }, field: "runtimeRef"},
		{name: "runtimeRef unset in spec", pair: tiInstallerPair, mutate: func(p *tiPair) { p.state.RuntimeRef = "go" }, field: "runtimeRef"},

		// package (not for the commands pattern)
		{name: "registry package changed", pair: tiAquaPair, mutate: func(p *tiPair) { p.state.Package = &resource.Package{Owner: "cli", Repo: "cli-legacy"} }, field: "package"},
		{name: "delegation package changed", pair: tiRuntimePair, mutate: func(p *tiPair) { p.spec.Package = &resource.Package{Name: "ansible-core"} }, field: "package"},
		{name: "package set, state unrecorded", pair: tiInstallerPair, mutate: func(p *tiPair) { p.state.Package = nil }, field: "package"},
		{name: "package unset in spec", pair: tiDownloadPair, mutate: func(p *tiPair) { p.state.Package = &resource.Package{Name: "mytool"} }, field: "package"},

		// source (explicit download only)
		{name: "source url changed", pair: tiDownloadPair, mutate: func(p *tiPair) {
			p.spec.Source.URL = "https://mirror.example.com/mytool_1.0.0_linux_amd64.tar.gz"
		}, field: "source"},
		{name: "source checksum changed", pair: tiDownloadPair, mutate: func(p *tiPair) {
			p.spec.Source.Checksum = &resource.Checksum{Value: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}
		}, field: "source"},
		{name: "source archiveType changed", pair: tiDownloadPair, mutate: func(p *tiPair) { p.spec.Source.ArchiveType = "zip" }, field: "source"},
		{name: "source set, state unrecorded", pair: tiDownloadPair, mutate: func(p *tiPair) { p.state.Source = nil }, field: "source"},

		// commands (either side non-nil)
		{name: "commands.install changed", pair: tiCommandsPair, mutate: func(p *tiPair) { p.spec.Commands.Install = []string{"brew install mytool"} }, field: "commands"},
		{name: "commands.update changed", pair: tiCommandsPair, mutate: func(p *tiPair) { p.spec.Commands.Update = []string{"brew upgrade mytool"} }, field: "commands"},
		{name: "commands.check changed", pair: tiCommandsPair, mutate: func(p *tiPair) { p.spec.Commands.Check = []string{"command -v mytool"} }, field: "commands"},
		{name: "commands.remove changed", pair: tiCommandsPair, mutate: func(p *tiPair) { p.spec.Commands.Remove = []string{"brew uninstall mytool"} }, field: "commands"},
		{name: "commands.resolveVersion changed", pair: tiCommandsPair, mutate: func(p *tiPair) { p.spec.Commands.ResolveVersion = []string{"github-release:o/mytool:v"} }, field: "commands"},
		{name: "commands set, state has none", pair: tiCommandsPair, mutate: func(p *tiPair) { p.state.Commands = nil }, field: "commands"},
		{name: "commands unset in spec, state has them", pair: tiAquaPair, mutate: func(p *tiPair) { p.state.Commands = tiCommands() }, field: "commands"},

		// args
		{name: "args changed", pair: tiRuntimePair, mutate: func(p *tiPair) { p.spec.Args = []string{"--with", "ansible-lint"} }, field: "args"},
		{name: "args added", pair: tiInstallerPair, mutate: func(p *tiPair) { p.spec.Args = append(p.spec.Args, "--atomic") }, field: "args"},
		{name: "args removed from spec", pair: tiRuntimePair, mutate: func(p *tiPair) { p.spec.Args = nil }, field: "args"},
		{name: "old state without args, spec has args (strict)", pair: tiRuntimePair, mutate: func(p *tiPair) { p.state.Args = nil }, field: "args"},

		// repositoryRef
		{name: "repositoryRef changed", pair: tiInstallerPair, mutate: func(p *tiPair) { p.spec.RepositoryRef = "jetstack" }, field: "repositoryRef"},
		{name: "repositoryRef set, state unrecorded (strict)", pair: tiInstallerPair, mutate: func(p *tiPair) { p.state.RepositoryRef = "" }, field: "repositoryRef"},
		{name: "repositoryRef unset in spec", pair: tiInstallerPair, mutate: func(p *tiPair) { p.spec.RepositoryRef = "" }, field: "repositoryRef"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := tt.pair()
			tt.mutate(&p)
			differ, reason := ToolInputsDiffer(tiTool(p.spec), tiRoundTrip(t, &p.state))
			assert.True(t, differ, "a %s change must be an input diff", tt.field)
			assert.Contains(t, reason, tt.field, "the reason names the field")
		})
	}
}

// TestToolInputsDiffer_NotAnInput: fields that are not inputs of the install
// pattern, and nil vs empty values, do not differ.
func TestToolInputsDiffer_NotAnInput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		pair   func() tiPair
		mutate func(p *tiPair)
	}{
		{name: "commands pattern: package is not an input", pair: tiCommandsPair, mutate: func(p *tiPair) { p.spec.Package = &resource.Package{Name: "mytool"} }},
		{name: "aqua: resolved state.Source with spec.Source nil", pair: tiAquaPair, mutate: func(p *tiPair) {
			p.state.Source = &resource.DownloadSource{URL: "https://github.com/cli/cli/releases/download/v2.1.0/gh_2.1.0_linux_amd64.tar.gz"}
		}},
		{name: "commands.check [] vs nil", pair: tiCommandsPair, mutate: func(p *tiPair) {
			p.spec.Commands.Check = []string{}
			p.state.Commands.Check = nil
		}},
		{name: "commands.update nil vs []", pair: tiCommandsPair, mutate: func(p *tiPair) {
			p.spec.Commands.Update = nil
			p.state.Commands.Update = []string{}
		}},
		{name: "args [] vs nil", pair: tiDownloadPair, mutate: func(p *tiPair) {
			p.spec.Args = []string{}
			p.state.Args = nil
		}},
		{name: "args nil vs []", pair: tiAquaPair, mutate: func(p *tiPair) {
			p.spec.Args = nil
			p.state.Args = []string{}
		}},
		{name: "distinct pointers with equal values", pair: tiDownloadPair, mutate: func(p *tiPair) {
			src := *p.spec.Source
			cs := *src.Checksum
			src.Checksum = &cs
			p.state.Source = &src
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := tt.pair()
			tt.mutate(&p)
			differ, reason := ToolInputsDiffer(tiTool(p.spec), tiRoundTrip(t, &p.state))
			assert.False(t, differ, "unexpected diff: %s", reason)
		})
	}
}

// TestToolInputsDiffer_Privileged (R1 #325): privileged is a declared input of
// the tomei-managed download and registry patterns (it routes the symlink to
// the system bin dir, and buildState records it). For the commands pattern it
// is ToolComparator's (one owner per field), and for installer delegation it
// is ignored (the installer owns the destination; not recorded in state).
func TestToolInputsDiffer_Privileged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		pair      func() tiPair
		specPriv  bool
		statePriv bool
		want      bool
	}{
		{name: "download: privileged set", pair: tiDownloadPair, specPriv: true, statePriv: false, want: true},
		{name: "download: privileged unset", pair: tiDownloadPair, specPriv: false, statePriv: true, want: true},
		{name: "download: privileged equal", pair: tiDownloadPair, specPriv: true, statePriv: true, want: false},
		{name: "aqua: privileged set", pair: tiAquaPair, specPriv: true, statePriv: false, want: true},
		{name: "aqua: privileged unset", pair: tiAquaPair, specPriv: false, statePriv: true, want: true},
		{name: "aqua: privileged equal", pair: tiAquaPair, specPriv: true, statePriv: true, want: false},
		{name: "commands: privileged flip is ToolComparator's", pair: tiCommandsPair, specPriv: true, statePriv: false, want: false},
		{name: "installer delegation: privileged ignored", pair: tiInstallerPair, specPriv: true, statePriv: false, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := tt.pair()
			p.spec.Privileged, p.state.Privileged = tt.specPriv, tt.statePriv
			differ, reason := ToolInputsDiffer(tiTool(p.spec), tiRoundTrip(t, &p.state))
			assert.Equal(t, tt.want, differ, "reason: %s", reason)
			if tt.want {
				assert.Contains(t, reason, "privileged", "the reason names the field")
			}
		})
	}

	// The commands-pattern flip is still caught, by ToolComparator.
	p := tiCommandsPair()
	p.spec.Privileged = true
	changed, reason := ToolComparator()(tiTool(p.spec), tiRoundTrip(t, &p.state))
	assert.True(t, changed)
	assert.Contains(t, reason, "privileged")
}
