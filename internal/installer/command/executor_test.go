package command

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewExecutor(t *testing.T) {
	t.Parallel()
	e := NewExecutor("/tmp")
	assert.NotNil(t, e)
	assert.Equal(t, "/tmp", e.workDir)
}

func TestExecutor_expand(t *testing.T) {
	t.Parallel()
	e := NewExecutor("")

	tests := []struct {
		name     string
		cmdStr   string
		vars     Vars
		expected string
	}{
		{
			name:   "expand all variables",
			cmdStr: "go install {{.Package}}@{{.Version}}",
			vars: Vars{
				Package: "golang.org/x/tools/gopls",
				Version: "v0.16.0",
			},
			expected: "go install golang.org/x/tools/gopls@v0.16.0",
		},
		{
			name:   "expand name and binpath",
			cmdStr: "rm -f {{.BinPath}}/{{.Name}}",
			vars: Vars{
				Name:    "gopls",
				BinPath: "/home/user/go/bin",
			},
			expected: "rm -f /home/user/go/bin/gopls",
		},
		{
			name:     "no variables",
			cmdStr:   "echo hello",
			vars:     Vars{},
			expected: "echo hello",
		},
		{
			name:   "expand args",
			cmdStr: "uv tool install {{.Package}}=={{.Version}} {{.Args}}",
			vars: Vars{
				Package: "ansible",
				Version: "13.3.0",
				Args:    "--with-executables-from ansible-core",
			},
			expected: "uv tool install ansible==13.3.0 --with-executables-from ansible-core",
		},
		{
			name:   "args with conditional template",
			cmdStr: "go install {{.Package}}@{{.Version}}{{if .Args}} {{.Args}}{{end}}",
			vars: Vars{
				Package: "golang.org/x/tools/gopls",
				Version: "v0.16.0",
				Args:    "",
			},
			expected: "go install golang.org/x/tools/gopls@v0.16.0",
		},
		{
			name:   "empty variable values",
			cmdStr: "cmd {{.Package}} {{.Version}}",
			vars: Vars{
				Package: "",
				Version: "",
			},
			expected: "cmd  ",
		},
		{
			name:   "expand minimumReleaseAge",
			cmdStr: "install --min-age={{.MinimumReleaseAge}} {{.Package}}",
			vars: Vars{
				Package:           "gopls",
				MinimumReleaseAge: "168h",
			},
			expected: "install --min-age=168h gopls",
		},
		{
			name:   "empty minimumReleaseAge expands to empty string",
			cmdStr: "install --min-age={{.MinimumReleaseAge}} {{.Package}}",
			vars: Vars{
				Package: "gopls",
			},
			expected: "install --min-age= gopls",
		},
		{
			name:     "expand installDir",
			cmdStr:   "lay install {{.InstallDir}} {{.Version}}",
			vars:     WithInstallDir(Vars{Version: "stable"}, "/rt/mock/stable"),
			expected: "lay install /rt/mock/stable stable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result, err := e.expand(tt.cmdStr, tt.vars)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestExecutor_BuildCommand_AlwaysUsesSh guards against regressions that
// would re-introduce implicit sudo wrapping. Tomei runs every user-authored
// command as the invoking user via "sh -c". Tools that need a step to run
// as root should write "sudo <cmd>" explicitly; the apply flow caches a sudo
// timestamp in --system mode so such "sudo" calls succeed without prompting.
func TestExecutor_BuildCommand_AlwaysUsesSh(t *testing.T) {
	t.Parallel()
	e := NewExecutor("")

	ctx := context.Background()
	cmd := e.buildCommand(ctx, "echo hello", nil)
	assert.Equal(t, "sh", filepath.Base(cmd.Path))
	assert.Equal(t, []string{"sh", "-c", "echo hello"}, cmd.Args)
}

func TestExecutor_Execute(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("successful command", func(t *testing.T) {
		t.Parallel()
		e := NewExecutor("")
		err := e.Execute(ctx, []string{"echo hello"}, Vars{})
		require.NoError(t, err)
	})

	t.Run("command with variables", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		testFile := filepath.Join(tmpDir, "test.txt")

		e := NewExecutor("")
		err := e.Execute(ctx, []string{"echo {{.Name}} > " + testFile}, Vars{Name: "gopls"})
		require.NoError(t, err)

		content, err := os.ReadFile(testFile)
		require.NoError(t, err)
		assert.Contains(t, string(content), "gopls")
	})

	t.Run("failing command", func(t *testing.T) {
		t.Parallel()
		e := NewExecutor("")
		err := e.Execute(ctx, []string{"exit 1"}, Vars{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "command failed")
	})

	t.Run("with working directory", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		e := NewExecutor(tmpDir)
		err := e.Execute(ctx, []string{"pwd > output.txt"}, Vars{})
		require.NoError(t, err)

		content, err := os.ReadFile(filepath.Join(tmpDir, "output.txt"))
		require.NoError(t, err)
		assert.Contains(t, string(content), tmpDir)
	})
}

func TestExecutor_ExecuteWithEnv(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmpDir := t.TempDir()

	t.Run("with environment variables", func(t *testing.T) {
		t.Parallel()
		e := NewExecutor("")
		testFile := filepath.Join(tmpDir, "env_test.txt")

		env := map[string]string{
			"MY_VAR": "test_value",
		}

		err := e.ExecuteWithEnv(ctx, []string{"echo $MY_VAR > " + testFile}, Vars{}, env)
		require.NoError(t, err)

		content, err := os.ReadFile(testFile)
		require.NoError(t, err)
		assert.Contains(t, string(content), "test_value")
	})
}

func TestExecutor_Check(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := NewExecutor("")

	t.Run("successful check", func(t *testing.T) {
		t.Parallel()
		result := e.Check(ctx, []string{"true"}, Vars{}, nil)
		assert.True(t, result)
	})

	t.Run("failing check", func(t *testing.T) {
		t.Parallel()
		result := e.Check(ctx, []string{"false"}, Vars{}, nil)
		assert.False(t, result)
	})

	t.Run("check with command -v", func(t *testing.T) {
		t.Parallel()
		// sh should exist on all systems
		result := e.Check(ctx, []string{"command -v sh"}, Vars{}, nil)
		assert.True(t, result)

		// nonexistent command
		result = e.Check(ctx, []string{"command -v nonexistent_command_12345"}, Vars{}, nil)
		assert.False(t, result)
	})

	t.Run("check with variables", func(t *testing.T) {
		t.Parallel()
		result := e.Check(ctx, []string{"test {{.Name}} = gopls"}, Vars{Name: "gopls"}, nil)
		assert.True(t, result)

		result = e.Check(ctx, []string{"test {{.Name}} = other"}, Vars{Name: "gopls"}, nil)
		assert.False(t, result)
	})
}

func TestExecutor_ContextCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	e := NewExecutor("")
	err := e.Execute(ctx, []string{"sleep 10"}, Vars{})
	require.Error(t, err)
}

func TestExecutor_ExecuteWithOutput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := NewExecutor("")

	t.Run("streams output lines", func(t *testing.T) {
		t.Parallel()
		var lines []string
		callback := func(line string) {
			lines = append(lines, line)
		}

		err := e.ExecuteWithOutput(ctx, []string{"echo line1; echo line2; echo line3"}, Vars{}, nil, callback)
		require.NoError(t, err)
		assert.Equal(t, []string{"line1", "line2", "line3"}, lines)
	})

	t.Run("captures stderr", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var lines []string
		callback := func(line string) {
			mu.Lock()
			lines = append(lines, line)
			mu.Unlock()
		}

		err := e.ExecuteWithOutput(ctx, []string{"echo stdout; echo stderr >&2"}, Vars{}, nil, callback)
		require.NoError(t, err)
		assert.Contains(t, lines, "stdout")
		assert.Contains(t, lines, "stderr")
	})

	t.Run("with variables", func(t *testing.T) {
		t.Parallel()
		var lines []string
		callback := func(line string) {
			lines = append(lines, line)
		}

		err := e.ExecuteWithOutput(ctx, []string{"echo {{.Name}} {{.Version}}"}, Vars{Name: "gopls", Version: "v0.16.0"}, nil, callback)
		require.NoError(t, err)
		assert.Equal(t, []string{"gopls v0.16.0"}, lines)
	})

	t.Run("with environment variables", func(t *testing.T) {
		t.Parallel()
		var lines []string
		callback := func(line string) {
			lines = append(lines, line)
		}

		env := map[string]string{"MY_VAR": "test_value"}
		err := e.ExecuteWithOutput(ctx, []string{"echo $MY_VAR"}, Vars{}, env, callback)
		require.NoError(t, err)
		assert.Equal(t, []string{"test_value"}, lines)
	})

	t.Run("nil callback drains output", func(t *testing.T) {
		t.Parallel()
		err := e.ExecuteWithOutput(ctx, []string{"echo hello"}, Vars{}, nil, nil)
		require.NoError(t, err)
	})

	t.Run("failing command", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var lines []string
		callback := func(line string) {
			mu.Lock()
			lines = append(lines, line)
			mu.Unlock()
		}

		err := e.ExecuteWithOutput(ctx, []string{"echo before_fail; exit 1"}, Vars{}, nil, callback)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "command failed")
		assert.Contains(t, lines, "before_fail")
	})
}

func TestExecutor_ExecuteCapture(t *testing.T) {
	t.Parallel()
	e := NewExecutor("")
	ctx := context.Background()

	t.Run("captures stdout", func(t *testing.T) {
		t.Parallel()
		result, err := e.ExecuteCapture(ctx, []string{"echo hello"}, Vars{}, nil)
		require.NoError(t, err)
		assert.Equal(t, "hello", result)
	})

	t.Run("trims whitespace", func(t *testing.T) {
		t.Parallel()
		result, err := e.ExecuteCapture(ctx, []string{"echo '  1.83.0  '"}, Vars{}, nil)
		require.NoError(t, err)
		assert.Equal(t, "1.83.0", result)
	})

	t.Run("with variables", func(t *testing.T) {
		t.Parallel()
		result, err := e.ExecuteCapture(ctx, []string{"echo {{.Version}}"}, Vars{Version: "stable"}, nil)
		require.NoError(t, err)
		assert.Equal(t, "stable", result)
	})

	t.Run("with environment", func(t *testing.T) {
		t.Parallel()
		env := map[string]string{"MY_VER": "2.0.0"}
		result, err := e.ExecuteCapture(ctx, []string{"echo $MY_VER"}, Vars{}, env)
		require.NoError(t, err)
		assert.Equal(t, "2.0.0", result)
	})

	t.Run("failing command", func(t *testing.T) {
		t.Parallel()
		_, err := e.ExecuteCapture(ctx, []string{"exit 1"}, Vars{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "command failed")
	})

	t.Run("stderr not captured in result", func(t *testing.T) {
		t.Parallel()
		result, err := e.ExecuteCapture(ctx, []string{"echo stdout; echo stderr >&2"}, Vars{}, nil)
		require.NoError(t, err)
		assert.Equal(t, "stdout", result)
	})
}

// TestExpand_InstallDirOnlyForRuntimeCommands pins #319: {{.InstallDir}} is
// part of the template data only for a Runtime's bootstrap, resolveVersion and
// remove commands (WithInstallDir). Any lookup of it in other commands fails
// at expansion, before a shell is started, however it is spelled.
func TestExpand_InstallDirOnlyForRuntimeCommands(t *testing.T) {
	t.Parallel()
	e := NewExecutor("")
	tool := Vars{Package: "pkg", Version: "1.0.0"}

	for name, cmd := range map[string]string{
		"field":          "install {{.InstallDir}}",
		"local variable": "{{$v := .}}install {{$v.InstallDir}}",
		"root variable":  "install {{$.InstallDir}}",
		"named template": `{{define "dir"}}{{.InstallDir}}{{end}}install {{template "dir" .}}`,
		"condition":      "install {{if .InstallDir}}x{{end}}",
	} {
		t.Run("tool command: "+name, func(t *testing.T) {
			t.Parallel()
			_, err := e.expand(cmd, tool)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "{{.InstallDir}} is only available in a Runtime's bootstrap, env, resolveVersion and remove")
		})
	}

	t.Run("tool command never reaches the shell", func(t *testing.T) {
		t.Parallel()
		marker := filepath.Join(t.TempDir(), "ran")
		err := e.ExecuteWithEnv(context.Background(), []string{"touch " + marker + " {{.InstallDir}}"}, tool, nil)
		require.Error(t, err)
		assert.NoFileExists(t, marker)
	})

	t.Run("a literal spelling is not a lookup", func(t *testing.T) {
		t.Parallel()
		got, err := e.expand(`echo {{printf ".InstallDir"}}`, tool)
		require.NoError(t, err)
		assert.Equal(t, "echo .InstallDir", got)
	})

	t.Run("runtime command", func(t *testing.T) {
		t.Parallel()
		vars := WithInstallDir(Vars{Version: "stable"}, "/rt/mock/stable")
		got, err := e.expand(`{{$v := .}}lay {{$v.InstallDir}} {{.Version}} {{.InstallDir}}`, vars)
		require.NoError(t, err)
		assert.Equal(t, "lay /rt/mock/stable stable /rt/mock/stable", got)
		assert.Equal(t, "/rt/mock/stable", InstallDirOf(vars))
	})
}
