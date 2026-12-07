package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/terassyi/tomei/internal/age"
	"github.com/terassyi/tomei/internal/graph"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/executor"
	"github.com/terassyi/tomei/internal/installer/reconciler"
	"github.com/terassyi/tomei/internal/installer/tool"
	"github.com/terassyi/tomei/internal/path"
	"github.com/terassyi/tomei/internal/registry/aqua"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
	"golang.org/x/sync/semaphore"
)

// ToolInstaller defines the interface for installing tools.
type ToolInstaller interface {
	Install(ctx context.Context, res *resource.Tool, name string) (*resource.ToolState, error)
	Remove(ctx context.Context, st *resource.ToolState, name string) error
	// CheckInstalled runs the tool's commands.check and reports whether it
	// passed; false when the tool has no commands or no check. Used to affirm
	// that a commands-pattern tool is still installed after a failed refresh.
	CheckInstalled(ctx context.Context, res *resource.Tool, name string) bool
	RegisterRuntime(name string, info *tool.RuntimeInfo)
	RegisterInstaller(name string, info *tool.InstallerInfo)
	SetToolBinPaths(paths map[string]string)
	SetProgressCallback(callback download.ProgressCallback)
	SetOutputCallback(callback download.OutputCallback)
}

// RuntimeInstaller defines the interface for installing runtimes.
type RuntimeInstaller interface {
	Install(ctx context.Context, res *resource.Runtime, name string) (*resource.RuntimeState, error)
	Remove(ctx context.Context, st *resource.RuntimeState, name string) error
	SetProgressCallback(callback download.ProgressCallback)
	// ToolInstallPath returns the installPath registered for tool installs
	// of the runtime name recorded as st (checked where it is used, #319).
	ToolInstallPath(name string, st *resource.RuntimeState) string
}

// InstallerRepositoryInstaller defines the interface for installing installer repositories.
type InstallerRepositoryInstaller interface {
	Install(ctx context.Context, res *resource.InstallerRepository, name string) (*resource.InstallerRepositoryState, error)
	Remove(ctx context.Context, st *resource.InstallerRepositoryState, name string) error
	SetToolBinPaths(paths map[string]string)
}

// ResolverConfigurer is a callback to configure the tool resolver after state is loaded.
// This allows resolver setup to happen after the lock is acquired and state is read.
type ResolverConfigurer func(st *state.UserState) error

// PrivilegeHandler manages the sudo session lifecycle for privileged tool execution.
// The caller (cmd layer) is responsible for calling Acquire/Release and setting
// the handler on the engine via SetPrivilegeHandler before Apply.
type PrivilegeHandler interface {
	// Acquire validates sudo credentials and starts a keepalive goroutine.
	// It should prompt the user for a password if needed (interactive).
	Acquire(ctx context.Context) error

	// Release invalidates the sudo timestamp and stops the keepalive goroutine.
	// Safe to call multiple times (idempotent via sync.Once).
	Release() error
}

// Phase represents the execution phase of the engine.
type Phase int

const (
	// PhaseDAG is the normal dependency-layer execution phase.
	PhaseDAG Phase = iota
	// PhaseTaint marks a tool rebuilt because its runtime version changed
	// (taintOnUpgrade). Its events come from the tool's own DAG layer.
	PhaseTaint
	// PhaseRemove is the removal phase for dropped resources.
	PhaseRemove
)

// EventType represents the type of engine event.
type EventType int

const (
	// EventStart is emitted when an action starts.
	EventStart EventType = iota
	// EventProgress is emitted during download to report progress.
	EventProgress
	// EventOutput is emitted for each line of command output (delegation pattern).
	EventOutput
	// EventComplete is emitted when an action completes successfully.
	EventComplete
	// EventError is emitted when an action fails.
	EventError
	// EventLayerStart is emitted at the beginning of each execution layer.
	EventLayerStart
)

// MethodDownload is the value reported in Event.Method for resources that
// install via direct download (no delegation, no runtime).
const MethodDownload = "download"

// MethodCommands is the value reported in Event.Method for self-managed
// tools using the commands pattern.
const MethodCommands = "commands"

// Event represents an engine event for progress reporting.
type Event struct {
	Type  EventType
	Phase Phase // execution phase (default PhaseDAG)
	Kind  resource.Kind
	// DisplayKind is the surfaced kind for user-facing labels when it differs
	// from the dispatch Kind (e.g. a sugar SystemPackage dispatched as a
	// SystemPackageSet). Empty means "use Kind". UI keys stay on Kind. (#285)
	DisplayKind resource.Kind
	Name        string
	Version     string
	Action      resource.ActionType
	Error       error
	Downloaded  int64  // bytes downloaded (for EventProgress)
	Total       int64  // total bytes (-1 if unknown, for EventProgress)
	Output      string // output line (for EventOutput)
	Method      string // install method: MethodDownload, "go install", etc.

	// EventLayerStart fields
	Layer         int        // current layer index (0-based)
	TotalLayers   int        // total number of layers
	LayerNodes    []string   // node names in the current layer
	AllLayerNodes [][]string // node names for all layers (for rendering pending layer headers)

	// EventComplete fields
	InstallPath string // install path (for EventComplete)

	// RefreshOnly marks an EventError for a refresh-only failure (#313): the
	// previous install is kept and the apply continues. Consumers count it
	// as not refreshed instead of failed.
	RefreshOnly bool
}

// EventHandler is a callback for engine events.
type EventHandler func(event Event)

const (
	// DefaultParallelism is the default number of concurrent installations.
	DefaultParallelism = 5

	// MaxParallelism is the maximum allowed parallelism.
	MaxParallelism = 20
)

// Engine orchestrates the apply process.
type Engine struct {
	store                   *state.Store[state.UserState]
	stateCache              *executor.StateCache[state.UserState]
	toolStore               executor.StateStore[*resource.ToolState]
	runtimeStore            executor.StateStore[*resource.RuntimeState]
	installerRepoStore      executor.StateStore[*resource.InstallerRepositoryState]
	toolInstaller           ToolInstaller
	runtimeInstaller        RuntimeInstaller
	installerRepoInstaller  InstallerRepositoryInstaller
	runtimeReconciler       *reconciler.Reconciler[*resource.Runtime, *resource.RuntimeState]
	runtimeExecutor         *executor.Executor[*resource.Runtime, *resource.RuntimeState]
	toolReconciler          *reconciler.Reconciler[*resource.Tool, *resource.ToolState]
	toolExecutor            *executor.Executor[*resource.Tool, *resource.ToolState]
	installerRepoReconciler *reconciler.Reconciler[*resource.InstallerRepository, *resource.InstallerRepositoryState]
	installerRepoExecutor   *executor.Executor[*resource.InstallerRepository, *resource.InstallerRepositoryState]
	resolverConfigurer      ResolverConfigurer
	privilegeHandler        PrivilegeHandler
	eventHandler            EventHandler
	parallelism             int
	updateCfg               UpdateConfig
	skippedPrivileged       int // count of privileged removals skipped (no --system)
	// skipUserKindRemovals: when true, handleRemovals skips ActionRemove for
	// non-privileged Tools, Runtimes, and InstallerRepositories. Set by the
	// cmd layer under --system-only so the engine does not tear down
	// user-level state that was installed by a prior plain `tomei apply`.
	// Counterpart of the privilegeHandler==nil skip for priv tools.
	skipUserKindRemovals   bool
	skippedUserKindRemoves int // count of user-kind removals skipped (--system-only)

	// ageFetcher resolves upstream release publication time for the
	// minimumReleaseAge gate. nil disables the gate entirely.
	ageFetcher age.Fetcher
	// releaseTagResolver and releaseTagRef give the GitHub repository and
	// tag for an aqua tool in the minimumReleaseAge gate (#306).
	releaseTagResolver ReleaseTagResolver
	releaseTagRef      aqua.RegistryRef
	// skipMu guards skippedReleaseAge, unverifiedReleaseAge and
	// refreshFailed, which are appended from parallel tool-node goroutines
	// during Apply, and heldBack.
	skipMu               sync.Mutex
	skippedReleaseAge    []SkipInfo
	unverifiedReleaseAge []UnverifiedInfo
	// heldBack are the floating tools this Apply held back (#314), as
	// returned by applyUpdateTaints.
	heldBack []HeldBackTool
	// refreshFailed are the tools whose refresh failed softly in this Apply
	// (#313), in completion order; RefreshFailed sorts them.
	refreshFailed []RefreshFailure
}

// SkipInfo records a tool whose install was skipped because its upstream
// release is younger than the configured minimumReleaseAge.
type SkipInfo struct {
	Kind      resource.Kind
	Name      string
	MinAge    time.Duration
	ActualAge time.Duration
	Source    age.Source
}

// UnverifiedInfo records a tool whose minimumReleaseAge gate was enabled but
// could not be evaluated (fetch error or no upstream timestamp available), and
// which was therefore installed anyway (fail-open). Surfaced so a configured
// supply-chain control failing open is visible rather than silent.
type UnverifiedInfo struct {
	Name   string
	Source age.Source
	Reason string
}

// UpdateConfig holds update-related flags for apply and plan commands.
type UpdateConfig struct {
	// SyncMode taints tools with VersionKind=latest (for --sync).
	SyncMode bool
	// UpdateTools taints tools with VersionKind=latest or alias (for --update-tools).
	UpdateTools bool
	// UpdateRuntimes taints runtimes with VersionKind=alias or latest (for --update-runtimes).
	// The kind is read via RuntimeState.EffectiveVersionKind, so legacy fake-exact
	// alias states (#309) are included.
	UpdateRuntimes bool
	// IgnoreMinReleaseAge bypasses the minimumReleaseAge gate (for --ignore-min-release-age).
	IgnoreMinReleaseAge bool
}

// NewEngine creates a new Engine.
func NewEngine(
	toolInstaller ToolInstaller,
	runtimeInstaller RuntimeInstaller,
	installerRepoInstaller InstallerRepositoryInstaller,
	store *state.Store[state.UserState],
) *Engine {
	sc := executor.NewStateCache[state.UserState](store)
	toolStore := executor.NewToolStore(sc)
	runtimeStore := executor.NewRuntimeStore(sc)
	repoStore := executor.NewInstallerRepositoryStore(sc)
	return &Engine{
		store:                   store,
		stateCache:              sc,
		toolStore:               toolStore,
		runtimeStore:            runtimeStore,
		installerRepoStore:      repoStore,
		toolInstaller:           toolInstaller,
		runtimeInstaller:        runtimeInstaller,
		installerRepoInstaller:  installerRepoInstaller,
		runtimeReconciler:       reconciler.NewRuntimeReconciler(),
		runtimeExecutor:         executor.New(resource.KindRuntime, runtimeInstaller, runtimeStore),
		toolReconciler:          reconciler.NewToolReconciler(),
		toolExecutor:            executor.New(resource.KindTool, toolInstaller, toolStore),
		installerRepoReconciler: reconciler.NewInstallerRepositoryReconciler(),
		installerRepoExecutor:   executor.New(resource.KindInstallerRepository, installerRepoInstaller, repoStore),
		parallelism:             DefaultParallelism,
	}
}

// SetParallelism sets the number of concurrent installations.
// Values are clamped to [1, MaxParallelism].
func (e *Engine) SetParallelism(n int) {
	if n < 1 {
		n = 1
	}
	if n > MaxParallelism {
		n = MaxParallelism
	}
	e.parallelism = n
}

// SetResolverConfigurer sets a callback to configure the resolver after state is loaded.
// This ensures resolver configuration happens while holding the state lock.
func (e *Engine) SetResolverConfigurer(configurer ResolverConfigurer) {
	e.resolverConfigurer = configurer
}

// SetEventHandler sets a callback for engine events.
func (e *Engine) SetEventHandler(handler EventHandler) {
	e.eventHandler = handler
}

// SetUpdateConfig sets the update configuration (sync, update-tools, update-runtimes flags).
func (e *Engine) SetUpdateConfig(cfg UpdateConfig) {
	e.updateCfg = cfg
}

// SetPrivilegeHandler sets the handler used to indicate that privileged
// operations are allowed. Engine.Apply does not call Acquire or Release;
// the privilege lifecycle is managed by the caller (cmd layer). Presence
// of a handler signals the engine that privileged install/removal actions
// may proceed.
func (e *Engine) SetPrivilegeHandler(handler PrivilegeHandler) {
	e.privilegeHandler = handler
}

// SkippedPrivileged returns the number of privileged tool removals that were
// skipped because --system was not used. Call after Apply() completes.
func (e *Engine) SkippedPrivileged() int {
	return e.skippedPrivileged
}

// SetAgeFetcher sets the release-age fetcher backing the minimumReleaseAge
// gate. A nil fetcher (the default) disables the gate entirely.
func (e *Engine) SetAgeFetcher(f age.Fetcher) {
	e.ageFetcher = f
}

// SetReleaseTagResolver sets the registry lookup that the minimumReleaseAge
// gate uses to find the GitHub repository and tag of an aqua tool. Without
// it, the gate cannot check aqua tools and fails open for them.
func (e *Engine) SetReleaseTagResolver(r ReleaseTagResolver, ref aqua.RegistryRef) {
	e.releaseTagResolver = r
	e.releaseTagRef = ref
}

// SkippedReleaseAge returns tools whose install was skipped because their
// upstream release was younger than the configured minimumReleaseAge. Call
// after Apply() completes.
func (e *Engine) SkippedReleaseAge() []SkipInfo {
	e.skipMu.Lock()
	defer e.skipMu.Unlock()
	return slices.Clone(e.skippedReleaseAge)
}

// HeldBack returns the floating tools the last Apply held back because a
// floating runtime they depend on was not refreshed in that run (#314). Call
// after Apply() completes. apply does not print it: its plan preview already
// shows the same set (#331).
func (e *Engine) HeldBack() []HeldBackTool {
	e.skipMu.Lock()
	defer e.skipMu.Unlock()
	return slices.Clone(e.heldBack)
}

// RefreshFailure records a tool whose refresh-only reinstall failed in the
// last Apply while its previous install was kept (#313).
type RefreshFailure struct {
	Kind resource.Kind
	Name string
	// TaintReason is the flag taint that requested the refresh (before it
	// was cleared): it tells which flag retries the refresh.
	TaintReason resource.TaintReason
	// Runtime is the floating runtime that would hold the tool back on a
	// refresh requested by tool flags alone ("" if none): retrying then needs
	// the runtime refreshed in the same run (--update-all).
	Runtime string
	Error   error
}

// RefreshFailed returns the tools whose refresh failed in the last Apply with
// the previous install kept (#313), sorted by name. Call after Apply()
// completes.
func (e *Engine) RefreshFailed() []RefreshFailure {
	e.skipMu.Lock()
	defer e.skipMu.Unlock()
	out := slices.Clone(e.refreshFailed)
	slices.SortFunc(out, func(a, b RefreshFailure) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// UnverifiedReleaseAge returns tools whose minimumReleaseAge gate was enabled
// but could not be evaluated (and which were installed anyway). Call after
// Apply() completes.
func (e *Engine) UnverifiedReleaseAge() []UnverifiedInfo {
	e.skipMu.Lock()
	defer e.skipMu.Unlock()
	return slices.Clone(e.unverifiedReleaseAge)
}

// SetSkipUserKindRemovals enables the symmetric counterpart of the priv-
// removal skip for --system-only mode. When true, handleRemovals filters
// out ActionRemove for non-privileged Tools, Runtimes, and
// InstallerRepositories so that state installed by a prior `tomei apply`
// is preserved across `tomei apply --system-only`. Privileged Tool
// removals are unaffected (they're in scope under --system-only).
//
// As a safety side-effect, tool removals whose stored state is nil
// (corrupted/partial state) are also skipped — privilege cannot be
// determined and the installer's Remove would likely deref nil. These
// nil-state skips are logged at Warn and do NOT increment
// SkippedUserKindRemoves (the counter is reserved for confirmed
// user-kind skips).
func (e *Engine) SetSkipUserKindRemovals(skip bool) {
	e.skipUserKindRemovals = skip
}

// SkippedUserKindRemoves returns the number of user-kind removals
// (non-priv Tool, Runtime, InstallerRepository) skipped by
// SetSkipUserKindRemovals. Call after Apply() completes.
func (e *Engine) SkippedUserKindRemoves() int {
	return e.skippedUserKindRemoves
}

// eventEmitter is an unexported interface for emitting engine events.
// Both Engine and SystemEngine satisfy this interface.
type eventEmitter interface {
	emitEvent(event Event)
}

// emitEvent emits an event to the handler if set.
func (e *Engine) emitEvent(event Event) {
	if e.eventHandler != nil {
		e.eventHandler(event)
	}
}

// ToolAction is an alias for tool-specific action type.
type ToolAction = reconciler.Action[*resource.Tool, *resource.ToolState]

// RuntimeAction is an alias for runtime-specific action type.
type RuntimeAction = reconciler.Action[*resource.Runtime, *resource.RuntimeState]

// InstallerRepositoryAction is an alias for installer-repository-specific action type.
type InstallerRepositoryAction = reconciler.Action[*resource.InstallerRepository, *resource.InstallerRepositoryState]

// Apply reconciles resources with state and executes actions using DAG-based ordering.
func (e *Engine) Apply(ctx context.Context, resources []resource.Resource) error {
	// Short-circuit if context is already canceled (e.g., signal received)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Reset per-run counters so the values reported by accessors like
	// SkippedPrivileged() reflect only this Apply invocation, not prior runs
	// when the Engine instance is reused (e.g., in tests or orchestration).
	e.skippedPrivileged = 0
	e.skippedUserKindRemoves = 0
	// Guards a concurrent SkippedReleaseAge()/UnverifiedReleaseAge() reader;
	// Apply itself is not re-entrant (store.Lock + wg.Wait serialize it).
	e.skipMu.Lock()
	e.skippedReleaseAge = nil
	e.unverifiedReleaseAge = nil
	e.heldBack = nil
	e.refreshFailed = nil
	e.skipMu.Unlock()

	// Expand set resources (ToolSet, etc.) into individual resources
	var err error
	resources, err = resource.ExpandSets(resources)
	if err != nil {
		return fmt.Errorf("failed to expand sets: %w", err)
	}

	slog.Debug("applying configuration", "resources", len(resources))

	// Reject user-declared Installer/aqua or Installer/download with a
	// mismatched spec.type before AppendBuiltinInstallers silently picks
	// up the override and changes the install mechanism.
	if err := resource.ValidateBuiltinInstallerOverrides(resources); err != nil {
		return fmt.Errorf("apply rejected: %w", err)
	}

	// Build dependency graph and get execution layers.
	// Inject builtin installers into the resolver only so that dependency
	// nodes like "Installer/aqua" are properly resolved. Builtins are NOT
	// added to the resources slice to avoid persisting them to state.
	resolver := graph.NewResolver()
	for _, res := range AppendBuiltinInstallers(resources) {
		resolver.AddResource(res)
	}

	layers, err := resolver.Resolve()
	if err != nil {
		return fmt.Errorf("failed to resolve dependencies: %w", err)
	}

	slog.Debug("dependency resolution completed", "layers", len(layers))

	// Acquire lock for execution
	if err := e.store.Lock(); err != nil {
		return fmt.Errorf("failed to acquire lock: %w", err)
	}
	defer func() { _ = e.store.Unlock() }()

	// Load current state
	st, err := e.store.Load()
	if err != nil {
		return fmt.Errorf("failed to load state: %w", err)
	}

	// Backup state before changes (non-fatal if fails)
	if err := state.CreateBackup(e.store); err != nil {
		slog.Warn("failed to create state backup", "error", err)
	}

	// Configure resolver after state is loaded (while holding lock)
	if e.resolverConfigurer != nil {
		if err := e.resolverConfigurer(st); err != nil {
			slog.Warn("failed to configure resolver", "error", err)
		}
	}

	// Apply taint marks based on update flags, and keep the tools held back
	// (HeldBack). The user-facing notice comes from the plan preview (#331).
	heldBack := applyUpdateTaints(st, e.updateCfg, resources)
	for _, h := range heldBack {
		slog.Info("held back floating tool: its floating runtime is not updated in this run (use --update-all)", "tool", h.Tool, "runtime", h.Runtime)
	}
	e.skipMu.Lock()
	e.heldBack = heldBack
	e.skipMu.Unlock()

	// Build resource maps for quick lookup
	resourceMap := BuildResourceMap(resources)

	// Collect the spec-declared minimumReleaseAge per runtime, keyed by name, so the
	// runtime-delegation tool-install path can expose it as {{.MinimumReleaseAge}}.
	// Sourced from the live manifest (not persisted state) and validated here, since
	// RuntimeSpec.Validate() is otherwise not called on the apply path (unlike
	// InstallerSpec, validated below) — this keeps an unparseable/negative duration
	// from reaching a delegation shell command.
	runtimeMinReleaseAge := make(map[string]string)
	for _, rt := range extractByKind[*resource.Runtime](resources) {
		if rt.RuntimeSpec == nil {
			continue
		}
		// Parse to validate; the value is threaded as a raw string below.
		if _, err := rt.RuntimeSpec.ParsedMinimumReleaseAge(); err != nil {
			return fmt.Errorf("invalid runtime %q: %w", rt.Name(), err)
		}
		runtimeMinReleaseAge[rt.Name()] = rt.RuntimeSpec.MinimumReleaseAge
	}

	// Register installers for delegation type and save to state
	for _, res := range resources {
		if inst, ok := res.(*resource.Installer); ok && inst.InstallerSpec != nil {
			if err := inst.InstallerSpec.Validate(); err != nil {
				return fmt.Errorf("invalid installer %q: %w", inst.Name(), err)
			}
			// Expand the installer's own binDir up front: it is both passed to the
			// tool installer (so delegation commands get it on PATH, #269) and
			// persisted in InstallerState below.
			var expandedBinDir string
			if inst.InstallerSpec.BinDir != "" {
				var err error
				expandedBinDir, err = path.Expand(inst.InstallerSpec.BinDir)
				if err != nil {
					return fmt.Errorf("failed to expand binDir for installer %q: %w", inst.Name(), err)
				}
			}
			e.toolInstaller.RegisterInstaller(inst.Name(), &tool.InstallerInfo{
				Type:              inst.InstallerSpec.Type,
				ToolRef:           inst.InstallerSpec.ToolRef,
				BinDir:            expandedBinDir,
				Commands:          inst.InstallerSpec.Commands,
				MinimumReleaseAge: inst.InstallerSpec.MinimumReleaseAge,
			})
			// Persist installer state (including ToolRef and BinDir) for removal lookup and env
			if st.Installers == nil {
				st.Installers = make(map[string]*resource.InstallerState)
			}
			// Preserve existing state fields (e.g., Version) that are not set here
			existing := st.Installers[inst.Name()]
			newState := &resource.InstallerState{
				ToolRef:   inst.InstallerSpec.ToolRef,
				BinDir:    expandedBinDir,
				UpdatedAt: time.Now(),
			}
			if existing != nil {
				newState.Version = existing.Version
			}
			st.Installers[inst.Name()] = newState
		}
	}
	if err := e.store.Save(st); err != nil {
		return fmt.Errorf("failed to save installer state: %w", err)
	}

	// Initialize the in-memory state cache for batch writes
	e.stateCache.Init(st)

	totalActions := 0

	// Build node names for all layers
	allLayerNodes := make([][]string, len(layers))
	for i, layer := range layers {
		for _, node := range layer.Nodes {
			allLayerNodes[i] = append(allLayerNodes[i], node.ID.String())
		}
	}

	// Execute layer by layer
	for i, layer := range layers {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		slog.Debug("executing layer", "layer", i, "nodes", len(layer.Nodes))

		// Emit layer start event for progress UI
		e.emitEvent(Event{
			Type:          EventLayerStart,
			Layer:         i,
			TotalLayers:   len(layers),
			LayerNodes:    allLayerNodes[i],
			AllLayerNodes: allLayerNodes,
		})

		layerErr := e.executeLayer(ctx, layer, resourceMap, &totalActions)

		// Flush cached state changes to disk after each layer, even on error.
		// This persists successfully installed tools for idempotent retries,
		// and a runtime's new version together with its dependents' taints.
		if err := e.stateCache.Flush(); err != nil {
			return fmt.Errorf("failed to flush state after layer %d: %w", i, err)
		}

		if layerErr != nil {
			return layerErr
		}

		// Use snapshot for inter-layer state reads
		st = e.stateCache.Snapshot()

		// Register runtimes for delegation pattern after runtime layer
		for name, runtimeState := range st.Runtimes {
			e.toolInstaller.RegisterRuntime(name, &tool.RuntimeInfo{
				InstallPath: e.runtimeInstaller.ToolInstallPath(name, runtimeState),
				BinDir:      runtimeState.BinDir,
				ToolBinPath: runtimeState.ToolBinPath,
				Env:         runtimeState.Env,
				Commands:    runtimeState.Commands,
				// Spec-sourced (live manifest), not state — see runtimeMinReleaseAge above.
				MinimumReleaseAge: runtimeMinReleaseAge[name],
			})
		}
	}

	// Handle removals: resources in state but not in config
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := e.handleRemovals(ctx, resources, &totalActions); err != nil {
		return err
	}

	// Final flush to persist any changes from removals
	if err := e.stateCache.Flush(); err != nil {
		return fmt.Errorf("failed to flush final state: %w", err)
	}

	slog.Debug("apply completed", "total_actions", totalActions)
	return nil
}

// executeLayer executes all nodes in a layer.
// Nodes are split by kind into three phases:
//
//	Phase 1: Runtime/Installer nodes (always first)
//	Phase 2: InstallerRepository nodes (after installers are ready)
//	Phase 3: Tool nodes (after repositories are configured)
//
// Each phase uses semaphore-based concurrency limiting.
// If any node fails, all running parallel nodes are canceled immediately.
//
// Tools depending on a runtime whose version changed in Phase 1 are tainted
// right after Phase 1 (taintOnUpgrade), and are rebuilt in their own later
// layer. The taints reach disk with the runtime's new version in the
// per-layer flush, even if this or a later layer fails (#310).
func (e *Engine) executeLayer(
	ctx context.Context,
	layer graph.Layer,
	resourceMap map[string]resource.Resource,
	totalActions *int,
) error {
	// Split nodes by kind into three groups
	var runtimeNodes, repoNodes, toolNodes []*graph.Node
	for _, node := range layer.Nodes {
		switch node.Kind {
		case resource.KindRuntime, resource.KindInstaller:
			runtimeNodes = append(runtimeNodes, node)
		case resource.KindInstallerRepository:
			repoNodes = append(repoNodes, node)
		default:
			toolNodes = append(toolNodes, node)
		}
	}

	// Phase 1: Execute Runtime/Installer nodes in parallel (always before repos and tools).
	// updatedRuntimes is local to this layer: a cumulative set would re-taint
	// dependents already rebuilt in an earlier layer.
	updatedRuntimes, phase1Err := e.executeNodeGroup(ctx, runtimeNodes, resourceMap, totalActions)

	// Taint dependents before returning on error, so a runtime that did change
	// is not left without its rebuild. Runtime nodes ran in parallel; tainting
	// here, after they finished, keeps state reads and writes serial.
	if len(updatedRuntimes) > 0 {
		e.taintDependentTools(e.stateCache.Snapshot(), updatedRuntimes)
	}
	if phase1Err != nil {
		return phase1Err
	}

	// Update tool bin paths for InstallerRepository delegation commands.
	// After Phase 1, toolRef targets are installed and their binPaths are in state.
	st := e.stateCache.Snapshot()
	e.updateToolBinPaths(resourceMap, st)

	// Phase 2: Execute InstallerRepository nodes in parallel (after installers, before tools)
	if _, err := e.executeNodeGroup(ctx, repoNodes, resourceMap, totalActions); err != nil {
		return err
	}

	// Phase 3: Execute Tool nodes with delegation serialization.
	// Tools installed via runtime delegation share global state within the
	// package manager, so concurrent invocations can corrupt it.
	return e.executeToolNodesWithDelegationSerialization(ctx, toolNodes, resourceMap, totalActions)
}

// executeNodeGroup executes a group of nodes, using parallel execution when there are
// multiple nodes and sequential execution for single or empty groups.
// It returns the names of the runtimes whose version changed, even on error.
func (e *Engine) executeNodeGroup(
	ctx context.Context,
	nodes []*graph.Node,
	resourceMap map[string]resource.Resource,
	totalActions *int,
) (map[string]bool, error) {
	if len(nodes) <= 1 {
		updatedRuntimes := make(map[string]bool)
		for _, node := range nodes {
			nodeCtx := e.buildNodeContext(ctx, node, resourceMap)
			changed, err := e.executeNode(nodeCtx, node, resourceMap, totalActions)
			if changed {
				updatedRuntimes[node.Name] = true
			}
			if err != nil {
				return updatedRuntimes, err
			}
		}
		return updatedRuntimes, nil
	}
	return e.executeNodesParallel(ctx, nodes, resourceMap, totalActions)
}

// executeNodesParallel executes nodes concurrently with continue-on-error semantics.
// When a node fails, other nodes in the same layer continue to completion.
// All errors are collected and returned as a joined error, together with the
// names of the runtimes whose version changed.
func (e *Engine) executeNodesParallel(
	ctx context.Context,
	nodes []*graph.Node,
	resourceMap map[string]resource.Resource,
	totalActions *int,
) (map[string]bool, error) {
	sem := semaphore.NewWeighted(int64(e.parallelism))

	var (
		atomicTotal     atomic.Int64
		mu              sync.Mutex // protects updatedRuntimes and errs
		updatedRuntimes = make(map[string]bool)
		errs            []error
		wg              sync.WaitGroup
	)

	for _, node := range nodes {
		// Acquire semaphore before launching goroutine to respect concurrency limit.
		// Parent context cancellation (e.g., SIGINT) still causes early exit here.
		if err := sem.Acquire(ctx, 1); err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
			break
		}

		wg.Go(func() {
			defer sem.Release(1)

			var localActions int

			nodeCtx := e.buildNodeContext(ctx, node, resourceMap)

			changed, err := e.executeNode(nodeCtx, node, resourceMap, &localActions)
			if changed {
				mu.Lock()
				updatedRuntimes[node.Name] = true
				mu.Unlock()
			}
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}

			atomicTotal.Add(int64(localActions))
		})
	}

	wg.Wait()

	*totalActions += int(atomicTotal.Load())

	return updatedRuntimes, errors.Join(errs...)
}

// buildNodeContext creates a context with per-node progress and output callbacks.
// This enables parallel execution where each node has its own isolated callbacks.
func (e *Engine) buildNodeContext(ctx context.Context, node *graph.Node, resourceMap map[string]resource.Resource) context.Context {
	res, ok := resourceMap[graph.NewNodeID(node.Kind, node.Name).String()]
	if !ok {
		return ctx
	}

	switch node.Kind {
	case resource.KindTool:
		t := res.(*resource.Tool)
		method := e.determineInstallMethod(t)
		ctx = download.WithCallback(ctx, download.ProgressCallback(func(downloaded, total int64) {
			e.emitEvent(Event{
				Type:       EventProgress,
				Kind:       resource.KindTool,
				Name:       node.Name,
				Version:    t.ToolSpec.Version,
				Downloaded: downloaded,
				Total:      total,
				Method:     method,
			})
		}))
		ctx = download.WithCallback(ctx, download.OutputCallback(func(line string) {
			e.emitEvent(Event{
				Type:    EventOutput,
				Kind:    resource.KindTool,
				Name:    node.Name,
				Version: t.ToolSpec.Version,
				Output:  line,
				Method:  method,
			})
		}))
	case resource.KindRuntime:
		rt := res.(*resource.Runtime)
		ctx = download.WithCallback(ctx, download.ProgressCallback(func(downloaded, total int64) {
			e.emitEvent(Event{
				Type:       EventProgress,
				Kind:       resource.KindRuntime,
				Name:       node.Name,
				Version:    rt.RuntimeSpec.Version,
				Downloaded: downloaded,
				Total:      total,
			})
		}))
		ctx = download.WithCallback(ctx, download.OutputCallback(func(line string) {
			e.emitEvent(Event{
				Type:    EventOutput,
				Kind:    resource.KindRuntime,
				Name:    node.Name,
				Version: rt.RuntimeSpec.Version,
				Output:  line,
			})
		}))
	}
	return ctx
}

// executeNode executes a single node based on its kind.
// runtimeChanged reports a runtime node whose version changed.
func (e *Engine) executeNode(
	ctx context.Context,
	node *graph.Node,
	resourceMap map[string]resource.Resource,
	totalActions *int,
) (runtimeChanged bool, err error) {
	res, ok := resourceMap[graph.NewNodeID(node.Kind, node.Name).String()]
	if !ok {
		// Node was auto-added as a dependency but not in resources
		slog.Debug("skipping node not in resources", "kind", node.Kind, "name", node.Name)
		return false, nil
	}

	switch node.Kind {
	case resource.KindRuntime:
		return e.executeRuntimeNode(ctx, res.(*resource.Runtime), totalActions)
	case resource.KindInstaller:
		// Installers don't need execution - they're just registered
		return false, nil
	case resource.KindInstallerRepository:
		return false, e.executeInstallerRepositoryNode(ctx, res.(*resource.InstallerRepository), totalActions)
	case resource.KindTool:
		return false, e.executeToolNode(ctx, res.(*resource.Tool), resourceMap, totalActions)
	default:
		slog.Debug("skipping unknown resource kind", "kind", node.Kind, "name", node.Name)
		return false, nil
	}
}

// executeRuntimeNode executes a runtime action. versionChanged reports an
// upgrade that actually changed the installed version.
func (e *Engine) executeRuntimeNode(
	ctx context.Context,
	rt *resource.Runtime,
	totalActions *int,
) (versionChanged bool, err error) {
	if e.runtimeExecutor == nil {
		return false, fmt.Errorf("runtime executor not configured")
	}

	// Build a single-runtime state map to avoid removing other runtimes
	// during per-node reconciliation.
	// Use runtimeStore.Load() for mutex-safe access during parallel execution.
	singleRuntimeState := make(map[string]*resource.RuntimeState)
	rs, exists, err := e.runtimeStore.Load(rt.Name())
	if err != nil {
		return false, fmt.Errorf("failed to load runtime state for %s: %w", rt.Name(), err)
	}
	if exists {
		singleRuntimeState[rt.Name()] = rs
	}

	// Reconcile single runtime against its own state only
	actions := e.runtimeReconciler.Reconcile([]*resource.Runtime{rt}, singleRuntimeState)
	if len(actions) == 0 {
		return false, nil
	}

	action := actions[0]
	if action.Type == resource.ActionNone {
		return false, nil
	}

	// Emit start event
	e.emitEvent(Event{
		Type:    EventStart,
		Kind:    resource.KindRuntime,
		Name:    action.Name,
		Version: rt.RuntimeSpec.Version,
		Action:  action.Type,
	})

	if err := e.runtimeExecutor.Execute(ctx, action); err != nil {
		e.emitEvent(Event{
			Type:   EventError,
			Kind:   resource.KindRuntime,
			Name:   action.Name,
			Action: action.Type,
			Error:  err,
		})
		return false, fmt.Errorf("failed to execute action %s for runtime %s: %w", action.Type, action.Name, err)
	}

	// Load updated state to get install path
	var runtimeInstallPath string
	if updatedRS, exists, loadErr := e.runtimeStore.Load(rt.Name()); loadErr == nil && exists {
		runtimeInstallPath = updatedRS.InstallPath
	}

	// Emit complete event
	e.emitEvent(Event{
		Type:        EventComplete,
		Kind:        resource.KindRuntime,
		Name:        action.Name,
		Action:      action.Type,
		InstallPath: runtimeInstallPath,
	})

	*totalActions++

	// Track if runtime was upgraded (not first install) and the version actually changed.
	// Only version changes should trigger taint on dependent tools.
	// This prevents unnecessary tool cascade when --update-runtimes re-resolves
	// an alias to the same version.
	if action.Type == resource.ActionUpgrade {
		oldVersion := ""
		if action.State != nil {
			oldVersion = action.State.Version
		}
		newRS, newExists, loadErr := e.runtimeStore.Load(rt.Name())
		if loadErr == nil && newExists && newRS.Version != oldVersion {
			return true, nil
		}
	}

	return false, nil
}

// updateToolBinPaths builds and sets the mapping from installer name to tool bin directory.
// This ensures delegation commands can find toolRef binaries in PATH.
// It first checks resources (for install/apply), then falls back to state (for removals
// where the Installer resource may no longer be in the manifest).
func (e *Engine) updateToolBinPaths(resourceMap map[string]resource.Resource, st *state.UserState) {
	toolBinPaths := make(map[string]string)
	// From resources (available during install/apply)
	for _, res := range resourceMap {
		inst, ok := res.(*resource.Installer)
		if !ok || inst.InstallerSpec == nil || inst.InstallerSpec.ToolRef == "" {
			continue
		}
		if ts, exists := st.Tools[inst.InstallerSpec.ToolRef]; exists && ts.BinPath != "" {
			toolBinPaths[inst.Name()] = filepath.Dir(ts.BinPath)
		}
	}
	// From state (fallback for removals when Installer is no longer in manifest)
	for name, instState := range st.Installers {
		if _, already := toolBinPaths[name]; already {
			continue
		}
		if instState.ToolRef == "" {
			continue
		}
		if ts, exists := st.Tools[instState.ToolRef]; exists && ts.BinPath != "" {
			toolBinPaths[name] = filepath.Dir(ts.BinPath)
		}
	}
	e.installerRepoInstaller.SetToolBinPaths(toolBinPaths)
	e.toolInstaller.SetToolBinPaths(toolBinPaths)
}

// executeInstallerRepositoryNode executes an installer repository action.
func (e *Engine) executeInstallerRepositoryNode(
	ctx context.Context,
	repo *resource.InstallerRepository,
	totalActions *int,
) error {
	if e.installerRepoExecutor == nil {
		return fmt.Errorf("installer repository executor not configured")
	}

	// Build a single-repo state map to avoid removing other repos.
	// Use installerRepoStore.Load() for mutex-safe access during parallel execution.
	singleRepoState := make(map[string]*resource.InstallerRepositoryState)
	rs, exists, err := e.installerRepoStore.Load(repo.Name())
	if err != nil {
		return fmt.Errorf("failed to load installer repository state for %s: %w", repo.Name(), err)
	}
	if exists {
		singleRepoState[repo.Name()] = rs
	}

	// Reconcile single repo against its own state only
	actions := e.installerRepoReconciler.Reconcile([]*resource.InstallerRepository{repo}, singleRepoState)
	if len(actions) == 0 {
		return nil
	}

	action := actions[0]
	if action.Type == resource.ActionNone {
		return nil
	}

	// Emit start event
	e.emitEvent(Event{
		Type:   EventStart,
		Kind:   resource.KindInstallerRepository,
		Name:   action.Name,
		Action: action.Type,
	})

	if err := e.installerRepoExecutor.Execute(ctx, action); err != nil {
		e.emitEvent(Event{
			Type:   EventError,
			Kind:   resource.KindInstallerRepository,
			Name:   action.Name,
			Action: action.Type,
			Error:  err,
		})
		return fmt.Errorf("failed to execute action %s for installer repository %s: %w", action.Type, action.Name, err)
	}

	// Emit complete event
	e.emitEvent(Event{
		Type:   EventComplete,
		Kind:   resource.KindInstallerRepository,
		Name:   action.Name,
		Action: action.Type,
	})

	*totalActions++
	return nil
}

// executeToolNode executes a tool action.
func (e *Engine) executeToolNode(
	ctx context.Context,
	t *resource.Tool,
	resourceMap map[string]resource.Resource,
	totalActions *int,
) error {
	// Build a single-tool state map to avoid removing other tools
	// during per-node reconciliation.
	// Use toolStore.Load() for mutex-safe access during parallel execution.
	singleToolState := make(map[string]*resource.ToolState)
	ts, exists, err := e.toolStore.Load(t.Name())
	if err != nil {
		return fmt.Errorf("failed to load tool state for %s: %w", t.Name(), err)
	}
	if exists {
		singleToolState[t.Name()] = ts
	}

	// Reconcile single tool against its own state only
	actions := e.toolReconciler.Reconcile([]*resource.Tool{t}, singleToolState)
	if len(actions) == 0 {
		return nil
	}

	action := actions[0]
	if action.Type == resource.ActionNone {
		return nil
	}

	// minimumReleaseAge gate: skip installs/upgrades/reinstalls whose upstream
	// release is younger than the configured threshold. Skipped tools are not
	// executed, not written to state, and not counted (no error).
	switch action.Type {
	case resource.ActionInstall, resource.ActionUpgrade, resource.ActionReinstall:
		if e.checkReleaseAgeGate(ctx, t, resourceMap) {
			return nil
		}
	}

	// Determine install method
	method := e.determineInstallMethod(t)

	// A rebuild caused only by a runtime version change (taintOnUpgrade) is
	// reported as a taint reinstall, so the summary counts it as Reinstalled.
	// If the tool's own version changes in this run, it is a regular upgrade:
	// the reconciler checks sha / version drift before taint, and so does this.
	phase := PhaseDAG
	if ts != nil && ts.TaintReason == resource.TaintReasonRuntimeUpgraded &&
		t.ToolSpec.SHA == ts.SHA &&
		!resource.SpecVersionDiffers(t.ToolSpec.Version, ts.VersionKind, ts.Version, ts.SpecVersion) {
		phase = PhaseTaint
	}

	// Emit start event
	e.emitEvent(Event{
		Type:    EventStart,
		Phase:   phase,
		Kind:    resource.KindTool,
		Name:    action.Name,
		Version: t.ToolSpec.Version,
		Action:  action.Type,
		Method:  method,
	})

	if err := e.toolExecutor.Execute(ctx, action); err != nil {
		refreshOnly := e.isRefreshOnlyFailure(ctx, t, ts, action.Type, resourceMap)
		if refreshOnly {
			if keepErr := e.keepPreviousInstall(t, ts, err, resourceMap); keepErr != nil {
				refreshOnly = false
				err = errors.Join(err, keepErr)
			}
		}
		e.emitEvent(Event{
			Type:        EventError,
			Phase:       phase,
			Kind:        resource.KindTool,
			Name:        action.Name,
			Action:      action.Type,
			Error:       err,
			Method:      method,
			RefreshOnly: refreshOnly,
		})
		if refreshOnly {
			return nil
		}
		return fmt.Errorf("failed to execute action %s for tool %s: %w", action.Type, action.Name, err)
	}

	// Load updated state to get install path
	var toolInstallPath string
	if updatedTS, exists, loadErr := e.toolStore.Load(t.Name()); loadErr == nil && exists {
		toolInstallPath = updatedTS.BinPath
		// A floating tool may re-resolve to a new version while rebuilt.
		if phase == PhaseTaint && updatedTS.Version != ts.Version {
			phase = PhaseDAG
		}
	}

	// Emit complete event
	e.emitEvent(Event{
		Type:        EventComplete,
		Phase:       phase,
		Kind:        resource.KindTool,
		Name:        action.Name,
		Action:      action.Type,
		Method:      method,
		InstallPath: toolInstallPath,
	})

	*totalActions++
	return nil
}

// isRefreshOnlyFailure reports whether a failed tool action is a refresh-only
// failure (#313), which keeps the previous install instead of failing the
// apply. It holds when all of:
//   - the action refreshes an installed tool (Upgrade) only because an update
//     flag tainted it (sync_update / update_requested; a runtime_upgraded
//     rebuild stays hard, since the runtime already changed under it);
//   - nothing else changed: the reconciler sees no change without the taint,
//     and the declared install inputs equal the state
//     (reconciler.ToolInputsDiffer);
//   - the failure is not a cancelation;
//   - the previous install is affirmed to be still present after the
//     failure: commands.check passes for the commands pattern, the recorded
//     BinPath resolves otherwise. An installer delegation records no BinPath
//     and cannot be affirmed, so it stays hard.
//
// Otherwise the declared state is not met and the failure stays hard.
func (e *Engine) isRefreshOnlyFailure(
	ctx context.Context,
	t *resource.Tool,
	ts *resource.ToolState,
	actionType resource.ActionType,
	resourceMap map[string]resource.Resource,
) bool {
	if actionType != resource.ActionUpgrade || ts == nil || t.ToolSpec == nil || !isFlagTaint(ts.TaintReason) {
		return false
	}
	if changedBesidesTaint(t, ts) {
		return false
	}
	if differ, _ := reconciler.ToolInputsDiffer(t, ts); differ {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	spec := t.ToolSpec
	switch {
	case spec.Commands != nil:
		return e.toolInstaller.CheckInstalled(ctx, t, t.Name())
	case spec.RuntimeRef == "" && isDelegationInstaller(spec.InstallerRef, resourceMap):
		return false
	default:
		if ts.BinPath == "" {
			return false
		}
		_, err := os.Stat(ts.BinPath)
		return err == nil
	}
}

// keepPreviousInstall records a refresh-only failure (#313): the previous
// state is saved with its flag taint cleared, so a plain run does not retry
// the refresh (the user retries with the flag), and the failure is listed by
// RefreshFailed. The state is copied, not mutated through the cache pointer.
//
// The failure names the floating runtime that would hold the tool back if the
// refresh were retried by tool flags alone (heldBackBy with no runtime counted
// as refreshed), so the retry hint can ask for the runtime too. It is judged
// on the runtime state after this run's runtime phase (runtimes are in
// earlier layers than their dependent tools), which is what hold-back sees on
// the next run. This runs during parallel execution, so runtime state is read
// through runtimeStore (under the cache lock), never from the state map.
func (e *Engine) keepPreviousInstall(t *resource.Tool, ts *resource.ToolState, cause error, resourceMap map[string]resource.Resource) error {
	name := t.Name()
	// Warn (not Info) so it is never wholly silent under --quiet, which
	// suppresses the post-apply sections but not Warn-level logs.
	slog.Warn("tool not refreshed; keeping the previous version",
		"tool", name, "version", ts.Version, "reason", ts.TaintReason, "error", cause)
	kept := *ts
	kept.ClearTaint()
	if err := e.toolStore.Save(name, &kept); err != nil {
		return fmt.Errorf("failed to save state for tool %s: %w", name, err)
	}
	rt := heldBackBy(t, resourceMap, func(rt *resource.Runtime) bool {
		rs, ok, err := e.runtimeStore.Load(rt.Name())
		return err == nil && ok && isFloatingRuntime(rt, rs)
	})
	e.skipMu.Lock()
	defer e.skipMu.Unlock()
	e.refreshFailed = append(e.refreshFailed, RefreshFailure{
		Kind:        resource.KindTool,
		Name:        name,
		TaintReason: ts.TaintReason,
		Runtime:     rt,
		Error:       cause,
	})
	return nil
}

// isDelegationInstaller reports whether ref names a delegation-type Installer
// resource (an un-overridden builtin aqua/download is not).
func isDelegationInstaller(ref string, resourceMap map[string]resource.Resource) bool {
	inst := lookupInstaller(ref, resourceMap)
	return inst != nil && inst.InstallerSpec != nil && inst.InstallerSpec.Type.IsDelegation()
}

// lookupInstaller resolves the Installer resource a tool references by name.
// Returns nil for an un-overridden builtin (aqua/download), which is absent
// from resources (and thus from resourceMap).
func lookupInstaller(ref string, resourceMap map[string]resource.Resource) *resource.Installer {
	if ref == "" {
		return nil
	}
	if res, ok := resourceMap[graph.NewNodeID(resource.KindInstaller, ref).String()]; ok {
		if inst, ok := res.(*resource.Installer); ok {
			return inst
		}
	}
	return nil
}

// ReleaseAgeKeyAndThreshold classifies a tool for the minimumReleaseAge gate.
// It is pure (no I/O) and shared between apply (the engine gate) and plan (the
// advisory display). enabled is false when the gate does not apply: commands
// pattern, runtime delegation, delegation installer, no fetchable source, or a
// zero/unset threshold.
//
// Classification is by installer TYPE, not name: any download-type installer
// (builtin aqua/download, an override, or a user-declared type:download
// installer) is gateable. The source is chosen by what the tool carries — a
// registry package (owner/repo) uses the GitHub Releases published_at; an
// explicit Source.URL uses the HTTP Last-Modified header.
//
// For an aqua key, Owner/Repo/Tag are only the manifest values (package path
// and spec.Version). They are not the real GitHub repository and tag when the
// registry has version_prefix or the package name has three segments. Call
// ResolveReleaseAgeKey before fetching to get the values from the registry.
func ReleaseAgeKeyAndThreshold(
	t *resource.Tool,
	resourceMap map[string]resource.Resource,
) (age.Key, time.Duration, bool) {
	spec := t.ToolSpec

	// Commands pattern and runtime delegation are the tool's own / the user
	// command's responsibility (#253), never gated here.
	if spec.Commands != nil || spec.RuntimeRef != "" {
		return age.Key{}, 0, false
	}

	inst := lookupInstaller(spec.InstallerRef, resourceMap)
	if inst != nil && inst.InstallerSpec != nil && inst.InstallerSpec.Type.IsDelegation() {
		return age.Key{}, 0, false
	}

	var key age.Key
	switch {
	case spec.Package.IsRegistry():
		key = age.Key{
			Source: age.SourceAquaGitHubReleases,
			Owner:  spec.Package.Owner,
			Repo:   spec.Package.Repo,
			Tag:    spec.Version,
		}
	case spec.Source != nil && spec.Source.URL != "":
		key = age.Key{Source: age.SourceLastModified, URL: spec.Source.URL}
	default:
		return age.Key{}, 0, false
	}

	// Threshold comes from the referenced installer's spec. An un-overridden
	// builtin (inst == nil) carries no threshold, so the gate is opt-in.
	if inst == nil || inst.InstallerSpec == nil {
		return age.Key{}, 0, false
	}
	minAge, err := inst.InstallerSpec.ParsedMinimumReleaseAge()
	if err != nil || minAge == 0 {
		return age.Key{}, 0, false
	}
	return key, minAge, true
}

// ReleaseTagResolver gives the GitHub repository and release tag of an aqua
// package version, as named by the registry. *aqua.Resolver implements it.
type ReleaseTagResolver interface {
	ReleaseTag(ctx context.Context, ref aqua.RegistryRef, pkg, version string) (owner, repo, tag string, err error)
}

// ResolveReleaseAgeKey replaces Owner, Repo and Tag of an aqua key with the
// values from the registry, so the gate checks the release that the installer
// downloads (#306). Other keys are returned as they are. A nil resolver or a
// lookup error returns an error; the caller must fail open and must not fetch
// with the manifest key. Both apply (the engine gate) and plan (the advisory)
// use this function, so they look up the same release.
func ResolveReleaseAgeKey(
	ctx context.Context,
	t *resource.Tool,
	key age.Key,
	r ReleaseTagResolver,
	ref aqua.RegistryRef,
) (age.Key, error) {
	if key.Source != age.SourceAquaGitHubReleases {
		return key, nil
	}
	if r == nil {
		return key, errors.New("aqua registry resolver is not configured; cannot determine the GitHub release tag")
	}
	owner, repo, tag, err := r.ReleaseTag(ctx, ref, t.ToolSpec.Package.String(), t.ToolSpec.Version)
	if err != nil {
		return key, fmt.Errorf("cannot determine the GitHub release tag from the aqua registry: %w", err)
	}
	key.Owner, key.Repo, key.Tag = owner, repo, tag
	return key, nil
}

// checkReleaseAgeGate reports whether a tool install should be SKIPPED because
// its upstream release is younger than the configured minimumReleaseAge.
//
// Fail-open: if the gate is enabled but the release time cannot be fetched
// (no registry resolver, registry lookup error, network error, 404, missing
// header), the install proceeds and the tool is recorded via
// UnverifiedReleaseAge so the failure is visible rather than silent.
func (e *Engine) checkReleaseAgeGate(
	ctx context.Context,
	t *resource.Tool,
	resourceMap map[string]resource.Resource,
) bool {
	if e.ageFetcher == nil || e.updateCfg.IgnoreMinReleaseAge {
		return false
	}
	key, minAge, enabled := ReleaseAgeKeyAndThreshold(t, resourceMap)
	if !enabled {
		return false
	}

	// Pre-flight: an aqua key whose tag is unresolved (empty / "latest") can
	// never match a GitHub release, so the fetcher would just fail open with a
	// generic reason. Surface a precise one instead, without a pointless call.
	if key.Source == age.SourceAquaGitHubReleases && resource.ClassifyVersion(key.Tag) != resource.VersionExact {
		e.failOpenReleaseAge(t.Name(), key.Source, "tool version is unresolved (e.g. latest); cannot determine the GitHub release tag")
		return false
	}

	key, err := ResolveReleaseAgeKey(ctx, t, key, e.releaseTagResolver, e.releaseTagRef)
	if err != nil {
		e.failOpenReleaseAge(t.Name(), key.Source, err.Error())
		return false
	}

	publishedAt, ok, err := e.ageFetcher.Fetch(ctx, key)
	if err != nil {
		e.failOpenReleaseAge(t.Name(), key.Source, "fetch error: "+err.Error())
		return false
	}
	if !ok {
		e.failOpenReleaseAge(t.Name(), key.Source, "no release timestamp available")
		return false
	}

	actualAge := time.Since(publishedAt)
	if actualAge >= minAge {
		return false
	}

	// Warn (not Info) so a fired gate is never wholly silent under --quiet,
	// which suppresses the fmt summary but not Warn-level logs.
	slog.Warn("skipping install: release younger than minimumReleaseAge",
		"tool", t.Name(), "source", key.Source, "minAge", minAge, "actualAge", actualAge)
	e.recordSkip(SkipInfo{
		Kind: resource.KindTool, Name: t.Name(),
		MinAge: minAge, ActualAge: actualAge, Source: key.Source,
	})
	return true
}

func (e *Engine) recordSkip(s SkipInfo) {
	e.skipMu.Lock()
	defer e.skipMu.Unlock()
	e.skippedReleaseAge = append(e.skippedReleaseAge, s)
}

func (e *Engine) recordUnverified(u UnverifiedInfo) {
	e.skipMu.Lock()
	defer e.skipMu.Unlock()
	e.unverifiedReleaseAge = append(e.unverifiedReleaseAge, u)
}

// failOpenReleaseAge records that an enabled gate could not be evaluated and
// warns (Warn so it survives --quiet), so the fail-open is visible, not silent.
func (e *Engine) failOpenReleaseAge(name string, source age.Source, reason string) {
	slog.Warn("minimumReleaseAge gate could not be evaluated; installing anyway",
		"tool", name, "source", source, "reason", reason)
	e.recordUnverified(UnverifiedInfo{Name: name, Source: source, Reason: reason})
}

// determineInstallMethod returns the install method string for a tool.
func (e *Engine) determineInstallMethod(t *resource.Tool) string {
	spec := t.ToolSpec

	// Self-managed tool (commands pattern)
	if spec.Commands != nil {
		return MethodCommands
	}

	// Runtime delegation (e.g., "go install")
	if spec.RuntimeRef != "" {
		return spec.RuntimeRef + " install"
	}

	// Installer delegation (e.g., "brew install")
	if spec.InstallerRef != "" && spec.InstallerRef != MethodDownload {
		return spec.InstallerRef + " install"
	}

	// Download pattern
	return MethodDownload
}

// delegationKeyForTool returns the serialization group key for a tool.
// Tools with the same non-empty key must be installed sequentially to avoid
// concurrent package manager invocations corrupting shared state (e.g.,
// concurrent `go install` or `pnpm add -g`).
// Returns "" for download-pattern tools and commands-pattern tools that can
// run fully in parallel. Commands-pattern tools have no shared package manager
// state, so they need no serialization.
func delegationKeyForTool(t *resource.Tool, resourceMap map[string]resource.Resource) string {
	// RuntimeRef takes precedence (e.g., "go install", "cargo install")
	if t.ToolSpec.RuntimeRef != "" {
		return "runtime:" + t.ToolSpec.RuntimeRef
	}
	// Check InstallerRef for delegation-type installers via resource map
	if ref := t.ToolSpec.InstallerRef; isDelegationInstaller(ref, resourceMap) {
		return "installer:" + ref
	}
	return "" // download pattern
}

// partitionToolsByDelegation splits tool nodes into download nodes (fully parallel)
// and delegation groups (sequential within each group, parallel across groups).
func partitionToolsByDelegation(
	nodes []*graph.Node,
	resourceMap map[string]resource.Resource,
) (downloadNodes []*graph.Node, delegationGroups [][]*graph.Node) {
	groups := make(map[string][]*graph.Node)
	for _, node := range nodes {
		res, ok := resourceMap[graph.NewNodeID(node.Kind, node.Name).String()]
		if !ok || node.Kind != resource.KindTool {
			downloadNodes = append(downloadNodes, node)
			continue
		}
		t := res.(*resource.Tool)
		key := delegationKeyForTool(t, resourceMap)
		if key == "" {
			downloadNodes = append(downloadNodes, node)
		} else {
			groups[key] = append(groups[key], node)
		}
	}
	// Sort groups by key for deterministic ordering (aids debugging and log reproducibility)
	for _, k := range slices.Sorted(maps.Keys(groups)) {
		delegationGroups = append(delegationGroups, groups[k])
	}
	return downloadNodes, delegationGroups
}

// executeToolNodesWithDelegationSerialization executes tool nodes with delegation
// groups serialized. Download-pattern tools run fully in parallel. Tools sharing
// the same delegation key (e.g., same RuntimeRef) run sequentially within the group
// but different groups run in parallel, all under the global semaphore.
func (e *Engine) executeToolNodesWithDelegationSerialization(
	ctx context.Context,
	nodes []*graph.Node,
	resourceMap map[string]resource.Resource,
	totalActions *int,
) error {
	downloadNodes, delegationGroups := partitionToolsByDelegation(nodes, resourceMap)

	// Fast path: no delegation groups — fully parallel as before
	if len(delegationGroups) == 0 {
		_, err := e.executeNodeGroup(ctx, downloadNodes, resourceMap, totalActions)
		return err
	}

	// Fast path: no download nodes and a single delegation group — sequential.
	// This uses fail-fast (returns on first error) because a failed package manager
	// invocation may leave shared state (GOPATH, module cache) in a broken state,
	// making subsequent installs in the same group unreliable.
	// A refresh-only failure (#313) returns nil and does not stop the group: the
	// failing member's previous install was affirmed, and a broken shared
	// package manager makes the later members fail on their own (soft or hard).
	if len(downloadNodes) == 0 && len(delegationGroups) == 1 {
		for _, node := range delegationGroups[0] {
			nodeCtx := e.buildNodeContext(ctx, node, resourceMap)
			if _, err := e.executeNode(nodeCtx, node, resourceMap, totalActions); err != nil {
				return err
			}
		}
		return nil
	}

	// Mixed execution: download tools + delegation groups under shared semaphore
	sem := semaphore.NewWeighted(int64(e.parallelism))

	var (
		atomicTotal atomic.Int64
		mu          sync.Mutex // protects errs
		errs        []error
		wg          sync.WaitGroup
	)

	// Launch download tools as individual goroutines (same as executeNodesParallel)
	for _, node := range downloadNodes {
		if err := sem.Acquire(ctx, 1); err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
			break
		}

		wg.Go(func() {
			defer sem.Release(1)

			var localActions int

			nodeCtx := e.buildNodeContext(ctx, node, resourceMap)

			if _, err := e.executeNode(nodeCtx, node, resourceMap, &localActions); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}

			atomicTotal.Add(int64(localActions))
		})
	}

	// Launch each delegation group as a single goroutine with internal sequential execution.
	// Within a group, a failure stops remaining tools because a failed package manager
	// invocation may leave shared state in a broken state. A refresh-only failure
	// (#313) returns nil and does not stop the group, for the same reason as in
	// the fast path above.
	for _, group := range delegationGroups {
		if ctx.Err() != nil {
			break
		}

		wg.Go(func() {
			for i, node := range group {
				// Acquire semaphore per tool to maintain fair scheduling with download tools
				if err := sem.Acquire(ctx, 1); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					return
				}

				var localActions int

				nodeCtx := e.buildNodeContext(ctx, node, resourceMap)
				_, err := e.executeNode(nodeCtx, node, resourceMap, &localActions)

				sem.Release(1)

				if err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()

					// Log only tools that were actually skipped (after the failed one)
					for _, remaining := range group[i+1:] {
						slog.Debug("skipping delegation tool due to group error",
							"tool", remaining.Name, "error", err)
					}
					return
				}

				atomicTotal.Add(int64(localActions))
			}
		})
	}

	wg.Wait()

	*totalActions += int(atomicTotal.Load())

	return errors.Join(errs...)
}

// BuildResourceMap creates a map of resources by their node ID.
func BuildResourceMap(resources []resource.Resource) map[string]resource.Resource {
	m := make(map[string]resource.Resource)
	for _, res := range resources {
		id := graph.NewNodeID(res.Kind(), res.Name())
		m[id.String()] = res
	}
	return m
}

// handleRemovals processes resources that are in state but not in the config.
// Removal order: Tools first, then InstallerRepositories, then Runtimes.
func (e *Engine) handleRemovals(ctx context.Context, resources []resource.Resource, totalActions *int) error {
	// Use snapshot for current state (may include unflushed changes)
	st := e.stateCache.Snapshot()

	// Get full reconciliation to detect removals
	tools := extractByKind[*resource.Tool](resources)
	runtimes := extractByKind[*resource.Runtime](resources)
	repos := extractByKind[*resource.InstallerRepository](resources)

	toolActions := e.toolReconciler.Reconcile(tools, st.Tools)
	repoActions := e.installerRepoReconciler.Reconcile(repos, st.InstallerRepositories)
	runtimeActions := e.runtimeReconciler.Reconcile(runtimes, st.Runtimes)

	// Skip removal of privileged tools when no PrivilegeHandler is set (--system not used).
	// Privileged tools require sudo for removal; without --system, warn and skip.
	if e.privilegeHandler == nil {
		filtered := make([]ToolAction, 0, len(toolActions))
		for _, action := range toolActions {
			if action.Type == resource.ActionRemove && action.State != nil && action.State.Privileged {
				slog.Warn("skipping removal of privileged tool (use --system or --system-only)",
					"name", action.Name,
					"reason", action.State.PrivilegedRemovalReason())
				e.skippedPrivileged++
				continue
			}
			filtered = append(filtered, action)
		}
		toolActions = filtered
	}

	// --system-only: skip removals of non-priv Tools, Runtimes, and
	// InstallerRepositories. These were filtered out of the manifest at
	// the cmd layer (scopeUserResources in cmd/tomei/apply.go), so
	// the reconciler sees their state entries as orphaned and emits
	// ActionRemove. Skipping them here preserves the prior `tomei apply`
	// installation across `tomei apply --system-only`. Priv Tool removals
	// are NOT skipped — privilege is in scope under --system-only.
	if e.skipUserKindRemovals {
		filteredTools := make([]ToolAction, 0, len(toolActions))
		for _, action := range toolActions {
			if action.Type != resource.ActionRemove {
				filteredTools = append(filteredTools, action)
				continue
			}
			switch {
			case action.State == nil:
				// Partial/corrupted state: we can't determine privilege.
				// Skip removal conservatively (the installer's Remove would
				// likely deref the nil state and panic) and log distinctly
				// so this case is not conflated with non-priv tools. Do NOT
				// increment skippedUserKindRemoves — this is unknown-
				// privilege, not necessarily a user-kind, and would mislead
				// the counter.
				slog.Warn("skipping tool removal with nil state (--system-only)",
					"name", action.Name)
			case !action.State.Privileged:
				slog.Info("skipping removal of non-privileged tool (--system-only)",
					"name", action.Name)
				e.skippedUserKindRemoves++
			default:
				// Privileged removal: in scope under --system-only, keep it.
				filteredTools = append(filteredTools, action)
			}
		}
		toolActions = filteredTools

		filteredRuntimes := make([]RuntimeAction, 0, len(runtimeActions))
		for _, action := range runtimeActions {
			if action.Type == resource.ActionRemove {
				slog.Info("skipping removal of runtime (--system-only)",
					"name", action.Name)
				e.skippedUserKindRemoves++
				continue
			}
			filteredRuntimes = append(filteredRuntimes, action)
		}
		runtimeActions = filteredRuntimes

		filteredRepos := make([]InstallerRepositoryAction, 0, len(repoActions))
		for _, action := range repoActions {
			if action.Type == resource.ActionRemove {
				slog.Info("skipping removal of installer repository (--system-only)",
					"name", action.Name)
				e.skippedUserKindRemoves++
				continue
			}
			filteredRepos = append(filteredRepos, action)
		}
		repoActions = filteredRepos
	}

	// Validate no remaining tools depend on runtimes being removed
	var runtimeRemovals []string
	for _, action := range runtimeActions {
		if action.Type == resource.ActionRemove {
			runtimeRemovals = append(runtimeRemovals, action.Name)
		}
	}
	if len(runtimeRemovals) > 0 {
		if err := checkRemovalDependencies(runtimeRemovals, tools); err != nil {
			return err
		}
	}

	// Collect all removal node names for the layer header
	var layerNodes []string
	layerNodes = collectRemovalNodes(layerNodes, resource.KindTool, toolActions)
	layerNodes = collectRemovalNodes(layerNodes, resource.KindInstallerRepository, repoActions)
	layerNodes = collectRemovalNodes(layerNodes, resource.KindRuntime, runtimeActions)

	if len(layerNodes) == 0 {
		return nil
	}

	// Emit layer start for removal phase
	e.emitEvent(Event{
		Type:       EventLayerStart,
		Phase:      PhaseRemove,
		LayerNodes: layerNodes,
	})

	// Execute remove actions: tools first, then repos, then runtimes
	if err := executeRemovals(ctx, e, resource.KindTool, toolActions, e.toolExecutor, totalActions); err != nil {
		return err
	}

	// Update tool bin paths for InstallerRepository remove commands (e.g., helm repo remove)
	e.updateToolBinPaths(BuildResourceMap(resources), st)

	if err := executeRemovals(ctx, e, resource.KindInstallerRepository, repoActions, e.installerRepoExecutor, totalActions); err != nil {
		return err
	}

	return executeRemovals(ctx, e, resource.KindRuntime, runtimeActions, e.runtimeExecutor, totalActions)
}

// collectRemovalNodes appends node names for removal actions to the slice.
func collectRemovalNodes[R resource.Resource, S resource.State](
	nodes []string,
	kind resource.Kind,
	actions []reconciler.Action[R, S],
) []string {
	for _, action := range actions {
		if action.Type == resource.ActionRemove {
			nodes = append(nodes, fmt.Sprintf("%s/%s", kind, action.Name))
		}
	}
	return nodes
}

// executeRemovals iterates over actions, executing removals with PhaseRemove events.
func executeRemovals[R resource.Resource, S resource.State](
	ctx context.Context,
	emitter eventEmitter,
	kind resource.Kind,
	actions []reconciler.Action[R, S],
	exec *executor.Executor[R, S],
	totalActions *int,
) error {
	for _, action := range actions {
		if action.Type != resource.ActionRemove {
			continue
		}
		emitter.emitEvent(Event{
			Type:   EventStart,
			Phase:  PhaseRemove,
			Kind:   kind,
			Name:   action.Name,
			Action: action.Type,
		})
		if err := exec.Execute(ctx, action); err != nil {
			emitter.emitEvent(Event{
				Type:   EventError,
				Phase:  PhaseRemove,
				Kind:   kind,
				Name:   action.Name,
				Action: action.Type,
				Error:  err,
			})
			return fmt.Errorf("failed to remove %s %s: %w", kind, action.Name, err)
		}
		emitter.emitEvent(Event{
			Type:   EventComplete,
			Phase:  PhaseRemove,
			Kind:   kind,
			Name:   action.Name,
			Action: action.Type,
		})
		*totalActions++
	}
	return nil
}

// PlanAll returns runtime, installer repository, and tool actions based on resources and current state.
func (e *Engine) PlanAll(ctx context.Context, resources []resource.Resource) ([]RuntimeAction, []InstallerRepositoryAction, []ToolAction, error) {
	slog.Debug("planning configuration", "resources", len(resources))

	// Extract resources
	runtimes := extractByKind[*resource.Runtime](resources)
	repos := extractByKind[*resource.InstallerRepository](resources)
	tools := extractByKind[*resource.Tool](resources)

	// Acquire lock for state read
	if err := e.store.Lock(); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to acquire lock: %w", err)
	}

	// Load current state
	st, err := e.store.Load()
	if err != nil {
		_ = e.store.Unlock()
		return nil, nil, nil, fmt.Errorf("failed to load state: %w", err)
	}

	_ = e.store.Unlock()

	// Apply taint marks based on update flags (same as Apply)
	applyUpdateTaints(st, e.updateCfg, resources)

	// Reconcile runtimes
	var runtimeActions []RuntimeAction
	if e.runtimeReconciler != nil {
		runtimeActions = e.runtimeReconciler.Reconcile(runtimes, st.Runtimes)
	}

	// Reconcile installer repositories
	var repoActions []InstallerRepositoryAction
	if e.installerRepoReconciler != nil {
		repoActions = e.installerRepoReconciler.Reconcile(repos, st.InstallerRepositories)
	}

	// Reconcile tools
	toolActions := e.toolReconciler.Reconcile(tools, st.Tools)

	// Validate no remaining tools depend on runtimes being removed
	var runtimeRemovals []string
	for _, action := range runtimeActions {
		if action.Type == resource.ActionRemove {
			runtimeRemovals = append(runtimeRemovals, action.Name)
		}
	}
	if len(runtimeRemovals) > 0 {
		if err := checkRemovalDependencies(runtimeRemovals, tools); err != nil {
			return nil, nil, nil, err
		}
	}

	slog.Debug("plan completed", "runtimeActions", len(runtimeActions), "repoActions", len(repoActions), "toolActions", len(toolActions))
	return runtimeActions, repoActions, toolActions, nil
}

// taintDependentTools marks tools that depend on the updated runtimes for reinstallation.
// Tainted state is written to the cache via toolStore.Save() and flushed later.
// Tools not in this run's resources are tainted too (the runtime did change).
//
// A flag-derived taint (sync_update / update_requested) on a dependent is
// rewritten to runtime_upgraded: the runtime under the tool has now changed,
// so the rebuild is owed regardless of flags. Otherwise, if the tool is not
// rebuilt in this run (its install fails, or the run stops before its layer),
// the next apply would see a flag taint on a floating tool whose floating
// runtime is not refreshed, hold it back and clear the taint, leaving the tool
// built by the old runtime. A tool already tainted runtime_upgraded is left
// as is; it is rebuilt in its own layer either way.
// Must not run while nodes execute in parallel: it reads st without the cache lock.
func (e *Engine) taintDependentTools(st *state.UserState, updatedRuntimes map[string]bool) {
	taintedCount := 0
	for name, toolState := range st.Tools {
		if toolState == nil || toolState.RuntimeRef == "" || !updatedRuntimes[toolState.RuntimeRef] {
			continue
		}
		// Only taint if the runtime has TaintOnUpgrade enabled
		rs, ok := st.Runtimes[toolState.RuntimeRef]
		if !ok || rs == nil || !rs.TaintOnUpgrade {
			continue
		}
		if toolState.IsTainted() && !isFlagTaint(toolState.TaintReason) {
			continue
		}
		toolState.Taint(resource.TaintReasonRuntimeUpgraded)
		if err := e.toolStore.Save(name, toolState); err != nil {
			slog.Warn("failed to save runtime_upgraded taint; the tool may not be rebuilt", "tool", name, "runtime", toolState.RuntimeRef, "error", err)
			continue
		}
		taintedCount++
		slog.Debug("tainted tool due to runtime upgrade", "tool", name, "runtime", toolState.RuntimeRef)
	}

	if taintedCount > 0 {
		slog.Debug("tainted tools for reinstallation", "count", taintedCount)
	}
}

// ApplyUpdateTaints applies taint marks to state based on update flags and
// returns the floating tools held back because their floating runtime is not
// refreshed in this run (see applyUpdateTaints).
// Called before stateCache.Init(), so it modifies st directly.
// Exported for use by plan command.
// resources are the resources the engine handles in this run (already
// scope-filtered by the caller); taints and walks are limited to them.
// Runtime specs among them decide whether a legacy fake-exact runtime state is
// read as alias (RuntimeState.EffectiveVersionKind).
func ApplyUpdateTaints(st *state.UserState, cfg UpdateConfig, resources []resource.Resource) []HeldBackTool {
	return applyUpdateTaints(st, cfg, resources)
}

// HeldBackTool is a floating tool held back (not re-resolved, left installed
// as it is) because a floating runtime it depends on is not refreshed in this
// run (#314).
type HeldBackTool struct {
	Tool    string
	Runtime string
}

// applyUpdateTaints marks what the update flags re-resolve in this run:
// --sync taints latest tools (sync_update), --update-tools latest and alias
// tools (update_requested), --update-runtimes latest and alias runtimes
// (update_requested). Only resources handled in this run are tainted, and an
// existing taint reason is kept.
//
// A floating tool resolved by a floating runtime (e.g. `cargo install` against
// the active rustc) must not be re-resolved while that runtime stays put: the
// result is a combination that never existed upstream (#314). So a
// flag-derived taint (sync_update / update_requested) on a floating tool is
// withheld when a floating runtime it depends on is not refreshed in this run,
// and the tool is returned as held back. The same check runs on such taints
// persisted by earlier runs, with or without flags, and clears them, so a
// taint left by a failed run does not keep failing. runtime_upgraded taints
// are not affected. A tool whose spec version or sha changes in this run is
// not held back either: the reconciler upgrades it for that change anyway.
func applyUpdateTaints(st *state.UserState, cfg UpdateConfig, resources []resource.Resource) []HeldBackTool {
	declaredTools := make(map[string]*resource.ToolState)
	declaredRuntimes := make(map[string]*resource.RuntimeState)
	specs := make(map[string]*resource.RuntimeSpec)
	for _, res := range resources {
		switch r := res.(type) {
		case *resource.Tool:
			if s, ok := st.Tools[r.Name()]; ok {
				declaredTools[r.Name()] = s
			}
		case *resource.Runtime:
			specs[r.Name()] = r.RuntimeSpec
			if s, ok := st.Runtimes[r.Name()]; ok {
				declaredRuntimes[r.Name()] = s
			}
		}
	}

	if cfg.SyncMode {
		taintMatching(declaredTools, func(_ string, s *resource.ToolState) bool {
			return s.VersionKind == resource.VersionLatest
		}, resource.TaintReasonSyncUpdate, "tool")
	}
	if cfg.UpdateTools {
		taintMatching(declaredTools, func(_ string, s *resource.ToolState) bool {
			return isFloatingKind(s.VersionKind)
		}, resource.TaintReasonUpdateRequested, "tool")
	}
	if cfg.UpdateRuntimes {
		taintMatching(declaredRuntimes, func(name string, s *resource.RuntimeState) bool {
			return isFloatingKind(s.EffectiveVersionKind(specs[name]))
		}, resource.TaintReasonUpdateRequested, "runtime")
	}

	// Runtime taints are final now, so "refreshed in this run" can be decided.
	resourceMap := BuildResourceMap(resources)
	var held []HeldBackTool
	for _, t := range extractByKind[*resource.Tool](resources) {
		s := declaredTools[t.Name()]
		if t.ToolSpec == nil || s == nil || !isFlagTaint(s.TaintReason) || !isFloatingKind(s.VersionKind) {
			continue
		}
		if changedBesidesTaint(t, s) {
			continue
		}
		if rt := heldBackBy(t, resourceMap, func(rt *resource.Runtime) bool {
			return holdsBack(rt, st.Runtimes[rt.Name()])
		}); rt != "" {
			s.ClearTaint()
			held = append(held, HeldBackTool{Tool: t.Name(), Runtime: rt})
		}
	}
	slices.SortFunc(held, func(a, b HeldBackTool) int { return strings.Compare(a.Tool, b.Tool) })
	return held
}

// changedBesidesTaint reports whether the tool reconciler would act on the
// tool even without its taint (spec sha / version drift, binaryName, ...),
// using the reconciler's own comparator. Such a tool is re-installed in this
// run anyway, so holding it back would only misreport it.
func changedBesidesTaint(t *resource.Tool, s *resource.ToolState) bool {
	untainted := *s
	untainted.ClearTaint()
	changed, _ := reconciler.ToolComparator()(t, &untainted)
	return changed
}

// heldBackBy walks Spec().Dependencies() upward from a tool over the engine's
// resources and returns the first runtime it reaches for which holds reports
// true (the runtime the tool is held back by), or "" if there is none.
// Installers,
// installer repositories and tools (exact, floating, or not yet installed) are
// passed through; a runtime ends its branch; anything outside resourceMap
// stops it. A visited set keeps the walk finite on cyclic input (PlanAll does
// not run cycle detection).
func heldBackBy(t *resource.Tool, resourceMap map[string]resource.Resource, holds func(*resource.Runtime) bool) string {
	start := graph.NewNodeID(resource.KindTool, t.Name())
	visited := map[graph.NodeID]bool{start: true}
	queue := []resource.Resource{t}
	for len(queue) > 0 {
		res := queue[0]
		queue = queue[1:]
		for _, dep := range res.Spec().Dependencies() {
			id := graph.NewNodeID(dep.Kind, dep.Name)
			if visited[id] {
				continue
			}
			visited[id] = true
			depRes, ok := resourceMap[id.String()]
			if !ok {
				continue
			}
			if rt, ok := depRes.(*resource.Runtime); ok {
				if holds(rt) {
					return rt.Name()
				}
				continue
			}
			queue = append(queue, depRes)
		}
	}
	return ""
}

// holdsBack reports whether a runtime holds back the floating tools built by
// it: it is floating (EffectiveVersionKind latest / alias, the
// --update-runtimes predicate) and is not refreshed in this run, i.e. it is
// installed and the runtime reconciler sees nothing to do (no taint, no spec
// version change).
func holdsBack(rt *resource.Runtime, s *resource.RuntimeState) bool {
	if !isFloatingRuntime(rt, s) {
		return false
	}
	refreshed, _ := reconciler.RuntimeComparator()(rt, s)
	return !refreshed
}

// isFloatingRuntime reports whether an installed runtime is floating
// (EffectiveVersionKind latest / alias, the --update-runtimes predicate).
func isFloatingRuntime(rt *resource.Runtime, s *resource.RuntimeState) bool {
	return s != nil && rt.RuntimeSpec != nil && isFloatingKind(s.EffectiveVersionKind(rt.RuntimeSpec))
}

// isFloatingKind reports whether a version kind is re-resolved by update flags.
func isFloatingKind(vk resource.VersionKind) bool {
	return vk == resource.VersionLatest || vk == resource.VersionAlias
}

// isFlagTaint reports whether a taint was set by an update flag, as opposed to
// a runtime version change (runtime_upgraded).
func isFlagTaint(reason resource.TaintReason) bool {
	switch reason {
	case resource.TaintReasonSyncUpdate, resource.TaintReasonUpdateRequested:
		return true
	default:
		return false
	}
}

// taintable is the constraint for state types that support taint marking.
type taintable[T any] interface {
	*T
	IsTainted() bool
	Taint(resource.TaintReason)
}

// taintMatching taints the state entries matching the predicate. Nil entries
// (possible in a read-only loaded state) are skipped, and an entry that is
// already tainted keeps its reason.
func taintMatching[T any, S taintable[T]](states map[string]S, match func(string, S) bool, reason resource.TaintReason, kind string) {
	count := 0
	for name, s := range states {
		if s == nil || !match(name, s) || s.IsTainted() {
			continue
		}
		s.Taint(reason)
		count++
		slog.Debug("tainted "+kind+" for update", kind, name)
	}
	if count > 0 {
		slog.Debug("tainted "+kind+"s for update", "count", count)
	}
}

// extractByKind filters resources of a specific concrete type from a list.
func extractByKind[R resource.Resource](resources []resource.Resource) []R {
	var result []R
	for _, res := range resources {
		if r, ok := res.(R); ok {
			result = append(result, r)
		}
	}
	return result
}

// checkRemovalDependencies validates that no remaining tools depend on runtimes being removed.
func checkRemovalDependencies(runtimeRemovals []string, remainingTools []*resource.Tool) error {
	removingRuntimes := make(map[string]bool, len(runtimeRemovals))
	for _, name := range runtimeRemovals {
		removingRuntimes[name] = true
	}

	var blocked []string
	for _, t := range remainingTools {
		if t.ToolSpec.RuntimeRef != "" && removingRuntimes[t.ToolSpec.RuntimeRef] {
			blocked = append(blocked, fmt.Sprintf("tool %q depends on runtime %q", t.Name(), t.ToolSpec.RuntimeRef))
		}
	}

	if len(blocked) > 0 {
		return fmt.Errorf("cannot remove runtime: dependent tools still in spec:\n  %s", strings.Join(blocked, "\n  "))
	}
	return nil
}

// AppendBuiltinInstallers adds builtin installer resources (download, aqua)
// to the resource list if they are not already present. This ensures that
// DAG dependency nodes like "Installer/aqua" have a real resource backing them.
func AppendBuiltinInstallers(resources []resource.Resource) []resource.Resource {
	existing := make(map[string]bool)
	for _, res := range resources {
		if res.Kind() == resource.KindInstaller {
			existing[res.Name()] = true
		}
	}

	for _, inst := range []*resource.Installer{
		download.BuiltinInstaller,
		download.BuiltinAquaInstaller,
	} {
		if !existing[inst.Name()] {
			resources = append(resources, inst)
		}
	}

	return resources
}
