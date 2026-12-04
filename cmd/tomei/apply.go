package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/fatih/color"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"github.com/terassyi/tomei/internal/age"
	"github.com/terassyi/tomei/internal/config"
	"github.com/terassyi/tomei/internal/github"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/engine"
	"github.com/terassyi/tomei/internal/installer/place"
	"github.com/terassyi/tomei/internal/installer/repository"
	"github.com/terassyi/tomei/internal/installer/runtime"
	"github.com/terassyi/tomei/internal/installer/tool"
	tomeilog "github.com/terassyi/tomei/internal/log"
	"github.com/terassyi/tomei/internal/path"
	"github.com/terassyi/tomei/internal/registry/aqua"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
	"github.com/terassyi/tomei/internal/ui"
)

// applyConfig holds configuration for the apply command.
type applyConfig struct {
	loadConfig
	quiet               bool
	parallel            int
	yes                 bool
	timeout             time.Duration
	ignoreMinReleaseAge bool
}

var applyCfg applyConfig

var applyCmd = &cobra.Command{
	Use:   "apply <files or directories...>",
	Short: "Apply the configuration",
	Long: `Apply the configuration to install, upgrade, or remove resources.

Tomei compares the desired state (CUE manifests) with the current state
(state.json in the data directory, default ~/.local/share/tomei/) and performs the minimal set of actions
to reconcile the difference. Running apply twice with unchanged manifests
produces no changes (idempotent).

For manifest writing guides (presets, platform tags, resource types),
see "tomei cue --help".

For user-level resources (Runtime, Tool, ToolSet):
  tomei apply .
  tomei apply tools.cue runtime.cue
  tomei apply ~/.config/tomei/

For privileged resources (tools with privileged: true):
  tomei apply --system .

For system resources (SystemInstaller, SystemPackageRepository, SystemPackageSet):
  tomei apply --system .

With --system, tomei prompts for sudo credentials once and keeps the
timestamp refreshed. Privileged tool commands and system package operations
run as the invoking user, using the cached sudo ticket without re-prompting
(subject to sudoers policy). Without --system, privileged and system
resources are skipped with a warning.

For privileged + system reapply WITHOUT touching user-level resources:
  tomei apply --system-only .

--system-only is the inverse half: privileged tools and system resources
are applied, but non-privileged user-level resources (Runtime, non-priv
Tool, Installer, InstallerRepository) are skipped. Useful for CI
provisioning and cron-driven privileged reapply on servers. Mutually
exclusive with --system.`,
	Args: cobra.MinimumNArgs(1),
	RunE: runApply,
}

func init() {
	applyCfg.registerFlags(applyCmd)
	applyCmd.Flags().BoolVar(&applyCfg.quiet, "quiet", false, "Suppress progress output")
	applyCmd.Flags().IntVar(&applyCfg.parallel, "parallel", engine.DefaultParallelism, "Maximum number of parallel installations (1-20)")
	applyCmd.Flags().BoolVarP(&applyCfg.yes, "yes", "y", false, "Skip confirmation prompt")
	applyCmd.Flags().DurationVar(&applyCfg.timeout, "timeout", download.DefaultDownloadTimeout, "Per-download timeout (e.g., 5m, 10m, 1h)")
	applyCmd.Flags().BoolVar(&applyCfg.ignoreMinReleaseAge, "ignore-min-release-age", false, "Bypass the minimumReleaseAge gate and install regardless of upstream release age (aqua gating is best-effort: tag mismatches fail open)")
}

func runApply(cmd *cobra.Command, args []string) error {
	if applyCfg.noColor {
		color.NoColor = true
	}

	scope := scopeFromFlags()
	switch scope {
	case ScopeAll:
		cmd.Printf("Applying resources (including privileged and system) from %v\n", args)
	case ScopeSystemOnly:
		cmd.Printf("Applying privileged and system resources only from %v\n", args)
	default:
		cmd.Printf("Applying user-level resources from %v\n", args)
	}
	return executeApply(cmd.Context(), args, cmd.OutOrStdout(), &applyCfg, scope)
}

func executeApply(ctx context.Context, paths []string, w io.Writer, cfg *applyConfig, scope ApplyScope) error {
	// Load resources from paths (manifests)
	loader := config.NewLoader(nil, cfg.verifierOpts()...)
	resources, err := loader.LoadPaths(paths)
	if err != nil {
		return fmt.Errorf("failed to load resources: %w", err)
	}

	// Expand set resources (ToolSet, etc.) into individual resources
	resources, err = resource.ExpandSets(resources)
	if err != nil {
		return fmt.Errorf("failed to expand sets: %w", err)
	}

	// Split resources into what the user Engine and the SystemEngine handle
	// under this scope (plan computes its update taints over the same split).
	scoped := scopeResources(resources, scope)
	userResources, systemResources := scoped.user, scoped.system

	// Handle system resources: skip or prepare for execution
	var sysEng *engine.SystemEngine
	var supportedSystemResources []resource.Resource
	if !scope.IncludesSystemKinds() && len(systemResources) > 0 {
		for _, r := range systemResources {
			slog.Info("skipping system resource (use --system or --system-only)", "kind", r.Kind(), "name", r.Name())
		}
		fmt.Fprintf(w, "%d system resource(s) skipped. Use 'tomei apply --system' or 'tomei apply --system-only' to manage.\n\n", len(systemResources))
	}
	if scope.IncludesSystemKinds() && len(systemResources) > 0 {
		// Reject overlapping SystemPackageSet declarations before any
		// host mutation. Gated on IncludesSystemKinds() because outside
		// --system / --system-only the system resources are skipped
		// entirely and overlap is moot. See ValidateSystemPackageSetOverlap
		// for the full rationale on why the apt installer's Remove /
		// upgrade-drain paths are unsafe under multi-owner package state.
		if err := resource.ValidateSystemPackageSetOverlap(systemResources); err != nil {
			return fmt.Errorf("apply rejected: %w", err)
		}
		// Filter to resources with concrete installer implementations. As
		// of #198 all system kinds have installers; the helper is retained
		// so future system kinds can be staged through this channel.
		supported, skipped := filterSupportedSystemResources(systemResources)
		supportedSystemResources = supported
		if len(skipped) > 0 {
			for _, r := range skipped {
				slog.Info("skipping system resource (no installer wired)", "kind", r.Kind(), "name", r.Name())
			}
			fmt.Fprintf(w, "%d system resource(s) skipped (no installer wired for this kind).\n\n", len(skipped))
		}
	}

	// Report the user-kind resources this scope skips.
	logPrivilegedSkips(w, scoped.skippedPrivileged)
	logNonPrivilegedSkips(w, scoped.skippedNonPrivileged)

	// Load config from fixed path (~/.config/tomei/config.cue)
	appCfg, err := config.LoadConfig(config.DefaultConfigDir)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Setup paths from config
	pathConfig, err := path.NewFromConfig(appCfg)
	if err != nil {
		return fmt.Errorf("failed to initialize paths: %w", err)
	}

	// Check if tomei has been initialized
	stateFile := filepath.Join(pathConfig.UserDataDir(), "state.json")
	if _, err := os.Stat(stateFile); os.IsNotExist(err) {
		return fmt.Errorf("tomei is not initialized. Run 'tomei init' first")
	}

	// Ensure directories exist
	if err := path.EnsureDir(pathConfig.UserDataDir()); err != nil {
		return fmt.Errorf("failed to create data directory: %w", err)
	}
	if err := path.EnsureDir(pathConfig.UserBinDir()); err != nil {
		return fmt.Errorf("failed to create bin directory: %w", err)
	}

	// Create state store
	store, err := state.NewStore[state.UserState](pathConfig.UserDataDir())
	if err != nil {
		return fmt.Errorf("failed to create state store: %w", err)
	}

	// Create GitHub-aware HTTP clients:
	// - ghClient: API client with Client.Timeout for registry sync, version resolution
	// - dlClient: download client with transport-level timeouts only (no Client.Timeout)
	//   to allow large binary downloads to complete at any speed
	token := github.TokenFromEnv()
	ghClient := github.NewHTTPClient(token)
	dlClient := &http.Client{
		Transport: github.WrapTransport(token, download.DefaultTransport()),
	}

	// Sync registry if --sync flag is set, or if --update-tools/--update-all
	// is used (latest tools need latest registry for accurate resolution)
	if cfg.syncRegistry || cfg.updateTools || cfg.updateAll {
		if err := aqua.SyncRegistry(ctx, store, ghClient); err != nil {
			slog.Warn("failed to sync aqua registry", "error", err)
		}
	}

	// Show plan and ask for confirmation when there are changes
	updCfg := engine.UpdateConfig{
		SyncMode:            cfg.syncRegistry,
		UpdateTools:         cfg.updateTools || cfg.updateAll,
		UpdateRuntimes:      cfg.updateRuntimes || cfg.updateAll,
		IgnoreMinReleaseAge: cfg.ignoreMinReleaseAge,
	}
	// Show plan with all resources (system + user) for complete picture
	hasChanges, err := planForResources(w, resources, cfg.noColor, updCfg, scope)
	if err != nil {
		return fmt.Errorf("failed to plan: %w", err)
	}
	if hasChanges && !cfg.yes {
		fmt.Fprint(w, "\nDo you want to continue? [y/N] ")
		reader := bufio.NewReader(os.Stdin)
		answer, _ := reader.ReadString('\n')
		answer = strings.TrimSpace(strings.ToLower(answer))
		if answer != "y" && answer != "yes" { //nolint:goconst // simple confirmation pattern
			fmt.Fprintln(w, "Canceled.")
			return nil
		}
	}
	fmt.Fprintln(w)

	// Create installers
	downloader := download.NewDownloaderWithClient(dlClient, download.WithDownloadTimeout(cfg.timeout))
	toolsDir := pathConfig.UserDataDir() + "/tools"
	runtimesDir := pathConfig.UserDataDir() + "/runtimes"

	placer := place.NewPlacer(toolsDir)
	toolInstaller := tool.NewInstaller(downloader, placer, pathConfig.UserBinDir(), pathConfig.SystemBinDir())
	runtimeInstaller := runtime.NewInstaller(downloader, runtimesDir)
	reposDir := pathConfig.UserDataDir() + "/repositories"
	repoInstaller := repository.NewInstaller(reposDir)

	// Create engine with event handler for progress display
	eng := engine.NewEngine(toolInstaller, runtimeInstaller, repoInstaller, store)
	eng.SetParallelism(cfg.parallel)
	eng.SetUpdateConfig(updCfg)
	// minimumReleaseAge gate. Pass a nil httpClient so age builds its own
	// SSRF-hardened client for arbitrary Last-Modified hosts — the
	// token-bearing dlClient must not be reused (PAT-leak hazard). The aqua
	// client only ever talks to api.github.com.
	if !cfg.ignoreMinReleaseAge {
		eng.SetAgeFetcher(age.New(aqua.NewVersionClient(ghClient), nil))
	}
	// Under --system-only, scopeResources stripped non-priv
	// resources from userResources before the engine sees them, so the
	// reconciler would otherwise emit ActionRemove for their state
	// entries. Tell the engine to skip those removals so a prior plain
	// `tomei apply` is preserved.
	if !scope.IncludesUserKinds() {
		eng.SetSkipUserKindRemovals(true)
	}

	// Track results for summary
	results := &ui.ApplyResults{}

	// Create log store for capturing installation logs
	logsDir := pathConfig.UserCacheDir() + "/logs"
	logStore, err := tomeilog.NewStore(logsDir)
	if err != nil {
		slog.Warn("failed to create log store", "error", err)
	}
	if logStore != nil {
		defer logStore.Close()
	}

	// Set resolver configurer to be called after lock is acquired and state is loaded
	cacheDir := pathConfig.UserCacheDir() + "/registry/aqua"
	eng.SetResolverConfigurer(func(st *state.UserState) error {
		if st.Registry != nil && st.Registry.Aqua != nil {
			resolver := aqua.NewResolver(cacheDir, ghClient)
			ref := aqua.RegistryRef(st.Registry.Aqua.Ref)
			toolInstaller.SetResolver(resolver, ref)
			eng.SetReleaseTagResolver(resolver, ref)
			slog.Debug("configured aqua-registry resolver", "ref", st.Registry.Aqua.Ref)
		}
		return nil
	})

	// Create SystemEngine when system kinds are in scope (--system or
	// --system-only). Even with zero system resources in the manifest,
	// state may contain entries that need removal.
	if scope.IncludesSystemKinds() {
		// systemDownloader is an un-authenticated downloader (no GitHub token
		// wrap) for SystemPackageRepository GPG-key fetches. It deliberately
		// does NOT share dlClient with the user-tier downloader: dlClient
		// wraps a GitHub PAT via github.WrapTransport, which host-scopes the
		// token to github.com / *.githubusercontent.com. A manifest pointing
		// keyUrl at a github-hosted URL would otherwise leak the PAT to the
		// request log of any GitHub repo the manifest author controls.
		// Vendor GPG keys (download.docker.com, dl.google.com, etc.) need
		// no GitHub auth.
		//
		// cfg.timeout here bounds only the GPG-key HTTP fetch. The apt-get
		// update invoked at the tail of the apt installer's Install runs via
		// command.Executor (shell-out), independent of this timeout — on a
		// slow mirror it may run longer than --timeout.
		systemDownloader := download.NewDownloader(download.WithDownloadTimeout(cfg.timeout))
		se, err := createSystemEngine(pathConfig.SystemDataDir(), systemDownloader)
		if err != nil {
			return fmt.Errorf("failed to create system engine: %w", err)
		}
		sysEng = se
	}

	// Acquire sudo credentials when privileged work is in scope (--system
	// or --system-only), before TUI starts to allow the interactive
	// prompt. Always acquire when scope demands it, not only when the
	// manifest contains privileged tools, because privileged tools may
	// exist only in state (removal case).
	if scope.IncludesPrivileged() {
		handler := &sudoHandler{}
		if err := handler.Acquire(ctx); err != nil {
			return err
		}
		defer func() {
			if err := handler.Release(); err != nil {
				slog.Warn("failed to invalidate sudo timestamp", "error", err)
			}
		}()
		eng.SetPrivilegeHandler(handler)
		if sysEng != nil {
			sysEng.SetPrivilegeHandler(handler)
		}
	}

	// Choose TUI or ProgressManager based on TTY
	isTTY := isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd())
	var applyErr error
	if isTTY && !cfg.quiet {
		applyErr = runApplyWithTUI(ctx, eng, userResources, sysEng, supportedSystemResources, results, logStore, w, cfg)
	} else {
		applyErr = runApplyWithProgressManager(ctx, eng, userResources, sysEng, supportedSystemResources, results, logStore, w, cfg)
	}

	if !cfg.quiet {
		reportApplySkips(w, eng)
	}

	return applyErr
}

// applySkipReporter is what the post-apply summary reads from the Engine
// once Apply has returned.
type applySkipReporter interface {
	SkippedPrivileged() int
	SkippedReleaseAge() []engine.SkipInfo
	UnverifiedReleaseAge() []engine.UnverifiedInfo
	HeldBack() []engine.HeldBackTool
	RefreshFailed() []engine.RefreshFailure
}

// reportApplySkips prints, after apply, what the Engine skipped or could not
// verify in this run.
func reportApplySkips(w io.Writer, eng applySkipReporter) {
	// When privileged manifest resources are excluded without --system, they
	// can otherwise be misrepresented here as removals (they're absent from
	// the desired resource list but still intended to be installed).
	if n := eng.SkippedPrivileged(); n > 0 {
		fmt.Fprintf(w, "\n%d privileged resource action(s) skipped (%s). Use 'tomei apply --system' or 'tomei apply --system-only' to manage privileged resources.\n", n, privilegedSkipReasonsFragment)
	}

	if skips := eng.SkippedReleaseAge(); len(skips) > 0 {
		fmt.Fprintf(w, "\n%d tool(s) skipped (release younger than minimumReleaseAge):\n", len(skips))
		for _, s := range skips {
			fmt.Fprintf(w, "  - %s: released %s ago, requires %s (source: %s)\n",
				s.Name, s.ActualAge.Truncate(time.Minute), s.MinAge, s.Source)
		}
		fmt.Fprintln(w, "Use --ignore-min-release-age to override.")
	}

	if unv := eng.UnverifiedReleaseAge(); len(unv) > 0 {
		fmt.Fprintf(w, "\n%d tool(s): minimumReleaseAge could not be verified, installed anyway:\n", len(unv))
		for _, u := range unv {
			fmt.Fprintf(w, "  - %s (source: %s): %s\n", u.Name, u.Source, u.Reason)
		}
	}

	// The plan preview already showed this notice; repeat what the Engine
	// actually held back, next to the other skips.
	printHeldBackNotice(w, eng.HeldBack())

	printRefreshFailedNotice(w, eng.RefreshFailed())
}

// printRefreshFailedNotice reports the tools whose refresh failed while their
// previous version was kept (#313), where to read each failure log, and how
// to retry. A tool that a floating runtime would hold back (Runtime, decided
// by the engine) is retried only together with that runtime, so it gets a
// line naming the tools and the runtime. Otherwise the hint follows the taint
// reason that requested the refresh, not this run's flags: the taint may
// persist from an earlier run. It prints nothing when there are none.
func printRefreshFailedNotice(w io.Writer, failed []engine.RefreshFailure) {
	if len(failed) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%d tool(s) not refreshed (previous version kept):\n", len(failed))
	reasons := make(map[resource.TaintReason]bool)
	byRuntime := make(map[string][]string)
	for _, f := range failed {
		fmt.Fprintf(w, "  - %s: %v (see: tomei logs %s/%s)\n", f.Name, f.Error, strings.ToLower(string(f.Kind)), f.Name)
		if f.Runtime != "" {
			byRuntime[f.Runtime] = append(byRuntime[f.Runtime], f.Name)
		} else {
			reasons[f.TaintReason] = true
		}
	}
	if reasons[resource.TaintReasonSyncUpdate] {
		fmt.Fprintln(w, "Run with --sync again to retry the refresh.")
	}
	if reasons[resource.TaintReasonUpdateRequested] {
		fmt.Fprintln(w, "Run with --update-tools (or --update-all) again to retry the refresh.")
	}
	for _, rt := range slices.Sorted(maps.Keys(byRuntime)) {
		tools := byRuntime[rt]
		slices.Sort(tools)
		fmt.Fprintf(w, "Run with --update-all (or --update-tools --update-runtimes) again to retry the refresh of %s together with their runtime %s.\n", strings.Join(tools, ", "), rt)
	}
}

// runApplyWithTUI runs apply with Bubble Tea TUI (for TTY mode).
func runApplyWithTUI(
	ctx context.Context,
	eng *engine.Engine,
	userResources []resource.Resource,
	sysEng *engine.SystemEngine,
	systemResources []resource.Resource,
	results *ui.ApplyResults,
	logStore *tomeilog.Store,
	w io.Writer,
	cfg *applyConfig,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	model := ui.NewApplyModel(results)
	p := tea.NewProgram(model, tea.WithAltScreen(), tea.WithOutput(w))

	// Route slog output into the TUI log panel instead of stderr
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(ui.NewTUILogHandler(p, globalLogLevel.Level())))
	defer slog.SetDefault(prevLogger)

	reporter := ui.NewThrottledReporter(p)

	// Set event handler: forward to reporter + log store
	eventHandler := func(event engine.Event) {
		reporter.HandleEvent(event)
		if logStore != nil {
			handleLogEvent(logStore, event)
		}
	}
	eng.SetEventHandler(eventHandler)
	if sysEng != nil {
		sysEng.SetEventHandler(eventHandler)
	}

	// Run engines in background goroutine; signal completion via channel.
	// SystemEngine runs first (sequential), then Engine for user resources.
	engineDone := make(chan struct{})
	go func() {
		defer close(engineDone)
		if sysEng != nil {
			if err := sysEng.Apply(ctx, systemResources); err != nil {
				if ctx.Err() != nil {
					reporter.Done(ctx.Err())
					return
				}
				slog.Error("system resource apply failed, continuing with user resources", "error", err)
			}
		}
		applyErr := eng.Apply(ctx, userResources)
		reporter.Done(applyErr)
	}()

	// Run Bubble Tea in AltScreen (blocks until quit).
	// Note: Bubble Tea guarantees that Send() is safe to call after Run() returns —
	// once the program has terminated, Send() becomes a no-op.
	interrupted := false
	var tuiErr error
	if _, err := p.Run(); err != nil {
		if errors.Is(err, tea.ErrInterrupted) {
			interrupted = true
		} else {
			tuiErr = err
		}
	}
	if model.Interrupted() {
		interrupted = true
	}

	// Always cancel the engine context and wait for the goroutine to finish
	// before printing the summary or flushing logs. This ensures no concurrent
	// event emission during cleanup.
	cancel()
	<-engineDone

	if tuiErr != nil {
		return fmt.Errorf("TUI error: %w", tuiErr)
	}

	// AltScreen clears on exit, so reprint the final frame to scrollback
	fmt.Fprintln(w, model.FinalView())

	if interrupted {
		return finishApply(w, context.Canceled, results, logStore, nil, cfg)
	}

	// Post-run: flush logs, print failures, print summary
	return finishApply(w, model.Err(), results, logStore, eng.RefreshFailed(), cfg)
}

// runApplyWithProgressManager runs apply with mpb-based progress bars (for non-TTY/quiet mode).
func runApplyWithProgressManager(
	ctx context.Context,
	eng *engine.Engine,
	userResources []resource.Resource,
	sysEng *engine.SystemEngine,
	systemResources []resource.Resource,
	results *ui.ApplyResults,
	logStore *tomeilog.Store,
	w io.Writer,
	cfg *applyConfig,
) error {
	// Apply log level filter for non-TUI mode
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: globalLogLevel.Level()})))
	defer slog.SetDefault(prevLogger)

	pm := ui.NewProgressManager(w)
	defer pm.Wait()

	// Set event handler for progress display and log capture
	eventHandler := func(event engine.Event) {
		if !cfg.quiet {
			pm.HandleEvent(event, results)
		}
		if logStore != nil {
			handleLogEvent(logStore, event)
		}
	}
	eng.SetEventHandler(eventHandler)
	if sysEng != nil {
		sysEng.SetEventHandler(eventHandler)
	}

	// Run system engine first, then user engine
	if sysEng != nil {
		if err := sysEng.Apply(ctx, systemResources); err != nil {
			if ctx.Err() != nil {
				return finishApply(w, ctx.Err(), results, logStore, nil, cfg)
			}
			slog.Error("system resource apply failed, continuing with user resources", "error", err)
			fmt.Fprintf(w, "Warning: system resource apply failed: %v\n\n", err)
		}
	}

	applyErr := eng.Apply(ctx, userResources)
	return finishApply(w, applyErr, results, logStore, eng.RefreshFailed(), cfg)
}

// finishApply handles post-apply cleanup: flush logs, print failures, print summary.
// refreshFailed are the Engine's soft refresh failures (#313): their logs are
// kept for `tomei logs`, but they are reported in their own section, not in
// the failure details.
func finishApply(w io.Writer, applyErr error, results *ui.ApplyResults, logStore *tomeilog.Store, refreshFailed []engine.RefreshFailure, cfg *applyConfig) error {
	if logStore != nil {
		if flushErr := logStore.Flush(); flushErr != nil {
			slog.Warn("failed to flush installation logs", "error", flushErr)
		}
		if cleanupErr := logStore.Cleanup(5); cleanupErr != nil {
			slog.Warn("failed to clean up old log sessions", "error", cleanupErr)
		}
	}

	if applyErr != nil {
		if errors.Is(applyErr, context.Canceled) {
			return context.Canceled
		}
		if logStore != nil && !cfg.quiet {
			ui.PrintFailureLogs(w, hardFailures(logStore.FailedResources(), refreshFailed))
		}
		if !cfg.quiet {
			ui.PrintApplySummary(w, results)
		}
		return fmt.Errorf("apply failed: %w", applyErr)
	}

	if !cfg.quiet {
		ui.PrintApplySummary(w, results)
	}
	return nil
}

// hardFailures drops the soft refresh failures (#313) from the log store's
// failed resources, leaving the failures that failed the apply.
func hardFailures(failed []tomeilog.FailedResource, refreshFailed []engine.RefreshFailure) []tomeilog.FailedResource {
	if len(refreshFailed) == 0 {
		return failed
	}
	return slices.DeleteFunc(failed, func(f tomeilog.FailedResource) bool {
		return slices.ContainsFunc(refreshFailed, func(r engine.RefreshFailure) bool {
			return r.Kind == f.Kind && r.Name == f.Name
		})
	})
}

// handleLogEvent dispatches an engine event to the LogStore.
func handleLogEvent(logStore *tomeilog.Store, event engine.Event) {
	switch event.Type {
	case engine.EventStart:
		logStore.RecordStart(event.Kind, event.Name, event.Version, string(event.Action), event.Method)
	case engine.EventOutput:
		logStore.RecordOutput(event.Kind, event.Name, event.Output)
	case engine.EventError:
		logStore.RecordError(event.Kind, event.Name, event.Error)
	case engine.EventComplete:
		logStore.RecordComplete(event.Kind, event.Name)
	}
}

// sudoHandler implements engine.PrivilegeHandler for managing sudo session lifecycle.
// It validates credentials interactively, probes non-interactive access,
// and runs a background keepalive to prevent timeout during long installations.
type sudoHandler struct {
	cancel context.CancelFunc
	once   sync.Once
}

// Acquire validates sudo credentials and starts a keepalive goroutine.
func (h *sudoHandler) Acquire(ctx context.Context) error {
	// Probe first: if cached credentials or passwordless sudo already work,
	// avoid an unnecessary interactive prompt. This keeps CI / non-TTY flows
	// working when sudoers is configured for NOPASSWD.
	if err := exec.CommandContext(ctx, "sudo", "-n", "true").Run(); err != nil {
		stdinFD := os.Stdin.Fd()
		if !isatty.IsTerminal(stdinFD) && !isatty.IsCygwinTerminal(stdinFD) {
			return fmt.Errorf("sudo requires interactive authentication, but stdin is not a TTY; rerun interactively or configure passwordless sudo for --system mode: %w", err)
		}

		// Interactive sudo -v (prompts for password if needed).
		cmd := exec.CommandContext(ctx, "sudo", "-v")
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("sudo authentication failed: %w", err)
		}

		// Verify that non-interactive sudo now works as required by the
		// keepalive loop and later privileged commands.
		if err := exec.CommandContext(ctx, "sudo", "-n", "true").Run(); err != nil {
			return fmt.Errorf("sudo -n failed after sudo -v; your system may have tty_tickets enabled or a restrictive sudoers policy: %w", err)
		}
	}

	// Background keepalive: refresh sudo timestamp every 45 seconds.
	// Uses -n to avoid blocking on a password prompt if the timestamp expires
	// between ticks (e.g., system sleep/resume).
	keepCtx, cancel := context.WithCancel(ctx)
	h.cancel = cancel
	go func() {
		ticker := time.NewTicker(45 * time.Second)
		defer ticker.Stop()
		failures := 0
		for {
			select {
			case <-keepCtx.Done():
				return
			case <-ticker.C:
				if err := exec.CommandContext(keepCtx, "sudo", "-n", "-v").Run(); err != nil {
					failures++
					slog.Warn("sudo keepalive failed", "consecutive_failures", failures, "error", err)
					if failures >= 2 {
						slog.Error("sudo keepalive failed repeatedly, sudo session may have expired")
						return
					}
				} else {
					failures = 0
				}
			}
		}
	}()

	return nil
}

// Release invalidates the sudo timestamp and stops the keepalive goroutine.
// Safe to call multiple times (idempotent via sync.Once).
func (h *sudoHandler) Release() error {
	var err error
	h.once.Do(func() {
		if h.cancel != nil {
			h.cancel()
		}
		// Use a short timeout to avoid hanging if sudo is unresponsive.
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = exec.CommandContext(releaseCtx, "sudo", "-k").Run()
	})
	return err
}

// scopedResources is the split of manifest resources for one run.
type scopedResources struct {
	// user are the user-kind resources the user Engine handles.
	user []resource.Resource
	// system are the system-kind resources (resource.FilterSystemKinds),
	// handled by the SystemEngine when the scope includes system kinds.
	system []resource.Resource
	// skippedPrivileged / skippedNonPrivileged are the user-kind resources
	// the scope strips from user.
	skippedPrivileged    []resource.Resource
	skippedNonPrivileged []resource.Resource
}

// scopeResources splits resources into system kinds and the user-kind
// resources the user Engine handles under scope. Exactly one of the two
// user-kind filters runs for each defined scope:
//
//	ScopeUser:       strip privileged tools  (skippedPrivileged)
//	ScopeAll:        no filter
//	ScopeSystemOnly: strip non-privileged    (skippedNonPrivileged)
//
// It is pure: apply logs the skipped sets (logPrivilegedSkips /
// logNonPrivilegedSkips) and hands user to the Engine, and plan computes its
// update taints over user, so the two agree on what an update flag
// re-resolves (#314).
//
// The User Engine still runs in --system-only to handle privileged tools
// (a Tool attribute, not a kind). The non-privileged strip pairs with
// eng.SetSkipUserKindRemovals(true) in apply so the engine does not later
// tear down state for non-privileged resources installed by an earlier plain
// apply.
func scopeResources(resources []resource.Resource, scope ApplyScope) scopedResources {
	var s scopedResources
	s.user, s.system = resource.FilterSystemKinds(resources)
	if !scope.IncludesPrivileged() {
		s.user, s.skippedPrivileged = resource.FilterPrivileged(s.user)
	}
	if !scope.IncludesUserKinds() {
		s.skippedNonPrivileged, s.user = resource.FilterPrivileged(s.user)
	}
	return s
}

// privilegedSkipReasonsFragment is the parenthetical shared by both the
// install-time and post-apply summaries that mentions both privileged-tool
// modes. Centralized so the two summaries (and their tests) cannot drift.
// Wording: "symlinks" (not "binaries") — tomei places the binary itself in
// ~/.local/share/tomei/tools/, and only the symlink lives in SystemBinDir.
const privilegedSkipReasonsFragment = "privileged tools require a sudo cache for shell commands or for placing symlinks in the system bin directory"

// logPrivilegedSkips reports privileged resources skipped by
// scopeResources, emitting a per-resource slog.Info with a `reason`
// attribute and a summary line to w. The predicate (resource.IsPrivileged via
// FilterPrivileged) auto-extends post-SUB4 to both Commands and download/
// registry privileged tools; the slog reason distinguishes the two modes via
// resource.PrivilegedReason. Nothing is emitted for an empty set.
func logPrivilegedSkips(w io.Writer, privileged []resource.Resource) {
	if len(privileged) == 0 {
		return
	}
	for _, r := range privileged {
		slog.Info("skipping privileged resource (use --system or --system-only)",
			"kind", r.Kind(),
			"name", r.Name(),
			"reason", resource.PrivilegedReason(r))
	}
	fmt.Fprintf(w, "%d privileged resource(s) skipped (%s). Use 'tomei apply --system' or 'tomei apply --system-only' to install.\n\n", len(privileged), privilegedSkipReasonsFragment)
}

// systemOnlySkipReasonsFragment explains why non-privileged user-level
// resources are skipped under --system-only.
const systemOnlySkipReasonsFragment = "--system-only restricts apply to privileged tools and system resources"

// logNonPrivilegedSkips is the dual of logPrivilegedSkips: it reports the
// non-privileged user resources (Runtime, non-priv Tool, Installer,
// InstallerRepository) that --system-only strips, emitting per-resource
// slog.Info plus a summary line to w. Nothing is emitted for an empty set.
func logNonPrivilegedSkips(w io.Writer, normal []resource.Resource) {
	if len(normal) == 0 {
		return
	}
	for _, r := range normal {
		slog.Info("skipping non-privileged resource (--system-only)",
			"kind", r.Kind(),
			"name", r.Name())
	}
	fmt.Fprintf(w, "%d non-privileged resource(s) skipped (%s).\n\n", len(normal), systemOnlySkipReasonsFragment)
}
