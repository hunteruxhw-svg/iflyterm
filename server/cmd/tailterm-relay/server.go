package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"wt-mirror/internal/relayproto"
)

// ServerConfig holds all runtime parameters and resource guardrails for iflyterm-relay.
type ServerConfig struct {
	PublicHost         string
	AllowAnonymous     bool // immutable after startup
	Tokens             []string
	TrustedProxyCIDRs  []netip.Prefix
	ClientIPHeader     string // optional e.g. "CF-Connecting-IP" (only used when direct peer hits TrustedProxyCIDRs)
	MaxNodes           int
	MaxNodesPerIP      int
	MaxSessions        int
	MaxSessionsPerNode int
	MaxPendingPerNode  int
	MaxPendingPerIP    int
	PendingTimeout     time.Duration
	IdleTimeout        time.Duration
	HandshakeTimeout   time.Duration
	RatePerSec         float64
	RateBurst          float64
	MaxAuthFails       int
	BanDuration        time.Duration
	MaxNonceEntries    int
	MaxIPEntries       int
	Logger             *log.Logger
}

func (c *ServerConfig) applyDefaults() {
	if c.MaxNodes <= 0 {
		c.MaxNodes = 64
	}
	if c.MaxNodesPerIP <= 0 {
		c.MaxNodesPerIP = 4
	}
	if c.MaxSessions <= 0 {
		c.MaxSessions = 128
	}
	if c.MaxSessionsPerNode <= 0 {
		c.MaxSessionsPerNode = 8
	}
	if c.MaxPendingPerNode <= 0 {
		c.MaxPendingPerNode = 4
	}
	if c.MaxPendingPerIP <= 0 {
		c.MaxPendingPerIP = 2
	}
	if c.PendingTimeout <= 0 {
		c.PendingTimeout = 6 * time.Second
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 90 * time.Second
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = 10 * time.Second
	}
	if c.RatePerSec <= 0 {
		c.RatePerSec = 15
	}
	if c.RateBurst <= 0 {
		c.RateBurst = 30
	}
	if c.MaxAuthFails <= 0 {
		c.MaxAuthFails = 10
	}
	if c.BanDuration <= 0 {
		c.BanDuration = 60 * time.Second
	}
	if c.MaxNonceEntries <= 0 {
		c.MaxNonceEntries = 10000
	}
	if c.MaxIPEntries <= 0 {
		c.MaxIPEntries = 10000
	}
	if c.Logger == nil {
		c.Logger = log.New(io.Discard, "", 0)
	}
}

type ipBucket struct {
	tokens    float64
	lastRef   time.Time
	lastSeen  time.Time
	authFails int
	bannedTil time.Time
}

type pcControlNode struct {
	nodeID    string
	clientIP  string
	ws        *websocket.Conn
	sendCh    chan []byte
	ctx       context.Context
	cancel    context.CancelFunc
	createdAt time.Time
}

type pendingSession struct {
	sessionID string
	nodeID    string
	clientIP  string
	mobileWS  *websocket.Conn
	readyCh   chan *websocket.Conn
	timer     *time.Timer
	claimed   bool
	done      bool
}

// RelayServer implements the zero-trust iFlyTerm Rendezvous relay.
type RelayServer struct {
	cfg ServerConfig

	tokenMu sync.RWMutex
	tokens  []string

	// Nonce replay guard (bounded, fail-closed when full)
	nonceMu sync.Mutex
	nonces  map[string]time.Time

	// Per-IP token bucket & ban guard (bounded, never evicts active bans)
	ipMu           sync.Mutex
	ipBuckets      map[string]*ipBucket
	globalFallback ipBucket

	// Node registry + session quota state (all mutated under stateMu)
	stateMu      sync.Mutex
	nodes        map[string]*pcControlNode
	ipNodes      map[string]int
	nodeActive   map[string]int // tracks active bridges per nodeID across control reconnects
	nodePending  map[string]int
	pending      map[string]*pendingSession
	ipPending    map[string]int
	totalActive  int
	totalPending int
	peakNodes    int
	peakSessions int
	seenDayKey   string
	seenToday    map[string]struct{}
	seen7d       map[string]time.Time

	// Lock-free telemetry counters for private admin dashboard
	startedAt        time.Time
	totalSessions    atomic.Int64
	totalBytes       atomic.Int64
	totalAuthFails   atomic.Int64
	totalRateLimited atomic.Int64

	bufPool sync.Pool

	nowFn func() time.Time
}

func NewRelayServer(cfg ServerConfig) *RelayServer {
	cfg.applyDefaults()
	tokensCopy := append([]string(nil), cfg.Tokens...)
	now := time.Now()
	s := &RelayServer{
		cfg:       cfg,
		tokens:    tokensCopy,
		nonces:    make(map[string]time.Time),
		ipBuckets: make(map[string]*ipBucket),
		globalFallback: ipBucket{
			tokens:   cfg.RateBurst * 4,
			lastRef:  now,
			lastSeen: now,
		},
		nodes:       make(map[string]*pcControlNode),
		ipNodes:     make(map[string]int),
		nodeActive:  make(map[string]int),
		nodePending: make(map[string]int),
		pending:     make(map[string]*pendingSession),
		ipPending:   make(map[string]int),
		seenDayKey:  now.Format("2006-01-02"),
		seenToday:   make(map[string]struct{}),
		seen7d:      make(map[string]time.Time),
		startedAt:   now,
		bufPool: sync.Pool{
			New: func() any {
				b := make([]byte, 16*1024)
				return &b
			},
		},
		nowFn: time.Now,
	}
	return s
}

// SetTokens atomically replaces active tokens (never downgrades to anonymous mode).
func (s *RelayServer) SetTokens(tokens []string) error {
	var valid []string
	for _, t := range tokens {
		t = strings.TrimSpace(t)
		if len(t) >= 16 {
			valid = append(valid, t)
		}
	}
	if len(valid) == 0 {
		return errors.New("no valid tokens (>=16 chars) found")
	}
	s.tokenMu.Lock()
	s.tokens = valid
	s.tokenMu.Unlock()
	return nil
}

func (s *RelayServer) getTokens() []string {
	s.tokenMu.RLock()
	defer s.tokenMu.RUnlock()
	return s.tokens
}

// Stats returns current relay counts for monitoring/tests.
func (s *RelayServer) Stats() (nodes, pending, active int) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return len(s.nodes), s.totalPending, s.totalActive
}

func (s *RelayServer) rolloverSeenLocked(now time.Time) {
	dayKey := now.Format("2006-01-02")
	if dayKey != s.seenDayKey {
		s.seenDayKey = dayKey
		s.seenToday = make(map[string]struct{})
		for id := range s.nodes {
			if len(s.seenToday) >= 4096 {
				break
			}
			s.seenToday[id] = struct{}{}
		}
	}
	cutoff7d := now.Add(-7 * 24 * time.Hour)
	for k, ts := range s.seen7d {
		if ts.Before(cutoff7d) {
			if _, online := s.nodes[k]; !online {
				delete(s.seen7d, k)
			}
		}
	}
}

func (s *RelayServer) recordNodeSeenLocked(nodeID string, now time.Time) {
	s.rolloverSeenLocked(now)
	if _, exists := s.seenToday[nodeID]; exists || len(s.seenToday) < 4096 {
		s.seenToday[nodeID] = struct{}{}
	}
	if _, exists := s.seen7d[nodeID]; exists || len(s.seen7d) < 8192 {
		s.seen7d[nodeID] = now
	}
}

// RelayOnlineNode describes a currently connected PC control node for the private admin dashboard.
type RelayOnlineNode struct {
	NodeID         string `json:"node_id"`
	NodeShort      string `json:"node_short"`
	ClientIP       string `json:"client_ip"`
	ActiveSessions int    `json:"active_sessions"`
	Pending        int    `json:"pending_sessions"`
	OnlineSince    string `json:"online_since"`
	UptimeSec      int64  `json:"uptime_sec"`
}

// RelayDashboardSnapshot holds runtime & usage metrics exposed exclusively on the private admin port.
type RelayDashboardSnapshot struct {
	PublicHost        string            `json:"public_host"`
	AnonymousMode     bool              `json:"anonymous_mode"`
	StartedAt         string            `json:"started_at"`
	UptimeSec         int64             `json:"uptime_sec"`
	ServerTime        string            `json:"server_time"`
	OnlineNodes       int               `json:"online_nodes"`
	MaxNodes          int               `json:"max_nodes"`
	PeakNodes         int               `json:"peak_nodes"`
	ActiveSessions    int               `json:"active_sessions"`
	PendingSessions   int               `json:"pending_sessions"`
	MaxSessions       int               `json:"max_sessions"`
	PeakSessions      int               `json:"peak_sessions"`
	DAUNodes          int               `json:"dau_nodes"`
	WAUNodes          int               `json:"wau_nodes"`
	TotalSessions     int64             `json:"total_sessions"`
	TotalBytesRelayed int64             `json:"total_bytes_relayed"`
	TotalAuthFails    int64             `json:"total_auth_fails"`
	TotalRateLimited  int64             `json:"total_rate_limited"`
	BannedIPs         int               `json:"banned_ips"`
	Goroutines        int               `json:"goroutines"`
	HeapAllocMB       float64           `json:"heap_alloc_mb"`
	SysMemMB          float64           `json:"sys_mem_mb"`
	NumGC             uint32            `json:"num_gc"`
	Nodes             []RelayOnlineNode `json:"nodes"`
}

// DashboardSnapshot gathers a thread-safe usage snapshot without nested locks.
func (s *RelayServer) DashboardSnapshot() RelayDashboardSnapshot {
	now := s.nowFn()

	s.stateMu.Lock()
	s.rolloverSeenLocked(now)
	onlineList := make([]RelayOnlineNode, 0, len(s.nodes))
	for id, n := range s.nodes {
		up := int64(now.Sub(n.createdAt).Seconds())
		if up < 0 {
			up = 0
		}
		short := id
		if len(short) > 12 {
			short = short[:12]
		}
		onlineList = append(onlineList, RelayOnlineNode{
			NodeID:         id,
			NodeShort:      short,
			ClientIP:       n.clientIP,
			ActiveSessions: s.nodeActive[id],
			Pending:        s.nodePending[id],
			OnlineSince:    n.createdAt.UTC().Format(time.RFC3339),
			UptimeSec:      up,
		})
	}
	snap := RelayDashboardSnapshot{
		PublicHost:        s.cfg.PublicHost,
		AnonymousMode:     s.cfg.AllowAnonymous,
		StartedAt:         s.startedAt.UTC().Format(time.RFC3339),
		UptimeSec:         int64(now.Sub(s.startedAt).Seconds()),
		ServerTime:        now.UTC().Format(time.RFC3339),
		OnlineNodes:       len(s.nodes),
		MaxNodes:          s.cfg.MaxNodes,
		PeakNodes:         s.peakNodes,
		ActiveSessions:    s.totalActive,
		PendingSessions:   s.totalPending,
		MaxSessions:       s.cfg.MaxSessions,
		PeakSessions:      s.peakSessions,
		DAUNodes:          len(s.seenToday),
		WAUNodes:          len(s.seen7d),
		TotalSessions:     s.totalSessions.Load(),
		TotalBytesRelayed: s.totalBytes.Load(),
		TotalAuthFails:    s.totalAuthFails.Load(),
		TotalRateLimited:  s.totalRateLimited.Load(),
		Nodes:             onlineList,
	}
	s.stateMu.Unlock()

	sort.Slice(snap.Nodes, func(i, j int) bool {
		if snap.Nodes[i].ActiveSessions != snap.Nodes[j].ActiveSessions {
			return snap.Nodes[i].ActiveSessions > snap.Nodes[j].ActiveSessions
		}
		return snap.Nodes[i].UptimeSec > snap.Nodes[j].UptimeSec
	})

	s.ipMu.Lock()
	banned := 0
	for _, b := range s.ipBuckets {
		if now.Before(b.bannedTil) {
			banned++
		}
	}
	s.ipMu.Unlock()
	snap.BannedIPs = banned

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	snap.Goroutines = runtime.NumGoroutine()
	snap.HeapAllocMB = float64(ms.HeapAlloc) / (1024 * 1024)
	snap.SysMemMB = float64(ms.Sys) / (1024 * 1024)
	snap.NumGC = ms.NumGC
	return snap
}

func silent404(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusNotFound)
}

func (s *RelayServer) isTrustedProxyIP(ip netip.Addr) bool {
	if !ip.IsValid() || len(s.cfg.TrustedProxyCIDRs) == 0 {
		return false
	}
	ip = ip.Unmap()
	for _, pfx := range s.cfg.TrustedProxyCIDRs {
		if pfx.Contains(ip) {
			return true
		}
	}
	return false
}

func parseRemoteIP(remoteAddr string) netip.Addr {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

// extractClientIP implements v1.2 section 5.4 right-most untrusted XFF / explicit CF-Connecting-IP extraction.
func (s *RelayServer) extractClientIP(r *http.Request) string {
	direct := parseRemoteIP(r.RemoteAddr)
	if !direct.IsValid() {
		return r.RemoteAddr
	}
	if !s.isTrustedProxyIP(direct) {
		return direct.String()
	}
	if hdr := strings.TrimSpace(s.cfg.ClientIPHeader); hdr != "" {
		if raw := strings.TrimSpace(r.Header.Get(hdr)); raw != "" {
			if addr, err := netip.ParseAddr(raw); err == nil {
				return addr.Unmap().String()
			}
		}
		return direct.String()
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			cand := strings.TrimSpace(parts[i])
			addr, err := netip.ParseAddr(cand)
			if err != nil {
				continue
			}
			addr = addr.Unmap()
			if !s.isTrustedProxyIP(addr) {
				return addr.String()
			}
		}
	}
	return direct.String()
}

func (s *RelayServer) checkIPRate(ip string, now time.Time) bool {
	s.ipMu.Lock()
	defer s.ipMu.Unlock()

	b, ok := s.ipBuckets[ip]
	if ok {
		if now.Before(b.bannedTil) {
			return false
		}
		elapsed := now.Sub(b.lastRef).Seconds()
		if elapsed > 0 {
			b.tokens += elapsed * s.cfg.RatePerSec
			if b.tokens > s.cfg.RateBurst {
				b.tokens = s.cfg.RateBurst
			}
			b.lastRef = now
		}
		b.lastSeen = now
		if b.tokens < 1 {
			return false
		}
		b.tokens -= 1
		return true
	}

	if len(s.ipBuckets) >= s.cfg.MaxIPEntries {
		// Evict expired/idle unbanned buckets only; NEVER evict active bans.
		evicted := false
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.ipBuckets {
			if now.Before(v.bannedTil) {
				continue
			}
			if now.Sub(v.lastSeen) > 2*time.Minute {
				delete(s.ipBuckets, k)
				evicted = true
				continue
			}
			if oldestKey == "" || v.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastSeen
			}
		}
		if !evicted && oldestKey != "" {
			delete(s.ipBuckets, oldestKey)
			evicted = true
		}
		if !evicted {
			// Table full of active bans: degrade to strict global fallback limiter.
			if now.Before(s.globalFallback.bannedTil) {
				return false
			}
			elapsed := now.Sub(s.globalFallback.lastRef).Seconds()
			if elapsed > 0 {
				s.globalFallback.tokens += elapsed * (s.cfg.RatePerSec * 0.5)
				if s.globalFallback.tokens > s.cfg.RateBurst {
					s.globalFallback.tokens = s.cfg.RateBurst
				}
				s.globalFallback.lastRef = now
			}
			if s.globalFallback.tokens < 1 {
				return false
			}
			s.globalFallback.tokens -= 1
			return true
		}
	}

	s.ipBuckets[ip] = &ipBucket{
		tokens:   s.cfg.RateBurst - 1,
		lastRef:  now,
		lastSeen: now,
	}
	return true
}

func (s *RelayServer) recordAuthFail(ip string, now time.Time) {
	s.totalAuthFails.Add(1)
	s.ipMu.Lock()
	defer s.ipMu.Unlock()
	b, ok := s.ipBuckets[ip]
	if !ok {
		if len(s.ipBuckets) >= s.cfg.MaxIPEntries {
			// Table saturated with active bans: penalize global fallback bucket so attackers can't bypass auth-fail bans.
			s.globalFallback.authFails++
			s.globalFallback.tokens = 0
			if s.globalFallback.authFails >= s.cfg.MaxAuthFails {
				s.globalFallback.bannedTil = now.Add(10 * time.Second)
				s.globalFallback.authFails = 0
			}
			return
		}
		b = &ipBucket{
			tokens:   s.cfg.RateBurst,
			lastRef:  now,
			lastSeen: now,
		}
		s.ipBuckets[ip] = b
	}
	b.lastSeen = now
	b.authFails++
	if b.authFails >= s.cfg.MaxAuthFails {
		b.bannedTil = now.Add(s.cfg.BanDuration)
		b.authFails = 0
	}
}

func (s *RelayServer) checkAndInsertNonce(nonce string, now time.Time) bool {
	s.nonceMu.Lock()
	defer s.nonceMu.Unlock()
	if exp, exists := s.nonces[nonce]; exists && now.Before(exp) {
		return false
	}
	if len(s.nonces) >= s.cfg.MaxNonceEntries {
		for k, exp := range s.nonces {
			if !now.Before(exp) {
				delete(s.nonces, k)
			}
		}
		if len(s.nonces) >= s.cfg.MaxNonceEntries {
			// Fail-closed when full of unexpired nonces.
			return false
		}
	}
	s.nonces[nonce] = now.Add(120 * time.Second)
	return true
}

// ServeHTTP enforces strict edge checks before dispatching to /v1/pc, /v1/connect, or /v1/data.
func (s *RelayServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := s.nowFn()
	if r.Method != http.MethodGet {
		silent404(w)
		return
	}

	// 1. Exact path match & public-host enforcement.
	path := r.URL.Path
	switch path {
	case relayproto.PathPC, relayproto.PathConnect, relayproto.PathData:
	default:
		silent404(w)
		return
	}
	if s.cfg.PublicHost != "" {
		if relayproto.CanonicalHost(r.Host) != relayproto.CanonicalHost(s.cfg.PublicHost) {
			silent404(w)
			return
		}
	}

	clientIP := s.extractClientIP(r)
	if !s.checkIPRate(clientIP, now) {
		s.totalRateLimited.Add(1)
		silent404(w)
		return
	}

	// 2. Strict format validation.
	nodeID := strings.TrimSpace(r.Header.Get(relayproto.HeaderNode))
	if !relayproto.IsLowerHex(nodeID, 32) {
		s.recordAuthFail(clientIP, now)
		silent404(w)
		return
	}
	sessionID := ""
	if path == relayproto.PathData {
		sessionID = strings.TrimSpace(r.URL.Query().Get("session"))
		if !relayproto.IsLowerHex(sessionID, 32) {
			s.recordAuthFail(clientIP, now)
			silent404(w)
			return
		}
	}

	// 3 & 4. Edge HMAC auth + Nonce replay guard (verify signature BEFORE inserting nonce).
	if !s.cfg.AllowAnonymous {
		tsStr := strings.TrimSpace(r.Header.Get(relayproto.HeaderTs))
		nonce := strings.TrimSpace(r.Header.Get(relayproto.HeaderNonce))
		sig := strings.TrimSpace(r.Header.Get(relayproto.HeaderSig))
		var ts int64
		if len(tsStr) == 0 || len(tsStr) > 20 || !relayproto.IsLowerHex(nonce, 32) || !relayproto.IsLowerHex(sig, 64) {
			s.recordAuthFail(clientIP, now)
			silent404(w)
			return
		}
		parsedTS, err := parseStrictInt64(tsStr)
		if err != nil {
			s.recordAuthFail(clientIP, now)
			silent404(w)
			return
		}
		ts = parsedTS
		diff := now.Unix() - ts
		if diff < -60 || diff > 60 {
			s.recordAuthFail(clientIP, now)
			silent404(w)
			return
		}
		if !relayproto.VerifyEdgeSig(s.getTokens(), sig, r.Method, path, nodeID, sessionID, ts, nonce) {
			s.recordAuthFail(clientIP, now)
			silent404(w)
			return
		}
		if !s.checkAndInsertNonce(nonce, now) {
			s.recordAuthFail(clientIP, now)
			silent404(w)
			return
		}
	}

	switch path {
	case relayproto.PathPC:
		s.handlePCControl(w, r, nodeID, clientIP)
	case relayproto.PathConnect:
		s.handleMobileConnect(w, r, nodeID, clientIP)
	case relayproto.PathData:
		s.handlePCData(w, r, nodeID, sessionID)
	}
}

func parseStrictInt64(s string) (int64, error) {
	if len(s) == 0 || len(s) > 19 {
		return 0, errors.New("invalid length")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("non-digit")
		}
	}
	return strconv.ParseInt(s, 10, 64)
}

func acceptWS(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	return websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true, // Non-browser native clients; edge HMAC + Host check already verified
	})
}

func (s *RelayServer) canonicalHostForReg(r *http.Request) string {
	if s.cfg.PublicHost != "" {
		return relayproto.CanonicalHost(s.cfg.PublicHost)
	}
	return relayproto.CanonicalHost(r.Host)
}

func (s *RelayServer) handlePCControl(w http.ResponseWriter, r *http.Request, headerNodeID, clientIP string) {
	ws, err := acceptWS(w, r)
	if err != nil {
		return
	}
	ws.SetReadLimit(relayproto.MaxControlReadLimit)

	regCtx, regCancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer regCancel()

	nonce, err := relayproto.RandomHex(32)
	if err != nil {
		_ = ws.Close(websocket.StatusInternalError, "rand")
		return
	}
	serverTS := s.nowFn().Unix()
	chalBytes, _ := json.Marshal(relayproto.ControlMsg{
		Type:     "challenge",
		Nonce:    nonce,
		ServerTS: serverTS,
	})
	if err := ws.Write(regCtx, websocket.MessageText, chalBytes); err != nil {
		_ = ws.CloseNow()
		return
	}

	typ, raw, err := ws.Read(regCtx)
	if err != nil || typ != websocket.MessageText {
		_ = ws.Close(websocket.StatusPolicyViolation, "auth_timeout")
		return
	}
	var reg relayproto.ControlMsg
	if err := json.Unmarshal(raw, &reg); err != nil || reg.Type != "register" {
		_ = ws.Close(websocket.StatusPolicyViolation, "bad_register")
		return
	}
	if reg.NodeID != headerNodeID {
		s.recordAuthFail(clientIP, s.nowFn())
		_ = ws.Close(websocket.StatusPolicyViolation, "node_mismatch")
		return
	}
	pubRaw, err := base64.StdEncoding.DecodeString(reg.PubKey)
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		s.recordAuthFail(clientIP, s.nowFn())
		_ = ws.Close(websocket.StatusPolicyViolation, "bad_pubkey")
		return
	}
	sigRaw, err := base64.StdEncoding.DecodeString(reg.Sig)
	if err != nil || len(sigRaw) != ed25519.SignatureSize {
		s.recordAuthFail(clientIP, s.nowFn())
		_ = ws.Close(websocket.StatusPolicyViolation, "bad_sig")
		return
	}
	if relayproto.DeriveNodeID(ed25519.PublicKey(pubRaw)) != headerNodeID {
		s.recordAuthFail(clientIP, s.nowFn())
		_ = ws.Close(websocket.StatusPolicyViolation, "node_id_mismatch")
		return
	}
	regMsg := relayproto.BuildRegSignMessage(s.canonicalHostForReg(r), headerNodeID, nonce, serverTS)
	if !ed25519.Verify(ed25519.PublicKey(pubRaw), regMsg, sigRaw) {
		s.recordAuthFail(clientIP, s.nowFn())
		_ = ws.Close(websocket.StatusPolicyViolation, "sig_invalid")
		return
	}

	connCtx, connCancel := context.WithCancel(context.Background())
	node := &pcControlNode{
		nodeID:    headerNodeID,
		clientIP:  clientIP,
		ws:        ws,
		sendCh:    make(chan []byte, 16),
		ctx:       connCtx,
		cancel:    connCancel,
		createdAt: s.nowFn(),
	}

	// Register atomically; replace old control node if present, enforce MaxNodes & MaxNodesPerIP.
	var replaced *pcControlNode
	s.stateMu.Lock()
	if existing, ok := s.nodes[headerNodeID]; ok {
		if existing.clientIP != clientIP && s.ipNodes[clientIP] >= s.cfg.MaxNodesPerIP {
			s.stateMu.Unlock()
			connCancel()
			_ = ws.Close(relayproto.CloseBusy, "max_nodes_per_ip")
			return
		}
		replaced = existing
		if existing.clientIP != clientIP {
			if existing.clientIP != "" {
				s.ipNodes[existing.clientIP]--
				if s.ipNodes[existing.clientIP] <= 0 {
					delete(s.ipNodes, existing.clientIP)
				}
			}
			s.ipNodes[clientIP]++
		}
		s.nodes[headerNodeID] = node
	} else {
		if len(s.nodes) >= s.cfg.MaxNodes {
			s.stateMu.Unlock()
			connCancel()
			_ = ws.Close(relayproto.CloseBusy, "max_nodes")
			return
		}
		if s.ipNodes[clientIP] >= s.cfg.MaxNodesPerIP {
			s.stateMu.Unlock()
			connCancel()
			_ = ws.Close(relayproto.CloseBusy, "max_nodes_per_ip")
			return
		}
		s.nodes[headerNodeID] = node
		s.ipNodes[clientIP]++
	}
	s.recordNodeSeenLocked(headerNodeID, s.nowFn())
	if len(s.nodes) > s.peakNodes {
		s.peakNodes = len(s.nodes)
	}
	s.stateMu.Unlock()

	if replaced != nil {
		// Close old control conn asynchronously with a 1s hard deadline so a blackholed socket never leaks.
		go func(old *pcControlNode) {
			done := make(chan struct{})
			go func() {
				_ = old.ws.Close(relayproto.CloseReplaced, "replaced")
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(1 * time.Second):
				_ = old.ws.CloseNow()
			}
			old.cancel()
		}(replaced)
	}

	defer func() {
		connCancel()
		s.stateMu.Lock()
		// Pointer-equality guard prevents stale disconnect from deleting newer replacement node.
		if s.nodes[headerNodeID] == node {
			delete(s.nodes, headerNodeID)
			if node.clientIP != "" {
				s.ipNodes[node.clientIP]--
				if s.ipNodes[node.clientIP] <= 0 {
					delete(s.ipNodes, node.clientIP)
				}
			}
		}
		s.stateMu.Unlock()
		_ = ws.CloseNow()
	}()

	// Single-writer goroutine for this PC control connection.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-connCtx.Done():
				return
			case payload := <-node.sendCh:
				wctx, wcancel := context.WithTimeout(connCtx, 5*time.Second)
				werr := ws.Write(wctx, websocket.MessageText, payload)
				wcancel()
				if werr != nil {
					connCancel()
					return
				}
			}
		}
	}()

	regOK, _ := json.Marshal(relayproto.ControlMsg{
		Type:         "registered",
		NodeID:       headerNodeID,
		HeartbeatSec: 25,
	})
	select {
	case node.sendCh <- regOK:
	default:
		return
	}

	// Control read loop: expect application-layer JSON ping every 25s (75s read timeout).
	for {
		rctx, rcancel := context.WithTimeout(connCtx, 75*time.Second)
		mtyp, data, rerr := ws.Read(rctx)
		rcancel()
		if rerr != nil {
			break
		}
		if mtyp != websocket.MessageText {
			continue
		}
		var msg relayproto.ControlMsg
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.Type == "ping" {
			pong, _ := json.Marshal(relayproto.ControlMsg{Type: "pong", TS: msg.TS})
			select {
			case node.sendCh <- pong:
			default:
				// Writer congested; drop control connection.
				connCancel()
				<-writerDone
				return
			}
		}
	}
	connCancel()
	<-writerDone
}

func (s *RelayServer) handleMobileConnect(w http.ResponseWriter, r *http.Request, nodeID, clientIP string) {
	ws, err := acceptWS(w, r)
	if err != nil {
		return
	}
	ws.SetReadLimit(relayproto.MaxControlReadLimit)

	purpose := r.URL.Query().Get("purpose")
	if purpose != "pair" {
		purpose = "mux"
	}

	sessionID, err := relayproto.RandomHex(16)
	if err != nil {
		_ = ws.Close(websocket.StatusInternalError, "rand")
		return
	}

	// Atomically verify node online + all quotas (active + pending) and reserve pending slot.
	s.stateMu.Lock()
	node := s.nodes[nodeID]
	if node == nil {
		s.stateMu.Unlock()
		sendCtrlAndClose(ws, relayproto.ControlMsg{Type: "error", Code: "pc_offline"}, relayproto.ClosePCOffline, "pc_offline")
		return
	}
	if s.nodeActive[nodeID]+s.nodePending[nodeID] >= s.cfg.MaxSessionsPerNode ||
		s.nodePending[nodeID] >= s.cfg.MaxPendingPerNode ||
		s.ipPending[clientIP] >= s.cfg.MaxPendingPerIP ||
		s.totalActive+s.totalPending >= s.cfg.MaxSessions {
		s.stateMu.Unlock()
		sendCtrlAndClose(ws, relayproto.ControlMsg{Type: "error", Code: "busy"}, relayproto.CloseBusy, "busy")
		return
	}

	ps := &pendingSession{
		sessionID: sessionID,
		nodeID:    nodeID,
		clientIP:  clientIP,
		mobileWS:  ws,
		readyCh:   make(chan *websocket.Conn, 1),
	}
	s.nodePending[nodeID]++
	s.totalPending++
	s.ipPending[clientIP]++
	s.pending[sessionID] = ps

	incBytes, _ := json.Marshal(relayproto.ControlMsg{
		Type:      "incoming",
		SessionID: sessionID,
		Purpose:   purpose,
	})
	enqueued := false
	select {
	case node.sendCh <- incBytes:
		enqueued = true
	default:
	}
	if !enqueued {
		delete(s.pending, sessionID)
		s.decNodePendingLocked(nodeID)
		s.totalPending--
		s.decIPPendingLocked(clientIP)
		s.stateMu.Unlock()
		sendCtrlAndClose(ws, relayproto.ControlMsg{Type: "error", Code: "busy"}, relayproto.CloseBusy, "busy")
		return
	}

	ps.timer = time.AfterFunc(s.cfg.PendingTimeout, func() {
		s.expirePending(ps)
	})
	s.stateMu.Unlock()

	// Wait for PC to connect on /v1/data (NEVER start a cancellable Read on mobileWS here!).
	pcWS, ok := <-ps.readyCh
	if !ok || pcWS == nil {
		sendCtrlAndClose(ws, relayproto.ControlMsg{Type: "error", Code: "pc_timeout"}, relayproto.ClosePCOffline, "pc_timeout")
		return
	}

	// Ownership transferred to bridge; active slot already accounted for in handlePCData.
	s.bridgePair(nodeID, sessionID, ws, pcWS)
}

func (s *RelayServer) decIPPendingLocked(ip string) {
	if n := s.ipPending[ip]; n <= 1 {
		delete(s.ipPending, ip)
	} else {
		s.ipPending[ip] = n - 1
	}
}

func (s *RelayServer) decNodePendingLocked(nodeID string) {
	if n := s.nodePending[nodeID]; n <= 1 {
		delete(s.nodePending, nodeID)
	} else {
		s.nodePending[nodeID] = n - 1
	}
}

func (s *RelayServer) decNodeActiveLocked(nodeID string) {
	if n := s.nodeActive[nodeID]; n <= 1 {
		delete(s.nodeActive, nodeID)
	} else {
		s.nodeActive[nodeID] = n - 1
	}
}

func (s *RelayServer) expirePending(ps *pendingSession) {
	s.stateMu.Lock()
	if ps.claimed || ps.done {
		s.stateMu.Unlock()
		return
	}
	ps.done = true
	delete(s.pending, ps.sessionID)
	s.decNodePendingLocked(ps.nodeID)
	if s.totalPending > 0 {
		s.totalPending--
	}
	s.decIPPendingLocked(ps.clientIP)
	close(ps.readyCh)
	s.stateMu.Unlock()
}

func (s *RelayServer) handlePCData(w http.ResponseWriter, r *http.Request, headerNodeID, sessionID string) {
	ws, err := acceptWS(w, r)
	if err != nil {
		return
	}
	ws.SetReadLimit(relayproto.MaxControlReadLimit)

	// Atomically claim pending slot -> active slot.
	s.stateMu.Lock()
	ps := s.pending[sessionID]
	if ps == nil || ps.claimed || ps.done || ps.nodeID != headerNodeID {
		s.stateMu.Unlock()
		_ = ws.Close(websocket.StatusPolicyViolation, "invalid_session")
		return
	}
	ps.claimed = true
	ps.done = true
	if ps.timer != nil {
		ps.timer.Stop()
	}
	delete(s.pending, sessionID)
	s.decNodePendingLocked(ps.nodeID)
	s.nodeActive[ps.nodeID]++
	if s.totalPending > 0 {
		s.totalPending--
	}
	s.totalActive++
	s.totalSessions.Add(1)
	if s.totalActive > s.peakSessions {
		s.peakSessions = s.totalActive
	}
	s.decIPPendingLocked(ps.clientIP)
	s.stateMu.Unlock()

	// Hand pcWS to handleMobileConnect goroutine which owns the bridge lifecycle.
	ps.readyCh <- ws
	// Keep this HTTP handler alive until bridge finishes? No: coder/websocket hijacked conn lives independently!
	// Returning here is safe because websocket.Accept already hijacked the underlying net.Conn.
}

func sendCtrlAndClose(ws *websocket.Conn, msg relayproto.ControlMsg, code websocket.StatusCode, reason string) {
	b, _ := json.Marshal(msg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = ws.Write(ctx, websocket.MessageText, b)
	cancel()
	_ = ws.Close(code, reason)
}

func (s *RelayServer) bridgePair(nodeID, sessionID string, mobileWS, pcWS *websocket.Conn) {
	defer func() {
		s.stateMu.Lock()
		s.decNodeActiveLocked(nodeID)
		if s.totalActive > 0 {
			s.totalActive--
		}
		s.stateMu.Unlock()
		_ = mobileWS.CloseNow()
		_ = pcWS.CloseNow()
	}()

	readyBytes, _ := json.Marshal(relayproto.ControlMsg{
		Type:      "ready",
		SessionID: sessionID,
	})
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	errM := mobileWS.Write(wctx, websocket.MessageText, readyBytes)
	errP := pcWS.Write(wctx, websocket.MessageText, readyBytes)
	wcancel()
	if errM != nil || errP != nil {
		return
	}

	mobileWS.SetReadLimit(relayproto.MaxDataReadLimit)
	pcWS.SetReadLimit(relayproto.MaxDataReadLimit)

	// Long-lived session context (NEVER dial timeout context!).
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	defer sessionCancel()

	mConn := relayproto.NewChunkedConn(websocket.NetConn(sessionCtx, mobileWS, websocket.MessageBinary), relayproto.DataWriteChunkSize)
	pConn := relayproto.NewChunkedConn(websocket.NetConn(sessionCtx, pcWS, websocket.MessageBinary), relayproto.DataWriteChunkSize)

	var lastActive atomic.Int64
	lastActive.Store(s.nowFn().UnixNano())

	// Activity-aware idle watchdog (never interrupts active large downloads!).
	wdDone := make(chan struct{})
	go func() {
		defer close(wdDone)
		interval := s.cfg.IdleTimeout / 6
		if interval > 15*time.Second {
			interval = 15 * time.Second
		}
		if interval < 50*time.Millisecond {
			interval = 50 * time.Millisecond
		}
		tk := time.NewTicker(interval)
		defer tk.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-tk.C:
				last := time.Unix(0, lastActive.Load())
				if s.nowFn().Sub(last) > s.cfg.IdleTimeout {
					sessionCancel()
					return
				}
			}
		}
	}()

	copyDir := func(dst, src net.Conn) {
		bufPtr := s.bufPool.Get().(*[]byte)
		defer s.bufPool.Put(bufPtr)
		buf := *bufPtr
		for {
			n, rerr := src.Read(buf)
			if n > 0 {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					break
				}
				s.totalBytes.Add(int64(n))
				lastActive.Store(s.nowFn().UnixNano())
			}
			if rerr != nil {
				break
			}
		}
		sessionCancel()
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyDir(pConn, mConn)
	}()
	go func() {
		defer wg.Done()
		copyDir(mConn, pConn)
	}()
	wg.Wait()
	sessionCancel()
	<-wdDone
}

// limitedListener enforces global TCP connection limits and per-IP limits (exempting trusted proxy CIDRs).
type limitedListener struct {
	net.Listener
	maxTotal     int
	maxPerIP     int
	trustedCIDRs []netip.Prefix

	mu    sync.Mutex
	total int
	perIP map[string]int
}

func newLimitedListener(inner net.Listener, maxTotal, maxPerIP int, trustedCIDRs []netip.Prefix) *limitedListener {
	if maxTotal <= 0 {
		maxTotal = 512
	}
	if maxPerIP <= 0 {
		maxPerIP = 16
	}
	return &limitedListener{
		Listener:     inner,
		maxTotal:     maxTotal,
		maxPerIP:     maxPerIP,
		trustedCIDRs: trustedCIDRs,
		perIP:        make(map[string]int),
	}
}

func (l *limitedListener) isTrusted(ip netip.Addr) bool {
	if !ip.IsValid() || len(l.trustedCIDRs) == 0 {
		return false
	}
	ip = ip.Unmap()
	for _, p := range l.trustedCIDRs {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ipAddr := parseRemoteIP(c.RemoteAddr().String())
		exempt := l.isTrusted(ipAddr)
		ipKey := ipAddr.String()

		l.mu.Lock()
		if l.total >= l.maxTotal || (!exempt && l.perIP[ipKey] >= l.maxPerIP) {
			l.mu.Unlock()
			_ = c.Close()
			continue
		}
		l.total++
		if !exempt {
			l.perIP[ipKey]++
		}
		l.mu.Unlock()

		return &trackedConn{
			Conn:   c,
			parent: l,
			ipKey:  ipKey,
			exempt: exempt,
		}, nil
	}
}

type trackedConn struct {
	net.Conn
	parent *limitedListener
	ipKey  string
	exempt bool
	once   sync.Once
}

func (tc *trackedConn) Close() error {
	tc.once.Do(func() {
		l := tc.parent
		l.mu.Lock()
		if l.total > 0 {
			l.total--
		}
		if !tc.exempt {
			if n := l.perIP[tc.ipKey]; n <= 1 {
				delete(l.perIP, tc.ipKey)
			} else {
				l.perIP[tc.ipKey] = n - 1
			}
		}
		l.mu.Unlock()
	})
	return tc.Conn.Close()
}
