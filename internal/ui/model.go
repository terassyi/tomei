package ui

import (
	"log/slog"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/terassyi/tomei/internal/installer/engine"
	"github.com/terassyi/tomei/internal/resource"
)

const (
	tickInterval = 50 * time.Millisecond
	maxLogLines  = 5
	maxSlogLines = 5
)

// slogLine holds a single log line delivered from slog.
type slogLine struct {
	level   slog.Level
	message string
}

// taskStatus represents the current state of a task.
type taskStatus int

const (
	taskRunning taskStatus = iota
	taskDone
	taskFailed
	// taskNotRefreshed is a refresh-only failure (#313): the refresh failed
	// and the previous install was kept.
	taskNotRefreshed
)

// taskState holds the state for a single resource being installed.
type taskState struct {
	key  string
	kind resource.Kind
	// displayKind is the surfaced kind for the label when it differs from the
	// dispatch kind (e.g. sugar SystemPackage). Empty means "use kind". The
	// task key still uses kind. (#285)
	displayKind resource.Kind
	name        string
	version     string
	method      string
	action      resource.ActionType
	status      taskStatus
	startTime   time.Time
	downloaded  int64
	total       int64
	hasProgress bool // true after first EventProgress received
	installPath string
	logLines    []string
	elapsed     time.Duration // set on complete/error; for running tasks, computed from startTime
	err         error
}

// layerState holds the snapshot of a completed layer.
type layerState struct {
	phase          engine.Phase
	elapsed        time.Duration
	tasks          map[string]*taskState
	taskOrder      []string
	completedOrder []string // keys in completion order (done/failed)
}

// ApplyModel is the Bubble Tea model for the apply TUI.
type ApplyModel struct {
	// All layer information (set from first EventLayerStart.AllLayerNodes).
	// When --system runs, the system engine and user engine each emit their
	// own EventLayerStart streams; allLayerNodes / totalLayers are extended
	// when the second engine starts so the combined timeline indexes cleanly.
	allLayerNodes [][]string
	totalLayers   int

	// layerOffset is the index in allLayerNodes where the current engine's
	// layers start. Zero when only one engine has fired events; jumps to
	// len(allLayerNodes) at the moment a second engine begins emitting.
	// Used to translate engine-local event.Layer indices into our combined
	// timeline (currentLayer = layerOffset + event.Layer for DAG events).
	layerOffset int

	// Current layer index and phase
	currentLayer int
	currentPhase engine.Phase
	layerStart   time.Time
	layerElapsed time.Duration // cached for View()

	// Completed layer snapshots (indexed by layer number)
	completedLayers []*layerState

	// Timing
	applyStart   time.Time
	totalElapsed time.Duration // cached for View()

	// Current layer tasks (only tasks with EventStart are tracked)
	tasks          map[string]*taskState
	taskOrder      []string
	completedOrder []string // keys in completion order (done/failed)

	// Results
	results *ApplyResults

	// Slog panel (last N log lines from slog)
	slogLines []slogLine

	// State
	done        bool
	interrupted bool
	err         error
	width       int
}

// NewApplyModel creates a new ApplyModel.
func NewApplyModel(results *ApplyResults) *ApplyModel {
	return &ApplyModel{
		tasks:   make(map[string]*taskState),
		results: results,
		width:   80,
	}
}

// Init implements tea.Model.
func (m *ApplyModel) Init() tea.Cmd {
	return tick()
}

// Err returns the error from apply, if any.
func (m *ApplyModel) Err() error {
	return m.err
}

// Interrupted returns true if the user pressed Ctrl+C.
func (m *ApplyModel) Interrupted() bool {
	return m.interrupted
}

// FinalView returns the final rendered output for printing after AltScreen exits.
// This is the same as View() but intended for post-run output to scrollback.
func (m *ApplyModel) FinalView() string {
	return m.View()
}

// tick returns a command that sends a tickMsg after the tick interval.
func tick() tea.Cmd {
	return tea.Tick(tickInterval, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}
