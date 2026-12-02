//go:build e2e

package e2e

import (
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// heldBackNoticeLine is the notice line naming latest-mock-tool, a latest
// tool on the floating (alias) runtime mock-rt, when an update flag holds it
// back because mock-rt is not updated in the same run.
const heldBackNoticeLine = "  - latest-mock-tool (runtime mock-rt)"

// reinstallLine matches the plan tree line of a resource marked for reinstall.
func reinstallLine(kindName string) string {
	return regexp.QuoteMeta(kindName) + `[^\n]*\[↻ reinstall\]`
}

// exactToolInstalls counts the installs of latest-exact-tool (a latest tool on
// the exact runtime mock-exact-rt); each install appends one line.
func exactToolInstalls() int {
	GinkgoHelper()
	out, err := testExec.ExecBash("cat /tmp/mock-exact-rt/installs 2>/dev/null || true")
	Expect(err).NotTo(HaveOccurred())
	return strings.Count(out, "latest-exact-package")
}

func updateFlagsTests() {

	BeforeAll(func() {
		By("Resetting state for update-flags tests")
		_, _ = testExec.Exec("tomei", "init", "--yes", "--force")
		_, _ = testExec.ExecBash(`echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json`)
		// Clean up any leftover artifacts
		_, _ = testExec.ExecBash("rm -rf /tmp/mock-rt /tmp/mock-exact-rt")
	})

	Context("Initial Setup", func() {
		It("validates update-flags-test manifests", func() {
			By("Running tomei validate")
			output, err := testExec.Exec("tomei", "validate", "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(ContainSubstring("Validation successful"))
		})

		It("installs runtime and tool for update tests", func() {
			By("Applying update-flags-test manifests")
			output, err := ExecApply(testExec, "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(ContainSubstring("mock-rt"))

			By("Verifying runtime state")
			output, err = testExec.Exec("tomei", "get", "runtimes", "-o", "json")
			Expect(err).NotTo(HaveOccurred())
			// The resolved version should be 1.0.0 (from ResolveVersion echo)
			Expect(output).To(ContainSubstring("1.0.0"))
			// VersionKind should be alias (original spec was "stable")
			Expect(output).To(ContainSubstring("alias"))

			By("Checking marker file indicates install was used")
			marker, err := testExec.ExecBash("cat /tmp/mock-rt/marker")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(marker)).To(Equal("installed"))

			By("Checking the latest tool on the exact runtime was installed once")
			Expect(exactToolInstalls()).To(Equal(1))
		})

		It("is idempotent", func() {
			By("Running apply again without update flags")
			output, err := ExecApply(testExec, "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(ContainSubstring("No changes to apply"))
		})
	})

	Context("--update-runtimes", func() {
		It("shows reinstall in plan for alias-versioned runtime", func() {
			By("Running plan with --update-runtimes")
			output, err := testExec.Exec("tomei", "plan", "--update-runtimes", "--no-color", "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())

			By("Checking that runtime is marked for reinstall")
			Expect(output).To(MatchRegexp(reinstallLine("Runtime/mock-rt")))
			Expect(output).NotTo(MatchRegexp(reinstallLine("Runtime/mock-exact-rt")), "an exact runtime is not updated")
		})

		It("reinstalls alias runtime via --update-runtimes using update command", func() {
			By("Applying with --update-runtimes")
			output, err := ExecApply(testExec, "--update-runtimes", "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())

			By("Checking runtime was reinstalled")
			Expect(output).To(ContainSubstring("mock-rt"))

			By("Checking marker file indicates update command was used")
			marker, err := testExec.ExecBash("cat /tmp/mock-rt/marker")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(marker)).To(Equal("updated"))
		})

		It("is idempotent after update", func() {
			By("Running apply without update flags")
			output, err := ExecApply(testExec, "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(ContainSubstring("No changes to apply"))
		})
	})

	// --update-tools does not update runtimes. A latest tool on an exact
	// runtime is re-resolved as before; a latest tool on a floating runtime
	// (latest-mock-tool on the alias runtime mock-rt) is held back with a
	// notice pointing at --update-all (#314).
	Context("--update-tools", func() {
		It("shows reinstall in plan for the latest tool on the exact runtime only", func() {
			By("Running plan with --update-tools")
			output, err := testExec.Exec("tomei", "plan", "--update-tools", "--no-color", "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())

			By("Checking that the latest tool on the exact runtime is marked for reinstall")
			Expect(output).To(MatchRegexp(reinstallLine("Tool/latest-exact-tool")))
			Expect(output).To(ContainSubstring("1 to reinstall"))

			By("Checking that the latest tool on the floating runtime is held back with a notice")
			Expect(output).NotTo(MatchRegexp(reinstallLine("Tool/latest-mock-tool")))
			Expect(output).NotTo(MatchRegexp(reinstallLine("Runtime/mock-rt")), "--update-tools does not update runtimes")
			Expect(output).To(ContainSubstring(heldBackNoticeLine))
			Expect(output).To(ContainSubstring("--update-all"))
		})

		It("reinstalls the latest tool on the exact runtime and holds back the one on the floating runtime", func() {
			before := exactToolInstalls()
			_, err := testExec.ExecBash("echo installed > /tmp/mock-rt/marker")
			Expect(err).NotTo(HaveOccurred())

			By("Applying with --update-tools")
			output, err := ExecApply(testExec, "--update-tools", "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())

			By("Checking the latest tool on the exact runtime was reinstalled exactly once")
			Expect(exactToolInstalls()).To(Equal(before + 1))

			By("Checking the runtime was not updated")
			marker, err := testExec.ExecBash("cat /tmp/mock-rt/marker")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(marker)).To(Equal("installed"), "--update-tools must not run bootstrap.update")

			By("Checking the held-back tool is reported in the plan preview and again after the run")
			Expect(strings.Count(output, heldBackNoticeLine)).To(Equal(2), "apply output:\n%s", output)
		})

		It("is idempotent after update-tools", func() {
			By("Running apply without update flags")
			output, err := ExecApply(testExec, "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(ContainSubstring("No changes to apply"))
			Expect(output).NotTo(ContainSubstring(heldBackNoticeLine), "no taint is left behind for the held-back tool")
		})
	})

	Context("--update-all", func() {
		BeforeAll(func() {
			By("Resetting marker file before update-all tests")
			_, _ = testExec.ExecBash("echo installed > /tmp/mock-rt/marker")
		})

		It("shows plan with alias runtime reinstall", func() {
			By("Running plan with --update-all")
			output, err := testExec.Exec("tomei", "plan", "--update-all", "--no-color", "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())

			By("Checking alias runtime and both latest tools are marked for reinstall (exact-versioned tool is not)")
			Expect(output).To(MatchRegexp(reinstallLine("Runtime/mock-rt")))
			Expect(output).To(MatchRegexp(reinstallLine("Tool/latest-mock-tool")))
			Expect(output).To(MatchRegexp(reinstallLine("Tool/latest-exact-tool")))
			Expect(output).NotTo(MatchRegexp(reinstallLine("Tool/mock-tool")))
			Expect(output).NotTo(ContainSubstring(heldBackNoticeLine), "the runtime is updated in the same run, so nothing is held back")
		})

		It("reinstalls alias runtime via --update-all using update command", func() {
			before := exactToolInstalls()

			By("Applying with --update-all")
			output, err := ExecApply(testExec, "--update-all", "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())

			By("Checking the latest tool on the exact runtime was reinstalled exactly once")
			Expect(exactToolInstalls()).To(Equal(before + 1))
			Expect(output).NotTo(ContainSubstring(heldBackNoticeLine))

			By("Checking runtime was reinstalled")
			Expect(output).To(ContainSubstring("mock-rt"))

			By("Checking marker file indicates update command was used")
			marker, err := testExec.ExecBash("cat /tmp/mock-rt/marker")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(marker)).To(Equal("updated"))
		})

		It("is idempotent after update-all", func() {
			By("Running apply without update flags")
			output, err := ExecApply(testExec, "~/update-flags-test/")
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(ContainSubstring("No changes to apply"))
		})
	})

	AfterAll(func() {
		By("Cleaning up update-flags-test state")
		_, _ = testExec.ExecBash("rm -rf /tmp/mock-rt /tmp/mock-exact-rt")
	})
}
