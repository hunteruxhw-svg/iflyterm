package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type claudePIDSessionFile struct {
	PID       uint32 `json:"pid"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	StartedAt int64  `json:"startedAt"`
	Name      string `json:"name"`
	Status    string `json:"status"`
}

type cachedClaudePIDSession struct {
	path      string
	modTime   time.Time
	size      int64
	convID    string
	cwd       string
	startedAt int64
	parsedOK  bool
}

var (
	claudePIDSessMu    sync.Mutex
	claudePIDSessCache = make(map[uint32]cachedClaudePIDSession)

	claudeHookCheckMu      sync.Mutex
	claudeHookCheckPath    string
	claudeHookCheckModTime time.Time
	claudeHookCheckSize    int64
	claudeHookCheckVal     bool

	resumeScreenProbeMu   sync.Mutex
	resumeScreenProbeAt   = make(map[string]time.Time)
	resumeScreenProbeTTL  = 3 * time.Second
	vtStripCSIOscRe       = regexp.MustCompile(`\x1b(?:\[[0-9;?<>!=]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[PX^_][^\x1b]*\x1b\\|[@-Z\\-_])`)
	screenSessionUUIDHint = regexp.MustCompile(`(?i)\bsession:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\b`)
)

func claudeSessionsDir() string {
	if d := strings.TrimSpace(os.Getenv("CLAUDE_SESSIONS_DIR")); d != "" {
		return d
	}
	return filepath.Join(homeDirSafe(), ".claude", "sessions")
}

// lookupClaudePIDSession reads Claude Code's native ~/.claude/sessions/<PID>.json
// registry to deterministically identify the active conversation ID and CWD for an
// interactive Claude process without requiring hooks or a newly modified JSONL.
func lookupClaudePIDSession(agentPID uint32, agentStart time.Time) (convID, cwd string, ok bool) {
	if agentPID == 0 {
		return "", "", false
	}
	path := filepath.Join(claudeSessionsDir(), fmt.Sprintf("%d.json", agentPID))
	fi, err := os.Stat(path)
	if err != nil {
		claudePIDSessMu.Lock()
		delete(claudePIDSessCache, agentPID)
		claudePIDSessMu.Unlock()
		return "", "", false
	}

	claudePIDSessMu.Lock()
	c, cached := claudePIDSessCache[agentPID]
	hit := cached && c.path == path && c.modTime.Equal(fi.ModTime()) && c.size == fi.Size()
	claudePIDSessMu.Unlock()

	if !hit {
		if fi.Size() > 256*1024 {
			return "", "", false
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", "", false
		}
		var entry claudePIDSessionFile
		if json.Unmarshal(raw, &entry) != nil {
			return "", "", false
		}
		c = cachedClaudePIDSession{
			path:      path,
			modTime:   fi.ModTime(),
			size:      fi.Size(),
			startedAt: entry.StartedAt,
		}
		sid := strings.TrimSpace(entry.SessionID)
		if entry.PID == agentPID && sid != "" {
			cid := providerClaude + ":" + sid
			if isValidMultiConvID(cid) {
				c.convID = cid
				c.cwd = sanitizeStoredCwd(entry.Cwd)
				c.parsedOK = true
			}
		}
		claudePIDSessMu.Lock()
		if len(claudePIDSessCache) > 256 {
			claudePIDSessCache = make(map[uint32]cachedClaudePIDSession)
		}
		claudePIDSessCache[agentPID] = c
		claudePIDSessMu.Unlock()
	}

	if !c.parsedOK {
		return "", "", false
	}
	// Always validate process start time against the caller's live agentStart (never cache
	// this check) so OS PID reuse cannot bypass the guard on a cache hit.
	if !agentStart.IsZero() && c.startedAt > 0 {
		diff := time.UnixMilli(c.startedAt).Sub(agentStart)
		if diff < 0 {
			diff = -diff
		}
		if diff > 2*time.Minute {
			return "", "", false
		}
	}
	return c.convID, c.cwd, true
}

// isClaudeHookInstalled checks ~/.claude/settings.json (hooks object only, never env/secrets)
// to report whether iFlyTerm lifecycle hooks are currently configured for Claude Code.
func isClaudeHookInstalled() bool {
	settingsPath := filepath.Join(homeDirSafe(), ".claude", "settings.json")
	fi, err := os.Stat(settingsPath)
	if err != nil {
		return false
	}

	claudeHookCheckMu.Lock()
	if claudeHookCheckPath == settingsPath && claudeHookCheckModTime.Equal(fi.ModTime()) && claudeHookCheckSize == fi.Size() {
		v := claudeHookCheckVal
		claudeHookCheckMu.Unlock()
		return v
	}
	claudeHookCheckMu.Unlock()

	if fi.Size() > 1*1024*1024 {
		return false
	}
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		return false
	}
	var cfg struct {
		Hooks json.RawMessage `json:"hooks"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return false
	}
	lowerHooks := strings.ToLower(string(cfg.Hooks))
	installed := strings.Contains(lowerHooks, "hook notify") || strings.Contains(lowerHooks, "agy-wt-bridge")

	claudeHookCheckMu.Lock()
	claudeHookCheckPath = settingsPath
	claudeHookCheckModTime = fi.ModTime()
	claudeHookCheckSize = fi.Size()
	claudeHookCheckVal = installed
	claudeHookCheckMu.Unlock()
	return installed
}

// isResumeWithoutIDCmdLine reports whether an interactive CLI was launched with a
// resume/continue flag (e.g. `claude --resume`, `pi --resume`, `codex resume`)
// without specifying an explicit session UUID on the command line.
func isResumeWithoutIDCmdLine(provider, cmdLine string) bool {
	if strings.TrimSpace(cmdLine) == "" {
		return false
	}
	if extractProviderConvIDFromCmdLine(provider, cmdLine) != "" {
		return false
	}
	tokens := splitSimpleCmdArgs(cmdLine)
	for i, tok := range tokens {
		if i == 0 {
			continue
		}
		lt := strings.ToLower(strings.TrimSpace(tok))
		switch lt {
		case "--resume", "-r", "--continue", "-c":
			return true
		case "resume":
			if provider == providerCodex || provider == providerPi {
				return true
			}
		}
	}
	return false
}

func splitSimpleCmdArgs(cmdLine string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(cmdLine); i++ {
		ch := cmdLine[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// extractProjectHintFromTitle extracts a workspace/project directory basename hint from
// terminal titles such as "π - demo_app" or "π - session - myproj".
func extractProjectHintFromTitle(provider, title string) string {
	t := strings.TrimSpace(title)
	if t == "" {
		return ""
	}
	if provider == providerPi {
		if idx := strings.LastIndex(t, " - "); idx >= 0 {
			cand := strings.TrimSpace(t[idx+3:])
			if cand != "" && !strings.ContainsAny(cand, `/\:*?"<>|`) {
				return cand
			}
		}
	}
	return ""
}

func normalizeMatchLine(s string) string {
	fields := strings.Fields(strings.TrimSpace(s))
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

func isNoisyTerminalChromeLine(line string) bool {
	lower := strings.ToLower(line)
	for _, pat := range []string{
		"bypass permissions",
		"shift+tab to cycle",
		"jump to bottom",
		"update available",
		"new version",
		"changelog:",
		"run pi update",
		"for shortcuts",
		"press ctrl+",
		"ctrl+c to",
		"ctrl+d to",
		"session:",
		"routing group",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	// Skip box-drawing / horizontal rule lines or lines with mostly punctuation.
	alnumOrCJK := 0
	for _, r := range line {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r >= 0x4E00 {
			alnumOrCJK++
		}
	}
	return alnumOrCJK < 8
}

func isResumePickerScreen(tailLines []string) bool {
	for _, line := range tailLines {
		lower := strings.ToLower(strings.TrimSpace(line))
		if lower == "" {
			continue
		}
		for _, pat := range []string{
			"resume session",
			"select a session",
			"select conversation",
			"filter sessions",
			"enter to resume",
			"search sessions",
			"choose a session",
			"type to search",
		} {
			if strings.Contains(lower, pat) {
				return true
			}
		}
	}
	return false
}

// extractScreenAnchors extracts distinctive body-text anchor snippets from raw VT output
// (plus any explicit session:<uuid> hint shown in a TUI status bar).
// Returns empty anchors if the visible tail looks like an interactive --resume session picker
// so we never bind prematurely while the user is still choosing a session.
func extractScreenAnchors(rawVT []byte) (sessionUUIDHint string, anchors []string) {
	if len(rawVT) == 0 {
		return "", nil
	}
	clean := vtStripCSIOscRe.ReplaceAllString(string(rawVT), "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")

	rawLines := strings.Split(clean, "\n")
	tailStart := 0
	if len(rawLines) > 40 {
		tailStart = len(rawLines) - 40
	}
	if isResumePickerScreen(rawLines[tailStart:]) {
		return "", nil
	}

	if m := screenSessionUUIDHint.FindStringSubmatch(clean); len(m) == 2 {
		sessionUUIDHint = strings.ToLower(strings.TrimSpace(m[1]))
	}

	seen := make(map[string]bool)
	var cands []string
	for _, rawLine := range rawLines {
		norm := normalizeMatchLine(rawLine)
		if norm == "" {
			continue
		}
		// Strip common bullet / quote / heading prefixes so screen wraps match raw JSONL text.
		trimmed := strings.TrimLeft(norm, "●•❯>-*#│└├⎿ ")
		trimmed = normalizeMatchLine(trimmed)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		rLen := utf8.RuneCountInString(trimmed)
		if rLen < 12 || isNoisyTerminalChromeLine(trimmed) {
			continue
		}
		seen[trimmed] = true
		// Keep a compact 48-rune prefix to stay resilient against right-edge terminal line wraps.
		if rLen > 48 {
			runes := []rune(trimmed)
			trimmed = strings.TrimSpace(string(runes[:48]))
		}
		if utf8.RuneCountInString(trimmed) >= 12 {
			cands = append(cands, trimmed)
		}
	}

	// Prefer the most recent distinctive lines (tail of screen), sorted longest-first within the recent window.
	if len(cands) > 24 {
		cands = cands[len(cands)-24:]
	}
	sort.SliceStable(cands, func(i, j int) bool {
		return utf8.RuneCountInString(cands[i]) > utf8.RuneCountInString(cands[j])
	})
	if len(cands) > 12 {
		cands = cands[:12]
	}
	return sessionUUIDHint, cands
}

// readBrokerVTTailSnapshot connects read-only to a live local wt-mirror broker and reads
// up to maxBytes of its buffered VT output snapshot with a tight deadline.
func readBrokerVTTailSnapshot(addr, token string, maxBytes int) ([]byte, error) {
	if strings.TrimSpace(addr) == "" || token == "" {
		return nil, fmt.Errorf("empty broker addr or token")
	}
	if maxBytes <= 0 {
		maxBytes = 24 * 1024
	}
	conn, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	totalDeadline := time.Now().Add(300 * time.Millisecond)
	_ = conn.SetDeadline(totalDeadline)

	authPayload, err := json.Marshal(authRequest{
		Token:        token,
		ReadOnly:     true,
		Client:       "resume-matcher",
		MaxSnapBytes: maxBytes,
	})
	if err != nil {
		return nil, err
	}
	if err := writeFrame(conn, msgAuth, authPayload); err != nil {
		return nil, err
	}
	typ, _, err := readFrame(conn)
	if err != nil || typ != msgAuthOK {
		return nil, fmt.Errorf("broker auth failed: typ=%d err=%v", typ, err)
	}

	var out bytes.Buffer
	// Read initial snapshot frames until we have enough bytes or the short idle read times out.
	for i := 0; i < 8 && out.Len() < maxBytes; i++ {
		dl := time.Now().Add(60 * time.Millisecond)
		if dl.After(totalDeadline) {
			dl = totalDeadline
		}
		if !dl.After(time.Now()) {
			break
		}
		_ = conn.SetReadDeadline(dl)
		ftyp, payload, rerr := readFrame(conn)
		if rerr != nil {
			break
		}
		if ftyp == msgOut && len(payload) > 0 {
			out.Write(payload)
		}
	}
	return out.Bytes(), nil
}

func readFileTailTextForMatch(path string, maxTailBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	offset := int64(0)
	if fi.Size() > maxTailBytes {
		offset = fi.Size() - maxTailBytes
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return ""
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxTailBytes+4096))
	if err != nil || len(raw) == 0 {
		return ""
	}
	if offset > 0 {
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 && nl+1 < len(raw) {
			raw = raw[nl+1:]
		}
	}

	var sb strings.Builder
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 32*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		appendJSONStrings(&sb, obj, 0)
	}
	return normalizeMatchLine(sb.String())
}

func appendJSONStrings(sb *strings.Builder, v any, depth int) {
	if depth > 6 || sb.Len() > 160*1024 {
		return
	}
	switch x := v.(type) {
	case string:
		if len(x) >= 6 {
			sb.WriteByte(' ')
			sb.WriteString(x)
		}
	case []any:
		for _, item := range x {
			appendJSONStrings(sb, item, depth+1)
		}
	case map[string]any:
		for k, val := range x {
			switch k {
			case "signature", "thinkingSignature", "id", "parentId", "parentUuid", "uuid", "sessionId", "tool_use_id", "toolCallId":
				continue
			}
			appendJSONStrings(sb, val, depth+1)
		}
	}
}

func listResumeScreenCandidates(provider, title, cwd string, maxCandidates int) []discoveredSession {
	if maxCandidates <= 0 {
		maxCandidates = 24
	}
	projectHint := strings.ToLower(extractProjectHintFromTitle(provider, title))
	if projectHint == "" && cwd != "" {
		projectHint = strings.ToLower(filepath.Base(filepath.Clean(cwd)))
	}

	var hinted []discoveredSession
	if provider == providerPi && projectHint != "" {
		root := piSessionsDir()
		if dirs, err := os.ReadDir(root); err == nil {
			for _, d := range dirs {
				if !d.IsDir() {
					continue
				}
				if !strings.Contains(strings.ToLower(d.Name()), projectHint) {
					continue
				}
				subDir := filepath.Join(root, d.Name())
				entries, rerr := os.ReadDir(subDir)
				if rerr != nil {
					continue
				}
				for _, e := range entries {
					if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".jsonl") {
						continue
					}
					um := uuidInNameRe.FindStringSubmatch(e.Name())
					if len(um) < 2 {
						continue
					}
					cid := providerPi + ":" + um[1]
					if !isValidMultiConvID(cid) {
						continue
					}
					fi, serr := e.Info()
					if serr != nil || fi.Size() == 0 {
						continue
					}
					fullPath := filepath.Join(subDir, e.Name())
					hinted = append(hinted, discoveredSession{
						ConvID:   cid,
						Provider: providerPi,
						Path:     fullPath,
						Info:     fi,
					})
				}
			}
		}
		sort.Slice(hinted, func(i, j int) bool {
			return hinted[i].Info.ModTime().After(hinted[j].Info.ModTime())
		})
		if len(hinted) > maxCandidates {
			hinted = hinted[:maxCandidates]
		}
		for i := range hinted {
			hinted[i].Cwd = extractSessionCwdFromFile(providerPi, hinted[i].Path)
		}
	}

	recent := discoverProviderSessions(provider, maxCandidates)
	seen := make(map[string]bool, len(hinted)+len(recent))
	out := make([]discoveredSession, 0, maxCandidates)
	for _, s := range hinted {
		if seen[s.ConvID] {
			continue
		}
		seen[s.ConvID] = true
		out = append(out, s)
		if len(out) >= maxCandidates {
			return out
		}
	}
	for _, s := range recent {
		if seen[s.ConvID] {
			continue
		}
		seen[s.ConvID] = true
		out = append(out, s)
		if len(out) >= maxCandidates {
			break
		}
	}
	return out
}

func matchAnchorsAgainstCandidates(anchors []string, candidates []discoveredSession, usedConvs map[string]bool) (discoveredSession, bool) {
	if len(anchors) == 0 || len(candidates) == 0 {
		return discoveredSession{}, false
	}
	bestHits := 0
	bestRunes := 0
	bestHasLong := false
	secondBestHits := 0
	var bestCand discoveredSession
	tie := false

	for _, cand := range candidates {
		if usedConvs[cand.ConvID] || isSubagentTranscript(cand.ConvID) || cand.Path == "" {
			continue
		}
		haystack := readFileTailTextForMatch(cand.Path, 96*1024)
		if haystack == "" {
			continue
		}
		hits := 0
		hitRunes := 0
		hasLongHit := false
		for _, anc := range anchors {
			if strings.Contains(haystack, anc) {
				hits++
				rl := utf8.RuneCountInString(anc)
				hitRunes += rl
				if rl >= 28 {
					hasLongHit = true
				}
			}
		}
		if hits == 0 {
			continue
		}
		if hits > bestHits || (hits == bestHits && hitRunes > bestRunes) {
			if bestHits > secondBestHits {
				secondBestHits = bestHits
			}
			bestHits = hits
			bestRunes = hitRunes
			bestHasLong = hasLongHit
			bestCand = cand
			tie = false
		} else if hits == bestHits && hitRunes == bestRunes {
			secondBestHits = hits
			tie = true
		} else if hits > secondBestHits {
			secondBestHits = hits
		}
	}
	if bestHits == 0 || tie {
		return discoveredSession{}, false
	}
	// Require either >=2 distinct anchors or a single long (>=28-rune) anchor that has
	// zero overlapping hits on any other candidate (guards against picker/list previews).
	if bestHits < 2 && !(bestHasLong && secondBestHits == 0) {
		return discoveredSession{}, false
	}
	return bestCand, true
}

// matchResumedSessionByScreen attempts a throttled, high-confidence screen-content match
// for an unbound CLI tab launched with `--resume` / `--continue` whose resumed transcript
// file has not yet been written to since the CLI started (e.g. `pi --resume` browsing history).
func matchResumedSessionByScreen(provider string, ls liveSession, agentPID uint32, title, cwd string, usedConvs map[string]bool) (discoveredSession, bool) {
	if ls.File.Addr == "" || ls.File.Token == "" {
		return discoveredSession{}, false
	}
	probeKey := fmt.Sprintf("%d:%d:%s", ls.Info.PID, agentPID, provider)
	resumeScreenProbeMu.Lock()
	if last, ok := resumeScreenProbeAt[probeKey]; ok && time.Since(last) < resumeScreenProbeTTL {
		resumeScreenProbeMu.Unlock()
		return discoveredSession{}, false
	}
	if len(resumeScreenProbeAt) > 256 {
		resumeScreenProbeAt = make(map[string]time.Time)
	}
	resumeScreenProbeAt[probeKey] = time.Now()
	resumeScreenProbeMu.Unlock()

	rawVT, err := readBrokerVTTailSnapshot(ls.File.Addr, ls.File.Token, 24*1024)
	if err != nil || len(rawVT) == 0 {
		return discoveredSession{}, false
	}
	uuidHint, anchors := extractScreenAnchors(rawVT)
	if uuidHint != "" {
		cid := provider + ":" + uuidHint
		if isValidMultiConvID(cid) && !usedConvs[cid] {
			if _, p := resolveSessionPath(cid); p != "" {
				if fi, serr := os.Stat(p); serr == nil {
					return discoveredSession{
						ConvID:   cid,
						Provider: provider,
						Path:     p,
						Cwd:      extractSessionCwdFromFile(provider, p),
						Info:     fi,
					}, true
				}
			}
		}
	}

	candidates := listResumeScreenCandidates(provider, title, cwd, 24)
	return matchAnchorsAgainstCandidates(anchors, candidates, usedConvs)
}
