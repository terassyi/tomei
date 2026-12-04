//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Acceptance spec for #304: presets/node #PnpmRuntime with the real pnpm
// installer (network) across the pnpm 10 / 11+ layout change.
//
// Fixture: e2e/config/pnpm-layout-test/ with the node preset of THIS checkout
// vendored into cue.mod/pkg/ (Dockerfile COPY --from=cuemodule, or
// nativeExecutor.copyTestConfigs), so the spec runs the branch preset.
//   - pnpm: node.#PnpmRuntime, version from versions.cue (_pnpmVersion)
//   - prettier: tool A (_prettierVersion)
//   - json5: tool B, enabled by copying json5.cue.off to json5.cue
//
// P-1' after every apply: $PNPM_HOME/pnpm runs the declared pnpm, node runs
// from $PNPM_HOME, global bins are in $PNPM_HOME (on PATH through `tomei env`),
// and no pnpm copy of the other layout is left.
//
// The steps run in order in one home: 10.29.3 fresh + tool A; 10.29.3 ->
// 12.14.0 (tool A keeps running); add tool B and re-add tool A under 12;
// 12.14.0 -> 10.29.3; re-apply is a no-op; then, from an empty home, a fresh
// 12.14.0 install with both tools (the #304 repro).

const (
	pnConfigDir   = "~/pnpm-layout-test/"
	pnHome        = "~/.local/share/pnpm"
	pnV10         = "10.29.3"
	pnV12         = "12.14.0"
	pnPrettierOld = "3.5.3"
	pnPrettierNew = "3.6.2"
	pnJSON5       = "2.2.3"
)

// pnXDG keeps pnpm's config, store and cache inside the test home also when
// the host (native mode) sets XDG_* directories.
const pnXDG = `export XDG_CONFIG_HOME="$HOME/.config" XDG_DATA_HOME="$HOME/.local/share" XDG_CACHE_HOME="$HOME/.cache" XDG_STATE_HOME="$HOME/.local/state"`

// pnBash runs script (after pnXDG) and returns its trimmed combined output; it
// must succeed (version reads redirect stderr so notices do not end up in the
// value). why is reported with the output on failure.
func pnBash(why, script string) string {
	GinkgoHelper()
	out, err := testExec.ExecBash(pnXDG + " && " + script)
	Expect(err).NotTo(HaveOccurred(), "%s\n--- script ---\n%s\n--- output ---\n%s", why, script, out)
	return strings.TrimSpace(out)
}

// pnApply applies the fixture and returns the output; it must succeed.
func pnApply(why string) string {
	GinkgoHelper()
	out, err := testExec.ExecBash(pnXDG + " && tomei apply --yes " + pnConfigDir)
	if err != nil {
		logs, _ := testExec.Exec("tomei", "logs")
		fmt.Fprintf(GinkgoWriter, "=== tomei logs ===\n%s\n", logs)
	}
	Expect(err).NotTo(HaveOccurred(), "%s\n--- tomei apply output ---\n%s", why, out)
	return out
}

// pnSetVersions rewrites the declared pnpm and prettier versions.
func pnSetVersions(pnpm, prettier string) {
	GinkgoHelper()
	pnBash("rewrite versions.cue", fmt.Sprintf(
		`printf 'package tomei\n\n_pnpmVersion:     "%s"\n_prettierVersion: "%s"\n' > %sversions.cue`,
		pnpm, prettier, pnConfigDir))
}

// pnWithEnv runs script with the environment `tomei env` prints.
func pnWithEnv(why, script string) string {
	GinkgoHelper()
	return pnBash(why, `eval "$(tomei env)" && `+script)
}

// pnStateVersion returns the pnpm runtime version recorded in state.json.
func pnStateVersion() string {
	GinkgoHelper()
	out := pnBash("read state.json", "cat ~/.local/share/tomei/state.json")
	var st struct {
		Runtimes map[string]struct {
			Version string `json:"version"`
		} `json:"runtimes"`
	}
	Expect(json.Unmarshal([]byte(out), &st)).To(Succeed(), out)
	rs, ok := st.Runtimes["pnpm"]
	Expect(ok).To(BeTrue(), "runtime pnpm is missing from state:\n%s", out)
	return rs.Version
}

// pnExpectLayout checks P-1' for version.
func pnExpectLayout(version string) {
	GinkgoHelper()
	legacy := strings.HasPrefix(version, "10.")

	By("Running $PNPM_HOME/pnpm and pnpm from the tomei env PATH")
	Expect(pnBash("$PNPM_HOME/pnpm must run", pnHome+"/pnpm --version 2>/dev/null")).To(Equal(version))
	Expect(pnWithEnv("pnpm on PATH must run", "pnpm --version 2>/dev/null")).To(Equal(version))
	Expect(pnWithEnv("pnpm on PATH must be $PNPM_HOME/pnpm", "command -v pnpm")).
		To(Equal(pnBash("home", "echo $HOME/.local/share/pnpm/pnpm")))
	pnBash("$PNPM_HOME/pnpx must exist", "test -x "+pnHome+"/pnpx")

	By("Running node from $PNPM_HOME and from the tomei env PATH")
	Expect(pnBash("$PNPM_HOME/node must run", pnHome+"/node --version 2>/dev/null")).To(MatchRegexp(`^v[0-9]+\.`))
	Expect(pnWithEnv("node on PATH must run", "node --version 2>/dev/null")).To(MatchRegexp(`^v[0-9]+\.`))

	By("Checking that only the target layout is left")
	if legacy {
		pnBash("10.x: $PNPM_HOME/pnpm is the installer's file and no 11+ copy is left", fmt.Sprintf(
			`P=%s; test -f $P/pnpm && ! test -L $P/pnpm && for f in bin/pnpm bin/pnpx bin/pn bin/pnx pn pnx; do if [ -e "$P/$f" ] || [ -L "$P/$f" ]; then echo "left: $f"; exit 1; fi; done`, pnHome))
	} else {
		pnBash("11+: $PNPM_HOME/pnpm and pnpx are links into bin/ and no older copy is left", fmt.Sprintf(
			`P=%s; test -L $P/pnpm && test -L $P/pnpx && [ "$(readlink -f $P/pnpm)" = "$(readlink -f $P/bin/pnpm)" ] && [ "$(readlink -f $P/pnpx)" = "$(readlink -f $P/bin/pnpx)" ] && for f in pn pnx; do if [ -f "$P/$f" ] && ! [ -L "$P/$f" ]; then echo "copy left: $f"; exit 1; fi; done`, pnHome))
	}
	pnBash("no *.tomei-old may be left", fmt.Sprintf(
		`P=%s; for f in $P/*.tomei-old $P/bin/*.tomei-old; do if [ -e "$f" ]; then echo "left: $f"; exit 1; fi; done`, pnHome))

	By("Checking the recorded version")
	Expect(pnStateVersion()).To(Equal(version))
}

func pnpmLayoutTests() {

	BeforeAll(func() {
		By("Resetting tomei state, the pnpm home and the fixture")
		_, _ = testExec.Exec("tomei", "init", "--yes")
		pnBash("reset", `echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json`+
			` && rm -rf ~/.local/share/pnpm ~/.config/pnpm ~/.cache/pnpm ~/.local/state/pnpm `+pnConfigDir+`json5.cue`)
		pnSetVersions(pnV10, pnPrettierOld)
	})

	AfterAll(func() {
		By("Leaving no pnpm runtime behind for later contexts")
		_, _ = testExec.ExecBash(`echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json` +
			` && rm -rf ~/.local/share/pnpm ~/.config/pnpm ~/.cache/pnpm ~/.local/state/pnpm ` + pnConfigDir + `json5.cue`)
	})

	It("installs pnpm 10.29.3 fresh with tool A on PATH", func() {
		pnApply("fresh 10.29.3 apply must succeed")
		pnExpectLayout(pnV10)
		Expect(pnWithEnv("tool A must run from PATH", "prettier --version 2>/dev/null")).To(Equal(pnPrettierOld))
		pnBash("tool A must be in $PNPM_HOME", "test -e "+pnHome+"/prettier")
	})

	It("changes pnpm 10.29.3 -> 12.14.0 and keeps tool A running", func() {
		pnSetVersions(pnV12, pnPrettierOld)
		pnApply("10.29.3 -> 12.14.0 apply must succeed")
		pnExpectLayout(pnV12)
		Expect(pnWithEnv("tool A installed under 10 must keep running", "prettier --version 2>/dev/null")).To(Equal(pnPrettierOld))
		Expect(pnBash("tomei env", "tomei env")).To(ContainSubstring("pnpm_config_global_bin_dir"),
			"tomei env must export pnpm 11+'s global bin dir")
	})

	It("adds tool B and re-adds tool A under pnpm 12.14.0 into $PNPM_HOME", func() {
		pnBash("enable tool B", "cp "+pnConfigDir+"json5.cue.off "+pnConfigDir+"json5.cue")
		pnSetVersions(pnV12, pnPrettierNew)
		pnApply("adding tool B and re-adding tool A must succeed")
		Expect(pnWithEnv("tool B must run from PATH", "json5 --version 2>/dev/null")).To(Equal(pnJSON5))
		Expect(pnWithEnv("re-added tool A must run from PATH", "prettier --version 2>/dev/null")).To(Equal(pnPrettierNew))
		pnBash("global bins must land in $PNPM_HOME, not bin/", fmt.Sprintf(
			`P=%s; test -e $P/json5 && test -e $P/prettier && ! test -e $P/bin/json5 && ! test -e $P/bin/prettier`, pnHome))
		pnExpectLayout(pnV12)
	})

	It("changes pnpm 12.14.0 -> 10.29.3", func() {
		pnSetVersions(pnV10, pnPrettierNew)
		pnApply("12.14.0 -> 10.29.3 apply must succeed")
		pnExpectLayout(pnV10)
	})

	It("re-applies without changes", func() {
		out := pnApply("re-apply must succeed")
		Expect(out).To(ContainSubstring("No changes to apply"))
		pnExpectLayout(pnV10)
	})

	// The #304 repro: a fresh pnpm 11+ install (no pnpm 10 before it).
	It("installs pnpm 12.14.0 fresh with tools on PATH (#304 repro)", func() {
		pnBash("reset", `echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json`+
			` && rm -rf ~/.local/share/pnpm ~/.config/pnpm ~/.cache/pnpm ~/.local/state/pnpm`)
		pnSetVersions(pnV12, pnPrettierNew)
		pnApply("fresh 12.14.0 apply must succeed")
		pnExpectLayout(pnV12)
		Expect(pnWithEnv("tool A must run from PATH", "prettier --version 2>/dev/null")).To(Equal(pnPrettierNew))
		Expect(pnWithEnv("tool B must run from PATH", "json5 --version 2>/dev/null")).To(Equal(pnJSON5))
		pnBash("global bins must land in $PNPM_HOME, not bin/", fmt.Sprintf(
			`P=%s; test -e $P/json5 && test -e $P/prettier && ! test -e $P/bin/json5 && ! test -e $P/bin/prettier`, pnHome))
	})
}
