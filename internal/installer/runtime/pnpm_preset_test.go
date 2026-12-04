package runtime_test

// Acceptance tests for presets/node #PnpmRuntime (#304): the preset as
// written in cuemodule/presets/node/node.cue is evaluated with the config
// loader (vendored, CUE_REGISTRY=none) and installed with the runtime
// Installer, which runs its bootstrap through internal/installer/command
// (" && "-joined, {{.Version}}/{{.InstallDir}} templating, `sh -c`, spec env
// expanded with ~), then check, binDir linking and resolveVersion, as
// `tomei apply` does.
//
// The network-facing pieces are stubs on PATH (testdata/pnpmstub): curl serves
// a stub install.sh, which lays out a stub pnpm the way the real pnpm
// installer does for the target major (10: top-level $PNPM_HOME/pnpm; 11+:
// $PNPM_HOME/bin/ and the top-level pnpm/pnpx/pn/pnx removed). See the stub
// headers for the modeled behaviors and the issue #304 findings they come
// from. HOME is a temporary directory, so PNPM_HOME is
// $HOME/.local/share/pnpm inside it.
//
// P-1' (after every successful bootstrap): $PNPM_HOME/pnpm and pnpx run the
// target version, $PNPM_HOME/node runs, `pnpm add -g` puts bins into
// $PNPM_HOME, no pnpm/pn/pnx copy of the other layout remains and no
// *.tomei-old is left. A failed bootstrap returns an error and leaves the
// previous layout as it was.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/terassyi/tomei/cuemodule"
	"github.com/terassyi/tomei/internal/config"
	"github.com/terassyi/tomei/internal/installer/command"
	"github.com/terassyi/tomei/internal/installer/executor"
	rtinstaller "github.com/terassyi/tomei/internal/installer/runtime"
	"github.com/terassyi/tomei/internal/resource"
)

const (
	// pnpmStubLatest is what the stub install.sh installs for "latest".
	pnpmStubLatest = "12.14.0"
	// pnpmStubLatest10 is what the stub install.sh installs for "latest-10".
	pnpmStubLatest10 = "10.29.3"
	// pnpmStubNode is what the stub node prints (stub `env use --global lts`).
	pnpmStubNode = "v24.0.0"
)

// pnpmCopies are the pnpm entry points the installers write.
var pnpmCopies = []string{"pnpm", "pnpx", "pn", "pnx"}

// pnpmTestEnv is one isolated home with the stubs on PATH.
type pnpmTestEnv struct {
	home        string
	pnpmHome    string
	stubs       string
	ctl         string
	runtimesDir string
}

func newPnpmTestEnv(t *testing.T) *pnpmTestEnv {
	t.Helper()
	base := t.TempDir()
	e := &pnpmTestEnv{
		home:        filepath.Join(base, "home"),
		stubs:       filepath.Join(base, "stubs"),
		ctl:         filepath.Join(base, "ctl"),
		runtimesDir: filepath.Join(base, "runtimes"),
	}
	e.pnpmHome = filepath.Join(e.home, ".local", "share", "pnpm")
	for _, d := range []string{e.home, e.stubs, e.ctl, e.runtimesDir, filepath.Join(base, "tmp")} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	for _, f := range []string{"curl", "install.sh", "pnpm.tmpl"} {
		data, err := os.ReadFile(filepath.Join("testdata", "pnpmstub", f))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(e.stubs, f), data, 0o755))
	}

	t.Setenv("HOME", e.home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(e.home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(e.home, ".local", "share"))
	t.Setenv("TMPDIR", filepath.Join(base, "tmp"))
	t.Setenv("PATH", e.stubs+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TOMEI_PNPM_STUB_DIR", e.stubs)
	t.Setenv("TOMEI_PNPM_STUB_CTL", e.ctl)
	// The host's pnpm settings must not leak into the stubs (empty = unset).
	t.Setenv("PNPM_HOME", "")
	t.Setenv("pnpm_config_global_bin_dir", "")
	t.Setenv("npm_config_global_bin_dir", "")
	return e
}

// control creates (or removes, with content "") a stub control file.
func (e *pnpmTestEnv) control(t *testing.T, name, content string) {
	t.Helper()
	p := filepath.Join(e.ctl, name)
	if content == "" {
		require.NoError(t, os.RemoveAll(p))
		return
	}
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
}

// loadPnpmRuntime evaluates `node.#PnpmRuntime & {spec: version: <version>}`
// from the preset source in cuemodule/presets/node with the config loader,
// vendored into cue.mod/pkg (CUE_REGISTRY=none, no network).
func loadPnpmRuntime(t *testing.T, version string) *resource.Runtime {
	t.Helper()
	dir := t.TempDir()
	write := func(rel string, data []byte) {
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, data, 0o644))
	}
	preset, err := os.ReadFile(filepath.Join("..", "..", "..", "cuemodule", "presets", "node", "node.cue"))
	require.NoError(t, err)
	write("cue.mod/module.cue", []byte("module: \"manifests.local@v0\"\nlanguage: version: \"v0.9.0\"\n"))
	write("cue.mod/pkg/tomei.terassyi.net/schema/schema.cue", []byte(cuemodule.SchemaCUE))
	write("cue.mod/pkg/tomei.terassyi.net/presets/node/node.cue", preset)
	write("tools.cue", []byte(`package tomei

import "tomei.terassyi.net/presets/node"

pnpmRuntime: node.#PnpmRuntime & {spec: version: "`+version+`"}
`))
	t.Setenv("CUE_REGISTRY", "none")

	resources, err := config.NewLoader(nil).Load(dir)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	rt, ok := resources[0].(*resource.Runtime)
	require.True(t, ok, "want a Runtime, got %T", resources[0])
	return rt
}

// installPreset runs the preset for version through the runtime Installer
// with the given reconciler action (install for a new runtime, upgrade for any
// spec change or --update-runtimes, reinstall for a taint).
func (e *pnpmTestEnv) installPreset(t *testing.T, version string, action resource.ActionType) (*resource.Runtime, *resource.RuntimeState, error) {
	t.Helper()
	rt := loadPnpmRuntime(t, version)
	ctx := executor.WithAction(context.Background(), action)
	st, err := rtinstaller.NewInstaller(nil, e.runtimesDir).Install(ctx, rt, "pnpm")
	return rt, st, err
}

// sh runs script with extra environment variables (on top of the test env).
func (e *pnpmTestEnv) sh(t *testing.T, script string, env ...string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "PNPM_HOME="+e.pnpmHome)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "pre-state script failed: %s\n%s", script, out)
}

// Pre-states, built with the same stubs.

// pre10 is pnpm <version> (10.x) as the current preset leaves it: installer,
// `env use --global lts` (node/npm/npx top-level), and a tool added under 10.
func (e *pnpmTestEnv) pre10(t *testing.T, version string) {
	t.Helper()
	e.sh(t, `sh "$TOMEI_PNPM_STUB_DIR/install.sh" && "$PNPM_HOME/pnpm" env use --global lts && PATH="$PNPM_HOME:$PATH" "$PNPM_HOME/pnpm" add -g cowsay@1.5.0`,
		"PNPM_VERSION="+version)
	e.resetLogs(t)
}

// pre12 is pnpm <version> (11+) as the fixed preset is to leave it: bin/
// layout, top-level pnpm/pnpx links into bin/, node and a tool top-level
// (global-bin-dir = $PNPM_HOME).
func (e *pnpmTestEnv) pre12(t *testing.T, version string) {
	t.Helper()
	// The installer runs without pnpm_config_global_bin_dir (the 11+
	// installer honors it, B1); env use and add -g run with it.
	e.sh(t, `sh "$TOMEI_PNPM_STUB_DIR/install.sh" && ln -s bin/pnpm "$PNPM_HOME/pnpm" && ln -s bin/pnpx "$PNPM_HOME/pnpx" && pnpm_config_global_bin_dir="$PNPM_HOME" "$PNPM_HOME/pnpm" env use --global lts && PATH="$PNPM_HOME:$PATH" pnpm_config_global_bin_dir="$PNPM_HOME" "$PNPM_HOME/pnpm" add -g cowsay@1.5.0`,
		"PNPM_VERSION="+version)
	e.resetLogs(t)
}

// preHybrid is W4: pnpm 10 installed by the current preset, then replaced by
// pnpm 12 through `self-update` (current preset with latest +
// --update-runtimes, or by hand): top-level regular pn/pnpm/pnpx/pnx of 12,
// no bin/, node and the 10 tool top-level.
func (e *pnpmTestEnv) preHybrid(t *testing.T) {
	t.Helper()
	e.pre10(t, "10.29.3")
	for _, n := range pnpmCopies {
		e.sh(t, `sed "s/@VERSION@/12.10.0/g" "$TOMEI_PNPM_STUB_DIR/pnpm.tmpl" >"$PNPM_HOME/$N.new" && chmod 755 "$PNPM_HOME/$N.new" && mv -f "$PNPM_HOME/$N.new" "$PNPM_HOME/$N"`,
			"N="+n)
	}
}

// preFailedLatest is what the current preset leaves after a failed fresh
// install of latest (#304): the 12 installer ran (bin/{pn,pnpm,pnpx,pnx}),
// then `$PNPM_HOME/pnpm env use` failed; no top-level pnpm, no node, no state.
func (e *pnpmTestEnv) preFailedLatest(t *testing.T) {
	t.Helper()
	e.sh(t, `sh "$TOMEI_PNPM_STUB_DIR/install.sh"`, "PNPM_VERSION=latest")
	e.resetLogs(t)
}

func (e *pnpmTestEnv) resetLogs(t *testing.T) {
	t.Helper()
	e.control(t, "install.log", "")
	e.control(t, "curl.log", "")
}

// run runs a pnpm-home binary directly (not through PATH) and returns its
// trimmed stdout.
func (e *pnpmTestEnv) run(t *testing.T, rel string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(filepath.Join(e.pnpmHome, rel), args...)
	cmd.Env = append(os.Environ(), "PNPM_HOME="+e.pnpmHome)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func major(version string) string {
	m, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), ".")
	return m
}

func isLegacyMajor(version string) bool {
	switch major(version) {
	case "10", "9", "8":
		return true
	}
	return false
}

func lstatMissing(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err == nil {
		return false
	}
	require.ErrorIs(t, err, fs.ErrNotExist)
	return true
}

func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	require.NoError(t, err, "resolve %s", p)
	return r
}

// assertP1 asserts P-1' for target (the version the installer laid out).
func (e *pnpmTestEnv) assertP1(t *testing.T, target string) {
	t.Helper()
	for _, n := range []string{"pnpm", "pnpx"} {
		out, err := e.run(t, n, "--version")
		if assert.NoError(t, err, "$PNPM_HOME/%s must run", n) {
			assert.Equal(t, target, out, "$PNPM_HOME/%s --version", n)
		}
	}
	out, err := e.run(t, "node", "--version")
	if assert.NoError(t, err, "$PNPM_HOME/node must run") {
		assert.Equal(t, pnpmStubNode, out, "$PNPM_HOME/node --version")
	}

	bin := filepath.Join(e.pnpmHome, "bin")
	if isLegacyMajor(target) {
		info, err := os.Lstat(filepath.Join(e.pnpmHome, "pnpm"))
		if assert.NoError(t, err) {
			assert.True(t, info.Mode().IsRegular(), "10.x: $PNPM_HOME/pnpm is the installer's regular file")
		}
		for _, n := range pnpmCopies {
			assert.True(t, lstatMissing(t, filepath.Join(bin, n)), "10.x: no 11+ copy bin/%s may remain", n)
		}
		for _, n := range []string{"pn", "pnx"} {
			assert.True(t, lstatMissing(t, filepath.Join(e.pnpmHome, n)), "10.x: no 11+ top-level %s may remain (W5)", n)
		}
	} else {
		for _, n := range []string{"pnpm", "pnpx"} {
			top := filepath.Join(e.pnpmHome, n)
			info, err := os.Lstat(top)
			require.NoError(t, err, "11+: $PNPM_HOME/%s must exist", n)
			assert.NotZero(t, info.Mode()&os.ModeSymlink, "11+: $PNPM_HOME/%s must be a link into bin/, not a copy", n)
			if _, err := os.Stat(filepath.Join(bin, n)); assert.NoError(t, err, "11+: bin/%s must exist", n) {
				assert.Equal(t, realPath(t, filepath.Join(bin, n)), realPath(t, top), "11+: $PNPM_HOME/%s -> bin/%s", n, n)
			}
		}
		for _, n := range []string{"pn", "pnx"} {
			top := filepath.Join(e.pnpmHome, n)
			info, err := os.Lstat(top)
			if err != nil {
				continue
			}
			assert.NotZero(t, info.Mode()&os.ModeSymlink, "11+: a top-level %s must not be a regular (older) copy", n)
		}
	}

	for _, dir := range []string{e.pnpmHome, bin} {
		left, err := filepath.Glob(filepath.Join(dir, "*.tomei-old"))
		require.NoError(t, err)
		assert.Empty(t, left, "*.tomei-old must be cleaned up after a successful bootstrap")
	}
}

// assertRequested asserts that the bootstrap ran install.sh, last with
// PNPM_VERSION=version.
func (e *pnpmTestEnv) assertRequested(t *testing.T, version string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.ctl, "install.log"))
	require.NoError(t, err, "bootstrap must run install.sh")
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	assert.Equal(t, version, lines[len(lines)-1], "install.sh must get PNPM_VERSION={{.Version}}")
}

// assertGlobalBinDir runs the preset's tool install command the way the tool
// installer does (runtime state env, PATH = binDir first) and asserts that the
// bin lands in $PNPM_HOME, the runtime's toolBinPath.
func (e *pnpmTestEnv) assertGlobalBinDir(t *testing.T, rt *resource.Runtime, st *resource.RuntimeState) {
	t.Helper()
	env := maps.Clone(st.Env)
	if env == nil {
		env = map[string]string{}
	}
	env["PATH"] = st.BinDir + string(os.PathListSeparator) + os.Getenv("PATH")
	err := command.NewExecutor("").ExecuteWithEnv(context.Background(), rt.RuntimeSpec.Commands.Install,
		command.Vars{Package: "newtool", Version: "1.0.0", Name: "newtool"}, env)
	require.NoError(t, err, "`pnpm add -g` with the runtime env must succeed")
	_, err = os.Stat(filepath.Join(e.pnpmHome, "newtool"))
	require.NoError(t, err, "a global bin must land in $PNPM_HOME (toolBinPath)")
	assert.True(t, lstatMissing(t, filepath.Join(e.pnpmHome, "bin", "newtool")), "a global bin must not land in bin/ (off PATH)")
}

// snapshot records every entry under $PNPM_HOME: a regular file by content, a
// directory, a symlink by what it resolves to (not by its spelling).
func (e *pnpmTestEnv) snapshot(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	if lstatMissing(t, e.pnpmHome) {
		return out
	}
	err := filepath.WalkDir(e.pnpmHome, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(e.pnpmHome, p)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			if r, err := filepath.EvalSymlinks(p); err == nil {
				out[rel] = "link -> " + r
			} else {
				target, _ := os.Readlink(p)
				out[rel] = "dangling -> " + target
			}
		case d.IsDir():
			out[rel] = "dir"
		default:
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = "file " + string(data)
		}
		return nil
	})
	require.NoError(t, err)
	return out
}

type pnpmPreState int

const (
	preNone pnpmPreState = iota
	pre10_29_3
	pre12_14_0
	preHybridW4
	preFailedLatest
)

func (e *pnpmTestEnv) setup(t *testing.T, pre pnpmPreState) {
	t.Helper()
	switch pre {
	case preNone:
	case pre10_29_3:
		e.pre10(t, "10.29.3")
	case pre12_14_0:
		e.pre12(t, "12.14.0")
	case preHybridW4:
		e.preHybrid(t)
	case preFailedLatest:
		e.preFailedLatest(t)
	}
}

// TestPnpmPreset_Bootstrap runs the preset's bootstrap from each pre-state
// to each target and checks P-1'.
func TestPnpmPreset_Bootstrap(t *testing.T) {
	tests := []struct {
		name    string
		pre     pnpmPreState
		version string
		action  resource.ActionType
		// installed is what the stub installer lays out for version.
		installed string
		// keepTool: the tool installed in the pre-state still runs.
		keepTool bool
		// npmGBD: the user's environment sets npm_config_global_bin_dir
		// ($PNPM_HOME, not on PATH), which the 11+ installer honors too.
		npmGBD bool
	}{
		{name: "fresh 10.29.3", pre: preNone, version: "10.29.3", action: resource.ActionInstall, installed: "10.29.3"},
		{name: "fresh 12.14.0", pre: preNone, version: "12.14.0", action: resource.ActionInstall, installed: "12.14.0"},
		{name: "fresh latest (12 layout)", pre: preNone, version: "latest", action: resource.ActionInstall, installed: pnpmStubLatest},
		{name: "fresh latest-10 (10 layout)", pre: preNone, version: "latest-10", action: resource.ActionInstall, installed: pnpmStubLatest10},
		{name: "10.29.3 -> 12.14.0", pre: pre10_29_3, version: "12.14.0", action: resource.ActionUpgrade, installed: "12.14.0", keepTool: true},
		{name: "12.14.0 -> 10.29.3", pre: pre12_14_0, version: "10.29.3", action: resource.ActionUpgrade, installed: "10.29.3", keepTool: true},
		{name: "12.14.0 -> 12.14.0 rerun", pre: pre12_14_0, version: "12.14.0", action: resource.ActionReinstall, installed: "12.14.0", keepTool: true},
		{name: "10.29.3 -> latest (--update-runtimes)", pre: pre10_29_3, version: "latest", action: resource.ActionUpgrade, installed: pnpmStubLatest, keepTool: true},
		{name: "hybrid W4 -> 12.14.0", pre: preHybridW4, version: "12.14.0", action: resource.ActionUpgrade, installed: "12.14.0", keepTool: true},
		{name: "hybrid W4 -> 10.29.3 (W5)", pre: preHybridW4, version: "10.29.3", action: resource.ActionUpgrade, installed: "10.29.3", keepTool: true},
		{name: "failed fresh latest -> latest", pre: preFailedLatest, version: "latest", action: resource.ActionInstall, installed: pnpmStubLatest},
		{name: "failed fresh latest -> 10.29.3", pre: preFailedLatest, version: "10.29.3", action: resource.ActionInstall, installed: "10.29.3"},
		{name: "fresh 12.14.0 with npm_config_global_bin_dir set", pre: preNone, version: "12.14.0", action: resource.ActionInstall, installed: "12.14.0", npmGBD: true},
		{name: "10.29.3 -> 12.14.0 with npm_config_global_bin_dir set", pre: pre10_29_3, version: "12.14.0", action: resource.ActionUpgrade, installed: "12.14.0", keepTool: true, npmGBD: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newPnpmTestEnv(t)
			e.setup(t, tt.pre)
			if tt.npmGBD {
				t.Setenv("npm_config_global_bin_dir", e.pnpmHome)
			}

			rt, st, err := e.installPreset(t, tt.version, tt.action)
			require.NoError(t, err, "bootstrap must succeed")

			e.assertRequested(t, tt.version)
			e.assertP1(t, tt.installed)
			assert.Equal(t, tt.installed, st.Version, "state records the installed version")
			assert.Equal(t, e.pnpmHome, st.Env["PNPM_HOME"])
			if tt.keepTool {
				out, err := e.run(t, "cowsay")
				if assert.NoError(t, err, "a tool installed before the change must keep running from $PNPM_HOME") {
					assert.Contains(t, out, "cowsay@1.5.0")
				}
			}
			e.assertGlobalBinDir(t, rt, st)
		})
	}
}

// TestPnpmPreset_Chain runs 10 -> 12 -> 10 -> 12 -> latest-10 in one home,
// each step through the preset only: the layout follows the target, not the
// history.
func TestPnpmPreset_Chain(t *testing.T) {
	e := newPnpmTestEnv(t)
	steps := []struct {
		version   string
		action    resource.ActionType
		installed string
	}{
		{"10.29.3", resource.ActionInstall, "10.29.3"},
		{"12.14.0", resource.ActionUpgrade, "12.14.0"},
		{"10.29.3", resource.ActionUpgrade, "10.29.3"},
		{"12.14.0", resource.ActionUpgrade, "12.14.0"},
		{"latest-10", resource.ActionUpgrade, pnpmStubLatest10},
	}
	for i, s := range steps {
		_, st, err := e.installPreset(t, s.version, s.action)
		require.NoError(t, err, "step %d (%s) must succeed", i, s.version)
		e.assertP1(t, s.installed)
		assert.Equal(t, s.installed, st.Version, "step %d", i)
		if t.Failed() {
			t.Fatalf("stopping at step %d (%s)", i, s.version)
		}
	}
}

// TestPnpmPreset_FailureKeepsLayout checks that a failed bootstrap fails
// loudly and leaves the previous layout (files and links) as it was.
func TestPnpmPreset_FailureKeepsLayout(t *testing.T) {
	tests := []struct {
		name     string
		pre      pnpmPreState
		previous string
		version  string
		action   resource.ActionType
		control  string
	}{
		{name: "install.sh fetch fails, 10 layout, install", pre: pre10_29_3, previous: "10.29.3", version: "10.29.3", action: resource.ActionInstall, control: "curl_fail"},
		{name: "install.sh fetch fails, 10 layout -> 12", pre: pre10_29_3, previous: "10.29.3", version: "12.14.0", action: resource.ActionUpgrade, control: "curl_fail"},
		{name: "install.sh fetch fails, 12 layout -> 12 rerun", pre: pre12_14_0, previous: "12.14.0", version: "12.14.0", action: resource.ActionReinstall, control: "curl_fail"},
		{name: "installer fails, 12 layout -> 10", pre: pre12_14_0, previous: "12.14.0", version: "10.29.3", action: resource.ActionUpgrade, control: "install_fail"},
		{name: "installer fails, 12 layout -> 12 rerun", pre: pre12_14_0, previous: "12.14.0", version: "12.14.0", action: resource.ActionReinstall, control: "install_fail"},
		{name: "installer fails, 10 layout -> 12", pre: pre10_29_3, previous: "10.29.3", version: "12.14.0", action: resource.ActionUpgrade, control: "install_fail"},
		{name: "installer installs nothing, 10 layout -> 12", pre: pre10_29_3, previous: "10.29.3", version: "12.14.0", action: resource.ActionUpgrade, control: "install_noop"},
		{name: "installer installs nothing, 10 layout rerun", pre: pre10_29_3, previous: "10.29.3", version: "10.29.3", action: resource.ActionReinstall, control: "install_noop"},
		{name: "installer installs nothing, 10 layout -> latest", pre: pre10_29_3, previous: "10.29.3", version: "latest", action: resource.ActionUpgrade, control: "install_noop"},
		{name: "installer installs nothing, 10 layout -> latest-10", pre: pre10_29_3, previous: "10.29.3", version: "latest-10", action: resource.ActionUpgrade, control: "install_noop"},
		{name: "installer installs nothing, 12 layout -> 10", pre: pre12_14_0, previous: "12.14.0", version: "10.29.3", action: resource.ActionUpgrade, control: "install_noop"},
		// With a 12 layout bin/pnpm survives a no-op installer, so the probe
		// finds a pnpm; the exact-version check is what fails. (A 12.14.0
		// rerun would succeed with the unchanged, already matching layout.)
		{name: "installer installs nothing, 12 layout -> 12.15.0", pre: pre12_14_0, previous: "12.14.0", version: "12.15.0", action: resource.ActionUpgrade, control: "install_noop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newPnpmTestEnv(t)
			e.setup(t, tt.pre)
			before := e.snapshot(t)
			e.control(t, tt.control, "1")

			_, _, err := e.installPreset(t, tt.version, tt.action)
			require.Error(t, err, "a failed install.sh fetch/run must fail the bootstrap")

			assert.Equal(t, before, e.snapshot(t), "the previous layout must be left as it was (restored)")
			e.control(t, tt.control, "")
			e.assertP1(t, tt.previous)
		})
	}
}

// topLevel records every entry directly in $PNPM_HOME except bin/ exactly:
// a regular file by content, a symlink by its target as written, a
// directory as "dir".
func (e *pnpmTestEnv) topLevel(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(e.pnpmHome)
	if errors.Is(err, fs.ErrNotExist) {
		return out
	}
	require.NoError(t, err)
	for _, d := range entries {
		p := filepath.Join(e.pnpmHome, d.Name())
		switch {
		case d.Name() == "bin":
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			require.NoError(t, err)
			out[d.Name()] = "link -> " + target
		case d.IsDir():
			out[d.Name()] = "dir"
		default:
			data, err := os.ReadFile(p)
			require.NoError(t, err)
			out[d.Name()] = fileSummary(data)
		}
	}
	return out
}

// fileSummary identifies a file by content in a short form: the stub pnpm's
// version line when it is one, and a content hash.
func fileSummary(data []byte) string {
	sum := sha256.Sum256(data)
	label := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "v="); ok {
			label = " (stub pnpm " + v + ")"
			break
		}
	}
	return "file " + hex.EncodeToString(sum[:6]) + label
}

// TestPnpmPreset_FailureAfterWriteRestoresTopLevel checks an installer that
// places its entry points and then fails: the rollback removes what it put at
// the top level and puts back exactly what was there before (same entries,
// same types, same link targets as written; nothing where nothing was). A
// stale bin/ left by an 11+ installer is allowed.
func TestPnpmPreset_FailureAfterWriteRestoresTopLevel(t *testing.T) {
	tests := []struct {
		name     string
		pre      pnpmPreState
		previous string // "" = no working pnpm before
		version  string
		action   resource.ActionType
	}{
		{name: "12.14.0 -> 10.29.3", pre: pre12_14_0, previous: "12.14.0", version: "10.29.3", action: resource.ActionUpgrade},
		{name: "10.29.3 -> 12.14.0", pre: pre10_29_3, previous: "10.29.3", version: "12.14.0", action: resource.ActionUpgrade},
		{name: "10.29.3 -> 10.29.3 rerun", pre: pre10_29_3, previous: "10.29.3", version: "10.29.3", action: resource.ActionReinstall},
		{name: "12.14.0 -> 12.14.0 rerun", pre: pre12_14_0, previous: "12.14.0", version: "12.14.0", action: resource.ActionReinstall},
		{name: "hybrid W4 -> 10.29.3", pre: preHybridW4, previous: "12.10.0", version: "10.29.3", action: resource.ActionUpgrade},
		{name: "hybrid W4 -> 12.14.0", pre: preHybridW4, previous: "12.10.0", version: "12.14.0", action: resource.ActionUpgrade},
		{name: "failed fresh latest -> 10.29.3", pre: preFailedLatest, version: "10.29.3", action: resource.ActionInstall},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newPnpmTestEnv(t)
			e.setup(t, tt.pre)
			before := e.topLevel(t)
			e.control(t, "install_fail_after_write", "1")

			_, _, err := e.installPreset(t, tt.version, tt.action)
			require.Error(t, err, "an installer that fails after placing pnpm must fail the bootstrap")

			assert.Equal(t, before, e.topLevel(t), "the top level of $PNPM_HOME must be exactly as before")
			if tt.previous == "" {
				return
			}
			for _, n := range []string{"pnpm", "pnpx"} {
				out, err := e.run(t, n, "--version")
				if assert.NoError(t, err, "$PNPM_HOME/%s must run", n) {
					assert.Equal(t, tt.previous, out, "$PNPM_HOME/%s must run the previous pnpm", n)
				}
			}
			out, err := e.run(t, "node", "--version")
			if assert.NoError(t, err, "$PNPM_HOME/node must run") {
				assert.Equal(t, pnpmStubNode, out)
			}
		})
	}
}

// TestPnpmPreset_MoveAsideFailure checks a move-aside that fails partway
// (mv of pnpx to pnpx.tomei-old fails after pnpm was moved): the bootstrap
// fails before running the installer, and the top level is exactly as before
// (what was moved is put back, nothing that was not backed up is deleted, no
// *.tomei-old is left). A mv wrapper first on PATH fails only for a
// destination ending in /pnpx.tomei-old, so the stub installer's own renames
// are unaffected.
func TestPnpmPreset_MoveAsideFailure(t *testing.T) {
	tests := []struct {
		name    string
		pre     pnpmPreState
		userPnx bool // add the user's own regular pn/pnx at the top level
		version string
	}{
		{name: "12 layout with user pn/pnx -> 10.29.3", pre: pre12_14_0, userPnx: true, version: "10.29.3"},
		{name: "12 layout -> 12.14.0", pre: pre12_14_0, version: "12.14.0"},
		{name: "10 layout -> 12.14.0", pre: pre10_29_3, version: "12.14.0"},
		{name: "10 layout -> 10.29.3", pre: pre10_29_3, version: "10.29.3"},
	}
	realMv, err := exec.LookPath("mv")
	require.NoError(t, err)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newPnpmTestEnv(t)
			e.setup(t, tt.pre)
			if tt.userPnx {
				for _, n := range []string{"pn", "pnx"} {
					require.NoError(t, os.WriteFile(filepath.Join(e.pnpmHome, n), []byte("#!/bin/sh\necho user "+n+"\n"), 0o755))
				}
			}
			before := e.topLevel(t)
			beforeBin := e.snapshot(t)

			wrapDir := t.TempDir()
			wrapper := "#!/bin/sh\n" +
				"for last in \"$@\"; do :; done\n" +
				"case \"$last\" in\n" +
				"*/pnpx.tomei-old) echo \"mv: cannot move to $last: simulated failure\" >&2; exit 1 ;;\n" +
				"esac\n" +
				"exec " + realMv + " \"$@\"\n"
			require.NoError(t, os.WriteFile(filepath.Join(wrapDir, "mv"), []byte(wrapper), 0o755))
			t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			_, _, err := e.installPreset(t, tt.version, resource.ActionUpgrade)
			require.Error(t, err, "a failed move-aside must fail the bootstrap")

			assert.Equal(t, before, e.topLevel(t), "the top level of $PNPM_HOME must be exactly as before")
			assert.Equal(t, beforeBin, e.snapshot(t), "nothing under $PNPM_HOME may change")
			_, err = os.Stat(filepath.Join(e.ctl, "install.log"))
			assert.ErrorIs(t, err, fs.ErrNotExist, "the installer must not run after a failed move-aside")
		})
	}
}

// TestPnpmPreset_ExactVersionMismatch checks that a version spec (exact, or
// a major/minor prefix) the installed pnpm does not match fails the bootstrap
// and leaves the previous layout working where it can be restored.
func TestPnpmPreset_ExactVersionMismatch(t *testing.T) {
	tests := []struct {
		name      string
		pre       pnpmPreState
		version   string
		installed string
		action    resource.ActionType
		// previous is the version whose layout must be working again after
		// the failure; "" when there is none, or when it cannot be restored
		// (an 11+ installer overwrites an 11+ bin/ in place), where only
		// "fails and $PNPM_HOME/pnpm still runs a pnpm" is required.
		previous string
	}{
		{name: "fresh 10.29.3 gets 10.28.0", pre: preNone, version: "10.29.3", installed: "10.28.0", action: resource.ActionInstall},
		{name: "fresh 12.14.0 gets 12.13.0", pre: preNone, version: "12.14.0", installed: "12.13.0", action: resource.ActionInstall},
		{name: "10.29.3 -> 12.14.0 gets 12.13.0", pre: pre10_29_3, version: "12.14.0", installed: "12.13.0", action: resource.ActionUpgrade, previous: "10.29.3"},
		{name: "12.14.0 -> 10.29.3 gets 10.28.0", pre: pre12_14_0, version: "10.29.3", installed: "10.28.0", action: resource.ActionUpgrade, previous: "12.14.0"},
		{name: "12.14.0 -> 12.15.0 gets 12.14.0", pre: pre12_14_0, version: "12.15.0", installed: "12.14.0", action: resource.ActionUpgrade, previous: "12.14.0"},
		{name: "12.14.0 -> 12.15.0 gets 12.13.0 (bin/ overwritten)", pre: pre12_14_0, version: "12.15.0", installed: "12.13.0", action: resource.ActionUpgrade},
		// Bare majors resolved by the installer: the installed version must
		// start with the major on a dot boundary.
		{name: "10.29.3 -> 1 gets 12.14.0 (no prefix match inside a number)", pre: pre10_29_3, version: "1", installed: "12.14.0", action: resource.ActionUpgrade, previous: "10.29.3"},
		{name: "10.29.3 -> 12 gets 11.29.0", pre: pre10_29_3, version: "12", installed: "11.29.0", action: resource.ActionUpgrade, previous: "10.29.3"},
		{name: "12.14.0 -> 10 gets 12.14.0", pre: pre12_14_0, version: "10", installed: "12.14.0", action: resource.ActionUpgrade, previous: "12.14.0"},
		// "X.Y" is rejected by the installer itself ("Invalid pnpm version").
		{name: "10.29.3 -> 12.14 (rejected by the installer)", pre: pre10_29_3, version: "12.14", installed: "12.14.0", action: resource.ActionUpgrade, previous: "10.29.3"},
		{name: "12.14.0 -> 10.29 (rejected by the installer)", pre: pre12_14_0, version: "10.29", installed: "10.29.3", action: resource.ActionUpgrade, previous: "12.14.0"},
		{name: "fresh 12.14 (rejected by the installer)", pre: preNone, version: "12.14", installed: "12.14.0", action: resource.ActionInstall},
		{name: "10.29.3 -> v12.14.0 gets 12.13.0", pre: pre10_29_3, version: "v12.14.0", installed: "12.13.0", action: resource.ActionUpgrade, previous: "10.29.3"},
		{name: "fresh v12.14.0 gets 12.13.0", pre: preNone, version: "v12.14.0", installed: "12.13.0", action: resource.ActionInstall},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newPnpmTestEnv(t)
			e.setup(t, tt.pre)
			before := e.snapshot(t)
			e.control(t, "install_version_override", tt.installed)

			_, _, err := e.installPreset(t, tt.version, tt.action)
			require.Error(t, err, "pnpm %s installed for spec %s must fail the bootstrap", tt.installed, tt.version)
			if tt.pre == preNone {
				return
			}
			e.control(t, "install_version_override", "")
			if tt.previous == "" {
				out, err := e.run(t, "pnpm", "--version")
				require.NoError(t, err, "$PNPM_HOME/pnpm must still run a pnpm")
				assert.NotEmpty(t, out)
				return
			}
			// The previous layout works again: its pnpm/pnpx/node run, no copy of
			// the other layout and no *.tomei-old is left, and everything else
			// outside bin/ (tools, node links) is as it was.
			e.assertP1(t, tt.previous)
			after := e.snapshot(t)
			for rel, v := range before {
				if rel == "bin" || strings.HasPrefix(rel, "bin"+string(filepath.Separator)) {
					continue
				}
				switch rel {
				case "pnpm", "pnpx", "pn", "pnx":
					continue // checked by assertP1 (a link may be re-created)
				}
				assert.Equal(t, v, after[rel], "%s must be left as it was", rel)
			}
		})
	}
}

// TestPnpmPreset_PartialVersion checks bare majors and v-prefixed specs,
// which the installer accepts: the installed version must start with the
// spec (without a leading v) on a dot boundary. "X.Y" is rejected by the
// installer (see TestPnpmPreset_ExactVersionMismatch).
func TestPnpmPreset_PartialVersion(t *testing.T) {
	tests := []struct {
		name      string
		pre       pnpmPreState
		version   string
		installed string
		action    resource.ActionType
	}{
		{name: "fresh 12", pre: preNone, version: "12", installed: "12.14.0", action: resource.ActionInstall},
		{name: "fresh 10", pre: preNone, version: "10", installed: "10.29.3", action: resource.ActionInstall},
		{name: "10.29.3 -> 12", pre: pre10_29_3, version: "12", installed: "12.14.0", action: resource.ActionUpgrade},
		{name: "12.14.0 -> 10", pre: pre12_14_0, version: "10", installed: "10.29.3", action: resource.ActionUpgrade},
		{name: "fresh v12.14.0", pre: preNone, version: "v12.14.0", installed: "12.14.0", action: resource.ActionInstall},
		{name: "fresh v10.29.3", pre: preNone, version: "v10.29.3", installed: "10.29.3", action: resource.ActionInstall},
		{name: "10.29.3 -> v12.14.0", pre: pre10_29_3, version: "v12.14.0", installed: "12.14.0", action: resource.ActionUpgrade},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newPnpmTestEnv(t)
			e.setup(t, tt.pre)

			rt, st, err := e.installPreset(t, tt.version, tt.action)
			require.NoError(t, err, "spec %s with pnpm %s installed must succeed", tt.version, tt.installed)
			e.assertRequested(t, tt.version)
			e.assertP1(t, tt.installed)
			e.assertGlobalBinDir(t, rt, st)
		})
	}
}

// TestPnpmPreset_EnvUseFailure checks that a failing `pnpm env use` fails
// the bootstrap. The new pnpm may stay installed (state is not updated, so
// the next apply runs the bootstrap again), but $PNPM_HOME/pnpm must still
// run a pnpm.
func TestPnpmPreset_EnvUseFailure(t *testing.T) {
	tests := []struct {
		name    string
		pre     pnpmPreState
		version string
		action  resource.ActionType
	}{
		{name: "fresh 12.14.0", pre: preNone, version: "12.14.0", action: resource.ActionInstall},
		{name: "10.29.3 -> 12.14.0", pre: pre10_29_3, version: "12.14.0", action: resource.ActionUpgrade},
		{name: "12.14.0 -> 10.29.3", pre: pre12_14_0, version: "10.29.3", action: resource.ActionUpgrade},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newPnpmTestEnv(t)
			e.setup(t, tt.pre)
			e.control(t, "envuse_fail", "1")

			_, _, err := e.installPreset(t, tt.version, tt.action)
			require.Error(t, err, "a failing `pnpm env use` must fail the bootstrap")

			out, err := e.run(t, "pnpm", "--version")
			require.NoError(t, err, "$PNPM_HOME/pnpm must still run a pnpm")
			assert.NotEmpty(t, out)
		})
	}
}

// TestPnpmPreset_AutoHealLinkFailure checks that a failing auto-heal link
// only warns: the stub makes $PNPM_HOME read-only right after `env use`, so
// the heal's ln fails while everything before it succeeded.
func TestPnpmPreset_AutoHealLinkFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only $PNPM_HOME")
	}
	e := newPnpmTestEnv(t)
	e.preFailedLatest(t)
	e.sh(t, `PATH="$PNPM_HOME/bin:$PATH" "$PNPM_HOME/bin/pnpm" add -g cowsay@1.6.0`)
	t.Cleanup(func() { _ = os.Chmod(e.pnpmHome, 0o755) })
	e.control(t, "envuse_readonly", "1")

	_, st, err := e.installPreset(t, "latest", resource.ActionUpgrade)
	require.NoError(t, err, "a failed auto-heal link must not fail the bootstrap")
	assert.Equal(t, pnpmStubLatest, st.Version)
	require.NoError(t, os.Chmod(e.pnpmHome, 0o755))
	e.assertP1(t, pnpmStubLatest)
	assert.True(t, lstatMissing(t, filepath.Join(e.pnpmHome, "cowsay")), "the heal link could not be created")
}

// TestPnpmPreset_AutoHeal checks the hybrid-state heal: on the 11+ layout,
// every bin/ entry other than pnpm/pnpx/pn/pnx/node without a top-level entry
// gets a top-level link; existing top-level entries are left alone.
func TestPnpmPreset_AutoHeal(t *testing.T) {
	e := newPnpmTestEnv(t)
	e.preFailedLatest(t)
	// Tools added while the global bin dir was bin/ (default of 11+), one of
	// which also has a top-level entry of its own, and an 11+ node in bin/.
	e.sh(t, `"$PNPM_HOME/bin/pnpm" env use --global lts &&
PATH="$PNPM_HOME/bin:$PATH" "$PNPM_HOME/bin/pnpm" add -g cowsay@1.6.0 &&
PATH="$PNPM_HOME/bin:$PATH" "$PNPM_HOME/bin/pnpm" add -g prettier@3.5.3 &&
printf '#!/bin/sh\necho top-level prettier\n' >"$PNPM_HOME/prettier" && chmod 755 "$PNPM_HOME/prettier"`)
	_, err := os.Stat(filepath.Join(e.pnpmHome, "bin", "node"))
	require.NoError(t, err, "pre-state: bin/node")

	_, _, err = e.installPreset(t, "latest", resource.ActionUpgrade)
	require.NoError(t, err)
	e.assertP1(t, pnpmStubLatest)

	cowsay := filepath.Join(e.pnpmHome, "cowsay")
	info, err := os.Lstat(cowsay)
	if assert.NoError(t, err, "bin/cowsay must get a top-level link") {
		assert.NotZero(t, info.Mode()&os.ModeSymlink, "top-level cowsay must be a link")
		assert.Equal(t, realPath(t, filepath.Join(e.pnpmHome, "bin", "cowsay")), realPath(t, cowsay))
	}
	out, err := e.run(t, "prettier")
	if assert.NoError(t, err) {
		assert.Equal(t, "top-level prettier", out, "an existing top-level entry must be left alone")
	}
	// bin/node and the node `env use` links top-level resolve to the same file;
	// the heal must not be what created $PNPM_HOME/node.
	if target, err := os.Readlink(filepath.Join(e.pnpmHome, "node")); assert.NoError(t, err, "$PNPM_HOME/node must be a link") {
		if !filepath.IsAbs(target) {
			target = filepath.Join(e.pnpmHome, target)
		}
		assert.NotEqual(t, filepath.Join(e.pnpmHome, "bin", "node"), filepath.Clean(target),
			"node is excluded from the heal: $PNPM_HOME/node comes from `env use`")
	}
	for _, n := range []string{"pn", "pnx"} {
		assert.True(t, lstatMissing(t, filepath.Join(e.pnpmHome, n)), "%s is excluded from the heal", n)
	}
}
