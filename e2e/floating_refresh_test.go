//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Acceptance spec for the milestone "Consistent refresh of floating versions"
// (#308, #309, #310, #314).
//
// Fixture: e2e/config/floating-refresh-test/
//   - mock-rust: delegation runtime (version "stable", taintOnUpgrade) shaped
//     like rust.#RustRuntime, backed by rtup.sh, a mock of rustup/rustc/cargo
//     whose resolved version moves when "upstream" moves.
//   - mock-crate: latest tool on mock-rust (like cargo-binstall).
//   - mock-pinned-crate: exact-pinned tool on mock-rust.
//
// "Upstream" lives in ~/.floating-refresh-mock/upstream and is rewritten by the
// specs. Every successful mock `cargo install` appends one line
// "<pkg>@<version> rustc=<active rustc>" to ~/.floating-refresh-mock/cargo-installs.log,
// which is the install-count oracle.
//
// Each It starts from an empty tomei state and an empty mock, so every It can
// be run on its own (e.g. with -ginkgo.focus).

const (
	frConfigDir   = "~/floating-refresh-test/"
	frMockHome    = "~/.floating-refresh-mock"
	frRtup        = "sh ~/floating-refresh-test/rtup.sh"
	frRuntimeName = "mock-rust"
	frLatestTool  = "mock-crate"
	frPinnedTool  = "mock-pinned-crate"
)

type frRuntimeState struct {
	Version     string `json:"version"`
	VersionKind string `json:"versionKind"`
	SpecVersion string `json:"specVersion"`
	TaintReason string `json:"taintReason"`
}

type frToolState struct {
	Version     string `json:"version"`
	VersionKind string `json:"versionKind"`
	TaintReason string `json:"taintReason"`
}

type frState struct {
	Runtimes map[string]*frRuntimeState `json:"runtimes"`
	Tools    map[string]*frToolState    `json:"tools"`
}

func frLoadState() frState {
	GinkgoHelper()
	out, err := testExec.ExecBash("cat ~/.local/share/tomei/state.json")
	Expect(err).NotTo(HaveOccurred(), out)
	var st frState
	Expect(json.Unmarshal([]byte(out), &st)).To(Succeed(), out)
	return st
}

func frRuntime(st frState) *frRuntimeState {
	GinkgoHelper()
	rs := st.Runtimes[frRuntimeName]
	Expect(rs).NotTo(BeNil(), "runtime %s is missing from state", frRuntimeName)
	return rs
}

// frInstalls returns the mock `cargo install` log lines for pkg, oldest first.
func frInstalls(pkg string) []string {
	GinkgoHelper()
	out, err := testExec.ExecBash("cat " + frMockHome + "/cargo-installs.log 2>/dev/null || true")
	Expect(err).NotTo(HaveOccurred(), out)
	var lines []string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, pkg+"@") {
			lines = append(lines, line)
		}
	}
	return lines
}

func frExecBash(script string) {
	GinkgoHelper()
	out, err := testExec.ExecBash(script)
	Expect(err).NotTo(HaveOccurred(), out)
}

// frSetUpstreamChannel publishes version as the upstream release of a channel.
func frSetUpstreamChannel(alias, version string) {
	GinkgoHelper()
	frExecBash(fmt.Sprintf("mkdir -p %[1]s/upstream/channels && printf '%%s\\n' '%[3]s' > %[1]s/upstream/channels/%[2]s",
		frMockHome, alias, version))
}

// frPublishCrate makes version the latest upstream release of pkg, requiring
// rustc >= rustVersion to build.
func frPublishCrate(pkg, version, rustVersion string) {
	GinkgoHelper()
	frExecBash(fmt.Sprintf("mkdir -p %[1]s/upstream/crates/%[2]s && printf '%%s\\n' '%[3]s' > %[1]s/upstream/crates/%[2]s/latest && printf '%%s\\n' '%[4]s' > %[1]s/upstream/crates/%[2]s/%[3]s.rust-version",
		frMockHome, pkg, version, rustVersion))
}

// frSetRuntimeVersion rewrites the declared mock-rust version.
func frSetRuntimeVersion(version string) {
	GinkgoHelper()
	frExecBash(fmt.Sprintf(`printf 'package tomei\n\n_rtVersion: "%s"\n' > %sversion.cue`, version, frConfigDir))
}

// frActiveRustc is what the mock rustc proxy reports (the default toolchain).
func frActiveRustc() string {
	GinkgoHelper()
	out, err := testExec.ExecBash(frRtup + " rustc --version")
	Expect(err).NotTo(HaveOccurred(), out)
	return strings.TrimSpace(out)
}

// frApply runs tomei apply on the fixture with extra flags and requires it to
// succeed. why is reported, followed by the apply output, on failure.
func frApply(why string, flags ...string) string {
	GinkgoHelper()
	out, err := ExecApply(testExec, append(flags, frConfigDir)...)
	Expect(err).NotTo(HaveOccurred(), "%s\n--- tomei apply output ---\n%s", why, out)
	return out
}

func frExpectNoTaints() {
	GinkgoHelper()
	st := frLoadState()
	Expect(frRuntime(st).TaintReason).To(BeEmpty(), "runtime %s still tainted", frRuntimeName)
	for _, name := range []string{frLatestTool, frPinnedTool} {
		ts := st.Tools[name]
		Expect(ts).NotTo(BeNil(), "tool %s is missing from state", name)
		Expect(ts.TaintReason).To(BeEmpty(), "tool %s still tainted", name)
	}
}

func floatingRefreshTests() {

	BeforeAll(func() {
		By("Initializing tomei for floating-refresh tests")
		_, _ = testExec.Exec("tomei", "init", "--yes", "--force")
	})

	BeforeEach(func() {
		By("Resetting tomei state, the mock runtime and the declared version")
		frExecBash(`echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json`)
		frExecBash("rm -rf " + frMockHome)
		frSetRuntimeVersion("stable")
		frSetUpstreamChannel("stable", "1.0.0")
	})

	// #309: on a clean machine resolveVersion fails before bootstrap (no rustc
	// yet). The alias must still be recorded as alias, with the version that is
	// actually installed after bootstrap.
	It("records a first-installed alias runtime as versionKind alias with the installed version (#309)", func() {
		By("Applying on a clean machine")
		frApply("initial apply must succeed")
		Expect(frActiveRustc()).To(Equal("rustc 1.0.0 (mock)"))

		By("Checking the runtime state")
		rs := frRuntime(frLoadState())
		Expect(rs.SpecVersion).To(Equal("stable"))
		Expect(rs.VersionKind).To(Equal("alias"), "a non-numeric spec version must be recorded as alias")
		Expect(rs.Version).To(Equal("1.0.0"), "state must record the version resolved after bootstrap")
	})

	// #308: --update-runtimes moves the alias forward. State must record the
	// version resolved after bootstrap, so taintOnUpgrade fires.
	It("records the post-update version on --update-runtimes and rebuilds dependent tools (#308)", func() {
		By("Pre-installing the mock rustup outside tomei so resolveVersion works on first install (isolates #308 from #309)")
		frExecBash(frRtup + " init stable")

		By("Applying the initial configuration")
		frApply("initial apply must succeed")
		rs := frRuntime(frLoadState())
		Expect(rs.VersionKind).To(Equal("alias"))
		Expect(rs.Version).To(Equal("1.0.0"))
		latestBefore := len(frInstalls(frLatestTool))
		pinnedBefore := len(frInstalls(frPinnedTool))
		Expect(latestBefore).To(Equal(1))
		Expect(pinnedBefore).To(Equal(1))

		By("Moving upstream stable to 2.0.0")
		frSetUpstreamChannel("stable", "2.0.0")

		By("Applying with --update-runtimes")
		frApply("--update-runtimes must succeed", "--update-runtimes")

		By("Checking the toolchain really moved (bootstrap.update ran with the alias)")
		Expect(frActiveRustc()).To(Equal("rustc 2.0.0 (mock)"))

		By("Checking state records the post-update version")
		rs = frRuntime(frLoadState())
		Expect(rs.Version).To(Equal("2.0.0"), "state must record the version resolved after bootstrap.update")
		Expect(rs.VersionKind).To(Equal("alias"))

		By("Checking taintOnUpgrade rebuilt each dependent tool once against the new toolchain")
		latest := frInstalls(frLatestTool)
		pinned := frInstalls(frPinnedTool)
		Expect(latest).To(HaveLen(latestBefore+1), "latest tool must be rebuilt exactly once: %v", latest)
		Expect(pinned).To(HaveLen(pinnedBefore+1), "pinned tool must be rebuilt exactly once: %v", pinned)
		Expect(latest[len(latest)-1]).To(HaveSuffix("rustc=2.0.0"))
		Expect(pinned[len(pinned)-1]).To(HaveSuffix("rustc=2.0.0"))
		frExpectNoTaints()
	})

	// #314 (with #310 for the install count): --sync re-resolves the latest
	// tool, so it must also refresh the floating runtime the tool is built
	// with, before the tool.
	It("refreshes the floating runtime before the latest tool on --sync (#314)", func() {
		By("Applying the initial configuration")
		frApply("initial apply must succeed")
		latestBefore := len(frInstalls(frLatestTool))
		pinnedBefore := len(frInstalls(frPinnedTool))
		Expect(latestBefore).To(Equal(1))
		Expect(pinnedBefore).To(Equal(1))

		By("Moving upstream: stable is 2.0.0 and the latest mock-crate (2.0.0) requires rustc 2.0.0")
		frSetUpstreamChannel("stable", "2.0.0")
		frPublishCrate(frLatestTool, "2.0.0", "2.0.0")

		By("Applying with --sync")
		frApply("--sync must refresh the floating runtime before rebuilding the latest tool", "--sync")

		By("Checking the runtime was refreshed")
		Expect(frActiveRustc()).To(Equal("rustc 2.0.0 (mock)"))
		Expect(frRuntime(frLoadState()).Version).To(Equal("2.0.0"))

		By("Checking the latest tool was installed exactly once, after the runtime refresh")
		latest := frInstalls(frLatestTool)
		Expect(latest).To(HaveLen(latestBefore+1), "latest tool must be installed exactly once: %v", latest)
		Expect(latest[len(latest)-1]).To(Equal("mock-crate@2.0.0 rustc=2.0.0"))

		By("Checking the exact-pinned tool was rebuilt once by taintOnUpgrade")
		pinned := frInstalls(frPinnedTool)
		Expect(pinned).To(HaveLen(pinnedBefore+1), "pinned tool must be rebuilt exactly once: %v", pinned)
		Expect(pinned[len(pinned)-1]).To(Equal("mock-pinned-crate@0.1.0 rustc=2.0.0"))

		By("Checking no taint is left in state")
		frExpectNoTaints()

		By("Checking a second apply is a no-op")
		output := frApply("second apply must succeed")
		Expect(output).To(ContainSubstring("No changes to apply"))
		Expect(frInstalls(frLatestTool)).To(HaveLen(latestBefore + 1))
		Expect(frInstalls(frPinnedTool)).To(HaveLen(pinnedBefore + 1))
	})

	// #310: a tool already reinstalled in its layer must not be reinstalled
	// again by the taintOnUpgrade cascade in the same run. Exact-pinned tools
	// are still rebuilt (once).
	It("installs each dependent tool once when the runtime changes under --update-all (#310)", func() {
		By("Applying the initial configuration")
		frApply("initial apply must succeed")
		latestBefore := len(frInstalls(frLatestTool))
		pinnedBefore := len(frInstalls(frPinnedTool))
		Expect(latestBefore).To(Equal(1))
		Expect(pinnedBefore).To(Equal(1))

		By("Pinning the runtime to exact 2.0.0")
		frSetRuntimeVersion("2.0.0")

		By("Applying with --update-all")
		frApply("--update-all must succeed", "--update-all")

		By("Checking the runtime switched to 2.0.0")
		Expect(frActiveRustc()).To(Equal("rustc 2.0.0 (mock)"))
		Expect(frRuntime(frLoadState()).Version).To(Equal("2.0.0"))

		By("Checking each dependent tool was installed exactly once")
		latest := frInstalls(frLatestTool)
		pinned := frInstalls(frPinnedTool)
		Expect(latest).To(HaveLen(latestBefore+1), "latest tool must be installed exactly once in one apply: %v", latest)
		Expect(pinned).To(HaveLen(pinnedBefore+1), "pinned tool must be rebuilt exactly once: %v", pinned)
		Expect(latest[len(latest)-1]).To(HaveSuffix("rustc=2.0.0"))
		Expect(pinned[len(pinned)-1]).To(HaveSuffix("rustc=2.0.0"))
		frExpectNoTaints()
	})

	AfterAll(func() {
		By("Cleaning up floating-refresh-test state")
		_, _ = testExec.ExecBash(`echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json`)
		_, _ = testExec.ExecBash("rm -rf " + frMockHome)
		_, _ = testExec.ExecBash(`printf 'package tomei\n\n_rtVersion: "stable"\n' > ~/floating-refresh-test/version.cue`)
	})
}
