package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// AgyContextStats summarizes the latest model & token context usage of an agy conversation.
type AgyContextStats struct {
	Model           string  `json:"model"`
	InputTokens     int     `json:"input_tokens"`
	CacheReadTokens int     `json:"cache_read_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	ContextUsed     int     `json:"context_used"`
	ContextLimit    int     `json:"context_limit"`
	ContextPercent  float64 `json:"context_percent"`
	CacheHitPercent float64 `json:"cache_hit_percent"`
	UserTurns       int     `json:"user_turns"`
	CompactCount    int     `json:"compact_count"`
	TotalSteps      int     `json:"total_steps"`
}

// AgyBgTask describes a background shell/workflow task launched inside an agy conversation.
type AgyBgTask struct {
	TaskID      string `json:"task_id"`
	Description string `json:"description"`
	Status      string `json:"status"` // "running" | "done" | "failed"
	ExitCode    *int   `json:"exit_code,omitempty"`
	Duration    string `json:"duration,omitempty"`
	LogPath     string `json:"log_path,omitempty"`
	LogBytes    int64  `json:"log_bytes,omitempty"`
	StartedAt   string `json:"started_at,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// LocalBuildProc represents an active local build tool process on the workstation.
type LocalBuildProc struct {
	PID  uint32 `json:"pid"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type cachedTelemetry struct {
	size    int64
	modNano int64
	ctx     AgyContextStats
	tasks   []AgyBgTask
}

type telemetryStore struct {
	mu          sync.RWMutex
	byConv      map[string]cachedTelemetry
	rbuildCache string
	rbuildAt    time.Time
}

func newTelemetryStore() *telemetryStore {
	return &telemetryStore{
		byConv: make(map[string]cachedTelemetry),
	}
}

func estimateModelContextLimit(model string) int {
	lower := strings.ToLower(model)
	switch {
	case strings.Contains(lower, "gemini"), strings.Contains(lower, "1m"):
		return 1_000_000
	case strings.Contains(lower, "claude"):
		return 200_000
	case strings.Contains(lower, "gpt"):
		return 200_000
	default:
		return 1_000_000
	}
}

var (
	bgTaskStartRe  = regexp.MustCompile(`(?m)^Tool is running as a background task with task id:\s*[^\s/]+/(task-\d+)`)
	bgTaskDescRe   = regexp.MustCompile(`(?m)^Task Description:\s*(.+)$`)
	bgTaskLogRe    = regexp.MustCompile(`file:///([^\s\r\n]+?\.log)`)
	bgTaskDoneRe   = regexp.MustCompile(`Task id "[^"]*/(task-\d+)" finished with result:`)
	bgTaskSenderRe = regexp.MustCompile(`sender=[^\s/]+/(task-\d+)`)
	bgTaskDurRe    = regexp.MustCompile(`(?m)^Duration:\s*([^\r\n]+)`)
	bgTaskExitRe   = regexp.MustCompile(`Command exited with code\s+(-?\d+)`)
)

type rawTelemetryStep struct {
	StepIndex       int             `json:"step_index"`
	Source          string          `json:"source"`
	Type            string          `json:"type"`
	Status          string          `json:"status"`
	CreatedAt       string          `json:"created_at"`
	Model           string          `json:"model"`
	InputTokens     int             `json:"input_tokens"`
	CacheReadTokens int             `json:"cache_read_tokens"`
	OutputTokens    int             `json:"output_tokens"`
	Content         string          `json:"content"`
	ToolCalls       []rawAgyToolReq `json:"tool_calls"`
}

func extractTaskDescription(content, fallbackSummary, tid string) string {
	if fallbackSummary != "" {
		return truncateRunes(fallbackSummary, 90)
	}
	idx := strings.Index(content, "Task Description:")
	if idx >= 0 {
		rest := strings.ReplaceAll(content[idx+len("Task Description:"):], "\r\n", "\n")
		for _, rawLine := range strings.Split(rest, "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" ||
				strings.HasPrefix(line, "$ErrorActionPreference") ||
				strings.HasPrefix(line, "$env:") ||
				strings.HasPrefix(line, "#") ||
				strings.HasPrefix(line, "Log:") ||
				strings.HasPrefix(line, "Created At:") {
				continue
			}
			return truncateRunes(line, 110)
		}
	}
	if dm := bgTaskDescRe.FindStringSubmatch(content); len(dm) >= 2 {
		return truncateRunes(strings.TrimSpace(dm[1]), 110)
	}
	return tid
}

func (ts *telemetryStore) getForConversation(convID string) (AgyContextStats, []AgyBgTask) {
	if !isValidConvID(convID) {
		return AgyContextStats{}, nil
	}
	_, tp := resolveSessionPath(convID)
	if tp == "" {
		return AgyContextStats{}, nil
	}
	fi, err := os.Stat(tp)
	if err != nil {
		return AgyContextStats{}, nil
	}
	size := fi.Size()
	modNano := fi.ModTime().UnixNano()

	ts.mu.RLock()
	if c, ok := ts.byConv[convID]; ok && c.size == size && c.modNano == modNano {
		tasksCopy := make([]AgyBgTask, len(c.tasks))
		copy(tasksCopy, c.tasks)
		ctxCopy := c.ctx
		ts.mu.RUnlock()
		refreshTaskLogStats(tasksCopy)
		return ctxCopy, tasksCopy
	}
	ts.mu.RUnlock()

	ctxStats, tasks := parseTelemetryByConvID(convID)
	refreshTaskLogStats(tasks)

	ts.mu.Lock()
	if len(ts.byConv) > 128 {
		ts.byConv = make(map[string]cachedTelemetry)
	}
	ts.byConv[convID] = cachedTelemetry{
		size:    size,
		modNano: modNano,
		ctx:     ctxStats,
		tasks:   tasks,
	}
	ts.mu.Unlock()

	tasksCopy := make([]AgyBgTask, len(tasks))
	copy(tasksCopy, tasks)
	return ctxStats, tasksCopy
}

func parseTelemetryFromTranscript(convID, path string) (AgyContextStats, []AgyBgTask) {
	var stats AgyContextStats
	stats.ContextLimit = 1_000_000

	f, err := os.Open(path)
	if err != nil {
		return stats, nil
	}
	defer f.Close()

	tasksByID := make(map[string]*AgyBgTask)
	var taskOrder []string
	var pendingRunSummaries []string

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var st rawTelemetryStep
		if err := json.Unmarshal(line, &st); err != nil {
			continue
		}
		stats.TotalSteps++

		switch {
		case st.Type == "USER_INPUT" && st.Source == "USER_EXPLICIT":
			pendingRunSummaries = nil
			if strings.Contains(st.Content, "<CONTEXT_SUMMARY>") {
				stats.CompactCount++
			} else {
				stats.UserTurns++
			}
		case st.Type == "CHECKPOINT":
			stats.CompactCount++
		case st.Type == "PLANNER_RESPONSE":
			pendingRunSummaries = nil
			if st.Model != "" {
				stats.Model = st.Model
			}
			if st.InputTokens > 0 || st.CacheReadTokens > 0 {
				stats.InputTokens = st.InputTokens
				stats.CacheReadTokens = st.CacheReadTokens
				stats.OutputTokens = st.OutputTokens
				stats.ContextUsed = st.InputTokens + st.CacheReadTokens
			}
			for _, tc := range st.ToolCalls {
				if tc.Name == "run_command" {
					if v, ok := tc.Args["toolSummary"]; ok {
						if s := cleanArgString(v); s != "" {
							pendingRunSummaries = append(pendingRunSummaries, s)
						}
					}
				}
			}
		case st.Type == "GENERIC" && st.Source == "MODEL":
			if m := bgTaskStartRe.FindStringSubmatch(st.Content); len(m) >= 2 {
				tid := m[1]
				if existing, exists := tasksByID[tid]; exists && existing.Status != "running" {
					continue
				}
				fallbackSum := ""
				if len(pendingRunSummaries) > 0 {
					fallbackSum = pendingRunSummaries[0]
					pendingRunSummaries = pendingRunSummaries[1:]
				}
				desc := extractTaskDescription(st.Content, fallbackSum, tid)
				logPath := filepath.Join(agyBrainDir(), convID, ".system_generated", "tasks", tid+".log")
				if lm := bgTaskLogRe.FindStringSubmatch(st.Content); len(lm) >= 2 {
					logPath = filepath.FromSlash(lm[1])
				}
				if _, exists := tasksByID[tid]; !exists {
					taskOrder = append(taskOrder, tid)
				}
				tasksByID[tid] = &AgyBgTask{
					TaskID:      tid,
					Description: desc,
					Status:      "running",
					LogPath:     logPath,
					StartedAt:   st.CreatedAt,
					UpdatedAt:   st.CreatedAt,
				}
			}
		case st.Type == "SYSTEM_MESSAGE":
			if m := bgTaskDoneRe.FindStringSubmatch(st.Content); len(m) >= 2 {
				tid := m[1]
				t, ok := tasksByID[tid]
				if !ok {
					t = &AgyBgTask{
						TaskID:  tid,
						LogPath: filepath.Join(agyBrainDir(), convID, ".system_generated", "tasks", tid+".log"),
					}
					tasksByID[tid] = t
					taskOrder = append(taskOrder, tid)
				}
				if dm := bgTaskDurRe.FindStringSubmatch(st.Content); len(dm) >= 2 {
					t.Duration = strings.TrimSpace(dm[1])
				}
				status := "done"
				if em := bgTaskExitRe.FindStringSubmatch(st.Content); len(em) >= 2 {
					if code, err := strconv.Atoi(em[1]); err == nil {
						t.ExitCode = &code
						if code != 0 {
							status = "failed"
						}
					}
				}
				t.Status = status
				t.UpdatedAt = st.CreatedAt
			} else if sm := bgTaskSenderRe.FindStringSubmatch(st.Content); len(sm) >= 2 {
				if t, ok := tasksByID[sm[1]]; ok && t.Status == "running" {
					t.Status = "done"
					t.UpdatedAt = st.CreatedAt
				}
			}
		}
	}

	stats.ContextLimit = estimateModelContextLimit(stats.Model)
	if stats.ContextLimit > 0 && stats.ContextUsed > 0 {
		stats.ContextPercent = float64(stats.ContextUsed) * 100.0 / float64(stats.ContextLimit)
		stats.CacheHitPercent = float64(stats.CacheReadTokens) * 100.0 / float64(stats.ContextUsed)
	}

	// Build task list: running first, then newest finished (up to 15).
	var running, finished []AgyBgTask
	for i := len(taskOrder) - 1; i >= 0; i-- {
		t := tasksByID[taskOrder[i]]
		if t == nil {
			continue
		}
		if t.Status == "running" {
			running = append(running, *t)
		} else {
			finished = append(finished, *t)
		}
	}
	out := append(running, finished...)
	if out == nil {
		out = []AgyBgTask{}
	}
	if len(out) > 15 {
		out = out[:15]
	}
	return stats, out
}

func refreshTaskLogStats(tasks []AgyBgTask) {
	now := time.Now()
	for i := range tasks {
		var lastTouch time.Time
		if tasks[i].StartedAt != "" {
			if ts, err := time.Parse(time.RFC3339, tasks[i].StartedAt); err == nil {
				lastTouch = ts
			}
		}
		if tasks[i].LogPath != "" {
			if fi, err := os.Stat(tasks[i].LogPath); err == nil {
				tasks[i].LogBytes = fi.Size()
				tasks[i].UpdatedAt = fi.ModTime().UTC().Format(time.RFC3339)
				if fi.ModTime().After(lastTouch) {
					lastTouch = fi.ModTime()
				}
			}
		}
		// Prevent historical stale/killed tasks (e.g. from previous days/sessions) from staying marked "running".
		if tasks[i].Status == "running" && !lastTouch.IsZero() && now.Sub(lastTouch) > 20*time.Minute {
			tasks[i].Status = "done"
		}
	}
	// Keep genuinely running tasks at top after stale-status cleanup.
	sort.SliceStable(tasks, func(i, j int) bool {
		ri := tasks[i].Status == "running"
		rj := tasks[j].Status == "running"
		return ri && !rj
	})
}

func countRunningTasks(tasks []AgyBgTask) int {
	n := 0
	for _, t := range tasks {
		if t.Status == "running" {
			n++
		}
	}
	return n
}

func detectLocalBuildProcs() []LocalBuildProc {
	procs := snapshotProcesses()
	out := make([]LocalBuildProc, 0)
	for _, p := range procs {
		kind := ""
		switch p.Name {
		case "msbuild.exe", "cl.exe", "link.exe", "cmake.exe", "ninja.exe":
			kind = "MSBuild / C++"
		case "go.exe":
			kind = "Go 编译"
		case "cargo.exe", "rustc.exe":
			kind = "Rust / Cargo"
		case "dart.exe", "flutter.exe":
			kind = "Flutter / Dart"
		case "gradle.exe":
			kind = "Gradle 构建"
		case "javac.exe", "aapt2.exe":
			kind = "Android / Java 编译"
		case "java.exe":
			kind = "JVM / Gradle"
		}
		if kind != "" {
			out = append(out, LocalBuildProc{
				PID:  p.PID,
				Name: p.Name,
				Kind: kind,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].PID < out[j].PID
	})
	if len(out) > 12 {
		out = out[:12]
	}
	return out
}

func (ts *telemetryStore) getRbuildStatus() string {
	// Optional user-configured external build status script (e.g., IFLYTERM_BUILD_STATUS_CMD).
	scriptPath := strings.TrimSpace(os.Getenv("IFLYTERM_BUILD_STATUS_SCRIPT"))
	if scriptPath == "" {
		return ""
	}
	if _, err := os.Stat(scriptPath); err != nil {
		return ""
	}
	ts.mu.RLock()
	if time.Since(ts.rbuildAt) < 15*time.Second && ts.rbuildCache != "" {
		res := ts.rbuildCache
		ts.mu.RUnlock()
		return res
	}
	ts.mu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	psExe := "pwsh.exe"
	if _, err := exec.LookPath(psExe); err != nil {
		psExe = "powershell.exe"
	}
	cmd := exec.CommandContext(ctx, psExe, "-NoProfile", "-NonInteractive", "-File", scriptPath, "status")
	cmd.SysProcAttr = &windows.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	raw, err := cmd.CombinedOutput()
	res := strings.TrimSpace(string(raw))
	if err != nil && res == "" {
		res = fmt.Sprintf("查询构建状态超时或不可达: %v", err)
	}
	res = truncateRunes(res, 1200)

	ts.mu.Lock()
	ts.rbuildCache = res
	ts.rbuildAt = time.Now()
	ts.mu.Unlock()
	return res
}
