package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/terassyi/tomei/internal/installer/engine"
	tomeilog "github.com/terassyi/tomei/internal/log"
	"github.com/terassyi/tomei/internal/resource"
)

// TestLogPrivilegedSkips covers the --system gate that strips privileged
// resources from `tomei apply` input (scopeResources under ScopeUser) and
// reports them (logPrivilegedSkips). Post-SUB4 the predicate auto-extends to
// both Commands and download/registry privileged tools; this test pins the
// per-resource slog `reason` attribute and the summary text.
//
// Cannot t.Parallel(): slog.SetDefault mutates global state.
// Subtests below run sequentially for the same reason — DO NOT add
// t.Parallel() inside the subtests; capture-then-cleanup breaks because
// parallel siblings would race on the same process-global default logger.
func TestLogPrivilegedSkips(t *testing.T) {
	// scopeAndLog composes the pure scope split with the skip logging, as
	// apply does under the default (user) scope.
	scopeAndLog := func(w io.Writer, in []resource.Resource) []resource.Resource {
		s := scopeResources(in, ScopeUser)
		logPrivilegedSkips(w, s.skippedPrivileged)
		return s.user
	}
	capture := func(t *testing.T) *bytes.Buffer {
		t.Helper()
		// Pattern mirrors cmd/tomei/system_engine_test.go:68-77; LevelInfo
		// here because apply.go's per-resource skip log is slog.Info.
		var buf bytes.Buffer
		handler := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })
		return &buf
	}

	commandsTool := func(name string, priv bool) *resource.Tool {
		return &resource.Tool{
			BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: name}},
			ToolSpec: &resource.ToolSpec{
				Commands:   &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"echo " + name}}},
				Privileged: priv,
			},
		}
	}
	downloadTool := func(name string, priv bool) *resource.Tool {
		return &resource.Tool{
			BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: name}},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "aqua",
				Version:      "1.0.0",
				Source:       &resource.DownloadSource{URL: "https://example.com/" + name + ".tar.gz"},
				Privileged:   priv,
			},
		}
	}
	registryTool := func(name string, priv bool) *resource.Tool {
		return &resource.Tool{
			BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: name}},
			ToolSpec: &resource.ToolSpec{
				InstallerRef: "aqua",
				Package:      &resource.Package{Owner: "owner", Repo: name},
				Privileged:   priv,
			},
		}
	}

	const cmdsReason = "requires sudo cache for shell commands"
	const placeReason = "places a symlink in the system bin directory requiring sudo"
	const summaryFragment = "privileged tools require a sudo cache for shell commands or for placing symlinks in the system bin directory"

	t.Run("privileged commands tool is filtered with commands reason", func(t *testing.T) {
		buf := capture(t)
		var w bytes.Buffer
		got := scopeAndLog(&w, []resource.Resource{commandsTool("priv-cmds", true)})
		assert.Empty(t, got, "privileged tool must be filtered out")
		assert.Contains(t, buf.String(), "reason="+`"`+cmdsReason+`"`, "slog must carry the commands reason")
		assert.Contains(t, buf.String(), "name=priv-cmds")
		assert.Contains(t, w.String(), "1 privileged resource(s) skipped")
		assert.Contains(t, w.String(), summaryFragment)
		assert.Contains(t, w.String(), "tomei apply --system")
	})

	t.Run("privileged download tool is filtered with placement reason", func(t *testing.T) {
		buf := capture(t)
		var w bytes.Buffer
		got := scopeAndLog(&w, []resource.Resource{downloadTool("priv-dl", true)})
		assert.Empty(t, got)
		assert.Contains(t, buf.String(), "reason="+`"`+placeReason+`"`)
		assert.Contains(t, buf.String(), "name=priv-dl")
		assert.Contains(t, w.String(), "1 privileged resource(s) skipped")
		assert.Contains(t, w.String(), summaryFragment)
	})

	t.Run("privileged registry tool uses the same placement reason as download", func(t *testing.T) {
		buf := capture(t)
		var w bytes.Buffer
		got := scopeAndLog(&w, []resource.Resource{registryTool("priv-reg", true)})
		assert.Empty(t, got)
		assert.Contains(t, buf.String(), "reason="+`"`+placeReason+`"`)
		assert.Contains(t, buf.String(), "name=priv-reg")
	})

	t.Run("mixed privileged and non-privileged: non-privileged passes through", func(t *testing.T) {
		buf := capture(t)
		var w bytes.Buffer
		input := []resource.Resource{
			commandsTool("priv-cmds", true),
			commandsTool("plain-cmds", false),
			downloadTool("priv-dl", true),
		}
		got := scopeAndLog(&w, input)
		assert.Len(t, got, 1)
		assert.Equal(t, "plain-cmds", got[0].Name())
		assert.Contains(t, buf.String(), "name=priv-cmds")
		assert.Contains(t, buf.String(), "name=priv-dl")
		assert.NotContains(t, buf.String(), "name=plain-cmds")
		assert.Contains(t, w.String(), "2 privileged resource(s) skipped")
	})

	// skipMsg is the literal log message emitted by logPrivilegedSkips
	// per-resource. The negative-path subtests assert it's absent from the
	// captured buffer (rather than asserting buf is fully empty), so unrelated
	// concurrent slog emissions cannot induce a false failure.
	const skipMsg = "skipping privileged resource"

	t.Run("empty input emits no log and no summary", func(t *testing.T) {
		buf := capture(t)
		var w bytes.Buffer
		got := scopeAndLog(&w, nil)
		assert.Empty(t, got)
		assert.NotContains(t, buf.String(), skipMsg, "no privileged-skip emission expected")
		assert.Empty(t, w.String())
	})

	t.Run("no privileged resources emits no log and no summary", func(t *testing.T) {
		buf := capture(t)
		var w bytes.Buffer
		input := []resource.Resource{commandsTool("plain-a", false), commandsTool("plain-b", false)}
		got := scopeAndLog(&w, input)
		assert.Len(t, got, 2)
		assert.NotContains(t, buf.String(), skipMsg, "no privileged-skip emission expected when nothing is filtered")
		assert.Empty(t, w.String())
	})
}

// TestLogNonPrivilegedSkips covers --system-only's reverse filter: strip
// non-privileged user resources, keep only privileged (scopeResources under
// ScopeSystemOnly), and report the stripped ones (logNonPrivilegedSkips).
// Same slog constraints as TestLogPrivilegedSkips — sequential subtests.
func TestLogNonPrivilegedSkips(t *testing.T) {
	// scopeAndLog composes the pure scope split with the skip logging, as
	// apply does under --system-only.
	scopeAndLog := func(w io.Writer, in []resource.Resource) []resource.Resource {
		s := scopeResources(in, ScopeSystemOnly)
		logNonPrivilegedSkips(w, s.skippedNonPrivileged)
		return s.user
	}
	capture := func(t *testing.T) *bytes.Buffer {
		t.Helper()
		var buf bytes.Buffer
		handler := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })
		return &buf
	}

	tool := func(name string, priv bool) *resource.Tool {
		return &resource.Tool{
			BaseResource: resource.BaseResource{Metadata: resource.Metadata{Name: name}},
			ToolSpec: &resource.ToolSpec{
				Commands:   &resource.ToolCommandSet{CommandSet: resource.CommandSet{Install: []string{"echo " + name}}},
				Privileged: priv,
			},
		}
	}

	t.Run("strips non-privileged, keeps privileged", func(t *testing.T) {
		// Use disjoint names (alpha = non-priv, omega = priv) so the
		// negative assertion below is not vulnerable to slog's
		// end-of-line newline rendering: a trailing-space match like
		// "name=priv " would miss "name=priv\n" and the priv tool could
		// be silently logged without the test catching it. Substrings
		// chosen here cannot prefix each other.
		buf := capture(t)
		var w bytes.Buffer
		got := scopeAndLog(&w, []resource.Resource{
			tool("alpha", false),
			tool("omega", true),
		})
		assert.Len(t, got, 1, "only the privileged tool should remain")
		assert.Equal(t, "omega", got[0].Name())
		assert.Contains(t, buf.String(), "name=alpha")
		assert.NotContains(t, buf.String(), "name=omega", "privileged tool must not be logged as skipped")
		// Exactly one "skipping non-privileged" line should appear.
		assert.Equal(t, 1, strings.Count(buf.String(), "skipping non-privileged resource"))
		assert.Contains(t, w.String(), "1 non-privileged resource(s) skipped")
		assert.Contains(t, w.String(), "--system-only restricts apply")
	})

	t.Run("all privileged: empty summary, returns unchanged set", func(t *testing.T) {
		buf := capture(t)
		var w bytes.Buffer
		got := scopeAndLog(&w, []resource.Resource{
			tool("priv-1", true),
			tool("priv-2", true),
		})
		assert.Len(t, got, 2)
		assert.NotContains(t, buf.String(), "skipping non-privileged")
		assert.Empty(t, w.String())
	})

	t.Run("all non-privileged: returns empty, logs all", func(t *testing.T) {
		buf := capture(t)
		var w bytes.Buffer
		got := scopeAndLog(&w, []resource.Resource{
			tool("a", false),
			tool("b", false),
		})
		assert.Empty(t, got)
		assert.Contains(t, buf.String(), "name=a")
		assert.Contains(t, buf.String(), "name=b")
		assert.Contains(t, w.String(), "2 non-privileged resource(s) skipped")
	})
}

// refreshFailedHeader is the header of the post-apply section listing tools
// whose refresh failed while their previous version was kept (#313).
const refreshFailedHeader = "tool(s) not refreshed (previous version kept):"

// Retry hints of the "not refreshed" section (#313). A tool without a
// floating runtime is retried by the flag of its taint reason; a tool that a
// floating runtime would hold back (RefreshFailure.Runtime) is retried only
// together with that runtime, so it gets a line naming the tools and the
// runtime with --update-all, never --update-tools or --update-runtimes alone.
const (
	refreshHintSync        = "Run with --sync again to retry the refresh."
	refreshHintUpdateTools = "Run with --update-tools (or --update-all) again to retry the refresh."
)

// refreshHintRuntime is the hint for tools held back by floating runtime rt.
func refreshHintRuntime(tools, rt string) string {
	return "Run with --update-all (or --update-tools --update-runtimes) again to retry the refresh of " + tools + " together with their runtime " + rt + "."
}

// refreshHintLines returns the retry hint lines of out.
func refreshHintLines(out string) []string {
	var lines []string
	for l := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(l, "Run with ") {
			lines = append(lines, l)
		}
	}
	return lines
}

// TestReportApplySkips_RefreshFailed pins the "not refreshed" section (#313
// D5/A4/A7): each tool is listed with its error and the command to read its
// log, and the retry hint follows the taint reason that selected the tool
// (sync_update -> --sync, update_requested -> --update-tools / --update-all),
// not the flags of the current run, unless a floating runtime would hold the
// tool back (Copilot #325): then --update-all naming the tools and runtime.
func TestReportApplySkips_RefreshFailed(t *testing.T) {
	t.Parallel()

	syncFail := engine.RefreshFailure{Kind: resource.KindTool, Name: "gh", TaintReason: resource.TaintReasonSyncUpdate, Error: errors.New("upstream unreachable")}
	updateFail := engine.RefreshFailure{Kind: resource.KindTool, Name: "jq", TaintReason: resource.TaintReasonUpdateRequested, Error: errors.New("404 not found")}
	goA := engine.RefreshFailure{Kind: resource.KindTool, Name: "gopls", TaintReason: resource.TaintReasonUpdateRequested, Runtime: "go", Error: errors.New("proxy unreachable")}
	goB := engine.RefreshFailure{Kind: resource.KindTool, Name: "staticcheck", TaintReason: resource.TaintReasonSyncUpdate, Runtime: "go", Error: errors.New("proxy unreachable")}
	rustA := engine.RefreshFailure{Kind: resource.KindTool, Name: "ripgrep", TaintReason: resource.TaintReasonUpdateRequested, Runtime: "rust", Error: errors.New("crates.io unreachable")}

	tests := []struct {
		name   string
		failed []engine.RefreshFailure
		// wantHints are the retry hint lines, in any order.
		wantHints []string
	}{
		{name: "sync_update", failed: []engine.RefreshFailure{syncFail}, wantHints: []string{refreshHintSync}},
		{name: "update_requested", failed: []engine.RefreshFailure{updateFail}, wantHints: []string{refreshHintUpdateTools}},
		{name: "both reasons", failed: []engine.RefreshFailure{syncFail, updateFail}, wantHints: []string{refreshHintSync, refreshHintUpdateTools}},
		{
			name:      "floating runtime (update_requested)",
			failed:    []engine.RefreshFailure{goA},
			wantHints: []string{refreshHintRuntime("gopls", "go")},
		},
		{
			// The runtime decides the hint whatever the taint reason was.
			name:      "floating runtime, both reasons, tools of one runtime on one line",
			failed:    []engine.RefreshFailure{goA, goB},
			wantHints: []string{refreshHintRuntime("gopls, staticcheck", "go")},
		},
		{
			name:      "two floating runtimes",
			failed:    []engine.RefreshFailure{goA, rustA},
			wantHints: []string{refreshHintRuntime("gopls", "go"), refreshHintRuntime("ripgrep", "rust")},
		},
		{
			name:      "floating runtime mixed with tools without one",
			failed:    []engine.RefreshFailure{syncFail, goA, updateFail},
			wantHints: []string{refreshHintSync, refreshHintUpdateTools, refreshHintRuntime("gopls", "go")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var w bytes.Buffer
			reportApplySkips(&w, fakeSkipReporter{refreshFailed: tt.failed})
			out := w.String()

			assert.Contains(t, out, fmt.Sprintf("%d %s", len(tt.failed), refreshFailedHeader))
			assert.Equal(t, 1, strings.Count(out, refreshFailedHeader), "one section")
			for _, f := range tt.failed {
				assert.Contains(t, out, fmt.Sprintf("  - %s: %v (see: tomei logs tool/%s)", f.Name, f.Error, f.Name))
			}
			assert.ElementsMatch(t, tt.wantHints, refreshHintLines(out))
			assert.NotContains(t, out, "Run with --update-runtimes", "never suggest --update-runtimes alone")
		})
	}

	t.Run("none", func(t *testing.T) {
		t.Parallel()
		var w bytes.Buffer
		reportApplySkips(&w, fakeSkipReporter{})
		assert.NotContains(t, w.String(), refreshFailedHeader)
		assert.Empty(t, refreshHintLines(w.String()))
	})
}

// TestHardFailures pins that the failure details list only the failures that
// failed the apply (#313 A4): soft refresh failures are dropped by kind and
// name, everything else is kept.
func TestHardFailures(t *testing.T) {
	t.Parallel()

	failed := []tomeilog.FailedResource{
		{Kind: resource.KindTool, Name: "gh"},
		{Kind: resource.KindTool, Name: "jq"},
		{Kind: resource.KindRuntime, Name: "gh"},
	}
	soft := []engine.RefreshFailure{{Kind: resource.KindTool, Name: "gh", TaintReason: resource.TaintReasonSyncUpdate}}

	got := hardFailures(slices.Clone(failed), soft)
	assert.Equal(t, []tomeilog.FailedResource{
		{Kind: resource.KindTool, Name: "jq"},
		{Kind: resource.KindRuntime, Name: "gh"},
	}, got)

	assert.Equal(t, failed, hardFailures(slices.Clone(failed), nil), "nothing is dropped without soft failures")
}
