//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Acceptance spec for #319: the contract for where a delegation runtime's
// bootstrap lays out runtimesDir, and how tomei links binDir to it.
//
// Fixture: e2e/config/delegation-layout-test/
//   - lay.sh: a mock self-installer (no network). Each binary it installs is
//     a sh script printing "<binary> <version>", so running a link in binDir
//     tells which tree it points to.
//   - common.cue: shared values and dl-anchor, a no-op runtime that keeps the
//     directory non-empty when every scenario is disabled.
//   - versions.cue: declared exact versions, rewritten by the spec.
//   - <scenario>.cue.off: one runtime per scenario. An It enables a scenario
//     by copying it to <scenario>.cue and removes the runtime by deleting the
//     copy and applying again.
//
// binDir is ~/.dl-mock/bin. The contract under test:
//   - {{.InstallDir}} = runtimesDir/<name>/<declared version>, given to
//     bootstrap and remove commands;
//   - a symlink in binDir pointing under runtimesDir/<name>/ is tomei-managed:
//     it is relinked to the current tree and removed with the runtime;
//   - everything else in binDir belongs to the delegated tool and is left alone;
//   - state installPath is the directory the links point into.
//
// Each It starts from an empty tomei state, an empty mock and no enabled
// scenario, so every It can be run on its own: GINKGO_FOCUS='\(#319\)'.

const (
	dlConfigDir = "~/delegation-layout-test/"
	dlMockHome  = "~/.dl-mock"
	dlBinDir    = "~/.dl-mock/bin"
)

var dlScenarios = []string{"exact", "alias", "mixed", "remove", "compat"}

type dlRuntimeState struct {
	Version     string `json:"version"`
	VersionKind string `json:"versionKind"`
	InstallPath string `json:"installPath"`
	TaintReason string `json:"taintReason"`
}

type dlState struct {
	Runtimes map[string]*dlRuntimeState `json:"runtimes"`
}

func dlExec(script string) string {
	GinkgoHelper()
	out, err := testExec.ExecBash(script)
	Expect(err).NotTo(HaveOccurred(), out)
	return out
}

// dlApply runs tomei apply on the fixture with extra flags and requires it to
// succeed. why is reported, followed by the apply output, on failure.
func dlApply(why string, flags ...string) string {
	GinkgoHelper()
	out, err := ExecApply(testExec, append(flags, dlConfigDir)...)
	Expect(err).NotTo(HaveOccurred(), "%s\n--- tomei apply output ---\n%s", why, out)
	return out
}

func dlEnable(scenario string) {
	GinkgoHelper()
	dlExec(fmt.Sprintf("cp %[1]s%[2]s.cue.off %[1]s%[2]s.cue", dlConfigDir, scenario))
}

func dlDisable(scenario string) {
	GinkgoHelper()
	dlExec(fmt.Sprintf("rm -f %s%s.cue", dlConfigDir, scenario))
}

// dlWriteVersions rewrites versions.cue with the declared exact versions.
func dlWriteVersions(exact, mixed, compat string) {
	GinkgoHelper()
	dlExec(fmt.Sprintf(`printf 'package tomei\n\n_dlExactVersion: "%s"\n_dlMixedVersion: "%s"\n_dlCompatVersion: "%s"\n' > %sversions.cue`,
		exact, mixed, compat, dlConfigDir))
}

func dlSetUpstreamChannel(alias, version string) {
	GinkgoHelper()
	dlExec(fmt.Sprintf("mkdir -p %[1]s/upstream/channels && printf '%%s\\n' '%[3]s' > %[1]s/upstream/channels/%[2]s",
		dlMockHome, alias, version))
}

// dlTree is the absolute runtimesDir/<name>/<version> directory.
func dlTree(name, version string) string {
	GinkgoHelper()
	home := strings.TrimSpace(dlExec("echo $HOME"))
	return home + "/.local/share/tomei/runtimes/" + name + "/" + version
}

// dlLinkTarget returns the target of binDir/<bin>; it fails when binDir/<bin>
// is not a symlink.
func dlLinkTarget(bin string) string {
	GinkgoHelper()
	p := dlBinDir + "/" + bin
	out := dlExec(fmt.Sprintf("if [ -L %[1]s ]; then readlink %[1]s; else echo 'NOT A SYMLINK'; ls -la %[1]s 2>&1 || true; fi", p))
	target := strings.TrimSpace(out)
	Expect(target).NotTo(HavePrefix("NOT A SYMLINK"), "%s must be a symlink:\n%s", p, out)
	return target
}

// dlRun runs binDir/<bin> and returns what it prints ("<bin> <version>").
func dlRun(bin string) string {
	GinkgoHelper()
	return strings.TrimSpace(dlExec(dlBinDir + "/" + bin))
}

// dlPresent reports whether binDir/<bin> exists (a dangling symlink counts).
func dlPresent(bin string) bool {
	GinkgoHelper()
	out := dlExec(fmt.Sprintf("if [ -e %[1]s ] || [ -L %[1]s ]; then echo yes; else echo no; fi", dlBinDir+"/"+bin))
	return strings.TrimSpace(out) == "yes"
}

func dlRuntime(name string) *dlRuntimeState {
	GinkgoHelper()
	out := dlExec("cat ~/.local/share/tomei/state.json")
	var st dlState
	Expect(json.Unmarshal([]byte(out), &st)).To(Succeed(), out)
	rs := st.Runtimes[name]
	Expect(rs).NotTo(BeNil(), "runtime %s is missing from state:\n%s", name, out)
	return rs
}

func dlToolInstalls() []string {
	GinkgoHelper()
	out := dlExec("cat " + dlMockHome + "/tool-installs.log 2>/dev/null || true")
	var lines []string
	for line := range strings.SplitSeq(out, "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func delegationLayoutTests() {

	BeforeAll(func() {
		By("Initializing tomei for delegation-layout tests")
		_, _ = testExec.Exec("tomei", "init", "--yes", "--force")
	})

	BeforeEach(func() {
		By("Resetting tomei state, the mock, the runtime trees and the scenarios")
		dlExec(`echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json`)
		dlExec("rm -rf " + dlMockHome + " ~/.local/share/tomei/runtimes/dl-*")
		for _, s := range dlScenarios {
			dlDisable(s)
		}
		dlWriteVersions("1.0.0", "1.0.0", "1.0.0")
		dlSetUpstreamChannel("stable", "1.0.0")
	})

	// Invariants: bootstrap gets {{.InstallDir}} = runtimesDir/<name>/<version>;
	// binDir/<bin> is a tomei symlink into that tree; state installPath is the
	// tree; after an exact version change the managed link is relinked to the
	// new tree (not left on the old one) and installPath moves with it.
	It("links an exact-versioned runtime laid out in {{.InstallDir}} and relinks it on a version change (#319)", func() {
		dlEnable("exact")

		By("Installing dl-exact 1.0.0")
		dlApply("install with {{.InstallDir}} must succeed")
		old := dlTree("dl-exact", "1.0.0")
		Expect(dlLinkTarget("dlx")).To(HavePrefix(old+"/"), "binDir/dlx must point into the 1.0.0 tree")
		Expect(dlRun("dlx")).To(Equal("dlx 1.0.0"))
		Expect(dlRuntime("dl-exact").InstallPath).To(Equal(old))

		By("Changing the declared version to 2.0.0")
		dlWriteVersions("2.0.0", "1.0.0", "1.0.0")
		dlApply("exact version change must succeed")

		By("Checking the managed link, installPath and the binary follow 2.0.0")
		cur := dlTree("dl-exact", "2.0.0")
		Expect(dlLinkTarget("dlx")).To(HavePrefix(cur+"/"), "binDir/dlx must be relinked into the 2.0.0 tree")
		Expect(dlRun("dlx")).To(Equal("dlx 2.0.0"))
		rs := dlRuntime("dl-exact")
		Expect(rs.InstallPath).To(Equal(cur))
		Expect(rs.Version).To(Equal("2.0.0"))
	})

	// Invariants: an alias runtime is laid out in runtimesDir/<name>/<alias>;
	// on first install the post-bootstrap resolveVersion (which runs
	// binDir/<bin>) sees the link, so state records the concrete version; an
	// update rewrites the tree in place, the link and state follow the new
	// version, and taintOnUpgrade rebuilds dependent tools with the new runtime.
	It("follows an alias update laid out in {{.InstallDir}} and rebuilds taintOnUpgrade tools against it (#319)", func() {
		dlEnable("alias")

		By("Installing dl-alias (stable = 1.0.0) and its dependent tool")
		dlApply("install with {{.InstallDir}} must succeed")
		tree := dlTree("dl-alias", "stable")
		Expect(dlLinkTarget("dla")).To(HavePrefix(tree+"/"), "binDir/dla must point into runtimesDir/dl-alias/stable")
		Expect(dlRun("dla")).To(Equal("dla 1.0.0"))
		rs := dlRuntime("dl-alias")
		Expect(rs.InstallPath).To(Equal(tree))
		Expect(rs.VersionKind).To(Equal("alias"))
		Expect(rs.Version).To(Equal("1.0.0"), "resolveVersion runs binDir/dla, so it must run after the link is created")
		Expect(dlToolInstalls()).To(Equal([]string{"dl-alias-tool rt=1.0.0"}))

		By("Moving upstream stable to 2.0.0 and applying with --update-runtimes")
		dlSetUpstreamChannel("stable", "2.0.0")
		dlApply("alias update must succeed", "--update-runtimes")

		By("Checking the link, the binary and state follow 2.0.0")
		Expect(dlLinkTarget("dla")).To(HavePrefix(tree + "/"))
		Expect(dlRun("dla")).To(Equal("dla 2.0.0"))
		rs = dlRuntime("dl-alias")
		Expect(rs.Version).To(Equal("2.0.0"))
		Expect(rs.InstallPath).To(Equal(tree))
		Expect(rs.TaintReason).To(BeEmpty())

		By("Checking the dependent tool was rebuilt once with the new runtime")
		Expect(dlToolInstalls()).To(Equal([]string{"dl-alias-tool rt=1.0.0", "dl-alias-tool rt=2.0.0"}))
	})

	// Invariants: only symlinks into runtimesDir/<name>/ are tomei-managed.
	// A regular file and a symlink outside runtimesDir that the delegated tool
	// put in binDir are never replaced by tomei (install, upgrade) nor removed
	// (remove); the managed link is linked, relinked and removed.
	It("leaves binaries the delegated tool owns in binDir untouched across install, upgrade and remove (#319)", func() {
		dlEnable("mixed")
		external := strings.TrimSpace(dlExec("echo $HOME")) + "/.dl-mock/external/dlm-ext"

		expectOwned := func(version string) {
			GinkgoHelper()
			out := dlExec(fmt.Sprintf("if [ -L %[1]s/dlm-file ]; then echo symlink; elif [ -f %[1]s/dlm-file ]; then echo file; else echo missing; fi", dlBinDir))
			Expect(strings.TrimSpace(out)).To(Equal("file"), "binDir/dlm-file must stay the tool's regular file")
			Expect(dlRun("dlm-file")).To(Equal("dlm-file " + version))
			Expect(dlLinkTarget("dlm-ext")).To(Equal(external), "binDir/dlm-ext must keep pointing outside runtimesDir")
		}

		By("Installing dl-mixed 1.0.0")
		dlApply("install with a mixed binaries list must succeed")
		Expect(dlLinkTarget("dlm")).To(HavePrefix(dlTree("dl-mixed", "1.0.0") + "/"))
		Expect(dlRun("dlm")).To(Equal("dlm 1.0.0"))
		expectOwned("1.0.0")
		Expect(dlRuntime("dl-mixed").InstallPath).To(Equal(dlTree("dl-mixed", "1.0.0")))

		By("Upgrading to 2.0.0")
		dlWriteVersions("1.0.0", "2.0.0", "1.0.0")
		dlApply("upgrade with a mixed binaries list must succeed")
		Expect(dlLinkTarget("dlm")).To(HavePrefix(dlTree("dl-mixed", "2.0.0") + "/"))
		Expect(dlRun("dlm")).To(Equal("dlm 2.0.0"))
		expectOwned("2.0.0")
		Expect(dlRuntime("dl-mixed").InstallPath).To(Equal(dlTree("dl-mixed", "2.0.0")))

		By("Removing dl-mixed")
		dlDisable("mixed")
		dlApply("removal must succeed")
		Expect(dlPresent("dlm")).To(BeFalse(), "the tomei-managed link binDir/dlm must be removed")
		expectOwned("2.0.0")
	})

	// Invariants: the remove command receives {{.Version}} (the declared
	// version) and {{.InstallDir}} (the tree the links pointed into), both
	// non-empty; the managed link is removed.
	It("passes {{.Version}} and {{.InstallDir}} to the remove command and removes the managed link (#319)", func() {
		dlEnable("remove")

		By("Installing dl-remove 1.0.0")
		dlApply("install must succeed")
		tree := dlTree("dl-remove", "1.0.0")
		Expect(dlLinkTarget("dlr")).To(HavePrefix(tree + "/"))

		By("Removing dl-remove")
		dlDisable("remove")
		dlApply("removal must succeed")

		By("Checking what the remove command received")
		args := strings.TrimSpace(dlExec("cat " + dlMockHome + "/remove-args"))
		Expect(args).To(Equal("1.0.0 "+tree), "remove must get \"<version> <install dir>\"")
		Expect(dlPresent("dlr")).To(BeFalse(), "the tomei-managed link binDir/dlr must be removed")
	})

	// Invariant: a runtime written without {{.InstallDir}}, with
	// ~/.local/share/tomei/runtimes/<name>/{{.Version}} spelled out, installs
	// as before (regression guard; passes before and after #319).
	It("compatibility: keeps installing a runtime that spells out runtimesDir/<name>/{{.Version}} (#319)", func() {
		dlEnable("compat")

		dlApply("install must succeed")
		tree := dlTree("dl-compat", "1.0.0")
		Expect(dlLinkTarget("dlc")).To(HavePrefix(tree + "/"))
		Expect(dlRun("dlc")).To(Equal("dlc 1.0.0"))
		Expect(dlRuntime("dl-compat").InstallPath).To(Equal(tree))
	})

	// Invariant: the same spelled-out runtime is relinked on an exact version
	// change (the stale managed link of issue item 1 is replaced).
	It("compatibility: relinks a runtime that spells out runtimesDir/<name>/{{.Version}} on an exact version change (#319)", func() {
		dlEnable("compat")

		By("Installing dl-compat 1.0.0")
		dlApply("install must succeed")
		Expect(dlRun("dlc")).To(Equal("dlc 1.0.0"))

		By("Changing the declared version to 2.0.0")
		dlWriteVersions("1.0.0", "1.0.0", "2.0.0")
		dlApply("exact version change must succeed")

		cur := dlTree("dl-compat", "2.0.0")
		Expect(dlLinkTarget("dlc")).To(HavePrefix(cur+"/"), "binDir/dlc must be relinked into the 2.0.0 tree")
		Expect(dlRun("dlc")).To(Equal("dlc 2.0.0"))
		Expect(dlRuntime("dl-compat").InstallPath).To(Equal(cur))
	})

	AfterAll(func() {
		By("Cleaning up delegation-layout-test state")
		_, _ = testExec.ExecBash(`echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json`)
		_, _ = testExec.ExecBash("rm -rf " + dlMockHome + " ~/.local/share/tomei/runtimes/dl-*")
		_, _ = testExec.ExecBash("rm -f ~/delegation-layout-test/exact.cue ~/delegation-layout-test/alias.cue ~/delegation-layout-test/mixed.cue ~/delegation-layout-test/remove.cue ~/delegation-layout-test/compat.cue")
		_, _ = testExec.ExecBash(`printf 'package tomei\n\n_dlExactVersion: "1.0.0"\n_dlMixedVersion: "1.0.0"\n_dlCompatVersion: "1.0.0"\n' > ~/delegation-layout-test/versions.cue`)
	})
}
