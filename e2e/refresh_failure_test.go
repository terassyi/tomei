//go:build e2e

package e2e

import (
	"encoding/json"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Acceptance spec for #313: a failed refresh of an installed floating tool
// whose spec did not change does not fail the apply. The previous install and
// its state are kept, the failure is reported in a "not refreshed" section,
// the exit code is 0, and the next plain run does not retry it.
//
// Fixture: e2e/config/refresh-failure-test/
//   - rf-rt: exact delegation runtime; its install command copies
//     /tmp/rf-upstream/version into the tool's BinPath and fails while
//     /tmp/rf-upstream/broken-<package> exists.
//   - rf-broken, rf-sibling: latest tools on rf-rt (one delegation group).

const (
	rfConfigDir = "~/refresh-failure-test/"
	// rfSectionHeader is the header of the post-apply section listing tools
	// whose refresh failed while their previous version was kept.
	rfSectionHeader = "tool(s) not refreshed (previous version kept):"
	// rfSyncHint is the retry hint for a sync_update tool that no floating
	// runtime holds back.
	rfSyncHint = "Run with --sync again to retry the refresh."
)

type rfToolJSON struct {
	Version     string `json:"version"`
	TaintReason string `json:"taintReason"`
	UpdatedAt   string `json:"updatedAt"`
	BinPath     string `json:"binPath"`
}

func rfGetTool(name string) rfToolJSON {
	GinkgoHelper()
	out, err := testExec.Exec("tomei", "get", "tools", name, "-o", "json")
	Expect(err).NotTo(HaveOccurred(), out)
	var m map[string]rfToolJSON
	Expect(json.Unmarshal([]byte(out), &m)).To(Succeed(), out)
	ts, ok := m[name]
	Expect(ok).To(BeTrue(), "tool %s is missing from `tomei get` output:\n%s", name, out)
	return ts
}

// rfInstalledVersion is the upstream version the mock installed for a tool.
func rfInstalledVersion(name string) string {
	GinkgoHelper()
	out, err := testExec.ExecBash("cat /tmp/rf-rt/bin/" + name)
	Expect(err).NotTo(HaveOccurred(), out)
	return strings.TrimSpace(out)
}

func rfBash(script string) {
	GinkgoHelper()
	out, err := testExec.ExecBash(script)
	Expect(err).NotTo(HaveOccurred(), out)
}

func refreshFailureTests() {

	BeforeAll(func() {
		By("Resetting state for refresh-failure tests")
		_, _ = testExec.Exec("tomei", "init", "--yes", "--force")
		_, _ = testExec.ExecBash(`echo '{"runtimes":{},"tools":{},"installers":{},"installerRepositories":{}}' > ~/.local/share/tomei/state.json`)
		_, _ = testExec.ExecBash("rm -rf /tmp/rf-rt /tmp/rf-upstream")
		rfBash("mkdir -p /tmp/rf-upstream && echo 1.0.0 > /tmp/rf-upstream/version")
	})

	It("installs the mock runtime and both latest tools", func() {
		output, err := ExecApply(testExec, rfConfigDir)
		Expect(err).NotTo(HaveOccurred(), output)
		Expect(rfInstalledVersion("rf-broken")).To(Equal("1.0.0"))
		Expect(rfInstalledVersion("rf-sibling")).To(Equal("1.0.0"))
	})

	It("keeps the previous install and exits 0 when the --sync refresh of one tool fails", func() {
		before := rfGetTool("rf-broken")

		By("Publishing 2.0.0 upstream and breaking the refresh of rf-broken")
		rfBash("echo 2.0.0 > /tmp/rf-upstream/version && touch /tmp/rf-upstream/broken-rf-broken")

		By("Applying with --sync")
		output, err := ExecApply(testExec, "--sync", rfConfigDir)
		Expect(err).NotTo(HaveOccurred(), "a refresh-only failure must exit 0:\n%s", output)

		By("Checking the not-refreshed section and the summary")
		Expect(output).To(ContainSubstring("1 " + rfSectionHeader))
		Expect(output).To(ContainSubstring("rf-broken"))
		Expect(output).To(ContainSubstring("tomei logs tool/rf-broken"))
		Expect(output).To(MatchRegexp(`(?m)^`+regexp.QuoteMeta(rfSyncHint)+`\r?$`), "the exact --sync retry hint")
		Expect(output).NotTo(ContainSubstring("--update-all"), "rf-rt is exact: no runtime holds rf-broken back")
		Expect(output).To(ContainSubstring("Not refreshed: 1"))
		Expect(output).NotTo(ContainSubstring("Failed:"))
		Expect(output).NotTo(ContainSubstring("Apply completed with errors"))

		By("Checking the previous install and its state are kept, untainted")
		after := rfGetTool("rf-broken")
		Expect(after.Version).To(Equal(before.Version))
		Expect(after.UpdatedAt).To(Equal(before.UpdatedAt), "the state of rf-broken is not rewritten")
		Expect(after.BinPath).To(Equal(before.BinPath))
		Expect(after.TaintReason).To(BeEmpty(), "the flag taint is cleared")
		Expect(rfInstalledVersion("rf-broken")).To(Equal("1.0.0"))

		By("Checking the sibling in the same delegation group was refreshed")
		Expect(rfInstalledVersion("rf-sibling")).To(Equal("2.0.0"))

		By("Checking the failure log is kept for `tomei logs`")
		logs, err := testExec.Exec("tomei", "logs", "tool/rf-broken")
		Expect(err).NotTo(HaveOccurred(), logs)
		Expect(logs).To(ContainSubstring("upstream of rf-broken is unreachable"))
	})

	It("does not retry the refresh on the next plain run", func() {
		output, err := ExecApply(testExec, rfConfigDir)
		Expect(err).NotTo(HaveOccurred(), output)
		Expect(output).To(ContainSubstring("No changes to apply"))
		Expect(output).NotTo(ContainSubstring(rfSectionHeader))
		Expect(rfInstalledVersion("rf-broken")).To(Equal("1.0.0"))
	})

	It("refreshes the tool with --sync once upstream recovers", func() {
		rfBash("rm -f /tmp/rf-upstream/broken-rf-broken")
		output, err := ExecApply(testExec, "--sync", rfConfigDir)
		Expect(err).NotTo(HaveOccurred(), output)
		Expect(output).NotTo(ContainSubstring(rfSectionHeader))
		Expect(rfInstalledVersion("rf-broken")).To(Equal("2.0.0"))
	})

	AfterAll(func() {
		By("Cleaning up refresh-failure-test state")
		_, _ = testExec.ExecBash("rm -rf /tmp/rf-rt /tmp/rf-upstream")
	})
}
