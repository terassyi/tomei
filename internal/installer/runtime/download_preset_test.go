package runtime_test

// Tests for the presets that download an installer script and run it (#316):
// rust #RustRuntime (rustup), python #UvRuntime (uv) and brew #Homebrew. A
// failed download must fail the install, even when the binary that the
// bootstrap check runs is already there. Before #316 the presets piped curl
// into sh (`curl ... | sh`, `bash -c "$(curl ...)"`), so a failed download ran
// an empty script, which exits 0.
//
// The presets are evaluated from cuemodule/presets with the config loader
// (vendored, CUE_REGISTRY=none). The runtimes are installed with the runtime
// Installer, as `tomei apply` does; the brew commands run through the command
// Executor. curl and the installer scripts are stubs (testdata/dlstub), and
// HOME and TMPDIR are temporary directories.

import (
	"context"
	"os"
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

// dlTestEnv is one isolated home with the stub curl on PATH.
type dlTestEnv struct {
	home        string
	stubs       string
	ctl         string
	tmp         string
	runtimesDir string
}

func newDLTestEnv(t *testing.T) *dlTestEnv {
	t.Helper()
	base := t.TempDir()
	e := &dlTestEnv{
		home:        filepath.Join(base, "home"),
		stubs:       filepath.Join(base, "stubs"),
		ctl:         filepath.Join(base, "ctl"),
		tmp:         filepath.Join(base, "tmp"),
		runtimesDir: filepath.Join(base, "runtimes"),
	}
	for _, d := range []string{e.home, filepath.Join(e.stubs, "served"), e.ctl, e.tmp, e.runtimesDir} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	data, err := os.ReadFile(filepath.Join("testdata", "dlstub", "curl"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(e.stubs, "curl"), data, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(e.ctl, "bins"), nil, 0o644))

	t.Setenv("HOME", e.home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(e.home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(e.home, ".local", "share"))
	t.Setenv("TMPDIR", e.tmp)
	t.Setenv("PATH", e.stubs+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TOMEI_DL_STUB_DIR", e.stubs)
	t.Setenv("TOMEI_DL_STUB_CTL", e.ctl)
	// The host's toolchain settings must not leak into the stubs.
	t.Setenv("CARGO_HOME", "")
	t.Setenv("RUSTUP_HOME", "")
	return e
}

// serve makes the stub curl serve the stub installer script for url.
func (e *dlTestEnv) serve(t *testing.T, url string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "dlstub", "installer.sh"))
	require.NoError(t, err)
	key := strings.Map(func(r rune) rune {
		if ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') || ('0' <= r && r <= '9') {
			return r
		}
		return '_'
	}, url)
	require.NoError(t, os.WriteFile(filepath.Join(e.stubs, "served", key), data, 0o644))
}

// bins sets the binaries the stub installer writes: "<path relative to
// HOME> <version line>" per line.
func (e *dlTestEnv) bins(t *testing.T, lines ...string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(e.ctl, "bins"), []byte(strings.Join(lines, "\n")+"\n"), 0o644))
}

// control creates a stub control file.
func (e *dlTestEnv) control(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(e.ctl, name), nil, 0o644))
}

// preinstall writes a binary that prints line at rel under HOME, as if it
// was installed outside tomei, and returns its path.
func (e *dlTestEnv) preinstall(t *testing.T, rel, line string) string {
	t.Helper()
	p := filepath.Join(e.home, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\necho \""+line+"\"\n"), 0o755))
	return p
}

// preinstallAll preinstalls every binary of a bins list (see bins), so that
// the bootstrap check, the binary links and resolveVersion all succeed without
// the installer, and returns their paths.
func (e *dlTestEnv) preinstallAll(t *testing.T, bins []string) []string {
	t.Helper()
	var paths []string
	for _, b := range bins {
		rel, line, _ := strings.Cut(b, " ")
		paths = append(paths, e.preinstall(t, rel, line))
	}
	return paths
}

// log returns the lines of a stub log ("curl.log" or "install.log").
func (e *dlTestEnv) log(t *testing.T, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.ctl, name))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

// assertTmpEmpty checks that no downloaded installer script is left in TMPDIR.
func (e *dlTestEnv) assertTmpEmpty(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(e.tmp)
	require.NoError(t, err)
	var names []string
	for _, ent := range entries {
		names = append(names, ent.Name())
	}
	assert.Empty(t, names, "TMPDIR must not keep downloaded installer scripts")
}

// loadPreset evaluates `<pkg>.<def> & {spec: version: <version>}` (or
// `<pkg>.<def>` when version is empty) from cuemodule/presets/<pkg>/<pkg>.cue.
func loadPreset(t *testing.T, pkg, def, version string) resource.Resource {
	t.Helper()
	dir := t.TempDir()
	write := func(rel string, data []byte) {
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, data, 0o644))
	}
	preset, err := os.ReadFile(filepath.Join("..", "..", "..", "cuemodule", "presets", pkg, pkg+".cue"))
	require.NoError(t, err)
	write("cue.mod/module.cue", []byte("module: \"manifests.local@v0\"\nlanguage: version: \"v0.9.0\"\n"))
	write("cue.mod/pkg/tomei.terassyi.net/schema/schema.cue", []byte(cuemodule.SchemaCUE))
	write("cue.mod/pkg/tomei.terassyi.net/presets/"+pkg+"/"+pkg+".cue", preset)
	expr := pkg + "." + def
	if version != "" {
		expr += ` & {spec: version: "` + version + `"}`
	}
	write("tools.cue", []byte("package tomei\n\nimport \"tomei.terassyi.net/presets/"+pkg+"\"\n\nres: "+expr+"\n"))
	t.Setenv("CUE_REGISTRY", "none")

	resources, err := config.NewLoader(nil).Load(dir)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	return resources[0]
}

func (e *dlTestEnv) installRuntime(t *testing.T, pkg, def, version string) error {
	t.Helper()
	rt, ok := loadPreset(t, pkg, def, version).(*resource.Runtime)
	require.True(t, ok, "want a Runtime")
	ctx := executor.WithAction(context.Background(), resource.ActionInstall)
	_, err := rtinstaller.NewInstaller(nil, e.runtimesDir).Install(ctx, rt, rt.Name())
	return err
}

// dlRuntimeCase is one runtime preset whose bootstrap install downloads an
// installer script.
type dlRuntimeCase struct {
	name     string
	pkg      string
	def      string
	version  string
	url      string   // installer URL the preset must download
	args     string   // arguments the installer script must get
	bins     []string // what the stub installer writes
	checkBin string   // the binary the bootstrap check runs, relative to HOME
}

var dlRuntimeCases = []dlRuntimeCase{
	{
		name:     "rust stable",
		pkg:      "rust",
		def:      "#RustRuntime",
		url:      "https://sh.rustup.rs",
		args:     "-y --default-toolchain stable",
		bins:     []string{".cargo/bin/rustc rustc 1.90.0 (1159e78c4 2025-09-14)", ".cargo/bin/cargo cargo 1.90.0", ".cargo/bin/rustup rustup 1.28.2"},
		checkBin: ".cargo/bin/rustc",
	},
	{
		name:     "rust exact",
		pkg:      "rust",
		def:      "#RustRuntime",
		version:  "1.90.0",
		url:      "https://sh.rustup.rs",
		args:     "-y --default-toolchain 1.90.0",
		bins:     []string{".cargo/bin/rustc rustc 1.90.0 (1159e78c4 2025-09-14)", ".cargo/bin/cargo cargo 1.90.0", ".cargo/bin/rustup rustup 1.28.2"},
		checkBin: ".cargo/bin/rustc",
	},
	{
		name:     "uv latest",
		pkg:      "python",
		def:      "#UvRuntime",
		url:      "https://astral.sh/uv/install.sh",
		bins:     []string{".local/bin/uv uv 0.10.2", ".local/bin/uvx uvx 0.10.2"},
		checkBin: ".local/bin/uv",
	},
	{
		name:     "uv exact",
		pkg:      "python",
		def:      "#UvRuntime",
		version:  "0.10.2",
		url:      "https://astral.sh/uv/0.10.2/install.sh",
		bins:     []string{".local/bin/uv uv 0.10.2", ".local/bin/uvx uvx 0.10.2"},
		checkBin: ".local/bin/uv",
	},
}

func TestDownloadPreset_Install(t *testing.T) {
	for _, tc := range dlRuntimeCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDLTestEnv(t)
			e.serve(t, tc.url)
			e.bins(t, tc.bins...)

			require.NoError(t, e.installRuntime(t, tc.pkg, tc.def, tc.version))

			curlLog := e.log(t, "curl.log")
			require.Len(t, curlLog, 1)
			assert.Contains(t, curlLog[0], tc.url)
			assert.Equal(t, []string{"args:" + tc.args}, e.log(t, "install.log"))
			assert.FileExists(t, filepath.Join(e.home, tc.checkBin))
			e.assertTmpEmpty(t)
		})
	}
}

// The rustup download keeps its TLS restrictions.
func TestDownloadPreset_RustupTLSFlags(t *testing.T) {
	e := newDLTestEnv(t)
	e.serve(t, "https://sh.rustup.rs")
	e.bins(t, dlRuntimeCases[0].bins...)

	require.NoError(t, e.installRuntime(t, "rust", "#RustRuntime", ""))

	curlLog := e.log(t, "curl.log")
	require.Len(t, curlLog, 1)
	assert.Contains(t, curlLog[0], "--proto =https")
	assert.Contains(t, curlLog[0], "--tlsv1.2")
}

func TestDownloadPreset_DownloadFailure(t *testing.T) {
	failures := []struct {
		name  string
		setup func(t *testing.T, e *dlTestEnv, tc dlRuntimeCase)
	}{
		// curl -f: the URL returns 404.
		{name: "http error", setup: func(*testing.T, *dlTestEnv, dlRuntimeCase) {}},
		{name: "network error", setup: func(t *testing.T, e *dlTestEnv, tc dlRuntimeCase) {
			e.serve(t, tc.url)
			e.control(t, "curl_fail")
		}},
	}
	for _, tc := range dlRuntimeCases {
		for _, f := range failures {
			t.Run(tc.name+"/"+f.name, func(t *testing.T) {
				e := newDLTestEnv(t)
				e.bins(t, tc.bins...)
				f.setup(t, e, tc)

				require.Error(t, e.installRuntime(t, tc.pkg, tc.def, tc.version))
				assert.Empty(t, e.log(t, "install.log"), "the installer must not run")
				e.assertTmpEmpty(t)
			})
		}
	}
}

// Binaries installed outside tomei pass the bootstrap check, so a failed
// download must fail the install command itself.
func TestDownloadPreset_DownloadFailureWithExistingBinary(t *testing.T) {
	for _, tc := range dlRuntimeCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDLTestEnv(t)
			e.bins(t, tc.bins...)
			existing := e.preinstallAll(t, tc.bins)

			require.Error(t, e.installRuntime(t, tc.pkg, tc.def, tc.version))
			assert.Empty(t, e.log(t, "install.log"), "the installer must not run")
			for _, p := range existing {
				assert.FileExists(t, p)
			}
			e.assertTmpEmpty(t)
		})
	}
}

func TestDownloadPreset_InstallerFailure(t *testing.T) {
	for _, tc := range dlRuntimeCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDLTestEnv(t)
			e.serve(t, tc.url)
			e.bins(t, tc.bins...)
			e.preinstallAll(t, tc.bins)
			e.control(t, "install_fail")

			require.Error(t, e.installRuntime(t, tc.pkg, tc.def, tc.version))
			assert.Equal(t, []string{"args:" + tc.args}, e.log(t, "install.log"))
			e.assertTmpEmpty(t)
		})
	}
}

// brew #Homebrew install and remove download install.sh / uninstall.sh and
// run them with bash.
func TestDownloadPreset_Homebrew(t *testing.T) {
	const (
		installURL   = "https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh"
		uninstallURL = "https://raw.githubusercontent.com/Homebrew/install/HEAD/uninstall.sh"
	)
	tool, ok := loadPreset(t, "brew", "#Homebrew", "").(*resource.Tool)
	require.True(t, ok, "want a Tool")
	cmds := tool.ToolSpec.Commands
	require.NotNil(t, cmds)

	steps := []struct {
		name string
		url  string
		cmds []string
	}{
		{name: "install", url: installURL, cmds: cmds.Install},
		{name: "remove", url: uninstallURL, cmds: cmds.Remove},
	}
	for _, s := range steps {
		t.Run(s.name+"/success", func(t *testing.T) {
			e := newDLTestEnv(t)
			e.serve(t, s.url)

			require.NoError(t, command.NewExecutor("").Execute(context.Background(), s.cmds, command.Vars{Name: "homebrew"}))
			curlLog := e.log(t, "curl.log")
			require.Len(t, curlLog, 1)
			assert.Contains(t, curlLog[0], s.url)
			assert.Equal(t, []string{"args:"}, e.log(t, "install.log"))
			e.assertTmpEmpty(t)
		})
		t.Run(s.name+"/download failure", func(t *testing.T) {
			e := newDLTestEnv(t)
			e.serve(t, s.url)
			e.control(t, "curl_fail")

			require.Error(t, command.NewExecutor("").Execute(context.Background(), s.cmds, command.Vars{Name: "homebrew"}))
			assert.Empty(t, e.log(t, "install.log"), "the script must not run")
			e.assertTmpEmpty(t)
		})
		t.Run(s.name+"/script failure", func(t *testing.T) {
			e := newDLTestEnv(t)
			e.serve(t, s.url)
			e.control(t, "install_fail")

			require.Error(t, command.NewExecutor("").Execute(context.Background(), s.cmds, command.Vars{Name: "homebrew"}))
			e.assertTmpEmpty(t)
		})
	}
}
