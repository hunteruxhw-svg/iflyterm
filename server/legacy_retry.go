package main

import (
	"encoding/json"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

var defaultLegacyRetryMgr atomic.Pointer[legacyRetryManager]

func getLegacyRetryState(pid uint32) *AutoRetryState {
	if pid == 0 {
		return nil
	}
	if m := defaultLegacyRetryMgr.Load(); m != nil {
		return m.State(pid)
	}
	return nil
}

// legacyRetryManager attaches a single server-side autoRetryWatcher per legacy
// wt-mirror run session (AutoRetryCapable == false) so already-open tabs get
// auto-retry immediately after restarting wt-mirror web-daemon without duplicates.
type legacyRetryManager struct {
	mu          sync.Mutex
	guards      map[uint32]*legacySessionGuard
	subscribers map[uint32]map[chan AutoRetryState]struct{}
	closed      bool
	stopCh      chan struct{}
}

type legacySessionGuard struct {
	pid      uint32
	childPID uint32
	watcher  *autoRetryWatcher
	conn     net.Conn
	writeMu  sync.Mutex
	done     chan struct{}
	once     sync.Once
}

func newLegacyRetryManager() *legacyRetryManager {
	m := &legacyRetryManager{
		guards:      make(map[uint32]*legacySessionGuard),
		subscribers: make(map[uint32]map[chan AutoRetryState]struct{}),
		stopCh:      make(chan struct{}),
	}
	defaultLegacyRetryMgr.Store(m)
	go m.syncLoop()
	return m
}

func (m *legacyRetryManager) Close() {
	defaultLegacyRetryMgr.CompareAndSwap(m, nil)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.stopCh)
	guards := make([]*legacySessionGuard, 0, len(m.guards))
	for _, g := range m.guards {
		guards = append(guards, g)
	}
	m.guards = make(map[uint32]*legacySessionGuard)
	m.mu.Unlock()

	for _, g := range guards {
		g.close()
	}
}

func (m *legacyRetryManager) syncLoop() {
	m.syncOnce()
	ticker := time.NewTicker(12 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.syncOnce()
		}
	}
}

func (m *legacyRetryManager) syncOnce() {
	sessions := listLiveSessions()
	liveLegacy := make(map[uint32]liveSession)
	for _, s := range sessions {
		if !s.Info.AutoRetryCapable {
			liveLegacy[s.Info.PID] = s
		}
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	var toClose []*legacySessionGuard
	for pid, g := range m.guards {
		if _, ok := liveLegacy[pid]; !ok {
			toClose = append(toClose, g)
			delete(m.guards, pid)
		}
	}
	var toStart []liveSession
	for pid, s := range liveLegacy {
		if _, exists := m.guards[pid]; !exists {
			toStart = append(toStart, s)
		}
	}
	m.mu.Unlock()

	for _, g := range toClose {
		g.close()
	}
	for _, s := range toStart {
		m.ensureGuard(s)
	}
}

func (m *legacyRetryManager) ensureGuard(s liveSession) {
	if s.Info.AutoRetryCapable {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if _, exists := m.guards[s.Info.PID]; exists {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	conn, err := net.DialTimeout("tcp", s.File.Addr, 2*time.Second)
	if err != nil {
		return
	}
	authPayload, _ := json.Marshal(authRequest{
		Token:    s.File.Token,
		ReadOnly: false,
		NoSnap:   true,
		Client:   "web-retry-guard",
	})
	if err := writeFrame(conn, msgAuth, authPayload); err != nil {
		_ = conn.Close()
		return
	}
	typ, _, err := readFrame(conn)
	if err != nil || typ != msgAuthOK {
		_ = conn.Close()
		return
	}

	g := &legacySessionGuard{
		pid:      s.Info.PID,
		childPID: s.Info.ChildPID,
		conn:     conn,
		done:     make(chan struct{}),
	}
	g.watcher = newAutoRetryWatcher(
		int(s.Info.Cols), int(s.Info.Rows),
		defaultAutoRetryConfig(),
		func() bool {
			return hasProcessInTree(g.childPID, "agy")
		},
		func(data []byte) error {
			g.writeMu.Lock()
			defer g.writeMu.Unlock()
			return writeFrame(g.conn, msgIn, data)
		},
		func(st AutoRetryState) {
			m.publish(g.pid, st)
		},
	)
	g.watcher.SetConfigReloader(loadEffectiveAutoRetryConfig)
	g.watcher.SetSessionBusyHook(func() bool {
		return isAgySessionBusyOrReviewing(g.pid)
	})

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.close()
		return
	}
	if _, exists := m.guards[s.Info.PID]; exists {
		m.mu.Unlock()
		g.close()
		return
	}
	m.guards[s.Info.PID] = g
	m.mu.Unlock()

	go func() {
		defer func() {
			g.close()
			m.mu.Lock()
			if cur, ok := m.guards[g.pid]; ok && cur == g {
				delete(m.guards, g.pid)
			}
			m.mu.Unlock()
		}()
		for {
			ft, fp, rerr := readFrame(g.conn)
			if rerr != nil {
				return
			}
			if ft == msgOut && len(fp) > 0 {
				g.watcher.Feed(fp)
			}
		}
	}()
}

func (g *legacySessionGuard) close() {
	g.once.Do(func() {
		close(g.done)
		if g.watcher != nil {
			g.watcher.Close()
		}
		if g.conn != nil {
			_ = g.conn.Close()
		}
	})
}

func (m *legacyRetryManager) publish(pid uint32, st AutoRetryState) {
	m.mu.Lock()
	subs := m.subscribers[pid]
	chans := make([]chan AutoRetryState, 0, len(subs))
	for ch := range subs {
		chans = append(chans, ch)
	}
	m.mu.Unlock()

	for _, ch := range chans {
		select {
		case ch <- st:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- st:
			default:
			}
		}
	}
}

func (m *legacyRetryManager) Subscribe(pid uint32) (ch chan AutoRetryState, current AutoRetryState, unsub func()) {
	ch = make(chan AutoRetryState, 8)
	m.mu.Lock()
	if m.subscribers[pid] == nil {
		m.subscribers[pid] = make(map[chan AutoRetryState]struct{})
	}
	m.subscribers[pid][ch] = struct{}{}
	if g, ok := m.guards[pid]; ok && g.watcher != nil {
		current = g.watcher.State()
	}
	m.mu.Unlock()

	unsub = func() {
		m.mu.Lock()
		if subs := m.subscribers[pid]; subs != nil {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(m.subscribers, pid)
			}
		}
		m.mu.Unlock()
	}
	return ch, current, unsub
}

func (m *legacyRetryManager) State(pid uint32) *AutoRetryState {
	m.mu.Lock()
	g := m.guards[pid]
	m.mu.Unlock()
	if g == nil || g.watcher == nil {
		return nil
	}
	st := g.watcher.State()
	if !st.Active() {
		return nil
	}
	return &st
}

func (m *legacyRetryManager) OnUserInput(pid uint32, data []byte) {
	m.mu.Lock()
	g := m.guards[pid]
	m.mu.Unlock()
	if g != nil && g.watcher != nil {
		g.watcher.OnUserInput(data)
	}
}

func (m *legacyRetryManager) OnResize(pid uint32, cols, rows int) {
	m.mu.Lock()
	g := m.guards[pid]
	m.mu.Unlock()
	if g != nil && g.watcher != nil {
		g.watcher.Resize(cols, rows)
	}
}

func (m *legacyRetryManager) Cancel(pid uint32) {
	m.mu.Lock()
	g := m.guards[pid]
	m.mu.Unlock()
	if g != nil && g.watcher != nil {
		g.watcher.Cancel()
	}
}

func (m *legacyRetryManager) RetryNow(pid uint32) {
	m.mu.Lock()
	g := m.guards[pid]
	m.mu.Unlock()
	if g != nil && g.watcher != nil {
		g.watcher.RetryNow()
	}
}

func (m *legacyRetryManager) ReloadConfig() {
	cfg := defaultAutoRetryConfigForce()
	m.mu.Lock()
	watchers := make([]*autoRetryWatcher, 0, len(m.guards))
	for _, g := range m.guards {
		if g != nil && g.watcher != nil {
			watchers = append(watchers, g.watcher)
		}
	}
	m.mu.Unlock()
	for _, w := range watchers {
		w.ApplyConfig(cfg)
	}
}
