package main

import (
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"

	cuecmd "github.com/terassyi/tomei/cmd/tomei/cue"
	statecmd "github.com/terassyi/tomei/cmd/tomei/state"
	"github.com/terassyi/tomei/internal/config"
	"github.com/terassyi/tomei/internal/verify"
)

const (
	outputJSON = "json"
	outputText = "text"
	outputYAML = "yaml"
	shellFish  = "fish"
)

// logLevelFlag implements pflag.Value for slog.Level.
type logLevelFlag struct {
	level slog.Level
}

func (f *logLevelFlag) String() string { return strings.ToLower(f.level.String()) }
func (f *logLevelFlag) Type() string   { return "string" }
func (f *logLevelFlag) Set(s string) error {
	switch strings.ToLower(s) {
	case "debug":
		f.level = slog.LevelDebug
	case "info":
		f.level = slog.LevelInfo
	case "warn":
		f.level = slog.LevelWarn
	case "error":
		f.level = slog.LevelError
	default:
		return fmt.Errorf("unknown log level %q (valid: debug, info, warn, error)", s)
	}
	return nil
}

func (f *logLevelFlag) Level() slog.Level { return f.level }

var (
	systemMode     bool
	systemOnlyMode bool
	globalLogLevel = &logLevelFlag{level: slog.LevelWarn}
)

// Persistent-flag names for the scope flags. Centralized so the flag
// registration, mutual-exclusion error message, and ApplyScope.String()
// share the same source of truth.
const (
	flagSystem     = "system"
	flagSystemOnly = "system-only"
)

// ApplyScope encodes the three apply/plan modes:
//   - ScopeUser: default. Only non-privileged user-level resources run.
//   - ScopeAll: --system. Both user-level and system-level resources run,
//     including privileged tools.
//   - ScopeSystemOnly: --system-only. Only privileged tools and system
//     kinds run; non-privileged user-level resources are forced to skip.
//
// --system and --system-only are mutually exclusive; PersistentPreRunE
// rejects the combination before any command body executes.
type ApplyScope int

const (
	ScopeUser ApplyScope = iota
	ScopeAll
	ScopeSystemOnly
)

// IncludesUserKinds reports whether non-privileged user-level resources
// (Runtime, non-privileged Tool, Installer, InstallerRepository) are in
// scope for this apply. False in --system-only mode.
func (s ApplyScope) IncludesUserKinds() bool { return s != ScopeSystemOnly }

// IncludesPrivileged reports whether privileged tools are in scope.
// True in --system and --system-only modes.
func (s ApplyScope) IncludesPrivileged() bool { return s != ScopeUser }

// IncludesSystemKinds reports whether system kinds (SystemInstaller,
// SystemPackageRepository, SystemPackageSet) are in scope. True in
// --system and --system-only modes.
func (s ApplyScope) IncludesSystemKinds() bool { return s != ScopeUser }

// String returns a short human-readable name for the scope. Used in log
// fields and skip-summary lines.
func (s ApplyScope) String() string {
	switch s {
	case ScopeAll:
		return flagSystem
	case ScopeSystemOnly:
		return flagSystemOnly
	default:
		return "user"
	}
}

// scopeFromFlags fans the two persistent bool flags into the scope enum.
// Mutual exclusion is enforced earlier in PersistentPreRunE; this only
// dispatches the three valid combinations.
func scopeFromFlags() ApplyScope {
	switch {
	case systemOnlyMode:
		return ScopeSystemOnly
	case systemMode:
		return ScopeAll
	default:
		return ScopeUser
	}
}

// loadConfig holds flags shared between apply and plan commands.
type loadConfig struct {
	syncRegistry   bool
	updateTools    bool
	updateRuntimes bool
	updateAll      bool
	noColor        bool
	ignoreCosign   bool
}

// registerFlags registers the common flags on the given command.
func (c *loadConfig) registerFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&c.syncRegistry, "sync", false, "Sync aqua registry to latest version and re-resolve latest tools (tools built by a floating runtime are left as is; use --update-all)")
	cmd.Flags().BoolVar(&c.updateTools, "update-tools", false, "Update tools with non-exact versions (latest + alias) to latest (tools built by a floating runtime are left as is; use --update-all)")
	cmd.Flags().BoolVar(&c.updateRuntimes, "update-runtimes", false, "Update runtimes with non-exact versions (latest + alias) to latest")
	cmd.Flags().BoolVar(&c.updateAll, "update-all", false, "Update all tools and runtimes with non-exact versions")
	cmd.Flags().BoolVar(&c.noColor, "no-color", false, "Disable colored output")
	cmd.Flags().BoolVar(&c.ignoreCosign, "ignore-cosign", false, "Skip cosign signature verification for CUE module dependencies")
}

// verifierOpts returns LoaderOptions for cosign signature verification.
// If ignoreCosign is set or the verifier cannot be created, returns nil (no verification).
func (c *loadConfig) verifierOpts() []config.LoaderOption {
	if c.ignoreCosign {
		return nil
	}
	v, err := verify.NewSigstoreVerifier(config.CUERegistryOrDefault())
	if err != nil {
		slog.Warn("failed to create cosign verifier, skipping verification", "error", err)
		return nil
	}
	return []config.LoaderOption{config.WithVerifier(v)}
}

var rootCmd = &cobra.Command{
	Use:   "tomei",
	Short: "Declarative development environment setup tool",
	Long: `Tomei is a declarative development environment setup tool.
It manages tools, language runtimes, and system packages
using a Kubernetes-like Spec/State reconciliation pattern.

Write the desired state in CUE manifests, run "tomei apply", and tomei
reconciles the difference — installing, upgrading, or removing resources
to reach the declared state idempotently.

Quick start:
  1. tomei init                  Initialize directories and state
  2. tomei cue init              Set up CUE module (enables imports & presets)
  3. tomei cue scaffold tool     Generate an editable manifest template
  4. tomei plan .                Preview what will change
  5. tomei apply .               Apply changes
  6. eval "$(tomei env)"         Load runtime env vars into your shell

For manifest writing guides (presets, platform tags, resource types),
see "tomei cue --help".

Commands are separated by privilege level:
  tomei apply               Apply user-level resources (Runtime, Tool)
  tomei apply --system      Also apply privileged tool operations and
                            system kinds; tomei prompts for sudo
                            credentials once and keeps the timestamp
                            cached so that "sudo ..." calls inside the
                            tool's own commands can use it without
                            re-prompting (subject to sudoers policy)
  tomei apply --system-only Apply only the privileged + system half;
                            non-privileged user-level resources are
                            skipped. Useful for CI provisioning and
                            cron-driven privileged reapply`,
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRunE: func(_ *cobra.Command, _ []string) error {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: globalLogLevel.Level()})))
		if systemMode && systemOnlyMode {
			return fmt.Errorf("--system and --system-only are mutually exclusive")
		}
		return nil
	},
}

func init() {
	// Global flags
	rootCmd.PersistentFlags().BoolVar(&systemMode, flagSystem, false, "Enable system package management and privileged operations. System state is stored per-user (~/.local/share/tomei/system/). In multi-user environments, each user maintains an independent view of system package state. This tool is designed for personal dev environment setup and does not detect out-of-band system changes")
	rootCmd.PersistentFlags().BoolVar(&systemOnlyMode, flagSystemOnly, false, "Apply only privileged tools and system resources; force non-privileged user-level resources to skip. Useful for CI provisioning and cron-driven privileged reapply. Mutually exclusive with --system")
	rootCmd.PersistentFlags().Var(globalLogLevel, "log-level", "Log level (debug, info, warn, error)")
	_ = rootCmd.RegisterFlagCompletionFunc("log-level", func(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
		return []string{"debug", "info", "warn", "error"}, cobra.ShellCompDirectiveNoFileComp
	})

	rootCmd.AddCommand(
		versionCmd,
		initCmd,
		uninitCmd,
		applyCmd,
		validateCmd,
		planCmd,
		doctorCmd,
		envCmd,
		logsCmd,
		getCmd,
		completionCmd,
		cuecmd.Cmd,
		statecmd.Cmd,
		upgradeCmd,
	)
}
