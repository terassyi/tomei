package runtime

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/terassyi/tomei/internal/checksum"
	"github.com/terassyi/tomei/internal/installer/command"
	"github.com/terassyi/tomei/internal/installer/download"
	"github.com/terassyi/tomei/internal/installer/executor"
	"github.com/terassyi/tomei/internal/installer/extract"
	"github.com/terassyi/tomei/internal/installer/resolve"
	"github.com/terassyi/tomei/internal/path"
	"github.com/terassyi/tomei/internal/resource"
)

// CommandRunner is the interface for executing shell commands.
// This enables testing with mocks instead of real command execution.
type CommandRunner interface {
	ExecuteWithEnv(ctx context.Context, cmds []string, vars command.Vars, env map[string]string) error
	ExecuteWithOutput(ctx context.Context, cmds []string, vars command.Vars, env map[string]string, callback command.OutputCallback) error
	ExecuteCapture(ctx context.Context, cmds []string, vars command.Vars, env map[string]string) (string, error)
	Check(ctx context.Context, cmds []string, vars command.Vars, env map[string]string) bool
}

// Installer installs runtimes using the download or delegation pattern.
type Installer struct {
	downloader       download.Downloader
	cmdExecutor      CommandRunner
	httpClient       *http.Client
	resolver         *resolve.Resolver
	runtimesDir      string
	progressCallback download.ProgressCallback
	// linkMu serializes delegation link operations (deciding which binDir
	// entries are tomei's and rewriting them), since runtimes are installed in
	// parallel and may share a binDir.
	linkMu sync.Mutex
	// warnedInstallPaths holds the toolInstallPathKey values ToolInstallPath
	// has warned about, so that it warns once per apply (one Installer).
	warnedInstallPaths sync.Map
}

// toolInstallPathKey identifies an installPath recorded for a runtime.
type toolInstallPathKey struct {
	name, installPath string
}

// NewInstaller creates a new runtime Installer.
func NewInstaller(downloader download.Downloader, runtimesDir string) *Installer {
	return &Installer{
		downloader:  downloader,
		cmdExecutor: command.NewExecutor(""),
		runtimesDir: runtimesDir,
	}
}

// NewInstallerWithRunner creates a new runtime Installer with a custom CommandRunner (for testing).
func NewInstallerWithRunner(downloader download.Downloader, runtimesDir string, runner CommandRunner) *Installer {
	return &Installer{
		downloader:  downloader,
		cmdExecutor: runner,
		runtimesDir: runtimesDir,
	}
}

// SetProgressCallback sets a callback for download progress.
func (i *Installer) SetProgressCallback(callback download.ProgressCallback) {
	i.progressCallback = callback
}

// SetHTTPClient sets a custom HTTP client for API calls (e.g., GitHub release resolution).
func (i *Installer) SetHTTPClient(client *http.Client) {
	i.httpClient = client
	// Update shared resolver with the new client
	i.resolver = resolve.NewResolver(i.cmdExecutor, client)
}

// Resolver returns the shared version resolver.
func (i *Installer) Resolver() *resolve.Resolver {
	return i.resolver
}

// Install installs a runtime according to the resource and returns its state.
// Supports both download and delegation types.
func (i *Installer) Install(ctx context.Context, res *resource.Runtime, name string) (*resource.RuntimeState, error) {
	spec := res.RuntimeSpec

	slog.Debug("installing runtime", "name", name, "version", spec.Version, "type", spec.Type)

	switch spec.Type {
	case resource.InstallTypeDownload:
		return i.installDownload(ctx, spec, name)
	case resource.InstallTypeDelegation:
		return i.installDelegation(ctx, spec, name)
	default:
		return nil, fmt.Errorf("unsupported type: %s", spec.Type)
	}
}

// installDownload installs a runtime using the download pattern.
func (i *Installer) installDownload(ctx context.Context, spec *resource.RuntimeSpec, name string) (*resource.RuntimeState, error) {
	// Validate spec
	if spec.Source == nil || spec.Source.URL == "" {
		return nil, fmt.Errorf("source.url is required for download pattern")
	}

	// Resolve version if configured
	resolvedVersion, versionKind, err := i.resolveVersion(ctx, spec.Version, spec.ResolveVersion)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve version: %w", err)
	}

	// Expand {{.Version}} templates in URL
	sourceURL, err := expandVersionTemplate(spec.Source.URL, resolvedVersion)
	if err != nil {
		return nil, fmt.Errorf("failed to expand source URL template: %w", err)
	}

	// Expand {{.Version}} in checksum URL if present
	var checksumSpec *resource.Checksum
	if spec.Source.Checksum != nil {
		checksumSpec = &resource.Checksum{
			Value:       spec.Source.Checksum.Value,
			FilePattern: spec.Source.Checksum.FilePattern,
		}
		if spec.Source.Checksum.URL != "" {
			checksumURL, err := expandVersionTemplate(spec.Source.Checksum.URL, resolvedVersion)
			if err != nil {
				return nil, fmt.Errorf("failed to expand checksum URL template: %w", err)
			}
			checksumSpec.URL = checksumURL
		}
	}

	// Calculate install path using resolved version
	installPath := filepath.Join(i.runtimesDir, name, resolvedVersion)

	// Check if already installed
	if _, err := os.Stat(installPath); err == nil {
		slog.Debug("runtime already installed, rebuilding symlinks", "name", name, "version", resolvedVersion)
		binDir, err := i.ensureSymlinks(installPath, spec)
		if err != nil {
			return nil, fmt.Errorf("failed to rebuild symlinks: %w", err)
		}
		return i.buildStateResolved(spec, installPath, binDir, resolvedVersion, versionKind), nil
	}

	// Download
	tmpDir, err := os.MkdirTemp("", "tomei-runtime-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	urlFilename := filepath.Base(sourceURL)
	archivePath := filepath.Join(tmpDir, urlFilename)
	// Prefer context callback for parallel execution
	progressCb := download.CallbackFromContext[download.ProgressCallback](ctx)
	if progressCb == nil {
		progressCb = i.progressCallback
	}
	_, err = i.downloader.DownloadWithProgress(ctx, sourceURL, archivePath, progressCb)
	if err != nil {
		return nil, fmt.Errorf("failed to download: %w", err)
	}

	// Verify checksum
	if err := i.downloader.Verify(ctx, archivePath, checksumSpec); err != nil {
		return nil, fmt.Errorf("failed to verify checksum: %w", err)
	}

	// Determine archive type
	archiveType := spec.Source.ArchiveType
	if archiveType == "" {
		archiveType = extract.DetectArchiveType(sourceURL)
		if archiveType == "" {
			return nil, fmt.Errorf("cannot determine archive type from URL: %s", sourceURL)
		}
		slog.Debug("auto-detected archive type", "type", archiveType)
	}

	// Extract
	extractor, err := extract.NewExtractor(archiveType)
	if err != nil {
		return nil, fmt.Errorf("failed to create extractor: %w", err)
	}

	extractDir := filepath.Join(tmpDir, "extracted")
	archiveFile, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open archive: %w", err)
	}
	defer archiveFile.Close()

	if err := extractor.Extract(archiveFile, extractDir); err != nil {
		return nil, fmt.Errorf("failed to extract: %w", err)
	}

	// Find the root directory in extracted content
	// Many runtimes have a top-level directory (e.g., go1.25.1.linux-amd64 extracts to "go/")
	rootDir, err := findExtractedRoot(extractDir)
	if err != nil {
		return nil, fmt.Errorf("failed to find extracted root: %w", err)
	}

	// Move to install path
	if err := os.MkdirAll(filepath.Dir(installPath), 0755); err != nil {
		return nil, fmt.Errorf("failed to create install directory: %w", err)
	}

	if err := os.Rename(rootDir, installPath); err != nil {
		// Rename may fail across filesystems, try copy
		if err := copyDir(rootDir, installPath); err != nil {
			return nil, fmt.Errorf("failed to move runtime to install path: %w", err)
		}
	}

	// Create symlinks for binaries
	binDir, err := i.ensureSymlinks(installPath, spec)
	if err != nil {
		return nil, fmt.Errorf("failed to create symlinks: %w", err)
	}

	slog.Debug("runtime installed successfully", "name", name, "version", resolvedVersion, "path", installPath)

	return i.buildStateResolved(spec, installPath, binDir, resolvedVersion, versionKind), nil
}

// Remove removes an installed runtime.
func (i *Installer) Remove(ctx context.Context, st *resource.RuntimeState, name string) error {
	slog.Debug("removing runtime", "name", name, "version", st.Version, "type", st.Type)

	if st.Type.IsDelegation() {
		return i.removeDelegation(ctx, st, name)
	}

	// Download pattern: remove symlinks and install directory
	removeSymlinks(st.BinDir, st.Binaries)

	if st.InstallPath != "" {
		if err := os.RemoveAll(st.InstallPath); err != nil {
			return fmt.Errorf("failed to remove install directory: %w", err)
		}
		// Try to remove version directory if empty
		versionDir := filepath.Dir(st.InstallPath)
		_ = os.Remove(versionDir)
	}

	slog.Debug("runtime removed", "name", name)
	return nil
}

// removeDelegation removes a delegation-pattern runtime by executing its remove command.
//
// The remove command receives {{.Version}} = the declared version (state
// specVersion, or version for a state written before specVersion existed) and
// {{.InstallDir}} = delegationLayout.installDirForRemove, which is always a
// directory under runtimesDir/<name>. Both are validated before anything is
// changed: on failure the managed links and state stay as they are.
func (i *Installer) removeDelegation(ctx context.Context, st *resource.RuntimeState, name string) error {
	layout, err := i.delegationRoot(name)
	if err != nil {
		return fmt.Errorf("runtimesDir layout: %w", err)
	}

	if len(st.RemoveCommand) == 0 {
		i.removeManagedLinks(layout, st)
		slog.Warn("no remove command for delegation runtime, skipping", "name", name)
		return nil
	}

	installDir, err := layout.installDirForRemove(st)
	if err != nil {
		return fmt.Errorf("runtimesDir layout: %w", err)
	}

	// Clean up tomei-managed symlinks (those into runtimesDir/<name>/) before
	// running the remove command. Anything else in binDir is the tool's.
	i.removeManagedLinks(layout, st)

	vars := command.WithInstallDir(command.Vars{Version: declaredVersion(st)}, installDir)
	if err := i.cmdExecutor.ExecuteWithEnv(ctx, st.RemoveCommand, vars, st.Env); err != nil {
		return fmt.Errorf("bootstrap remove failed: %w", err)
	}

	slog.Debug("delegation runtime removed", "name", name)
	return nil
}

// ToolInstallPath returns the installPath to give tool installs (whose
// commands get InstallPath/bin on PATH) for the runtime name recorded as st.
// For a delegation runtime it is st.InstallPath when that passes
// checkCandidate (checked where it is used, like every directory the layout
// hands out), else "" with a warning, so that PATH falls back to the order
// without an installPath (BinDir, then the inherited PATH). The warning is
// given once per (name, installPath) per Installer, i.e. once per apply;
// repeats are logged at Debug. Any other runtime type gets st.InstallPath
// unchanged.
func (i *Installer) ToolInstallPath(name string, st *resource.RuntimeState) string {
	if !st.Type.IsDelegation() || st.InstallPath == "" {
		return st.InstallPath
	}
	layout, err := i.delegationRoot(name)
	if err == nil {
		err = layout.checkCandidate(st.InstallPath)
	}
	if err != nil {
		const msg = "not giving the recorded installPath of a delegation runtime to tool installs, " +
			"PATH gets its binDir instead"
		key := toolInstallPathKey{name: name, installPath: st.InstallPath}
		if _, warned := i.warnedInstallPaths.LoadOrStore(key, struct{}{}); warned {
			slog.Debug(msg, "name", name, "installPath", st.InstallPath, "reason", err)
		} else {
			slog.Warn(msg, "name", name, "installPath", st.InstallPath, "reason", err)
		}
		return ""
	}
	return st.InstallPath
}

// removeManagedLinks removes st's managed links under linkMu.
func (i *Installer) removeManagedLinks(layout delegationLayout, st *resource.RuntimeState) {
	i.linkMu.Lock()
	defer i.linkMu.Unlock()
	layout.removeManagedLinks(st.Binaries, st.BinDir)
}

// removeSymlinks removes the download pattern's binaries from binDir, whatever
// their file type. Delegation runtimes use delegationLayout.removeManagedLinks.
func removeSymlinks(binDir string, binaries []string) {
	if binDir == "" {
		return
	}
	for _, binary := range binaries {
		linkPath := filepath.Join(binDir, binary)
		if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
			slog.Debug("failed to remove symlink", "path", linkPath, "error", err)
		}
	}
}

// buildStateResolved creates a RuntimeState with explicit resolved version and version kind.
func (i *Installer) buildStateResolved(spec *resource.RuntimeSpec, installPath, binDir, resolvedVersion string, versionKind resource.VersionKind) *resource.RuntimeState {
	var digest checksum.Digest
	if spec.Source != nil && spec.Source.Checksum != nil {
		digest = checksum.ExtractHash(spec.Source.Checksum.Value)
	}

	// Expand ~ in toolBinPath
	toolBinPath := spec.ToolBinPath
	if expanded, err := path.Expand(toolBinPath); err == nil {
		toolBinPath = expanded
	}

	env := expandEnv(spec.Env, resolvedVersion, installPath)

	return &resource.RuntimeState{
		Type:           spec.Type,
		Version:        resolvedVersion,
		VersionKind:    versionKind,
		SpecVersion:    spec.Version,
		Digest:         digest,
		InstallPath:    installPath,
		Binaries:       spec.Binaries,
		BinDir:         binDir,
		ToolBinPath:    toolBinPath,
		Commands:       spec.Commands,
		Env:            env,
		TaintOnUpgrade: spec.TaintOnUpgrade,
		UpdatedAt:      time.Now(),
	}
}

// resolveVersion resolves the runtime version using the given commands.
// If cmds is empty or the version is an exact version number,
// returns the version as-is.
// Delegates to the shared resolve.Resolver for built-in formats and shell commands.
func (i *Installer) resolveVersion(ctx context.Context, version string, cmds []string) (string, resource.VersionKind, error) {
	return i.resolveVersionWith(ctx, cmds, command.Vars{Version: version})
}

// resolveVersionWith is resolveVersion with the template variables given to
// shell resolvers; vars.Version is the version to resolve. Delegation runtimes
// also pass {{.InstallDir}}.
func (i *Installer) resolveVersionWith(ctx context.Context, cmds []string, vars command.Vars) (string, resource.VersionKind, error) {
	version := vars.Version
	// No resolveVersion configured — use version directly
	if len(cmds) == 0 {
		return version, resource.ClassifyVersion(version), nil
	}

	// Exact version specified — skip resolution even if resolveVersion is configured
	if resource.IsExactVersion(version) {
		return version, resource.VersionExact, nil
	}

	// Use shared resolver (falls back to inline resolver if not set)
	r := i.resolver
	if r == nil {
		r = resolve.NewResolver(i.cmdExecutor, i.httpClient)
	}

	resolved, err := r.Resolve(ctx, cmds, vars)
	if err != nil {
		return "", "", err
	}

	return resolved, resource.VersionAlias, nil
}

// versionVars holds template variables for version template expansion.
type versionVars struct {
	Version string
}

// expandVersionTemplate expands {{.Version}} in a template string.
// If the string contains no template markers, it is returned as-is.
func expandVersionTemplate(tmpl, version string) (string, error) {
	return expandTemplate(tmpl, versionVars{Version: version})
}

// expandTemplate expands tmpl with data. If the string contains no template
// markers, it is returned as-is.
func expandTemplate(tmpl string, data any) (string, error) {
	if !strings.Contains(tmpl, "{{") {
		return tmpl, nil
	}

	t, err := template.New("version").Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("failed to parse template %q: %w", tmpl, err)
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template %q: %w", tmpl, err)
	}

	return buf.String(), nil
}

// envVars holds the template variables available in a Runtime's env values.
type envVars struct {
	Version string
	// InstallDir is the runtime's install directory: the download pattern's
	// install path, or a delegation runtime's runtimesDir/<name>/<declared
	// version> (delegationLayout.primary).
	InstallDir string
}

// expandEnv expands {{.Version}} and {{.InstallDir}} templates and ~ in env
// values. A value whose template fails to expand is kept as written.
func expandEnv(env map[string]string, version, installDir string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		expanded, err := expandTemplate(v, envVars{Version: version, InstallDir: installDir})
		if err != nil {
			expanded = v
		}
		if pathExpanded, err := path.Expand(expanded); err == nil {
			out[k] = pathExpanded
		} else {
			out[k] = expanded
		}
	}
	return out
}

// installDelegation installs a runtime using the delegation pattern.
func (i *Installer) installDelegation(ctx context.Context, spec *resource.RuntimeSpec, name string) (*resource.RuntimeState, error) {
	// Validate spec
	if spec.Bootstrap == nil {
		return nil, fmt.Errorf("bootstrap is required for delegation pattern")
	}
	if len(spec.Bootstrap.Install) == 0 {
		return nil, fmt.Errorf("bootstrap.install is required for delegation pattern")
	}

	// layout decides where the runtime's files live under runtimesDir (#319).
	// Its primary directory is given to bootstrap, check, resolveVersion and env
	// as {{.InstallDir}}.
	layout, err := i.newDelegationLayout(name, spec.Version)
	if err != nil {
		return nil, fmt.Errorf("runtimesDir layout: %w", err)
	}

	// Resolve version using the shared resolver (supports http-text:, github-release:,
	// and shell command fallback). When no resolveVersion commands are configured,
	// resolveVersion returns spec.Version directly.
	action := executor.ActionFromContext(ctx)
	resolveVars := command.WithInstallDir(command.Vars{Version: spec.Version}, layout.primary)
	resolvedVersion, versionKind, err := i.resolveVersionWith(ctx, spec.Bootstrap.ResolveVersion, resolveVars)
	if err != nil {
		// Fall back to spec.Version and let bootstrap handle the alias directly,
		// for every action. On first install the runtime binary may not exist
		// yet, so shell resolvers (e.g. "rustc --version") fail. On upgrade the
		// resolver may be broken on this host (e.g. a GNU-only `grep -oP` on
		// macOS); failing here would block the update forever. Bootstrap only
		// needs the declared version, and the installed version is resolved
		// again after bootstrap (resolveInstalledVersion).
		slog.Debug("resolveVersion failed before bootstrap, falling back to spec version",
			"name", name, "action", action, "version", spec.Version, "error", err)
		resolvedVersion = spec.Version
		// An alias ("stable", "lts", ...) stays an alias even unresolved, so
		// --update-runtimes can still select it (#309).
		versionKind = resource.FallbackVersionKind(spec.Version)
	}

	// Prepare the bootstrap environment: expand {{.Version}} templates with the
	// version known before bootstrap and {{.InstallDir}} with the layout's
	// primary directory, then expand ~.
	env := expandEnv(spec.Env, resolvedVersion, layout.primary)

	// Select bootstrap command: use update if available and action is upgrade/reinstall
	cmds := spec.Bootstrap.Install
	errAction := "install"
	if (action == resource.ActionUpgrade || action == resource.ActionReinstall) && len(spec.Bootstrap.Update) > 0 {
		cmds = spec.Bootstrap.Update
		errAction = "update"
	}

	// Execute bootstrap command.
	//
	// Bootstrap install/update/check receive the DECLARED spec version, not the
	// resolved concrete version. Delegation tools (rustup, pnpm, uv, ...) manage
	// their own version channels, so an alias like "stable"/"latest" must reach
	// them verbatim: `rustup update {{.Version}}` has to expand to
	// `rustup update stable`, and pnpm's `PNPM_VERSION={{.Version}}` must hand
	// install.sh the alias (`latest`, `latest-10`) as written. Passing the resolved concrete version
	// (e.g. "1.96.0") would freeze the channel to whatever was first installed and
	// turn updates into no-ops. The concrete version is resolved again after
	// bootstrap and recorded in state (resolveInstalledVersion below). For exact
	// versions spec.Version == resolvedVersion, so this is a no-op there.
	//
	// MinimumReleaseAge is exposed to bootstrap/check commands as {{.MinimumReleaseAge}}
	// for symmetry with the tool-delegation path; tomei does not enforce it here (this is
	// the runtime's own self-install), so honoring it is the bootstrap command's choice.
	//
	// {{.InstallDir}} is runtimesDir/<name>/<declared version>, the directory
	// tomei links binaries from first (delegationLayout).
	vars := command.WithInstallDir(command.Vars{Version: spec.Version, MinimumReleaseAge: spec.MinimumReleaseAge}, layout.primary)
	if err := i.executeBootstrap(ctx, cmds, vars, env); err != nil {
		return nil, fmt.Errorf("bootstrap %s failed: %w", errAction, err)
	}

	// Bootstrap may have changed what runtimesDir/<name> and {{.InstallDir}}
	// resolve to (e.g. created runtimesDir/<name> as a symlink to its own
	// store, or made {{.InstallDir}} a symlink out of it): resolve the root
	// again and check the primary against it before check gets it as
	// {{.InstallDir}}, and again after check (which may change the layout too)
	// before anything is linked or recorded. root and primary stay the strings
	// the commands and env got, so the fallback is built from the same root. A
	// primary that fails is an error even when a fallback would hold the
	// binaries (delegationLayout I-1).
	layout, err = layout.reresolve()
	if err != nil {
		return nil, fmt.Errorf("{{.InstallDir}} after bootstrap: %w", err)
	}

	// Verify installation with check command
	if len(spec.Bootstrap.Check) > 0 {
		if !i.cmdExecutor.Check(ctx, spec.Bootstrap.Check, vars, env) {
			return nil, fmt.Errorf("bootstrap check failed after install")
		}
		layout, err = layout.reresolve()
		if err != nil {
			return nil, fmt.Errorf("{{.InstallDir}} after check: %w", err)
		}
	}

	binDir, err := i.resolveBinDir(spec)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve bin directory: %w", err)
	}

	// Link binDir to the tree bootstrap laid out. Only missing binaries and
	// tomei-managed links (into runtimesDir/<name>/) are touched, one by one;
	// the source is the primary directory, else runtimesDir/<name>/<version
	// resolved before bootstrap> for runtimes written before {{.InstallDir}}.
	// installPath is the source, or "" when every binary is already a file the
	// delegated tool (or its bootstrap) put in binDir (rustup, uv, pnpm; pnpm
	// 11+ entry points are the bootstrap's own links into $PNPM_HOME/bin).
	installPath := ""
	if binDir != "" && len(spec.Binaries) > 0 {
		var linkErr error
		i.linkMu.Lock()
		installPath, linkErr = layout.link(spec.Binaries, binDir, resolvedVersion)
		i.linkMu.Unlock()
		if linkErr != nil {
			return nil, fmt.Errorf("failed to create symlinks: %w", linkErr)
		}
	}

	// Resolve again now that bootstrap has run and binDir is linked: an update
	// of an alias (e.g. `rustup update stable`) or a first install changes what
	// resolveVersion reports. It runs after linking so that a resolver going
	// through binDir/<binary> sees the new tree. Recording the post-bootstrap
	// version lets the engine detect the version change (taintOnUpgrade) and
	// keeps state/plan accurate (#308).
	installedVersion, installedKind := i.resolveInstalledVersion(ctx, spec, name, resolveVars, resolvedVersion, versionKind)

	// Linking from the fallback (the directory of the version resolved before
	// bootstrap) is a guess that holds only while that version is current.
	if fallback, err := layout.dir(resolvedVersion); err == nil && installPath == fallback &&
		fallback != layout.primary && installedVersion != resolvedVersion {
		slog.Warn("binDir links point into the directory of the version resolved before bootstrap, which differs from the version resolved after it; state may record a version binDir does not point at",
			"name", name, "linked", installPath, "before", resolvedVersion, "after", installedVersion)
	}

	slog.Debug("runtime installed via delegation", "name", name, "version", installedVersion, "installPath", installPath)

	// State records the post-bootstrap version and kind. The env stays the one
	// expanded with the pre-bootstrap version (#318): {{.Version}} in env keeps
	// that value, and {{.InstallDir}} is the layout's primary directory.
	state := i.buildStateResolved(spec, installPath, binDir, installedVersion, installedKind)
	state.Env = env
	state.RemoveCommand = spec.Bootstrap.Remove
	return state, nil
}

// resolveInstalledVersion re-runs resolveVersion after a successful bootstrap and
// returns the version and kind to record in state. When resolution fails, the
// update is not failed: it warns and returns the values known before bootstrap
// (fallbackVersion/fallbackKind), matching the commands-pattern tool installer.
// Without resolveVersion commands, or for an exact spec version, resolveVersion
// returns spec.Version without running anything.
//
// Network resolvers (github-release:, http-text:) report the latest upstream
// release, not what bootstrap installed, so they are not queried again: the
// pre-bootstrap values are returned as-is. Only shell resolvers, which inspect
// the installed runtime, are re-run.
func (i *Installer) resolveInstalledVersion(ctx context.Context, spec *resource.RuntimeSpec, name string, vars command.Vars, fallbackVersion string, fallbackKind resource.VersionKind) (string, resource.VersionKind) {
	if resolve.IsNetworkResolver(spec.Bootstrap.ResolveVersion) {
		return fallbackVersion, fallbackKind
	}
	version, kind, err := i.resolveVersionWith(ctx, spec.Bootstrap.ResolveVersion, vars)
	if err != nil {
		slog.Warn("resolveVersion failed after bootstrap, recording the version resolved before bootstrap",
			"name", name, "version", fallbackVersion, "error", err)
		return fallbackVersion, fallbackKind
	}
	return version, kind
}

// ensureSymlinks resolves the bin directory and creates symlinks for runtime binaries.
// Returns the resolved binDir (may be empty if no symlinks are needed).
func (i *Installer) ensureSymlinks(installPath string, spec *resource.RuntimeSpec) (string, error) {
	binDir, err := i.resolveBinDir(spec)
	if err != nil {
		return "", fmt.Errorf("failed to resolve bin directory: %w", err)
	}
	if binDir != "" && len(spec.Binaries) > 0 {
		if err := i.createSymlinks(installPath, spec.Binaries, binDir); err != nil {
			return "", err
		}
	}
	return binDir, nil
}

// executeBootstrap runs bootstrap commands, routing output to the context callback if present.
func (i *Installer) executeBootstrap(ctx context.Context, cmds []string, vars command.Vars, env map[string]string) error {
	outputCb := download.CallbackFromContext[download.OutputCallback](ctx)
	if outputCb != nil {
		return i.cmdExecutor.ExecuteWithOutput(ctx, cmds, vars, env, command.OutputCallback(outputCb))
	}
	return i.cmdExecutor.ExecuteWithEnv(ctx, cmds, vars, env)
}

// resolveBinDir determines where to create symlinks for runtime binaries.
// Returns empty string if no symlinks should be created.
func (i *Installer) resolveBinDir(spec *resource.RuntimeSpec) (string, error) {
	// If BinDir is explicitly set, use it
	if spec.BinDir != "" {
		expanded, err := path.Expand(spec.BinDir)
		if err != nil {
			return "", fmt.Errorf("failed to expand binDir: %w", err)
		}
		return expanded, nil
	}

	// Default: use ToolBinPath (for Go, Rust, etc.)
	if spec.ToolBinPath != "" {
		expanded, err := path.Expand(spec.ToolBinPath)
		if err != nil {
			return "", fmt.Errorf("failed to expand toolBinPath: %w", err)
		}
		return expanded, nil
	}

	// No ToolBinPath either - no symlinks
	return "", nil
}

// createSymlinks links every binary of a download-pattern runtime from
// installPath into binDir, unconditionally replacing what is there.
func (i *Installer) createSymlinks(installPath string, binaries []string, binDir string) error {
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return fmt.Errorf("failed to create bin directory: %w", err)
	}

	for _, binary := range binaries {
		if err := linkBinary(installPath, binary, binDir); err != nil {
			return err
		}
	}

	return nil
}

// linkBinary makes binDir/<binary> a symlink to the binary found in
// installPath (findBinary), replacing whatever binDir/<binary> is. binDir must
// exist.
func linkBinary(installPath, binary, binDir string) error {
	binaryPath := findBinary(installPath, binary)
	if binaryPath == "" {
		return fmt.Errorf("binary %q not found in %s", binary, installPath)
	}
	return replaceSymlink(binaryPath, filepath.Join(binDir, binary))
}

// replaceSymlink makes linkPath a symlink to binaryPath, replacing whatever
// linkPath is, unless binaryPath already is linkPath.
func replaceSymlink(binaryPath, linkPath string) error {
	// Same-path guard: binary is already at the destination
	if binaryPath == linkPath {
		slog.Debug("binary already at destination, skipping symlink", "path", linkPath)
		return nil
	}

	// Remove existing symlink if any
	if _, err := os.Lstat(linkPath); err == nil {
		if err := os.Remove(linkPath); err != nil {
			return fmt.Errorf("failed to remove existing symlink: %w", err)
		}
	}

	// Create symlink
	if err := os.Symlink(binaryPath, linkPath); err != nil {
		return fmt.Errorf("failed to create symlink %s: %w", linkPath, err)
	}

	slog.Debug("created symlink", "link", linkPath, "target", binaryPath)
	return nil
}

// findExtractedRoot finds the root directory of extracted content.
// It filters out hidden entries and OS metadata (e.g., __MACOSX), then counts
// only directories. If there is exactly one directory, it is returned as the root.
// Top-level files (LICENSE, README, etc.) do not affect root detection.
// If there are zero or multiple directories, extractDir itself is returned.
func findExtractedRoot(extractDir string) (string, error) {
	entries, err := os.ReadDir(extractDir)
	if err != nil {
		return "", err
	}

	// Collect directories, filtering out hidden and OS metadata entries
	var dirs []os.DirEntry
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if isHidden(e.Name()) || isOSMetadata(e.Name()) {
			continue
		}
		dirs = append(dirs, e)
	}

	// Single directory → use it as root
	if len(dirs) == 1 {
		return filepath.Join(extractDir, dirs[0].Name()), nil
	}

	return extractDir, nil
}

// binaryLocations returns the common locations of binary within dir, in the
// order they are searched: dir/bin/<binary>, then dir/<binary>.
func binaryLocations(dir, binary string) []string {
	return []string{
		filepath.Join(dir, "bin", binary),
		filepath.Join(dir, binary),
	}
}

// findBinary searches for a binary in common locations within the install path.
func findBinary(installPath, binary string) string {
	for _, loc := range binaryLocations(installPath, binary) {
		if info, err := os.Stat(loc); err == nil && !info.IsDir() {
			return loc
		}
	}

	return ""
}

// isHidden returns true if the filename is hidden (starts with .)
func isHidden(name string) bool {
	return len(name) > 0 && name[0] == '.'
}

// isOSMetadata returns true if the name is an OS-specific metadata directory
// that should be ignored during archive root detection.
// Currently handles __MACOSX, which macOS ZIP tools inject.
func isOSMetadata(name string) bool {
	return name == extract.MacOSMetadataDir
}

// copyDir copies a directory recursively.
func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		relPath, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dst, relPath)

		if info.IsDir() {
			return os.MkdirAll(dstPath, info.Mode())
		}

		return copyFile(path, dstPath, info.Mode())
	})
}

// copyFile copies a single file.
func copyFile(src, dst string, mode os.FileMode) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	_, err = dstFile.ReadFrom(srcFile)
	return err
}
