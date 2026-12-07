package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/terassyi/tomei/internal/age"
	"github.com/terassyi/tomei/internal/config"
	"github.com/terassyi/tomei/internal/github"
	"github.com/terassyi/tomei/internal/graph"
	"github.com/terassyi/tomei/internal/installer/engine"
	"github.com/terassyi/tomei/internal/installer/reconciler"
	"github.com/terassyi/tomei/internal/path"
	"github.com/terassyi/tomei/internal/registry/aqua"
	"github.com/terassyi/tomei/internal/resource"
	"github.com/terassyi/tomei/internal/state"
)

var planCmd = &cobra.Command{
	Use:   "plan <files or directories...>",
	Short: "Show the execution plan",
	Long: `Show the execution plan without applying changes.

Compares CUE manifests (desired state) with the current state and shows
what actions would be taken by "tomei apply":
  - install: New resources to install
  - upgrade: Resources with version changes
  - reinstall: Tainted resources to reinstall (e.g., runtime upgrade, update flags)
  - remove: Resources in state but not in manifests
  - skip: Resources disabled via enabled: false

Resources are shown in dependency order as a tree. Execution layers
show which resources run in parallel.

Use --output json or --output yaml for machine-readable output
(suitable for scripting and programmatic consumption).`,
	Args: cobra.MinimumNArgs(1),
	RunE: runPlan,
}

// planConfig holds configuration for the plan command.
type planConfig struct {
	loadConfig
	outputFormat string
}

var planCfg planConfig

func init() {
	planCfg.registerFlags(planCmd)
	planCmd.Flags().StringVarP(&planCfg.outputFormat, "output", "o", outputText, "Output format: text, json, yaml")
	_ = planCmd.RegisterFlagCompletionFunc("output", func(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
		return []string{outputText, outputJSON, outputYAML}, cobra.ShellCompDirectiveNoFileComp
	})
}

func runPlan(cmd *cobra.Command, args []string) error {
	// Disable color if --no-color flag is set
	if planCfg.noColor {
		color.NoColor = true
	}

	// Sync registry if --sync or --update-tools/--update-all flag is set
	if planCfg.syncRegistry || planCfg.updateTools || planCfg.updateAll {
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		if err := syncRegistryForPlan(ctx); err != nil {
			slog.Warn("failed to sync aqua registry", "error", err)
		}
	}

	// Load configuration
	loader := config.NewLoader(nil, planCfg.verifierOpts()...)
	resources, err := loader.LoadPaths(args)
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	if len(resources) == 0 {
		cmd.Println("No resources found")
		return nil
	}

	// Collect disabled resources before expansion (for plan display)
	disabledResources := resource.CollectDisabled(resources)

	// Expand set resources (ToolSet, etc.) into individual resources
	resources, err = resource.ExpandSets(resources)
	if err != nil {
		return fmt.Errorf("failed to expand sets: %w", err)
	}

	scope := scopeFromFlags()

	// Reject overlapping SystemPackageSet declarations before plan emits
	// an Upgrade/Remove that would tear down a multi-owner package.
	// Gated on IncludesSystemKinds() because outside --system / --system-only
	// the system resources are forced to ActionSkip by resourceInfoFromState
	// and overlap is moot. See resource.ValidateSystemPackageSetOverlap.
	if scope.IncludesSystemKinds() {
		if err := resource.ValidateSystemPackageSetOverlap(resources); err != nil {
			return fmt.Errorf("plan rejected: %w", err)
		}
	}

	// Reject builtin-installer overrides whose type differs from the
	// builtin's hard-coded download type. See ValidateBuiltinInstallerOverrides
	// for rationale.
	if err := resource.ValidateBuiltinInstallerOverrides(resources); err != nil {
		return fmt.Errorf("plan rejected: %w", err)
	}

	updateCfg := engine.UpdateConfig{
		SyncMode:       planCfg.syncRegistry,
		UpdateTools:    planCfg.updateTools || planCfg.updateAll,
		UpdateRuntimes: planCfg.updateRuntimes || planCfg.updateAll,
	}
	result, err := resolvePlan(resources, updateCfg, scope)
	if err != nil {
		return err
	}

	// Inject disabled resource info into the plan
	addDisabledResourceInfo(result.resourceInfo, disabledResources)

	// Delegation lint (non-fatal): warn when minimumReleaseAge is declared but
	// no install command references it. Emitted to stderr regardless of output
	// format so machine-readable plan output stays clean.
	errW := cmd.ErrOrStderr()
	for _, w := range resource.LintMinimumReleaseAge(resources) {
		fmt.Fprintf(errW, "warning: %s\n", w)
	}

	// Output based on format
	switch planCfg.outputFormat {
	case outputJSON, outputYAML:
		return writeStructuredPlan(os.Stdout, errW, planCfg.outputFormat, result)
	case outputText:
		fallthrough
	default:
		// minimumReleaseAge advisory annotation (text path only — Note is not
		// serialized into JSON/YAML, and fetching there would be wasted).
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		annotateReleaseAgeAdvisory(ctx, errW, resources, result.resourceInfo, result.userState, result.pathConfig)
		return printTextPlan(cmd, args, resources, result)
	}
}

// writeStructuredPlan writes the plan as JSON or YAML to out. Notices go to
// errW, so the structured output stays machine-readable.
func writeStructuredPlan(out, errW io.Writer, format string, result *planResult) error {
	printHeldBackNotice(errW, result.heldBack)
	exporter := graph.NewExporter(result.filteredLayers, result.resourceInfo, result.edges)
	if format == outputYAML {
		return exporter.ExportYAML(out)
	}
	return exporter.ExportJSON(out)
}

// toolAction computes the plan action for a Tool that already has a persisted
// state entry, by comparing the spec's sha/version against state.
//
// sha is checked first, so a sha-pinned tool already installed at that sha
// (spec.sha == state.sha, both versions empty) reports ActionNone (#271). The
// version comparison uses resource.SpecVersionDiffers (VersionKind-aware), the
// same predicate the reconciler uses, so a version-less tool whose resolveVersion
// populated state.Version (e.g. #Homebrew) is not perpetually [~ upgrade] (#270).
//
// Ordering vs reconciler.ToolComparator: sha is checked first in both. The
// taint/version order intentionally differs (here taint precedes version) — a
// pre-existing choice. Note that plan surfaces a tainted resource as
// ActionReinstall whereas the reconciler maps any change to ActionUpgrade; that
// plan/apply label difference is pre-existing and out of scope here.
func toolAction(specSHA, specVersion string, st *resource.ToolState) resource.ActionType {
	switch {
	case st.SHA != specSHA:
		return resource.ActionUpgrade
	case st.IsTainted():
		return resource.ActionReinstall
	case resource.SpecVersionDiffers(specVersion, st.VersionKind, st.Version, st.SpecVersion):
		return resource.ActionUpgrade
	default:
		return resource.ActionNone
	}
}

// runtimeAction computes the plan action for a Runtime that already has a
// persisted state entry. Branch order (taint -> version) is preserved from the
// original inline branch; runtimes have no sha. The version comparison uses the
// shared VersionKind-aware resource.SpecVersionDiffers so a version-less runtime
// whose resolveVersion populated state.Version is not perpetually [~ upgrade]
// (#270). As with toolAction, this preserves the existing taint-as-Reinstall
// labeling, which differs from reconciler.RuntimeComparator (version-first,
// mapping any change to ActionUpgrade) — pre-existing and out of scope here.
func runtimeAction(spec *resource.RuntimeSpec, st *resource.RuntimeState) resource.ActionType {
	specVersion := ""
	if spec != nil {
		specVersion = spec.Version
	}
	switch {
	case st.IsTainted():
		return resource.ActionReinstall
	case resource.SpecVersionDiffers(specVersion, st.EffectiveVersionKind(spec), st.Version, st.SpecVersion):
		return resource.ActionUpgrade
	default:
		return resource.ActionNone
	}
}

// loadPlanState loads the user state read-only (no lock) and the paths from
// the config. userState is nil when tomei is not initialized.
func loadPlanState() (*state.UserState, *path.Paths) {
	// Load config and state
	var userState *state.UserState
	var pathConfig *path.Paths
	cfg, err := config.LoadConfig(config.DefaultConfigDir)
	if err == nil {
		pc, err := path.NewFromConfig(cfg)
		if err == nil {
			pathConfig = pc
			store, err := state.NewStore[state.UserState](pathConfig.UserDataDir())
			if err == nil {
				loaded, err := store.LoadReadOnly()
				if err == nil {
					userState = loaded
				}
			}
		}
	}

	// Fall back to default paths when config is unavailable, so system
	// resource plans can still compute SystemDataDir accurately.
	if pathConfig == nil {
		if pc, err := path.New(); err == nil {
			pathConfig = pc
		}
	}

	if userState == nil {
		fmt.Fprintln(os.Stderr, "Warning: tomei is not initialized. Run 'tomei init' for accurate state comparison.")
	}

	return userState, pathConfig
}

// resourceInfoFromState computes the plan's per-resource info from an already
// loaded user state (nil when tomei is not initialized). Update taints are
// applied to userState in place, as apply does before executing.
func resourceInfoFromState(resources []resource.Resource, updCfg engine.UpdateConfig, scope ApplyScope, userState *state.UserState, pathConfig *path.Paths) (map[graph.NodeID]graph.ResourceInfo, []engine.HeldBackTool) {
	info := make(map[graph.NodeID]graph.ResourceInfo)

	// Apply taint logic based on update flags (for plan preview), over the
	// same scope-filtered resources apply hands to the Engine.
	var heldBack []engine.HeldBackTool
	if userState != nil {
		heldBack = engine.ApplyUpdateTaints(userState, updCfg, scopeResources(resources, scope).user)
	}

	for _, res := range resources {
		nodeID := graph.NewNodeID(res.Kind(), res.Name())

		// System resources are added separately via addSystemResourceInfo using
		// the read-only store and reconcilers, so skip them in this per-resource loop.
		if resource.IsSystemKind(res.Kind()) {
			continue
		}

		resInfo := graph.ResourceInfo{
			Kind:       res.Kind(),
			Name:       res.Name(),
			Action:     resource.ActionInstall, // default to install
			Privileged: resource.IsPrivileged(res),
		}

		// Get version from spec
		switch res.Kind() {
		case resource.KindRuntime:
			if rt, ok := res.(*resource.Runtime); ok && rt.RuntimeSpec != nil {
				resInfo.Version = rt.RuntimeSpec.Version
			}
		case resource.KindTool:
			if tool, ok := res.(*resource.Tool); ok && tool.ToolSpec != nil {
				resInfo.Version = tool.ToolSpec.Version
				resInfo.SHA = tool.ToolSpec.SHA
			}
		}

		// In --system-only mode, non-privileged user-level resources are
		// out of scope. Mark them as skip and bypass state comparison so
		// the plan reflects what apply will actually do.
		if !scope.IncludesUserKinds() && !resInfo.Privileged {
			resInfo.Action = resource.ActionSkip
			info[nodeID] = resInfo
			continue
		}

		// Determine action by comparing with state. LoadReadOnly skips
		// validation, so guard against nil map entries (e.g.,
		// `"runtimes":{"go":null}` in a corrupted state.json) before
		// dereferencing — otherwise tomei plan panics. Treat nil as
		// "state entry unusable, default to install" rather than skip,
		// since the resource is still declared in the manifest.
		if userState != nil {
			switch res.Kind() {
			case resource.KindRuntime:
				if rt, ok := userState.Runtimes[res.Name()]; ok && rt != nil {
					var spec *resource.RuntimeSpec
					if r, ok := res.(*resource.Runtime); ok {
						spec = r.RuntimeSpec
					}
					resInfo.Action = runtimeAction(spec, rt)
				}
			case resource.KindTool:
				if tool, ok := userState.Tools[res.Name()]; ok && tool != nil {
					resInfo.Action = toolAction(resInfo.SHA, resInfo.Version, tool)
				}
			case resource.KindInstaller:
				// Installers don't have versions in state typically
				resInfo.Action = resource.ActionNone
			}
		}

		// Mark privileged tools as skip when privileged is not in scope
		// (i.e., default user mode). Consistent with the system-kind skip
		// pattern below.
		markPrivilegedAsSkip(&resInfo, res, scope.IncludesPrivileged())

		info[nodeID] = resInfo
	}

	// Handle system resources
	if scope.IncludesSystemKinds() && pathConfig != nil {
		addSystemResourceInfo(info, resources, pathConfig)
	} else {
		// System kinds out of scope — mark them all as skip.
		for _, res := range resources {
			if resource.IsSystemKind(res.Kind()) {
				nodeID := graph.NewNodeID(res.Kind(), res.Name())
				info[nodeID] = graph.ResourceInfo{
					Kind:        res.Kind(),
					DisplayKind: resource.DisplayKindOf(res), // surface authored SystemPackage (#285)
					Name:        res.Name(),
					Action:      resource.ActionSkip,
				}
			}
		}
	}

	// Detect removals: resources in state but not in manifests
	if userState != nil {
		for name, rt := range userState.Runtimes {
			nodeID := graph.NewNodeID(resource.KindRuntime, name)
			if _, exists := info[nodeID]; !exists {
				// LoadReadOnly skips validation; defend against a nil
				// entry from a corrupted state.json so plan stays robust.
				if rt == nil {
					slog.Warn("skipping nil runtime entry in state", "name", name)
					info[nodeID] = graph.ResourceInfo{
						Kind:   resource.KindRuntime,
						Name:   name,
						Action: resource.ActionSkip,
					}
					continue
				}
				action := resource.ActionRemove
				// Runtimes are user-kind; --system-only skips their removal.
				if !scope.IncludesUserKinds() {
					action = resource.ActionSkip
				}
				info[nodeID] = graph.ResourceInfo{
					Kind:    resource.KindRuntime,
					Name:    name,
					Version: rt.Version,
					Action:  action,
				}
			}
		}
		for name, tool := range userState.Tools {
			nodeID := graph.NewNodeID(resource.KindTool, name)
			if _, exists := info[nodeID]; !exists {
				if tool == nil {
					slog.Warn("skipping nil tool entry in state", "name", name)
					info[nodeID] = graph.ResourceInfo{
						Kind:   resource.KindTool,
						Name:   name,
						Action: resource.ActionSkip,
					}
					continue
				}
				action := resource.ActionRemove
				switch {
				case tool.Privileged && !scope.IncludesPrivileged():
					// Privileged tool removals require --system or
					// --system-only; outside those, skip.
					action = resource.ActionSkip
				case !tool.Privileged && !scope.IncludesUserKinds():
					// Non-priv tool removals require user kinds in scope;
					// --system-only skips them.
					action = resource.ActionSkip
				}
				info[nodeID] = graph.ResourceInfo{
					Kind:       resource.KindTool,
					Name:       name,
					Version:    tool.Version,
					SHA:        tool.SHA,
					Action:     action,
					Privileged: tool.Privileged,
				}
			}
		}

		// Predict taint reinstalls: if a runtime with TaintOnUpgrade is being upgraded,
		// tools that depend on it (via RuntimeRef) will be reinstalled.
		// Build a map of runtime specs to check TaintOnUpgrade from the manifest.
		runtimeSpecs := map[string]*resource.RuntimeSpec{}
		upgradedRuntimes := map[string]bool{}
		for _, res := range resources {
			if res.Kind() == resource.KindRuntime {
				if rt, ok := res.(*resource.Runtime); ok && rt.RuntimeSpec != nil {
					runtimeSpecs[res.Name()] = rt.RuntimeSpec
				}
				nodeID := graph.NewNodeID(res.Kind(), res.Name())
				if ri, ok := info[nodeID]; ok && (ri.Action == resource.ActionUpgrade || ri.Action == resource.ActionReinstall) {
					upgradedRuntimes[res.Name()] = true
				}
			}
		}
		if len(upgradedRuntimes) > 0 {
			for name, toolState := range userState.Tools {
				if toolState == nil {
					continue
				}
				if toolState.RuntimeRef == "" || !upgradedRuntimes[toolState.RuntimeRef] {
					continue
				}
				// Check TaintOnUpgrade from the runtime spec in the manifest
				spec, ok := runtimeSpecs[toolState.RuntimeRef]
				if !ok || !spec.TaintOnUpgrade {
					continue
				}
				nodeID := graph.NewNodeID(resource.KindTool, name)
				if ri, ok := info[nodeID]; ok && ri.Action == resource.ActionNone {
					ri.Action = resource.ActionReinstall
					info[nodeID] = ri
				}
			}
		}
	}

	return info, heldBack
}

// printHeldBackNotice reports floating tools held back because their floating
// runtime is not refreshed in this run (#314), and how to update them. It
// prints nothing when there are none.
func printHeldBackNotice(w io.Writer, heldBack []engine.HeldBackTool) {
	if len(heldBack) == 0 {
		return
	}
	fmt.Fprintf(w, "\nNote: %d tool(s) held back (left installed as they are): their floating runtime is not updated in this run, and re-resolving them against it could break.\n", len(heldBack))
	for _, h := range heldBack {
		fmt.Fprintf(w, "  - %s (runtime %s)\n", h.Tool, h.Runtime)
	}
	fmt.Fprintln(w, "Use --update-all (or add --update-runtimes) to update them together with their runtime.")
}

func printTextPlan(cmd *cobra.Command, args []string, resources []resource.Resource, result *planResult) error {
	cmd.Printf("Planning changes for %v\n\n", args)
	cmd.Printf("Found %d resource(s)\n\n", len(resources))

	// Print dependency tree, split into Tools / Privileged Tools / System sections
	w := cmd.OutOrStdout()
	printer := graph.NewTreePrinter(w, planCfg.noColor)
	renderSectionedTree(printer, w, result)

	// Print execution layers
	printer.PrintLayers(result.filteredLayers, result.resourceInfo)

	// Print disabled resources
	disabledInfos := collectSkipInfos(result.resourceInfo)
	if len(disabledInfos) > 0 {
		printer.PrintDisabled(disabledInfos)
	}

	// Print summary
	printer.PrintSummary(result.resourceInfo)
	printHeldBackNotice(w, result.heldBack)

	return nil
}

// planResult holds the resolved plan state.
type planResult struct {
	resolver       graph.Resolver
	filteredLayers []graph.Layer
	resourceInfo   map[graph.NodeID]graph.ResourceInfo
	edges          []graph.Edge
	heldBack       []engine.HeldBackTool
	// userState and pathConfig are what the plan was computed from. userState
	// is nil when tomei is not initialized.
	userState  *state.UserState
	pathConfig *path.Paths
}

// resolvePlan builds the dependency graph, resolves execution layers, and
// computes resource actions from the current state.
func resolvePlan(resources []resource.Resource, updateCfg engine.UpdateConfig, scope ApplyScope) (*planResult, error) {
	definedResources := make(map[string]struct{})
	for _, res := range resources {
		id := graph.NewNodeID(res.Kind(), res.Name())
		definedResources[id.String()] = struct{}{}
	}

	// Inject builtin installers into the resolver only so that dependency
	// nodes like "Installer/aqua" are properly resolved.
	resolver := graph.NewResolver()
	for _, res := range engine.AppendBuiltinInstallers(resources) {
		resolver.AddResource(res)
	}

	layers, err := resolver.Resolve()
	if err != nil {
		return nil, err
	}

	// Surface each node's authored kind (e.g. sugar SystemPackage) in layer/JSON
	// labels without touching the dispatch Kind or NodeID. Display-only (#285).
	graph.SetNodeDisplayKinds(layers, engine.BuildResourceMap(engine.AppendBuiltinInstallers(resources)))

	var filteredLayers []graph.Layer
	for _, layer := range layers {
		var filteredNodes []*graph.Node
		for _, node := range layer.Nodes {
			id := graph.NewNodeID(node.Kind, node.Name).String()
			if _, ok := definedResources[id]; ok {
				filteredNodes = append(filteredNodes, node)
			}
		}
		if len(filteredNodes) > 0 {
			filteredLayers = append(filteredLayers, graph.Layer{Nodes: filteredNodes})
		}
	}

	userState, pathConfig := loadPlanState()
	resourceInfo, heldBack := resourceInfoFromState(resources, updateCfg, scope, userState, pathConfig)

	return &planResult{
		resolver:       resolver,
		filteredLayers: filteredLayers,
		resourceInfo:   resourceInfo,
		heldBack:       heldBack,
		edges:          resolver.GetEdges(),
		userState:      userState,
		pathConfig:     pathConfig,
	}, nil
}

// planForResources runs the plan logic on already-loaded resources and
// writes the text plan to w. It returns true if there are any changes
// (install, upgrade, reinstall, or remove).
func planForResources(w io.Writer, resources []resource.Resource, disableColor bool, updateCfg engine.UpdateConfig, scope ApplyScope) (bool, error) {
	result, err := resolvePlan(resources, updateCfg, scope)
	if err != nil {
		return false, err
	}

	// Count only real change actions; ActionNone and ActionSkip don't run
	// anything, so they shouldn't trigger a confirmation prompt in apply.
	hasChanges := false
	for _, info := range result.resourceInfo {
		switch info.Action {
		case resource.ActionInstall, resource.ActionUpgrade, resource.ActionReinstall, resource.ActionRemove:
			hasChanges = true
		}
		if hasChanges {
			break
		}
	}

	fmt.Fprintf(w, "Found %d resource(s)\n\n", len(resources))
	printer := graph.NewTreePrinter(w, disableColor)
	renderSectionedTree(printer, w, result)
	printer.PrintLayers(result.filteredLayers, result.resourceInfo)
	printer.PrintSummary(result.resourceInfo)
	printHeldBackNotice(w, result.heldBack)

	return hasChanges, nil
}

// renderSectionedTree prints the dependency tree split into three subsections
// keyed by privilege/system-kind: regular Tools, Privileged Tools (require
// --system), and System resources. Empty sections are skipped. A node present
// in the resolver but absent from result.resourceInfo (e.g. builtin
// Installers added by engine.AppendBuiltinInstallers) gets a zero-value
// ResourceInfo and therefore routes to "Tools:".
func renderSectionedTree(printer *graph.TreePrinter, w io.Writer, result *planResult) {
	type section struct {
		heading string
		include func(graph.NodeID, graph.ResourceInfo) bool
	}
	sections := []section{
		{"Tools:", func(_ graph.NodeID, info graph.ResourceInfo) bool {
			return !info.Privileged && !resource.IsSystemKind(info.Kind)
		}},
		{"Privileged Tools (--system):", func(_ graph.NodeID, info graph.ResourceInfo) bool {
			return info.Privileged
		}},
		{"System:", func(_ graph.NodeID, info graph.ResourceInfo) bool {
			return resource.IsSystemKind(info.Kind)
		}},
	}

	// Lift (NodeID, ResourceInfo) predicates to the NodeID-only form
	// PrintTreeFiltered expects, looking the info up once per call.
	lift := func(pred func(graph.NodeID, graph.ResourceInfo) bool) func(graph.NodeID) bool {
		return func(id graph.NodeID) bool { return pred(id, result.resourceInfo[id]) }
	}

	// A section is non-empty if any resolver node passes its predicate.
	// Walking resolver.GetNodes() (not just result.resourceInfo) ensures
	// builtin Installers — which sit in the resolver but not in the info
	// map — count toward the "Tools:" section.
	nodes := result.resolver.GetNodes()
	rendered := 0
	for _, s := range sections {
		include := lift(s.include)
		empty := true
		for _, n := range nodes {
			if include(n.ID) {
				empty = false
				break
			}
		}
		if empty {
			continue
		}
		if rendered > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, s.heading)
		printer.PrintTreeFiltered(result.resolver, result.resourceInfo, include)
		rendered++
	}
}

// addDisabledResourceInfo injects disabled resources into the resource info map.
// Resources that already have an entry (e.g., ActionRemove for previously installed) are not overwritten.
func addDisabledResourceInfo(info map[graph.NodeID]graph.ResourceInfo, disabled []resource.Resource) {
	for _, res := range disabled {
		nodeID := graph.NewNodeID(res.Kind(), res.Name())
		// Do not overwrite existing entries (e.g., ActionRemove)
		if _, exists := info[nodeID]; exists {
			continue
		}
		ri := graph.ResourceInfo{
			Kind:       res.Kind(),
			Name:       res.Name(),
			Action:     resource.ActionSkip,
			Privileged: resource.IsPrivileged(res),
		}
		if tool, ok := res.(*resource.Tool); ok && tool.ToolSpec != nil {
			ri.Version = tool.ToolSpec.Version
			ri.SHA = tool.ToolSpec.SHA
		}
		info[nodeID] = ri
	}
}

// collectSkipInfos extracts ActionSkip entries from resourceInfo, sorted by kind then name.
func collectSkipInfos(resourceInfo map[graph.NodeID]graph.ResourceInfo) []graph.ResourceInfo {
	var infos []graph.ResourceInfo
	for _, info := range resourceInfo {
		if info.Action == resource.ActionSkip {
			infos = append(infos, info)
		}
	}
	slices.SortFunc(infos, func(a, b graph.ResourceInfo) int {
		if c := cmp.Compare(string(a.Kind), string(b.Kind)); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return infos
}

// addSystemResourceInfo computes accurate actions for system resources
// using reconcilers and LoadReadOnly (no lock, no filesystem side effects)
// and merges them into the info map.
func addSystemResourceInfo(info map[graph.NodeID]graph.ResourceInfo, resources []resource.Resource, pathConfig *path.Paths) {
	// Check if system state directory exists before creating a store.
	// plan is a read-only command and should not create directories.
	systemDir := pathConfig.SystemDataDir()
	if _, err := os.Stat(systemDir); os.IsNotExist(err) {
		// No system state yet (first run) — use install fallback for supported
		// system installers and skip unsupported system resource kinds.
		markAllSystemAsInstall(info, resources)
		return
	}

	store, err := state.NewStore[state.SystemState](systemDir)
	if err != nil {
		slog.Warn("failed to create system state store for plan", "error", err)
		markAllSystemAsInstall(info, resources)
		return
	}

	// Use LoadReadOnly to avoid acquiring the state lock.
	// plan should have no filesystem side effects.
	st, err := store.LoadReadOnly()
	if err != nil {
		slog.Warn("failed to load system state for plan", "error", err)
		markAllSystemAsInstall(info, resources)
		return
	}

	// Extract system resources by kind
	var installers []*resource.SystemInstaller
	var repos []*resource.SystemPackageRepository
	var packages []*resource.SystemPackageSet
	for _, res := range resources {
		switch r := res.(type) {
		case *resource.SystemInstaller:
			installers = append(installers, r)
		case *resource.SystemPackageRepository:
			repos = append(repos, r)
		case *resource.SystemPackageSet:
			packages = append(packages, r)
		}
	}

	// Reconcile each resource type directly (reconcilers are stateless)
	installerActions := reconciler.NewSystemInstallerReconciler().Reconcile(installers, st.SystemInstallers)
	repoActions := reconciler.NewSystemPackageRepositoryReconciler().Reconcile(repos, st.SystemPackageRepositories)
	pkgActions := reconciler.NewSystemPackageSetReconciler().Reconcile(packages, st.SystemPackages)

	convertActions[*resource.SystemInstaller, *resource.SystemInstallerState](info, resource.KindSystemInstaller, installerActions)
	convertActions[*resource.SystemPackageRepository, *resource.SystemPackageRepositoryState](info, resource.KindSystemPackageRepository, repoActions)
	convertActions[*resource.SystemPackageSet, *resource.SystemPackageSetState](info, resource.KindSystemPackageSet, pkgActions)
}

// markAllSystemAsInstall marks all system resources as ActionInstall (first-run fallback).
// All system kinds (SystemInstaller, SystemPackageRepository, SystemPackageSet)
// have concrete installers as of #198, so every kind goes on the Install path.
func markAllSystemAsInstall(info map[graph.NodeID]graph.ResourceInfo, resources []resource.Resource) {
	for _, res := range resources {
		if resource.IsSystemKind(res.Kind()) {
			nodeID := graph.NewNodeID(res.Kind(), res.Name())
			info[nodeID] = graph.ResourceInfo{
				Kind:        res.Kind(),
				DisplayKind: resource.DisplayKindOf(res), // surface authored SystemPackage (#285)
				Name:        res.Name(),
				Action:      resource.ActionInstall,
			}
		}
	}
}

// markPrivilegedAsSkip sets info.Action to ActionSkip when the resource is
// privileged and --system is not enabled. The predicate (resource.IsPrivileged)
// auto-extends to both Commands and download/registry-pattern privileged
// tools post-SUB4; the plan output mark is therefore consistent with the
// install-time skip in cmd/tomei/apply.go's scopeResources / logPrivilegedSkips.
func markPrivilegedAsSkip(info *graph.ResourceInfo, res resource.Resource, system bool) {
	if !system && resource.IsPrivileged(res) {
		info.Action = resource.ActionSkip
	}
}

// convertActions converts reconciler actions to graph.ResourceInfo entries.
func convertActions[R resource.Resource, S resource.State](
	info map[graph.NodeID]graph.ResourceInfo,
	kind resource.Kind,
	actions []reconciler.Action[R, S],
) {
	for _, action := range actions {
		// NodeID/Kind stay on the dispatch kind; DisplayKind surfaces a sugar
		// resource's authored kind (e.g. SystemPackage). action.Resource is the
		// zero value for Remove, where DisplayKindOf falls back to the dispatch
		// kind — so removals display as SystemPackageSet (state has no authored
		// kind to recover). (#285)
		nodeID := graph.NewNodeID(kind, action.Name)
		info[nodeID] = graph.ResourceInfo{
			Kind:        kind,
			DisplayKind: resource.DisplayKindOf(action.Resource),
			Name:        action.Name,
			Action:      action.Type,
		}
	}
}

// syncRegistryForPlan creates a store and syncs the aqua registry.
func syncRegistryForPlan(ctx context.Context) error {
	// Load config from fixed path (~/.config/tomei/config.cue)
	cfg, err := config.LoadConfig(config.DefaultConfigDir)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Setup paths from config
	pathConfig, err := path.NewFromConfig(cfg)
	if err != nil {
		return fmt.Errorf("failed to initialize paths: %w", err)
	}

	// Create state store
	store, err := state.NewStore[state.UserState](pathConfig.UserDataDir())
	if err != nil {
		return fmt.Errorf("failed to create state store: %w", err)
	}

	ghClient := github.NewHTTPClient(github.TokenFromEnv())
	return aqua.SyncRegistry(ctx, store, ghClient)
}

// advisoryEntry pairs a tool's plan node with its release-age gate key and
// per-tool threshold (two tools may share a key but carry different thresholds).
type advisoryEntry struct {
	nodeID graph.NodeID
	key    age.Key
	minAge time.Duration
}

// annotateReleaseAgeAdvisory annotates ResourceInfo.Note for change-action
// Tools whose upstream release is younger than a configured minimumReleaseAge.
// Informational only — apply re-fetches and re-decides. It builds the real
// release-age fetcher and the aqua registry resolver, and delegates to
// annotateReleaseAgeAdvisoryWith, which is the testable seam. Both share one
// GitHub client, as in apply: it calls api.github.com for releases and
// raw.githubusercontent.com for registry files, and its transport sends the
// token only to github.com and *.githubusercontent.com. The nil httpClient
// gives age its SSRF-hardened client for arbitrary Last-Modified hosts.
func annotateReleaseAgeAdvisory(ctx context.Context, errW io.Writer, resources []resource.Resource, info map[graph.NodeID]graph.ResourceInfo, userState *state.UserState, pathConfig *path.Paths) {
	ghClient := github.NewHTTPClient(github.TokenFromEnv())
	f := age.New(aqua.NewVersionClient(ghClient), nil)
	r, ref := planReleaseTagResolver(userState, pathConfig, ghClient)
	annotateReleaseAgeAdvisoryWith(ctx, errW, resources, info, f, r, ref)
}

// planReleaseTagResolver returns the aqua registry resolver that apply would
// use: the same cache directory and the registry ref from the user state. It
// returns a nil resolver when tomei is not initialized or has no aqua
// registry; aqua tools then count as unverified in the advisory.
func planReleaseTagResolver(userState *state.UserState, pathConfig *path.Paths, client *http.Client) (engine.ReleaseTagResolver, aqua.RegistryRef) {
	if userState == nil || userState.Registry == nil || userState.Registry.Aqua == nil || pathConfig == nil {
		return nil, ""
	}
	cacheDir := pathConfig.UserCacheDir() + "/registry/aqua"
	return aqua.NewResolver(cacheDir, client), aqua.RegistryRef(userState.Registry.Aqua.Ref)
}

// advisoryCandidate is a gated tool before its aqua key is resolved through
// the registry.
type advisoryCandidate struct {
	tool   *resource.Tool
	nodeID graph.NodeID
	key    age.Key
	minAge time.Duration
}

func annotateReleaseAgeAdvisoryWith(ctx context.Context, errW io.Writer, resources []resource.Resource, info map[graph.NodeID]graph.ResourceInfo, f age.Fetcher, r engine.ReleaseTagResolver, ref aqua.RegistryRef) {
	resourceMap := engine.BuildResourceMap(resources)

	var candidates []advisoryCandidate
	for _, res := range resources {
		tool, ok := res.(*resource.Tool)
		if !ok {
			continue
		}
		nodeID := graph.NewNodeID(resource.KindTool, tool.Name())
		ri, ok := info[nodeID]
		if !ok {
			continue
		}
		switch ri.Action {
		case resource.ActionInstall, resource.ActionUpgrade, resource.ActionReinstall:
		default:
			continue // Skip/None/Remove are never gated (matches apply)
		}
		key, minAge, enabled := engine.ReleaseAgeKeyAndThreshold(tool, resourceMap)
		if !enabled {
			continue
		}
		// Pre-flight: an unresolved aqua tag (empty/"latest") can't match a
		// release — don't fetch (mirrors the engine gate).
		if key.Source == age.SourceAquaGitHubReleases && resource.ClassifyVersion(key.Tag) != resource.VersionExact {
			continue
		}
		candidates = append(candidates, advisoryCandidate{tool: tool, nodeID: nodeID, key: key, minAge: minAge})
	}
	if len(candidates) == 0 {
		return // opt-in fast path: no gated tools → no registry lookup, no network
	}

	// The registry lookup and the fetch can take a while on a slow network;
	// give the user feedback rather than a silent pause before the tree prints.
	// Count tools, not keys — tools sharing a release dedup to one fetch.
	fmt.Fprintf(errW, "checking minimum release ages for %d tool(s)...\n", len(candidates))

	// Resolve aqua keys through the registry, the same way apply does. A tool
	// whose key cannot be resolved is not fetched with the manifest key.
	unverified := 0
	var entries []advisoryEntry
	seen := make(map[age.Key]bool)
	var keys []age.Key
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for _, c := range candidates {
		key, err := engine.ResolveReleaseAgeKey(ctx, c.tool, c.key, r, ref)
		if err != nil {
			slog.Debug("minimumReleaseAge advisory: cannot resolve release key", "tool", c.tool.Name(), "error", err)
			unverified++
			continue
		}
		entries = append(entries, advisoryEntry{nodeID: c.nodeID, key: key, minAge: c.minAge})
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}

	byKey := make(map[age.Key]age.Result, len(keys))
	if len(keys) > 0 {
		for _, res := range age.FetchAll(ctx, f, keys) {
			byKey[res.Key] = res
		}
	}

	for _, e := range entries {
		res, ok := byKey[e.key]
		if !ok || !res.OK || res.Err != nil {
			unverified++ // gate configured but couldn't be evaluated
			continue
		}
		if actual := time.Since(res.PublishedAt); actual < e.minAge {
			ri := info[e.nodeID]
			ri.Note = fmt.Sprintf("released %s ago, requires %s", actual.Truncate(time.Minute), e.minAge)
			info[e.nodeID] = ri
		}
	}
	if unverified > 0 {
		// Visible fail-open: a configured gate that couldn't be evaluated must
		// not be silent (parity with apply's UnverifiedReleaseAge).
		fmt.Fprintf(errW, "note: minimumReleaseAge advisory could not be computed for %d tool(s) (GitHub release tag or release date unavailable); apply will re-check\n", unverified)
	}
}
