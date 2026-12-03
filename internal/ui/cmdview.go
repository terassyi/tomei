package ui

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/terassyi/tomei/internal/resource"
)

// cmdTask represents a single command execution task.
type cmdTask struct {
	kind resource.Kind
	// displayKind is the surfaced kind for labels when it differs from the
	// dispatch kind (e.g. sugar SystemPackage). Empty means "use kind". (#285)
	displayKind resource.Kind
	name        string
	version     string
	method      string // installation method (e.g., "go install", "brew install")
	startTime   time.Time
	lastLog     string // most recent log line (for TTY spinner display)
	done        bool
	err         error
	// notRefreshed marks err as a refresh-only failure (#313): the previous
	// install was kept, so it is shown as "not refreshed", not "failed".
	notRefreshed bool
}

// labelKind returns the surfaced kind for display: displayKind when set, else
// the dispatch kind.
func (t *cmdTask) labelKind() resource.Kind {
	if t.displayKind != "" {
		return t.displayKind
	}
	return t.kind
}

// elapsed returns the duration since task start, rounded to 100ms.
func (t *cmdTask) elapsed() time.Duration {
	return time.Since(t.startTime).Round(100 * time.Millisecond)
}

// CommandView manages task state and non-TTY output for command execution tasks.
// All methods are safe for concurrent use. CommandView protects its own shared
// state (tasks map and io.Writer) via its internal mutex, so callers do not
// need to hold an external lock when calling CommandView methods.
type CommandView struct {
	mu            sync.RWMutex
	w             io.Writer
	tasks         map[string]*cmdTask
	headerPrinted bool
}

// NewCommandView creates a new CommandView.
func NewCommandView(w io.Writer) *CommandView {
	return &CommandView{
		w:     w,
		tasks: make(map[string]*cmdTask),
	}
}

// StartTask begins tracking a new command task. displayKind is the surfaced
// kind for labels (empty => use kind); the task key still uses the dispatch kind.
func (v *CommandView) StartTask(key string, kind, displayKind resource.Kind, name, version, method string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.tasks[key] = &cmdTask{
		kind:        kind,
		displayKind: displayKind,
		name:        name,
		version:     version,
		method:      method,
		startTime:   time.Now(),
	}
}

// AddOutput records the latest output line for a task.
func (v *CommandView) AddOutput(key, line string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	task, ok := v.tasks[key]
	if !ok || task.done {
		return
	}

	task.lastLog = line
}

// LastLog returns the most recent log line for a task.
func (v *CommandView) LastLog(key string) string {
	v.mu.RLock()
	defer v.mu.RUnlock()

	if task, ok := v.tasks[key]; ok {
		return task.lastLog
	}
	return ""
}

// CompleteTask marks a task as complete.
func (v *CommandView) CompleteTask(key string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if task, ok := v.tasks[key]; ok {
		task.done = true
		task.lastLog = ""
	}
}

// FailTask marks a task as failed.
func (v *CommandView) FailTask(key string, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if task, ok := v.tasks[key]; ok {
		task.done = true
		task.err = err
	}
}

// NotRefreshedTask marks a task as terminated by a refresh-only failure
// (#313): the refresh failed and the previous install was kept.
func (v *CommandView) NotRefreshedTask(key string, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if task, ok := v.tasks[key]; ok {
		task.done = true
		task.err = err
		task.notRefreshed = true
	}
}

// PrintTaskStart prints task start for non-TTY output.
func (v *CommandView) PrintTaskStart(key string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	task := v.tasks[key]
	if task == nil {
		return
	}

	if !v.headerPrinted {
		fmt.Fprintln(v.w)
		fmt.Fprintln(v.w, "Commands:")
		v.headerPrinted = true
	}

	style := NewStyle()
	fmt.Fprintf(v.w, " => %s/%s %s (%s)\n",
		task.labelKind(), style.Path.Sprint(task.name), task.version, task.method)
}

// PrintOutput prints a single output line for non-TTY output.
func (v *CommandView) PrintOutput(line string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	fmt.Fprintf(v.w, "    %s\n", line)
}

// PrintTaskComplete prints task completion for non-TTY output.
func (v *CommandView) PrintTaskComplete(key string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	task := v.tasks[key]
	if task == nil {
		return
	}

	style := NewStyle()
	elapsed := task.elapsed()

	switch {
	case task.notRefreshed:
		fmt.Fprintf(v.w, " => %s/%s not refreshed (%.1fs): %v (previous version kept)\n",
			task.labelKind(), task.name, elapsed.Seconds(), task.err)
	case task.err != nil:
		fmt.Fprintf(v.w, " => %s/%s failed (%.1fs): %v\n",
			task.labelKind(), task.name, elapsed.Seconds(), task.err)
	default:
		fmt.Fprintf(v.w, " => %s/%s %s done (%.1fs)\n",
			task.labelKind(), style.Path.Sprint(task.name), task.version, elapsed.Seconds())
	}
}

// truncateLine truncates a line to maxLen characters with ellipsis.
func truncateLine(line string, maxLen int) string {
	line = strings.TrimSpace(line)
	if len(line) <= maxLen {
		return line
	}
	return line[:maxLen-3] + "..."
}
