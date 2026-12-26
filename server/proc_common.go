package main

import "strings"

type procEntry struct {
	PID  uint32
	PPID uint32
	Name string // lowercase executable basename (e.g. "agy.exe" or "agy")
}

func stripExeSuffix(name string) string {
	s := strings.ToLower(strings.TrimSpace(baseNameAnyOS(name)))
	return strings.TrimSuffix(s, ".exe")
}

// findForegroundProcess walks the descendant tree of rootPID and returns the
// deepest active non-infrastructure executable name (e.g. "claude", "agy.exe", "zsh").
func findForegroundProcess(rootPID uint32, fallback string) string {
	if rootPID == 0 {
		return fallback
	}
	procs := snapshotProcesses()
	if len(procs) == 0 {
		return fallback
	}

	children := make(map[uint32][]procEntry, len(procs))
	for _, p := range procs {
		children[p.PPID] = append(children[p.PPID], p)
	}

	ignored := map[string]bool{
		"conhost":     true,
		"openconsole": true,
		"git":         true,
		"esbuild":     true,
		"rg":          true,
		"ps":          true,
		"lsof":        true,
	}
	isHelperProc := func(name string) bool {
		base := stripExeSuffix(name)
		if ignored[base] {
			return true
		}
		return strings.HasPrefix(base, "wt-mirror") ||
			strings.HasPrefix(base, "iflyterm") ||
			strings.HasPrefix(base, "tailterm") ||
			strings.Contains(base, "mcp")
	}

	bestName := fallback
	if root, ok := procs[rootPID]; ok && root.Name != "" {
		bestName = root.Name
	}
	bestDepth := 0

	type qItem struct {
		pid   uint32
		depth int
	}
	queue := []qItem{{pid: rootPID, depth: 0}}
	visited := map[uint32]bool{rootPID: true}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ch := range children[cur.pid] {
			if visited[ch.PID] {
				continue
			}
			visited[ch.PID] = true
			if isHelperProc(ch.Name) {
				continue
			}
			d := cur.depth + 1
			if d >= bestDepth {
				bestDepth = d
				bestName = ch.Name
			}
			queue = append(queue, qItem{pid: ch.PID, depth: d})
		}
	}
	return baseNameAnyOS(bestName)
}

// hasProcessInTree reports whether rootPID or any live descendant matches one of targetNames
// (case-insensitive, .exe suffix stripped on both sides).
func hasProcessInTree(rootPID uint32, targetNames ...string) bool {
	if rootPID == 0 || len(targetNames) == 0 {
		return false
	}
	want := make(map[string]bool, len(targetNames))
	for _, n := range targetNames {
		if norm := stripExeSuffix(n); norm != "" {
			want[norm] = true
		}
	}
	if len(want) == 0 {
		return false
	}

	procs := snapshotProcesses()
	children := make(map[uint32][]procEntry, len(procs))
	for _, p := range procs {
		children[p.PPID] = append(children[p.PPID], p)
	}

	queue := []uint32{rootPID}
	visited := map[uint32]bool{rootPID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if p, ok := procs[cur]; ok && want[stripExeSuffix(p.Name)] {
			return true
		}
		for _, ch := range children[cur] {
			if visited[ch.PID] {
				continue
			}
			visited[ch.PID] = true
			if want[stripExeSuffix(ch.Name)] {
				return true
			}
			queue = append(queue, ch.PID)
		}
	}
	return false
}
