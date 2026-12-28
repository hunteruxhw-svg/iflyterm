package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
	"wt-mirror/internal/relayproto"
)

type relayDeviceCtxKeyType struct{}

var relayDeviceCtxKey = relayDeviceCtxKeyType{}

// RelayAuthContext is injected via ConnContext into requests arriving through a verified mTLS Relay stream.
type RelayAuthContext struct {
	DeviceID string
	DeviceFP string
}

// relayStreamAddr implements net.Addr for yamux streams arriving from Relay.
type relayStreamAddr struct {
	deviceID string
}

func (a relayStreamAddr) Network() string { return "relay-mtls" }
func (a relayStreamAddr) String() string  { return "relay://" + a.deviceID }

type relayStreamConn struct {
	net.Conn
	deviceID string
	deviceFP string
}

func (c *relayStreamConn) RemoteAddr() net.Addr {
	return relayStreamAddr{deviceID: c.deviceID}
}

// chanListener is a panic-safe net.Listener fed by accepted yamux streams.
type chanListener struct {
	connCh chan net.Conn
	done   chan struct{}
	once   sync.Once
}

func newChanListener(buf int) *chanListener {
	if buf <= 0 {
		buf = 64
	}
	return &chanListener{
		connCh: make(chan net.Conn, buf),
		done:   make(chan struct{}),
	}
}

func (l *chanListener) Enqueue(c net.Conn) bool {
	select {
	case <-l.done:
		_ = c.Close()
		return false
	case l.connCh <- c:
		return true
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case c := <-l.connCh:
		return c, nil
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() {
		close(l.done)
	})
	return nil
}

func (l *chanListener) Addr() net.Addr {
	return relayStreamAddr{deviceID: "listener"}
}

type activeRelaySession struct {
	deviceID  string
	deviceFP  string
	sess      *yamux.Session
	tlsConn   *tls.Conn
	outerWS   *websocket.Conn
	cancel    context.CancelFunc
	createdAt time.Time
}

func (s *activeRelaySession) closeAll() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.sess != nil {
		_ = s.sess.Close()
	}
	if s.tlsConn != nil {
		_ = s.tlsConn.Close()
	}
	if s.outerWS != nil {
		_ = s.outerWS.CloseNow()
	}
}

type activePairing struct {
	code        string
	createdAt   time.Time
	expiresAt   time.Time
	attempts    int
	maxAttempts int
	lastAttempt time.Time
	consumed    bool
	locked      bool
	pairedDev   *AuthorizedDevice
	doneCh      chan struct{}
	closeOnce   sync.Once
}

func (p *activePairing) finish() {
	p.closeOnce.Do(func() {
		close(p.doneCh)
	})
}

// RelayStatusSnapshot summarizes current PC Relay tunnel state.
type RelayStatusSnapshot struct {
	Enabled         bool      `json:"enabled"`
	Connected       bool      `json:"connected"`
	RelayURL        string    `json:"relay_url"`
	NodeID          string    `json:"node_id"`
	PCFP            string    `json:"pc_fp"`
	ActiveSessions  int       `json:"active_sessions"`
	DevicesCount    int       `json:"devices_count"`
	PairingActive   bool      `json:"pairing_active"`
	LastError       string    `json:"last_error,omitempty"`
	LastConnectedAt time.Time `json:"last_connected_at,omitempty"`
}

// PairStartResult is returned to CLI/Admin when creating an active pairing window.
type PairStartResult struct {
	PairURI   string    `json:"pair_uri"`
	RelayURL  string    `json:"relay_url"`
	NodeID    string    `json:"node_id"`
	PCFP      string    `json:"pc_fp"`
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	PCName    string    `json:"pc_name"`
}

// PairStatusResult reports the current status of the active pairing session.
type PairStatusResult struct {
	Active       bool              `json:"active"`
	Consumed     bool              `json:"consumed"`
	Locked       bool              `json:"locked"`
	Expired      bool              `json:"expired"`
	Attempts     int               `json:"attempts"`
	ExpiresAt    time.Time         `json:"expires_at,omitempty"`
	PairedDevice *AuthorizedDevice `json:"paired_device,omitempty"`
}

// RelayManager manages the PC-side Relay control WSS, incoming data mTLS/yamux sessions,
// pairing state machine, and device authorization/revocation with zero TOCTOU.
type RelayManager struct {
	id              *relayproto.Identity
	chanLn          *chanListener
	outerTLS        *tls.Config  // optional override for tests (e.g. self-signed test relay CA)
	outerHTTPClient *http.Client // reusable client when outerTLS != nil (avoids Transport leaks)
	dialSem         chan struct{}
	pcName          string
	maxTotal        int
	maxPerDev       int
	maxPairCon      int

	// authMu guards BOTH device whitelist AND activeSessions + pairing state (prevents revoke TOCTOU).
	authMu         sync.Mutex
	devices        map[string]*AuthorizedDevice // keyed by DeviceFP
	activeSessions map[string]map[*activeRelaySession]struct{}
	activeTotal    int
	pairSession    *activePairing
	pairActive     int
	pairActiveFPs  map[string]bool

	// Lifecycle & status mutex
	runMu           sync.Mutex
	cfg             RelayConfig
	runCtx          context.Context
	runCancel       context.CancelFunc
	connected       bool
	lastError       string
	lastConnectedAt time.Time
	regCh           chan struct{}
	stopWg          sync.WaitGroup
}

func NewRelayManager(id *relayproto.Identity, outerTLS *tls.Config) (*RelayManager, error) {
	if id == nil {
		var err error
		id, err = loadOrCreatePCIdentity()
		if err != nil {
			return nil, err
		}
	}
	var devs map[string]*AuthorizedDevice
	err := withRelayStoreLock(func() error {
		var lerr error
		devs, lerr = loadAuthorizedDevicesMapLocked()
		return lerr
	})
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	host = relayproto.SanitizeMetadata(host, 64)
	if host == "" {
		host = "iFlyTerm-PC"
	}
	var outerClient *http.Client
	if outerTLS != nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = outerTLS.Clone()
		outerClient = &http.Client{Transport: tr}
	}
	return &RelayManager{
		id:              id,
		chanLn:          newChanListener(64),
		outerTLS:        outerTLS,
		outerHTTPClient: outerClient,
		dialSem:         make(chan struct{}, 8),
		pcName:          host,
		maxTotal:        16,
		maxPerDev:       2,
		maxPairCon:      4,
		devices:         devs,
		activeSessions:  make(map[string]map[*activeRelaySession]struct{}),
		pairActiveFPs:   make(map[string]bool),
		regCh:           make(chan struct{}),
	}, nil
}

// Listener returns the net.Listener feeding verified Relay yamux streams into http.Server.
func (m *RelayManager) Listener() net.Listener {
	return m.chanLn
}

// Identity returns PC's Ed25519 identity.
func (m *RelayManager) Identity() *relayproto.Identity {
	return m.id
}

// IsDeviceAuthorized checks under authMu whether deviceFP is currently authorized and not revoked.
func (m *RelayManager) IsDeviceAuthorized(deviceFP string) bool {
	m.authMu.Lock()
	defer m.authMu.Unlock()
	return m.isAuthorizedLocked(deviceFP) != nil
}

func (m *RelayManager) isAuthorizedLocked(deviceFP string) *AuthorizedDevice {
	d := m.devices[deviceFP]
	if d == nil || d.Revoked {
		return nil
	}
	return d
}

// StartOrReload dynamically starts or restarts the Relay control loop with new config.
func (m *RelayManager) StartOrReload(cfg RelayConfig) {
	m.runMu.Lock()
	if m.runCancel != nil {
		m.runCancel()
		m.runCancel = nil
	}
	m.cfg = cfg
	m.connected = false
	m.lastError = ""
	m.regCh = make(chan struct{})
	if !cfg.Enabled || strings.TrimSpace(cfg.RelayURL) == "" {
		m.runMu.Unlock()
		m.closeAllActiveSessions()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.runCtx = ctx
	m.runCancel = cancel
	m.stopWg.Add(1)
	m.runMu.Unlock()

	go func() {
		defer m.stopWg.Done()
		m.controlLoop(ctx, cfg)
	}()
}

// WaitRegistered waits up to timeout for the control WSS to reach registered state.
func (m *RelayManager) WaitRegistered(timeout time.Duration) error {
	m.runMu.Lock()
	if m.connected {
		m.runMu.Unlock()
		return nil
	}
	ch := m.regCh
	m.runMu.Unlock()

	select {
	case <-ch:
		return nil
	case <-time.After(timeout):
		m.runMu.Lock()
		lastErr := m.lastError
		m.runMu.Unlock()
		if lastErr != "" {
			return fmt.Errorf("relay not connected: %s", lastErr)
		}
		return errors.New("timeout waiting for relay registration")
	}
}

// Stop gracefully shuts down the control loop, active sessions, and chanListener.
func (m *RelayManager) Stop() {
	m.runMu.Lock()
	if m.runCancel != nil {
		m.runCancel()
		m.runCancel = nil
	}
	m.connected = false
	m.runMu.Unlock()

	m.closeAllActiveSessions()
	_ = m.chanLn.Close()
	m.stopWg.Wait()
	if m.outerHTTPClient != nil {
		m.outerHTTPClient.CloseIdleConnections()
	}
}

func (m *RelayManager) closeAllActiveSessions() {
	m.authMu.Lock()
	var toClose []*activeRelaySession
	for fp, set := range m.activeSessions {
		for s := range set {
			toClose = append(toClose, s)
		}
		delete(m.activeSessions, fp)
	}
	m.activeTotal = 0
	m.authMu.Unlock()

	for _, s := range toClose {
		s.closeAll()
	}
}

func (m *RelayManager) Status() RelayStatusSnapshot {
	m.runMu.Lock()
	snap := RelayStatusSnapshot{
		Enabled:         m.cfg.Enabled,
		Connected:       m.connected,
		RelayURL:        m.cfg.RelayURL,
		NodeID:          m.id.NodeID,
		PCFP:            m.id.SPKIFP,
		LastError:       m.lastError,
		LastConnectedAt: m.lastConnectedAt,
	}
	m.runMu.Unlock()

	m.authMu.Lock()
	snap.ActiveSessions = m.activeTotal
	snap.DevicesCount = len(m.devices)
	if m.pairSession != nil && !m.pairSession.consumed && !m.pairSession.locked && time.Now().Before(m.pairSession.expiresAt) {
		snap.PairingActive = true
	}
	m.authMu.Unlock()
	return snap
}

func (m *RelayManager) ListDevices() []*AuthorizedDevice {
	m.authMu.Lock()
	defer m.authMu.Unlock()
	out := make([]*AuthorizedDevice, 0, len(m.devices))
	for _, d := range m.devices {
		cp := *d
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PairedAt.Before(out[j].PairedAt)
	})
	return out
}

// StartPairing atomically creates/replaces a short-lived 128-bit pairing session and returns the URI.
func (m *RelayManager) StartPairing(ttl time.Duration) (PairStartResult, error) {
	if ttl <= 0 || ttl > 30*time.Minute {
		ttl = 5 * time.Minute
	}
	m.runMu.Lock()
	cfg := m.cfg
	m.runMu.Unlock()
	if !cfg.Enabled || strings.TrimSpace(cfg.RelayURL) == "" {
		return PairStartResult{}, errors.New("relay not configured; pass --relay-url first")
	}

	code, err := relayproto.RandomHex(16) // 128-bit CSPRNG
	if err != nil {
		return PairStartResult{}, err
	}
	now := time.Now().UTC()
	exp := now.Add(ttl)

	ps := &activePairing{
		code:        code,
		createdAt:   now,
		expiresAt:   exp,
		maxAttempts: 5,
		doneCh:      make(chan struct{}),
	}

	m.authMu.Lock()
	if m.pairSession != nil {
		m.pairSession.finish()
	}
	m.pairSession = ps
	m.authMu.Unlock()

	q := url.Values{}
	q.Set("v", "1")
	q.Set("mode", "relay")
	q.Set("relay", cfg.RelayURL)
	q.Set("node", m.id.NodeID)
	q.Set("fp", m.id.SPKIFP)
	q.Set("code", code)
	if cfg.RelayToken != "" {
		q.Set("rt", cfg.RelayToken)
	}
	if m.pcName != "" {
		q.Set("name", m.pcName)
	}
	uri := "iflyterm://pair?" + q.Encode()
	return PairStartResult{
		PairURI:   uri,
		RelayURL:  cfg.RelayURL,
		NodeID:    m.id.NodeID,
		PCFP:      m.id.SPKIFP,
		Code:      code,
		ExpiresAt: exp,
		PCName:    m.pcName,
	}, nil
}

func (m *RelayManager) PairStatus() PairStatusResult {
	m.authMu.Lock()
	defer m.authMu.Unlock()
	ps := m.pairSession
	if ps == nil {
		return PairStatusResult{}
	}
	expired := time.Now().After(ps.expiresAt)
	active := !ps.consumed && !ps.locked && !expired
	res := PairStatusResult{
		Active:    active,
		Consumed:  ps.consumed,
		Locked:    ps.locked,
		Expired:   expired,
		Attempts:  ps.attempts,
		ExpiresAt: ps.expiresAt,
	}
	if ps.pairedDev != nil {
		cp := *ps.pairedDev
		res.PairedDevice = &cp
	}
	return res
}

// RevokeDevice marks device revoked in memory + disk and IMMEDIATELY terminates all active sessions for its DeviceFP.
func (m *RelayManager) RevokeDevice(idOrFP string) (*AuthorizedDevice, error) {
	q := strings.ToLower(strings.TrimSpace(idOrFP))
	if q == "" {
		return nil, errors.New("empty device id")
	}

	var target *AuthorizedDevice
	var toClose []*activeRelaySession

	m.authMu.Lock()
	for _, d := range m.devices {
		if strings.EqualFold(d.DeviceID, q) || d.DeviceFP == q || (len(q) >= 8 && strings.HasPrefix(d.DeviceFP, q)) {
			d.Revoked = true
			d.RevokedAt = time.Now().UTC()
			cp := *d
			target = &cp
			break
		}
	}
	if target == nil {
		m.authMu.Unlock()
		return nil, fmt.Errorf("device not found: %s", idOrFP)
	}

	// Persist under unified OS lock while holding authMu (single-writer guarantee).
	saveErr := withRelayStoreLock(func() error {
		return saveAuthorizedDevicesMapLocked(m.devices)
	})
	if saveErr != nil {
		m.authMu.Unlock()
		return nil, saveErr
	}

	// Detach every active session for this device_fp inside authMu (eliminates TOCTOU).
	if set := m.activeSessions[target.DeviceFP]; len(set) > 0 {
		for s := range set {
			toClose = append(toClose, s)
		}
		m.activeTotal -= len(set)
		if m.activeTotal < 0 {
			m.activeTotal = 0
		}
		delete(m.activeSessions, target.DeviceFP)
	}
	m.authMu.Unlock()

	for _, s := range toClose {
		s.closeAll()
	}
	return target, nil
}

func (m *RelayManager) dialOptions(hdr http.Header) *websocket.DialOptions {
	opts := &websocket.DialOptions{
		HTTPHeader:      hdr,
		CompressionMode: websocket.CompressionDisabled,
	}
	if m.outerHTTPClient != nil {
		opts.HTTPClient = m.outerHTTPClient
	}
	return opts
}

func (m *RelayManager) controlLoop(ctx context.Context, cfg RelayConfig) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		startedAt := time.Now().Round(0)
		replaced, wokeFromSleep, err := m.runControlOnce(ctx, cfg)
		if ctx.Err() != nil {
			return
		}
		m.runMu.Lock()
		if ctx.Err() == nil {
			m.connected = false
			if err != nil {
				m.lastError = err.Error()
			}
			m.regCh = make(chan struct{})
		}
		m.runMu.Unlock()

		if wokeFromSleep && !replaced {
			// Immediate 0-backoff reconnect after Windows sleep/resume probe failure.
			backoff = time.Second
			continue
		}

		if replaced {
			// Anti-kick-storm backoff on Close 4001 replaced
			fmt.Fprintf(os.Stderr, "[relay] WARNING: control connection replaced (4001) - check for duplicate PC identity!\n")
			backoff = 10*time.Second + time.Duration(rand.Int64N(int64(20*time.Second)))
		} else if time.Now().Round(0).Sub(startedAt) > 60*time.Second {
			backoff = time.Second
		} else {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
		// Add ±25% jitter
		jitter := time.Duration(float64(backoff) * (0.75 + rand.Float64()*0.5))
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter):
		}
	}
}

func (m *RelayManager) runControlOnce(ctx context.Context, cfg RelayConfig) (replaced bool, wokeFromSleep bool, err error) {
	wsURL, urlPath, err := relayproto.BuildRelayWSURL(cfg.RelayURL, relayproto.PathPC, "")
	if err != nil {
		return false, false, err
	}
	canonHost, err := relayproto.CanonicalHostFromURL(wsURL)
	if err != nil {
		return false, false, err
	}
	hdr := make(http.Header)
	if err := relayproto.SignEdgeHeaders(hdr, cfg.RelayToken, canonHost, http.MethodGet, urlPath, m.id.NodeID, "", time.Now()); err != nil {
		return false, false, err
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 10*time.Second)
	ws, _, err := websocket.Dial(dialCtx, wsURL, m.dialOptions(hdr))
	dialCancel()
	if err != nil {
		return false, false, err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(relayproto.MaxControlReadLimit)

	// 1. Challenge-response Ed25519 domain-bound registration
	regCtx, regCancel := context.WithTimeout(ctx, 8*time.Second)
	_, raw, err := ws.Read(regCtx)
	if err != nil {
		regCancel()
		return false, false, fmt.Errorf("read challenge: %w", err)
	}
	var chal relayproto.ControlMsg
	if err := json.Unmarshal(raw, &chal); err != nil || chal.Type != "challenge" {
		regCancel()
		return false, false, errors.New("unexpected challenge frame")
	}
	if !relayproto.IsLowerHex(chal.Nonce, 64) {
		regCancel()
		return false, false, errors.New("invalid challenge nonce format")
	}
	skew := time.Now().Unix() - chal.ServerTS
	if skew < -300 || skew > 300 {
		regCancel()
		return false, false, fmt.Errorf("relay clock skew too large: %ds", skew)
	}
	regMsg := relayproto.BuildRegSignMessage(canonHost, m.id.NodeID, chal.Nonce, chal.ServerTS)
	sig := ed25519.Sign(m.id.PrivateKey, regMsg)
	regBytes, _ := json.Marshal(relayproto.ControlMsg{
		Type:   "register",
		NodeID: m.id.NodeID,
		PubKey: base64.StdEncoding.EncodeToString(m.id.PublicKey),
		Sig:    base64.StdEncoding.EncodeToString(sig),
	})
	if err := ws.Write(regCtx, websocket.MessageText, regBytes); err != nil {
		regCancel()
		return false, false, fmt.Errorf("write register: %w", err)
	}
	_, raw2, err := ws.Read(regCtx)
	regCancel()
	if err != nil {
		return false, false, fmt.Errorf("read registered: %w", err)
	}
	var regOK relayproto.ControlMsg
	if err := json.Unmarshal(raw2, &regOK); err != nil || regOK.Type != "registered" {
		return false, false, errors.New("relay registration rejected")
	}

	m.runMu.Lock()
	if ctx.Err() != nil {
		m.runMu.Unlock()
		return false, false, ctx.Err()
	}
	m.connected = true
	m.lastError = ""
	m.lastConnectedAt = time.Now().UTC()
	select {
	case <-m.regCh:
	default:
		close(m.regCh)
	}
	m.runMu.Unlock()

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	// Heartbeat & Windows sleep/resume wall-clock detector (Round(0) strips monotonic clock!).
	pongCh := make(chan int64, 4)
	var wokeMu sync.Mutex
	wokeFlag := false
	go func() {
		prevWall := time.Now().Round(0)
		tk := time.NewTicker(25 * time.Second)
		defer tk.Stop()
		missed := 0
		for {
			select {
			case <-connCtx.Done():
				return
			case <-tk.C:
				nowWall := time.Now().Round(0)
				wallDelta := nowWall.Sub(prevWall)
				prevWall = nowWall
				if wallDelta > 45*time.Second {
					// System likely woke from Windows sleep; probe immediately and mark wokeFlag.
					wokeMu.Lock()
					wokeFlag = true
					wokeMu.Unlock()
					missed = 1
				}
				ts := time.Now().UnixMilli()
				pb, _ := json.Marshal(relayproto.ControlMsg{Type: "ping", TS: ts})
				wctx, wcancel := context.WithTimeout(connCtx, 5*time.Second)
				werr := ws.Write(wctx, websocket.MessageText, pb)
				wcancel()
				if werr != nil {
					connCancel()
					return
				}
				waitTimer := time.NewTimer(10 * time.Second)
				matched := false
			waitLoop:
				for {
					select {
					case gotTS := <-pongCh:
						if gotTS == ts {
							matched = true
							break waitLoop
						}
					case <-waitTimer.C:
						break waitLoop
					case <-connCtx.Done():
						waitTimer.Stop()
						return
					}
				}
				waitTimer.Stop()
				if matched {
					missed = 0
					wokeMu.Lock()
					wokeFlag = false
					wokeMu.Unlock()
				} else {
					missed++
					if missed >= 2 {
						connCancel()
						return
					}
				}
			}
		}
	}()

	for {
		mtyp, data, rerr := ws.Read(connCtx)
		if rerr != nil {
			wokeMu.Lock()
			woke := wokeFlag
			wokeMu.Unlock()
			if ctx.Err() != nil {
				// Graceful close
				_ = ws.Close(websocket.StatusNormalClosure, "shutdown")
				return false, false, ctx.Err()
			}
			return websocket.CloseStatus(rerr) == relayproto.CloseReplaced, woke, rerr
		}
		if mtyp != websocket.MessageText {
			continue
		}
		var msg relayproto.ControlMsg
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "pong":
			select {
			case pongCh <- msg.TS:
			default:
			}
		case "incoming":
			if !relayproto.IsLowerHex(msg.SessionID, 32) {
				continue
			}
			// Guard against malicious relay incoming flood via bounded semaphore (cap 8).
			// Semaphore is released as soon as dial + inner TLS 1.3 handshake finish (NOT held for yamux lifetime!).
			select {
			case m.dialSem <- struct{}{}:
				m.stopWg.Add(1)
				go func(sid string) {
					defer m.stopWg.Done()
					var relOnce sync.Once
					releaseSem := func() {
						relOnce.Do(func() { <-m.dialSem })
					}
					defer releaseSem()
					m.handleIncomingSession(ctx, cfg, sid, releaseSem)
				}(msg.SessionID)
			default:
			}
		}
	}
}

func (m *RelayManager) handleIncomingSession(parentCtx context.Context, cfg RelayConfig, sessionID string, releaseDialSem func()) {
	wsURL, urlPath, err := relayproto.BuildRelayWSURL(cfg.RelayURL, relayproto.PathData, "session="+sessionID)
	if err != nil {
		return
	}
	canonHost, err := relayproto.CanonicalHostFromURL(wsURL)
	if err != nil {
		return
	}
	hdr := make(http.Header)
	if err := relayproto.SignEdgeHeaders(hdr, cfg.RelayToken, canonHost, http.MethodGet, urlPath, m.id.NodeID, "session="+sessionID, time.Now()); err != nil {
		return
	}

	// Hard 10s budget for outer dial + ready + inner TLS 1.3 handshake.
	hsCtx, hsCancel := context.WithTimeout(parentCtx, 10*time.Second)
	ws, _, err := websocket.Dial(hsCtx, wsURL, m.dialOptions(hdr))
	if err != nil {
		hsCancel()
		return
	}
	ws.SetReadLimit(relayproto.MaxControlReadLimit)
	_, raw, err := ws.Read(hsCtx)
	if err != nil {
		hsCancel()
		_ = ws.CloseNow()
		return
	}
	var ready relayproto.ControlMsg
	if json.Unmarshal(raw, &ready) != nil || ready.Type != "ready" {
		hsCancel()
		_ = ws.CloseNow()
		return
	}
	hsCancel()

	ws.SetReadLimit(relayproto.MaxDataReadLimit)
	// Long-lived session context (NEVER hsCtx!).
	connCtx, connCancel := context.WithCancel(parentCtx)
	rawConn := relayproto.NewChunkedConn(websocket.NetConn(connCtx, ws, websocket.MessageBinary), relayproto.DataWriteChunkSize)

	var peerFP string
	var peerDevID string

	tlsCfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		Certificates:           []tls.Certificate{m.id.Cert},
		ClientAuth:             tls.RequireAnyClientCert,
		NextProtos:             []string{relayproto.ALPNMux, relayproto.ALPNPair},
		VerifyConnection: func(cs tls.ConnectionState) error {
			fp, verr := relayproto.VerifyPeerSPKI(cs, "", "")
			if verr != nil {
				return verr
			}
			switch cs.NegotiatedProtocol {
			case relayproto.ALPNMux:
				m.authMu.Lock()
				dev := m.isAuthorizedLocked(fp)
				m.authMu.Unlock()
				if dev == nil {
					return errors.New("device not authorized or revoked")
				}
				peerFP = fp
				peerDevID = dev.DeviceID
				return nil
			case relayproto.ALPNPair:
				m.authMu.Lock()
				ps := m.pairSession
				ok := ps != nil && !ps.consumed && !ps.locked && time.Now().Before(ps.expiresAt) && m.pairActive < m.maxPairCon
				m.authMu.Unlock()
				if !ok {
					return errors.New("no active pairing session")
				}
				peerFP = fp
				return nil
			default:
				return fmt.Errorf("unsupported ALPN: %q", cs.NegotiatedProtocol)
			}
		},
	}

	tlsConn := tls.Server(rawConn, tlsCfg)
	_ = tlsConn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tlsConn.HandshakeContext(connCtx); err != nil {
		connCancel()
		_ = tlsConn.Close()
		_ = ws.CloseNow()
		return
	}
	_ = tlsConn.SetDeadline(time.Time{})

	// Dial + inner TLS 1.3 handshake completed: release concurrent-handshake semaphore BEFORE entering long-lived session.
	if releaseDialSem != nil {
		releaseDialSem()
	}

	alpn := tlsConn.ConnectionState().NegotiatedProtocol
	if alpn == relayproto.ALPNPair {
		m.handlePairConn(tlsConn, ws, connCancel, peerFP)
		return
	}
	if alpn == relayproto.ALPNMux {
		m.handleMuxConn(tlsConn, ws, connCancel, peerFP, peerDevID)
		return
	}
	connCancel()
	_ = tlsConn.Close()
	_ = ws.CloseNow()
}

func (m *RelayManager) handlePairConn(tlsConn *tls.Conn, ws *websocket.Conn, cancel context.CancelFunc, deviceFP string) {
	defer func() {
		cancel()
		_ = tlsConn.Close()
		_ = ws.CloseNow()
	}()

	m.authMu.Lock()
	if m.pairActive >= m.maxPairCon || m.pairActiveFPs[deviceFP] {
		m.authMu.Unlock()
		return
	}
	m.pairActive++
	m.pairActiveFPs[deviceFP] = true
	m.authMu.Unlock()
	defer func() {
		m.authMu.Lock()
		if m.pairActive > 0 {
			m.pairActive--
		}
		delete(m.pairActiveFPs, deviceFP)
		m.authMu.Unlock()
	}()

	_ = tlsConn.SetDeadline(time.Now().Add(3 * time.Second))
	var req relayproto.PairReq
	if err := relayproto.ReadLenJSON(tlsConn, &req, relayproto.MaxPairFrameSize); err != nil {
		return
	}

	cs := tlsConn.ConnectionState()
	cb, err := cs.ExportKeyingMaterial(relayproto.PairCBLabel, nil, 32)
	if err != nil {
		_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairResp{
			OK: false, ErrorCode: "internal_error", Message: "密钥导出失败",
		}, relayproto.MaxPairFrameSize)
		return
	}

	// Evaluate pairing atomically under authMu.
	m.authMu.Lock()
	ps := m.pairSession
	now := time.Now().UTC()
	if ps == nil {
		m.authMu.Unlock()
		_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairResp{
			OK: false, ErrorCode: "no_active_pairing", Message: "当前无活跃配对会话",
		}, relayproto.MaxPairFrameSize)
		return
	}
	if ps.consumed || ps.locked {
		code := "locked"
		if ps.consumed {
			code = "expired"
		}
		m.authMu.Unlock()
		_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairResp{
			OK: false, ErrorCode: code, Message: "配对码已失效或已锁定",
		}, relayproto.MaxPairFrameSize)
		return
	}
	if now.After(ps.expiresAt) {
		ps.finish()
		m.authMu.Unlock()
		_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairResp{
			OK: false, ErrorCode: "expired", Message: "配对码已过期",
		}, relayproto.MaxPairFrameSize)
		return
	}
	// Rate-limit 1 attempt/sec on the pairing session
	if !ps.lastAttempt.IsZero() && now.Sub(ps.lastAttempt) < time.Second {
		m.authMu.Unlock()
		_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairResp{
			OK: false, ErrorCode: "rate_limited", Message: "尝试过于频繁，请稍后重试",
		}, relayproto.MaxPairFrameSize)
		return
	}
	ps.lastAttempt = now

	if req.Version != 1 || !relayproto.VerifyPairProof(req.Proof, ps.code, cb, m.id.SPKIFP, deviceFP) {
		ps.attempts++
		errCode := "invalid_code"
		errMsg := "配对码无效"
		if ps.attempts >= ps.maxAttempts {
			ps.locked = true
			ps.finish()
			errCode = "locked"
			errMsg = "错误次数过多，本次配对码已作废，请在电脑重新生成"
		}
		m.authMu.Unlock()
		_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairResp{
			OK: false, ErrorCode: errCode, Message: errMsg,
		}, relayproto.MaxPairFrameSize)
		return
	}

	// Proof verified! Immediately consume pair code and upsert device keyed by device_fp.
	prevDev, hadPrev := m.devices[deviceFP]
	devRand, _ := relayproto.RandomHex(4)
	devName := relayproto.SanitizeMetadata(req.DeviceName, 64)
	if devName == "" {
		devName = "Android Device"
	}
	dev := &AuthorizedDevice{
		DeviceID:    "dev_" + devRand,
		DeviceFP:    deviceFP,
		DeviceName:  devName,
		DeviceModel: relayproto.SanitizeMetadata(req.DeviceModel, 64),
		AppVersion:  relayproto.SanitizeMetadata(req.AppVersion, 32),
		PairedAt:    now,
		LastSeen:    now,
		Revoked:     false,
	}
	m.devices[deviceFP] = dev
	saveErr := withRelayStoreLock(func() error {
		return saveAuthorizedDevicesMapLocked(m.devices)
	})
	if saveErr != nil {
		if hadPrev {
			m.devices[deviceFP] = prevDev
		} else {
			delete(m.devices, deviceFP)
		}
		m.authMu.Unlock()
		_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairResp{
			OK: false, ErrorCode: "persist_failed", Message: "保存授权设备失败",
		}, relayproto.MaxPairFrameSize)
		return
	}
	ps.consumed = true
	cp := *dev
	ps.pairedDev = &cp
	ps.finish()
	m.authMu.Unlock()

	_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairResp{
		OK:       true,
		DeviceID: dev.DeviceID,
		PCName:   m.pcName,
		DeviceFP: deviceFP,
	}, relayproto.MaxPairFrameSize)
}

func (m *RelayManager) handleMuxConn(tlsConn *tls.Conn, ws *websocket.Conn, cancel context.CancelFunc, deviceFP, deviceID string) {
	sess, err := yamux.Server(tlsConn, relayproto.DefaultYamuxConfig())
	if err != nil {
		cancel()
		_ = tlsConn.Close()
		_ = ws.CloseNow()
		return
	}

	as := &activeRelaySession{
		deviceID:  deviceID,
		deviceFP:  deviceFP,
		sess:      sess,
		tlsConn:   tlsConn,
		outerWS:   ws,
		cancel:    cancel,
		createdAt: time.Now(),
	}

	// Atomic post-handshake re-check + registration under authMu (eliminates revoke TOCTOU!).
	var evicted []*activeRelaySession
	m.authMu.Lock()
	dev := m.isAuthorizedLocked(deviceFP)
	if dev == nil {
		m.authMu.Unlock()
		as.closeAll()
		return
	}
	dev.LastSeen = time.Now().UTC()
	as.deviceID = dev.DeviceID

	if m.activeTotal >= m.maxTotal {
		m.authMu.Unlock()
		as.closeAll()
		return
	}
	set := m.activeSessions[deviceFP]
	if set == nil {
		set = make(map[*activeRelaySession]struct{})
		m.activeSessions[deviceFP] = set
	}
	// Per-device session cap (maxPerDev = 2): evict oldest session if exceeded.
	for len(set) >= m.maxPerDev {
		var oldest *activeRelaySession
		for s := range set {
			if oldest == nil || s.createdAt.Before(oldest.createdAt) {
				oldest = s
			}
		}
		if oldest == nil {
			break
		}
		delete(set, oldest)
		m.activeTotal--
		evicted = append(evicted, oldest)
	}
	set[as] = struct{}{}
	m.activeTotal++
	m.authMu.Unlock()

	for _, old := range evicted {
		old.closeAll()
	}

	defer func() {
		m.authMu.Lock()
		if curSet := m.activeSessions[deviceFP]; curSet != nil {
			if _, ok := curSet[as]; ok {
				delete(curSet, as)
				if m.activeTotal > 0 {
					m.activeTotal--
				}
			}
			if len(curSet) == 0 {
				delete(m.activeSessions, deviceFP)
			}
		}
		m.authMu.Unlock()
		as.closeAll()
	}()

	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			return
		}
		rc := &relayStreamConn{
			Conn:     stream,
			deviceID: as.deviceID,
			deviceFP: deviceFP,
		}
		if !m.chanLn.Enqueue(rc) {
			return
		}
	}
}

// RelayAuthFromContext extracts verified RelayAuthContext if the request arrived via Relay mTLS.
func RelayAuthFromContext(ctx context.Context) (RelayAuthContext, bool) {
	v, ok := ctx.Value(relayDeviceCtxKey).(RelayAuthContext)
	return v, ok
}

// InjectRelayConnContext is used as http.Server.ConnContext on relayHttpSrv.
func InjectRelayConnContext(ctx context.Context, c net.Conn) context.Context {
	if rc, ok := c.(*relayStreamConn); ok {
		return context.WithValue(ctx, relayDeviceCtxKey, RelayAuthContext{
			DeviceID: rc.deviceID,
			DeviceFP: rc.deviceFP,
		})
	}
	return ctx
}

// ReadFromDummy satisfies unused io import guard if needed.
var _ = io.EOF
