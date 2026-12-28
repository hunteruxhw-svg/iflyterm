package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	DefaultMaxFreeUsers         = 10000
	DefaultMaxTombstonesPerUser = 8
	DefaultBindingTTL           = 30 * 24 * time.Hour
)

var (
	ErrBindingStoreFull = errors.New("binding store user capacity reached")
)

// NodeBinding stores persisted metadata for one bound PC node under a free user subject.
type NodeBinding struct {
	HostLabel string `json:"host_label,omitempty"`
	BoundJTI  string `json:"bound_jti,omitempty"`
	BoundAt   int64  `json:"bound_at"`
	LastSeen  int64  `json:"last_seen"`
}

// UserBindings stores all active bound nodes and recent unbind tombstones for a subject.
type UserBindings struct {
	Nodes   map[string]*NodeBinding `json:"nodes"`
	Unbound map[string]int64        `json:"unbound,omitempty"`
}

type bindingsDiskFile struct {
	Version int                      `json:"version"`
	Users   map[string]*UserBindings `json:"users"`
}

// BindingStore abstracts free-user host binding persistence (single-node file now,
// extensible to multi-node central lease store later).
type BindingStore interface {
	HasNode(sub, nodeID string, now time.Time) bool
	IsTombstoned(sub, nodeID string, now time.Time) bool
	NodeCount(sub string, now time.Time) int
	UserCount() int
	ListNodes(sub string, now time.Time) map[string]NodeBinding
	UpsertNode(sub, nodeID, hostLabel, boundJTI string, maxHosts int, rebind bool, now time.Time) (boundCount int, newBinding bool, tombstoned bool, limitReached bool, err error)
	TouchLastSeen(sub, nodeID string, now time.Time) (dirty bool)
	UnbindNode(sub, nodeID string, now time.Time) (wasBound bool, version uint64)
	GC(now time.Time) (changed bool)
	DirtyVersion() uint64
	ScheduleFlush()
	FlushSync(targetVersion uint64) error
	Close() error
}

// LocalFileBindingStore is an in-memory map (guarded by caller's stateMu) paired with
// a decoupled streaming atomic disk flusher (guarded solely by persistMu).
// IMPORTANT: All mutation/read methods assume caller holds RelayServer.stateMu,
// EXCEPT FlushSync / Close which acquire a snapshot callback under stateMu and perform
// all disk I/O strictly outside stateMu.
type LocalFileBindingStore struct {
	filePath      string
	maxUsers      int
	maxTombstones int
	ttl           time.Duration

	users        map[string]*UserBindings
	dirtyVersion uint64

	// Snapshot helper injected by RelayServer so FlushSync can copy under stateMu cleanly.
	snapshotFn func() (uint64, *bindingsDiskFile)

	persistMu      sync.Mutex
	flushedVersion uint64

	schedMu    sync.Mutex
	schedTimer *time.Timer
	closed     bool
}

func NewLocalFileBindingStore(filePath string, maxUsers int, ttl time.Duration) (*LocalFileBindingStore, error) {
	if maxUsers <= 0 {
		maxUsers = DefaultMaxFreeUsers
	}
	if ttl <= 0 {
		ttl = DefaultBindingTTL
	}
	st := &LocalFileBindingStore{
		filePath:      filePath,
		maxUsers:      maxUsers,
		maxTombstones: DefaultMaxTombstonesPerUser,
		ttl:           ttl,
		users:         make(map[string]*UserBindings),
	}
	if filePath != "" {
		if err := st.loadFromDisk(); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func (s *LocalFileBindingStore) SetSnapshotFunc(fn func() (uint64, *bindingsDiskFile)) {
	s.snapshotFn = fn
}

func (s *LocalFileBindingStore) loadFromDisk() error {
	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	var df bindingsDiskFile
	if err := json.Unmarshal(raw, &df); err != nil {
		return fmt.Errorf("parse bindings file %s: %w", s.filePath, err)
	}
	if df.Users != nil {
		for sub, ub := range df.Users {
			if ub == nil {
				continue
			}
			if ub.Nodes == nil {
				ub.Nodes = make(map[string]*NodeBinding)
			}
			if ub.Unbound == nil {
				ub.Unbound = make(map[string]int64)
			}
			s.users[sub] = ub
		}
	}
	return nil
}

func (s *LocalFileBindingStore) pruneUserLocked(sub string, ub *UserBindings, nowSec int64) bool {
	if ub == nil {
		return false
	}
	changed := false
	cutoff := nowSec - int64(s.ttl.Seconds())
	for nid, b := range ub.Nodes {
		if b == nil || b.LastSeen < cutoff {
			delete(ub.Nodes, nid)
			changed = true
		}
	}
	for nid, ts := range ub.Unbound {
		if ts < cutoff {
			delete(ub.Unbound, nid)
			changed = true
		}
	}
	if len(ub.Nodes) == 0 && len(ub.Unbound) == 0 {
		delete(s.users, sub)
		changed = true
	}
	return changed
}

func (s *LocalFileBindingStore) HasNode(sub, nodeID string, now time.Time) bool {
	ub := s.users[sub]
	if ub == nil {
		return false
	}
	if s.pruneUserLocked(sub, ub, now.Unix()) {
		s.dirtyVersion++
	}
	ub = s.users[sub]
	if ub == nil {
		return false
	}
	_, ok := ub.Nodes[nodeID]
	return ok
}

func (s *LocalFileBindingStore) IsTombstoned(sub, nodeID string, now time.Time) bool {
	ub := s.users[sub]
	if ub == nil {
		return false
	}
	if s.pruneUserLocked(sub, ub, now.Unix()) {
		s.dirtyVersion++
	}
	ub = s.users[sub]
	if ub == nil {
		return false
	}
	_, ok := ub.Unbound[nodeID]
	return ok
}

func (s *LocalFileBindingStore) NodeCount(sub string, now time.Time) int {
	ub := s.users[sub]
	if ub == nil {
		return 0
	}
	if s.pruneUserLocked(sub, ub, now.Unix()) {
		s.dirtyVersion++
	}
	ub = s.users[sub]
	if ub == nil {
		return 0
	}
	return len(ub.Nodes)
}

func (s *LocalFileBindingStore) UserCount() int {
	return len(s.users)
}

func (s *LocalFileBindingStore) ListNodes(sub string, now time.Time) map[string]NodeBinding {
	out := make(map[string]NodeBinding)
	ub := s.users[sub]
	if ub == nil {
		return out
	}
	if s.pruneUserLocked(sub, ub, now.Unix()) {
		s.dirtyVersion++
	}
	ub = s.users[sub]
	if ub == nil {
		return out
	}
	for nid, b := range ub.Nodes {
		if b != nil {
			out[nid] = *b
		}
	}
	return out
}

func (s *LocalFileBindingStore) UpsertNode(sub, nodeID, hostLabel, boundJTI string, maxHosts int, rebind bool, now time.Time) (boundCount int, newBinding bool, tombstoned bool, limitReached bool, err error) {
	nowSec := now.Unix()
	ub := s.users[sub]
	if ub != nil {
		if s.pruneUserLocked(sub, ub, nowSec) {
			s.dirtyVersion++
		}
		ub = s.users[sub]
	}

	if ub != nil {
		if _, isDead := ub.Unbound[nodeID]; isDead && !rebind {
			return len(ub.Nodes), false, true, false, nil
		}
		if cur, exists := ub.Nodes[nodeID]; exists {
			changed := false
			if hostLabel != "" && cur.HostLabel != hostLabel {
				cur.HostLabel = hostLabel
				changed = true
			}
			if boundJTI != "" && cur.BoundJTI != boundJTI {
				cur.BoundJTI = boundJTI
				changed = true
			}
			if nowSec-cur.LastSeen >= 6*3600 {
				cur.LastSeen = nowSec
				changed = true
			}
			if _, hadTomb := ub.Unbound[nodeID]; hadTomb {
				delete(ub.Unbound, nodeID)
				changed = true
			}
			if changed {
				s.dirtyVersion++
			}
			return len(ub.Nodes), false, false, false, nil
		}
		if maxHosts > 0 && len(ub.Nodes) >= maxHosts {
			return len(ub.Nodes), false, false, true, nil
		}
	} else {
		if len(s.users) >= s.maxUsers {
			s.GC(now)
			if len(s.users) >= s.maxUsers {
				return 0, false, false, false, ErrBindingStoreFull
			}
		}
		ub = &UserBindings{
			Nodes:   make(map[string]*NodeBinding),
			Unbound: make(map[string]int64),
		}
		s.users[sub] = ub
	}

	delete(ub.Unbound, nodeID)
	ub.Nodes[nodeID] = &NodeBinding{
		HostLabel: hostLabel,
		BoundJTI:  boundJTI,
		BoundAt:   nowSec,
		LastSeen:  nowSec,
	}
	s.dirtyVersion++
	return len(ub.Nodes), true, false, false, nil
}

func (s *LocalFileBindingStore) TouchLastSeen(sub, nodeID string, now time.Time) bool {
	ub := s.users[sub]
	if ub == nil {
		return false
	}
	cur := ub.Nodes[nodeID]
	if cur == nil {
		return false
	}
	nowSec := now.Unix()
	if nowSec-cur.LastSeen >= 6*3600 {
		cur.LastSeen = nowSec
		s.dirtyVersion++
		return true
	}
	return false
}

func (s *LocalFileBindingStore) UnbindNode(sub, nodeID string, now time.Time) (bool, uint64) {
	ub := s.users[sub]
	if ub == nil {
		return false, s.dirtyVersion
	}
	nowSec := now.Unix()
	if s.pruneUserLocked(sub, ub, nowSec) {
		s.dirtyVersion++
	}
	ub = s.users[sub]
	if ub == nil {
		return false, s.dirtyVersion
	}
	if _, exists := ub.Nodes[nodeID]; !exists {
		// Strictly ZERO tombstone write and ZERO disk I/O when was_bound == false!
		return false, s.dirtyVersion
	}
	delete(ub.Nodes, nodeID)
	if ub.Unbound == nil {
		ub.Unbound = make(map[string]int64)
	}
	ub.Unbound[nodeID] = nowSec
	if len(ub.Unbound) > s.maxTombstones {
		type kv struct {
			k string
			t int64
		}
		list := make([]kv, 0, len(ub.Unbound))
		for k, t := range ub.Unbound {
			if k == nodeID {
				continue // Never evict the freshly inserted tombstone on same-second tie
			}
			list = append(list, kv{k, t})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].t < list[j].t })
		toEvict := len(ub.Unbound) - s.maxTombstones
		for i := 0; i < toEvict && i < len(list); i++ {
			delete(ub.Unbound, list[i].k)
		}
	}
	s.dirtyVersion++
	return true, s.dirtyVersion
}

func (s *LocalFileBindingStore) GC(now time.Time) bool {
	nowSec := now.Unix()
	changed := false
	for sub, ub := range s.users {
		if s.pruneUserLocked(sub, ub, nowSec) {
			changed = true
		}
	}
	if changed {
		s.dirtyVersion++
	}
	return changed
}

func (s *LocalFileBindingStore) DirtyVersion() uint64 {
	return s.dirtyVersion
}

// SnapshotLocked copies the current map for streaming disk flush; caller MUST hold stateMu.
func (s *LocalFileBindingStore) SnapshotLocked() (uint64, *bindingsDiskFile) {
	cp := &bindingsDiskFile{
		Version: 1,
		Users:   make(map[string]*UserBindings, len(s.users)),
	}
	for sub, ub := range s.users {
		if ub == nil {
			continue
		}
		nuc := &UserBindings{
			Nodes: make(map[string]*NodeBinding, len(ub.Nodes)),
		}
		for nid, nb := range ub.Nodes {
			if nb != nil {
				c := *nb
				nuc.Nodes[nid] = &c
			}
		}
		if len(ub.Unbound) > 0 {
			nuc.Unbound = make(map[string]int64, len(ub.Unbound))
			for nid, ts := range ub.Unbound {
				nuc.Unbound[nid] = ts
			}
		}
		cp.Users[sub] = nuc
	}
	return s.dirtyVersion, cp
}

func (s *LocalFileBindingStore) ScheduleFlush() {
	if s.filePath == "" {
		return
	}
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	if s.closed || s.schedTimer != nil {
		return
	}
	s.schedTimer = time.AfterFunc(2*time.Second, func() {
		s.schedMu.Lock()
		s.schedTimer = nil
		closed := s.closed
		s.schedMu.Unlock()
		if !closed {
			_ = s.FlushSync(0)
		}
	})
}

// FlushSync performs streaming JSON write + fsync + atomic rename strictly under persistMu
// (never holding stateMu during disk I/O). If targetVersion > 0 and already flushed, returns immediately.
func (s *LocalFileBindingStore) FlushSync(targetVersion uint64) error {
	if s.filePath == "" || s.snapshotFn == nil {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	if targetVersion > 0 && s.flushedVersion >= targetVersion {
		return nil
	}
	ver, snap := s.snapshotFn()
	if ver == s.flushedVersion && (targetVersion == 0 || s.flushedVersion >= targetVersion) {
		return nil
	}
	if err := writeBindingsStreamingAtomic(s.filePath, snap); err != nil {
		return err
	}
	s.flushedVersion = ver
	return nil
}

func (s *LocalFileBindingStore) Close() error {
	s.schedMu.Lock()
	s.closed = true
	if s.schedTimer != nil {
		s.schedTimer.Stop()
		s.schedTimer = nil
	}
	s.schedMu.Unlock()
	return s.FlushSync(0)
}

func writeBindingsStreamingAtomic(path string, data *bindingsDiskFile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_ = f.Chmod(0600)
	bw := bufio.NewWriterSize(f, 32*1024)
	enc := json.NewEncoder(bw)
	if err := enc.Encode(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
