//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	. "github.com/onsi/ginkgo/v2"
)

// executor is the interface for executing commands in E2E tests.
// It abstracts the difference between container and native execution modes.
type executor interface {
	// Exec executes a command and returns combined stdout/stderr output.
	Exec(name string, args ...string) (string, error)
	// ExecBash executes a bash script and returns combined stdout/stderr output.
	ExecBash(script string) (string, error)
	// Setup prepares the environment (called in BeforeSuite).
	Setup() error
	// Cleanup cleans up the environment (called in AfterSuite).
	Cleanup() error
	// Setenv sets an environment variable for subsequent command executions.
	Setenv(key, value string)
	// Getenv gets an environment variable value.
	Getenv(key string) string
}

// ExecApply runs "tomei apply --yes" and dumps "tomei logs" on failure for diagnostics.
func ExecApply(e executor, args ...string) (string, error) {
	applyArgs := append([]string{"apply", "--yes"}, args...)
	output, err := e.Exec("tomei", applyArgs...)
	if err != nil {
		fmt.Fprintf(GinkgoWriter, "\n=== tomei apply failed, dumping logs ===\n")
		// `tomei logs` (no args) shows failed resources from the latest session
		logsOutput, _ := e.Exec("tomei", "logs")
		fmt.Fprintf(GinkgoWriter, "%s\n", logsOutput)
		fmt.Fprintf(GinkgoWriter, "=== end of tomei logs ===\n\n")
	}
	return output, err
}

// containerExecutor executes commands inside a Docker container.
type containerExecutor struct {
	containerName string
	envVars       map[string]string
}

func (e *containerExecutor) Exec(name string, args ...string) (string, error) {
	cmdArgs := append([]string{"exec", e.containerName, name}, args...)
	cmd := exec.Command("docker", cmdArgs...)
	output, err := cmd.CombinedOutput()
	// Only output tomei commands to GinkgoWriter
	if name == "tomei" {
		fmt.Fprintf(GinkgoWriter, "$ %s %v\n%s", name, args, output)
		if err != nil {
			fmt.Fprintf(GinkgoWriter, "Error: %v\n", err)
		}
	}
	return string(output), err
}

func (e *containerExecutor) ExecBash(script string) (string, error) {
	// Prepend environment variable exports if any
	if len(e.envVars) > 0 {
		var exports []string
		for k, v := range e.envVars {
			exports = append(exports, fmt.Sprintf("export %s=%q", k, v))
		}
		script = strings.Join(exports, " && ") + " && " + script
	}
	return e.Exec("bash", "-c", script)
}

func (e *containerExecutor) Setup() error {
	// Verify container is running
	cmd := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", e.containerName)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("container %s is not running: %w", e.containerName, err)
	}
	if strings.TrimSpace(string(output)) != "true" {
		return fmt.Errorf("container %s is not running", e.containerName)
	}
	return nil
}

func (e *containerExecutor) Cleanup() error {
	// Container cleanup is handled by Makefile
	return nil
}

func (e *containerExecutor) Setenv(key, value string) {
	if e.envVars == nil {
		e.envVars = make(map[string]string)
	}
	e.envVars[key] = value
}

func (e *containerExecutor) Getenv(key string) string {
	if e.envVars == nil {
		return ""
	}
	return e.envVars[key]
}

// nativeExecutor executes commands directly on the host machine.
// It uses a temporary HOME directory to isolate test state.
type nativeExecutor struct {
	testHome    string            // Temporary HOME directory for test isolation
	tomeiBinary string            // Path to tomei binary
	envVars     map[string]string // Additional environment variables
}

func (e *nativeExecutor) Exec(name string, args ...string) (string, error) {
	var cmd *exec.Cmd
	if name == "tomei" {
		cmd = exec.Command(e.tomeiBinary, args...)
	} else {
		cmd = exec.Command(name, args...)
	}
	cmd.Dir = e.testHome
	cmd.Env = e.buildEnv()
	output, err := cmd.CombinedOutput()
	// Only output tomei commands to GinkgoWriter
	if name == "tomei" {
		fmt.Fprintf(GinkgoWriter, "$ %s %v\n%s", name, args, output)
		if err != nil {
			fmt.Fprintf(GinkgoWriter, "Error: %v\n", err)
		}
	}
	return string(output), err
}

func (e *nativeExecutor) ExecBash(script string) (string, error) {
	// Replace ~ with testHome
	script = strings.ReplaceAll(script, "~/", e.testHome+"/")
	script = strings.ReplaceAll(script, "$HOME", e.testHome)

	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = e.testHome
	cmd.Env = e.buildEnv()
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func (e *nativeExecutor) buildEnv() []string {
	env := append(os.Environ(), "HOME="+e.testHome)
	// Prepend the directory containing the tomei binary to PATH so that
	// ExecBash scripts can find "tomei" without a full path.
	if e.tomeiBinary != "" {
		binDir := filepath.Dir(e.tomeiBinary)
		for i, v := range env {
			if strings.HasPrefix(v, "PATH=") {
				env[i] = "PATH=" + binDir + string(os.PathListSeparator) + strings.TrimPrefix(v, "PATH=")
				break
			}
		}
	}
	for k, v := range e.envVars {
		env = append(env, k+"="+v)
	}
	return env
}

func (e *nativeExecutor) Setup() error {
	var err error
	e.testHome, err = os.MkdirTemp("", "tomei-e2e-")
	if err != nil {
		return fmt.Errorf("failed to create temp home: %w", err)
	}

	// Create necessary directory structure
	dirs := []string{
		filepath.Join(e.testHome, ".local", "bin"),
		filepath.Join(e.testHome, ".local", "share", "tomei", "tools"),
		filepath.Join(e.testHome, ".local", "share", "tomei", "runtimes"),
		filepath.Join(e.testHome, ".config", "tomei"),
		filepath.Join(e.testHome, "go", "bin"),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	// Copy test config files from e2e/config to testHome
	if err := e.copyTestConfigs(); err != nil {
		return fmt.Errorf("failed to copy test configs: %w", err)
	}

	return nil
}

// e2eConfigPath returns the absolute path of a fixture under e2e/config/.
// The path is anchored on this source file via runtime.Caller(0), so the
// resolution is independent of the runner's cwd — `go test ./e2e`, `dlv
// test`, and pre-built test binaries all resolve to the repo's checked-in
// e2e/config tree. Tests that need to read raw fixture bytes (e.g. drift
// detectors over manifest.cue pins) should use this helper rather than
// duplicating the runtime.Caller dance.
func e2eConfigPath(parts ...string) string {
	_, filename, _, _ := runtime.Caller(0)
	return filepath.Join(append([]string{filepath.Dir(filename), "config"}, parts...)...)
}

func (e *nativeExecutor) copyTestConfigs() error {
	// Find e2e/config directory relative to test file location
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		return fmt.Errorf("failed to get current file path")
	}
	e2eDir := filepath.Dir(filename)
	configDir := filepath.Join(e2eDir, "config")

	// Copy manifests
	if err := copyDir(filepath.Join(configDir, "manifests"), filepath.Join(e.testHome, "manifests")); err != nil {
		return fmt.Errorf("failed to copy manifests: %w", err)
	}

	// Copy registry configs to manifests/registry
	if err := copyDir(filepath.Join(configDir, "registry"), filepath.Join(e.testHome, "manifests", "registry")); err != nil {
		return fmt.Errorf("failed to copy registry: %w", err)
	}

	// Copy delegation-test configs
	if err := copyDir(filepath.Join(configDir, "delegation-test"), filepath.Join(e.testHome, "delegation-test")); err != nil {
		return fmt.Errorf("failed to copy delegation-test: %w", err)
	}

	// Copy dependency-test configs
	if err := copyDir(filepath.Join(configDir, "dependency-test"), filepath.Join(e.testHome, "dependency-test")); err != nil {
		return fmt.Errorf("failed to copy dependency-test: %w", err)
	}

	// Copy installer-repo-test configs
	if err := copyDir(filepath.Join(configDir, "installer-repo-test"), filepath.Join(e.testHome, "installer-repo-test")); err != nil {
		return fmt.Errorf("failed to copy installer-repo-test: %w", err)
	}

	// Copy logs-test configs
	if err := copyDir(filepath.Join(configDir, "logs-test"), filepath.Join(e.testHome, "logs-test")); err != nil {
		return fmt.Errorf("failed to copy logs-test: %w", err)
	}

	// Copy three-segment-test configs
	if err := copyDir(filepath.Join(configDir, "three-segment-test"), filepath.Join(e.testHome, "three-segment-test")); err != nil {
		return fmt.Errorf("failed to copy three-segment-test: %w", err)
	}

	// Copy taint-on-upgrade-test configs
	if err := copyDir(filepath.Join(configDir, "taint-on-upgrade-test"), filepath.Join(e.testHome, "taint-on-upgrade-test")); err != nil {
		return fmt.Errorf("failed to copy taint-on-upgrade-test: %w", err)
	}

	// Copy tar-xz-test configs
	if err := copyDir(filepath.Join(configDir, "tar-xz-test"), filepath.Join(e.testHome, "tar-xz-test")); err != nil {
		return fmt.Errorf("failed to copy tar-xz-test: %w", err)
	}

	// Copy update-flags-test configs
	if err := copyDir(filepath.Join(configDir, "update-flags-test"), filepath.Join(e.testHome, "update-flags-test")); err != nil {
		return fmt.Errorf("failed to copy update-flags-test: %w", err)
	}

	// Copy commands-test configs
	if err := copyDir(filepath.Join(configDir, "commands-test"), filepath.Join(e.testHome, "commands-test")); err != nil {
		return fmt.Errorf("failed to copy commands-test: %w", err)
	}

	// Copy binary-name-test configs
	if err := copyDir(filepath.Join(configDir, "binary-name-test"), filepath.Join(e.testHome, "binary-name-test")); err != nil {
		return fmt.Errorf("failed to copy binary-name-test: %w", err)
	}

	// Copy privileged-test configs
	if err := copyDir(filepath.Join(configDir, "privileged-test"), filepath.Join(e.testHome, "privileged-test")); err != nil {
		return fmt.Errorf("failed to copy privileged-test: %w", err)
	}

	// Copy system-package-test configs
	if err := copyDir(filepath.Join(configDir, "system-package-test"), filepath.Join(e.testHome, "system-package-test")); err != nil {
		return fmt.Errorf("failed to copy system-package-test: %w", err)
	}

	// Copy floating-refresh-test configs
	if err := copyDir(filepath.Join(configDir, "floating-refresh-test"), filepath.Join(e.testHome, "floating-refresh-test")); err != nil {
		return fmt.Errorf("failed to copy floating-refresh-test: %w", err)
	}

	// Copy delegation-layout-test configs
	if err := copyDir(filepath.Join(configDir, "delegation-layout-test"), filepath.Join(e.testHome, "delegation-layout-test")); err != nil {
		return fmt.Errorf("failed to copy delegation-layout-test: %w", err)
	}

	// Copy refresh-failure-test configs
	if err := copyDir(filepath.Join(configDir, "refresh-failure-test"), filepath.Join(e.testHome, "refresh-failure-test")); err != nil {
		return fmt.Errorf("failed to copy refresh-failure-test: %w", err)
	}

	// Copy pnpm-layout-test configs and vendor the node preset of this
	// checkout into its cue.mod/pkg/ (#304; the Dockerfile does the same with
	// COPY --from=cuemodule in container mode).
	pnpmDir := filepath.Join(e.testHome, "pnpm-layout-test")
	if err := copyDir(filepath.Join(configDir, "pnpm-layout-test"), pnpmDir); err != nil {
		return fmt.Errorf("failed to copy pnpm-layout-test: %w", err)
	}
	moduleDir := filepath.Join(e2eDir, "..", "cuemodule")
	pkgDir := filepath.Join(pnpmDir, "cue.mod", "pkg", "tomei.terassyi.net")
	for _, rel := range []string{filepath.Join("schema", "schema.cue"), filepath.Join("presets", "node", "node.cue")} {
		if err := copyFile(filepath.Join(moduleDir, rel), filepath.Join(pkgDir, rel)); err != nil {
			return fmt.Errorf("failed to vendor %s into pnpm-layout-test: %w", rel, err)
		}
	}

	return nil
}

// copyFile copies the regular file src to dst, creating dst's parent.
func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0644)
}

func copyDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}

	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		if entry.IsDir() {
			if err := copyDir(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			data, err := os.ReadFile(srcPath)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dstPath, data, 0644); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *nativeExecutor) Cleanup() error {
	if e.testHome != "" {
		return os.RemoveAll(e.testHome)
	}
	return nil
}

func (e *nativeExecutor) Setenv(key, value string) {
	if e.envVars == nil {
		e.envVars = make(map[string]string)
	}
	e.envVars[key] = value
}

func (e *nativeExecutor) Getenv(key string) string {
	if e.envVars == nil {
		return ""
	}
	return e.envVars[key]
}

// newExecutor creates an executor based on environment variables.
//
// Environment variables:
//   - TOMEI_E2E_CONTAINER: Container name for container mode
//   - TOMEI_E2E_NATIVE: Set to "true" for native mode
//   - TOMEI_E2E_BINARY: Path to tomei binary (native mode, optional)
func newExecutor() (executor, error) {
	// 1. Container mode (TOMEI_E2E_CONTAINER is set)
	if container := os.Getenv("TOMEI_E2E_CONTAINER"); container != "" {
		return &containerExecutor{containerName: container}, nil
	}

	// 2. Native mode (TOMEI_E2E_NATIVE is set)
	if os.Getenv("TOMEI_E2E_NATIVE") == "true" {
		binary := os.Getenv("TOMEI_E2E_BINARY")
		if binary == "" {
			// Look for tomei in PATH
			var err error
			binary, err = exec.LookPath("tomei")
			if err != nil {
				return nil, fmt.Errorf("tomei binary not found in PATH, set TOMEI_E2E_BINARY")
			}
		}
		// Resolve to absolute path so that buildEnv can reliably prepend
		// the binary's directory to PATH for ExecBash.
		if !filepath.IsAbs(binary) {
			abs, err := filepath.Abs(binary)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve absolute path for %s: %w", binary, err)
			}
			binary = abs
		}
		return &nativeExecutor{tomeiBinary: binary}, nil
	}

	// 3. Neither mode is set
	return nil, fmt.Errorf("set TOMEI_E2E_CONTAINER for container mode, or TOMEI_E2E_NATIVE=true for native mode")
}

// testExec is the global executor instance used by all tests
var testExec executor

// targetArch is the target architecture for tests
var targetArch string

func init() {
	// Get target architecture from GOARCH env var, default to host architecture
	targetArch = os.Getenv("GOARCH")
	if targetArch == "" {
		targetArch = runtime.GOARCH
	}
}
