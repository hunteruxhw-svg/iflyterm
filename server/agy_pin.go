package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxPinnedSessions = 200
)

// ServerSessionPin stores whether a conversation/tab is pinned and when it was pinned.
type ServerSessionPin struct {
	PinnedAt int64 `json:"pinned_at"` // Unix milliseconds
}

type agyPinStore struct {
	mu   sync.Mutex
	path string
	pins map[string]ServerSessionPin
}

func newAgyPinStore(path string) *agyPinStore {
	if strings.TrimSpace(path) == "" {
		path = filepath.Join(stateRootDir(), "agy-pins.json")
	}
	s := &agyPinStore{
		path: path,
		pins: make(map[string]ServerSessionPin),
	}
	s.loadLocked()
	return s
}

func (s *agyPinStore) loadLocked() {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var disk struct {
		Pins map[string]ServerSessionPin `json:"pins"`
	}
	if err := json.Unmarshal(raw, &disk); err != nil || disk.Pins == nil {
		return
	}
	nowMs := time.Now().UnixMilli()
	for k, p := range disk.Pins {
		if strings.TrimSpace(k) == "" {
			continue
		}
		if p.PinnedAt <= 0 {
			p.PinnedAt = nowMs
		}
		s.pins[k] = p
	}
}

func (s *agyPinStore) persistLocked() {
	if len(s.pins) > maxPinnedSessions {
		for len(s.pins) > maxPinnedSessions {
			var oldestKey string
			var oldestTS int64
			for k, p := range s.pins {
				if oldestKey == "" || p.PinnedAt < oldestTS {
					oldestKey = k
					oldestTS = p.PinnedAt
				}
			}
			if oldestKey == "" {
				break
			}
			delete(s.pins, oldestKey)
		}
	}
	disk := struct {
		Pins map[string]ServerSessionPin `json:"pins"`
	}{Pins: s.pins}
	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return
	}
	_ = atomicWriteFile(s.path, append(raw, '\n'))
}

// migratePIDToConvLocked moves a blank-tab pin (`pid:<wtPID>`) onto its newly bound `conv:<cid>` key.
func (s *agyPinStore) migratePIDToConvLocked(convID string, wtPID uint32) {
	if !isValidConvID(convID) || wtPID == 0 {
		return
	}
	pidKey := queueSessionKey("", wtPID)
	convKey := queueSessionKey(convID, 0)
	if pidKey == "" || convKey == "" {
		return
	}
	pPin, hasPID := s.pins[pidKey]
	if !hasPID {
		return
	}
	if cPin, hasConv := s.pins[convKey]; !hasConv || pPin.PinnedAt > cPin.PinnedAt {
		s.pins[convKey] = pPin
	}
	delete(s.pins, pidKey)
	s.persistLocked()
}

func (s *agyPinStore) Get(convID string, wtPID uint32) (bool, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if isValidConvID(convID) && wtPID > 0 {
		s.migratePIDToConvLocked(convID, wtPID)
	}
	key := queueSessionKey(convID, wtPID)
	if key == "" {
		return false, 0
	}
	p, ok := s.pins[key]
	if !ok {
		return false, 0
	}
	return true, p.PinnedAt
}

func (s *agyPinStore) Set(convID string, wtPID uint32, pinned bool) (bool, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := queueSessionKey(convID, wtPID)
	if key == "" {
		return false, 0
	}
	if !pinned {
		changed := false
		if _, ok := s.pins[key]; ok {
			delete(s.pins, key)
			changed = true
		}
		if isValidConvID(convID) && wtPID > 0 {
			if pk := queueSessionKey("", wtPID); pk != "" {
				if _, ok := s.pins[pk]; ok {
					delete(s.pins, pk)
					changed = true
				}
			}
		}
		if changed {
			s.persistLocked()
		}
		return false, 0
	}
	if isValidConvID(convID) && wtPID > 0 {
		s.migratePIDToConvLocked(convID, wtPID)
	}
	nowMs := time.Now().UnixMilli()
	if cur, ok := s.pins[key]; ok && cur.PinnedAt > 0 {
		return true, cur.PinnedAt
	}
	s.pins[key] = ServerSessionPin{PinnedAt: nowMs}
	s.persistLocked()
	return true, nowMs
}

func (s *agyPinStore) ClearByPID(wtPID uint32) {
	if wtPID == 0 {
		return
	}
	key := queueSessionKey("", wtPID)
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pins[key]; ok {
		delete(s.pins, key)
		s.persistLocked()
	}
}

// PruneDeadPIDs removes stale `pid:<wtPID>` pins whose processes have exited and are no longer live.
func (s *agyPinStore) PruneDeadPIDs(livePIDs map[uint32]bool) {
	s.mu.Lock()
	var candidates []uint32
	for k := range s.pins {
		if !strings.HasPrefix(k, "pid:") {
			continue
		}
		pidVal, err := strconv.ParseUint(strings.TrimPrefix(k, "pid:"), 10, 32)
		if err != nil || pidVal == 0 {
			continue
		}
		pid := uint32(pidVal)
		if livePIDs[pid] {
			continue
		}
		candidates = append(candidates, pid)
	}
	s.mu.Unlock()

	if len(candidates) == 0 {
		return
	}
	var deadKeys []string
	for _, pid := range candidates {
		if !isProcessAlive(pid) {
			deadKeys = append(deadKeys, queueSessionKey("", pid))
		}
	}
	if len(deadKeys) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, k := range deadKeys {
		if _, ok := s.pins[k]; ok {
			delete(s.pins, k)
			changed = true
		}
	}
	if changed {
		s.persistLocked()
	}
}

func handleAgyPinHTTP(
	w http.ResponseWriter,
	r *http.Request,
	checkAuth func(http.ResponseWriter, *http.Request) bool,
	mgr *agyManager,
	pins *agyPinStore,
	getCachedTitle func(uint32) string,
) {
	if checkAuth != nil && !checkAuth(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		ConversationID string `json:"conversation_id"`
		PID            uint32 `json:"pid"`
		Pinned         bool   `json:"pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	cid := strings.TrimSpace(req.ConversationID)
	pid := req.PID
	if cid != "" && !isValidConvID(cid) {
		http.Error(w, "invalid conversation_id", http.StatusBadRequest)
		return
	}
	if mgr != nil {
		if isValidConvID(cid) {
			resolvedCID, resolvedPID, _ := mgr.resolveBindingFast(cid, int(pid), getCachedTitle)
			switch {
			case resolvedPID != 0 && resolvedCID == cid:
				pid = resolvedPID
			case pid != 0:
				altCID, altPID, _ := mgr.resolveBindingFast(cid, 0, getCachedTitle)
				if altPID != 0 && altCID == cid {
					pid = altPID
				} else {
					// Never associate an unrelated/cleared tab PID with cid.
					pid = 0
				}
			default:
				pid = 0
			}
		} else if pid > 0 {
			resolvedCID, resolvedPID, _ := mgr.resolveBindingFast("", int(pid), getCachedTitle)
			if resolvedPID != 0 && isValidConvID(resolvedCID) {
				cid = resolvedCID
				pid = resolvedPID
			}
		}
	}
	if !isValidConvID(cid) && pid == 0 {
		http.Error(w, "conversation_id or pid required", http.StatusBadRequest)
		return
	}

	pinned, pinnedAt := pins.Set(cid, pid, req.Pinned)
	if mgr != nil {
		mgr.notify()
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":              true,
		"pinned":          pinned,
		"pinned_at":       pinnedAt,
		"conversation_id": cid,
		"pid":             pid,
	})
}

func sortAgyTabs(tabs []AgyTabSummary) {
	sort.SliceStable(tabs, func(i, j int) bool {
		a, b := tabs[i], tabs[j]
		if a.HasAgy != b.HasAgy {
			return a.HasAgy
		}
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if a.LastActiveAt != b.LastActiveAt {
			return a.LastActiveAt > b.LastActiveAt
		}
		if a.PinnedAt != b.PinnedAt {
			return a.PinnedAt > b.PinnedAt
		}
		return a.WTPID < b.WTPID
	})
}

func sortAgyConversations(convs []AgyConversationSummary) {
	sort.SliceStable(convs, func(i, j int) bool {
		a, b := convs[i], convs[j]
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if a.LastActiveAt != b.LastActiveAt {
			return a.LastActiveAt > b.LastActiveAt
		}
		if a.PinnedAt != b.PinnedAt {
			return a.PinnedAt > b.PinnedAt
		}
		return a.ConversationID < b.ConversationID
	})
}
