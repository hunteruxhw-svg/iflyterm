package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"wt-mirror/internal/relayproto"
)

func dialSignedWS(ctx context.Context, baseHTTPURL, path, rawQuery, token, nodeID, sessionID, hostOverride string) (*websocket.Conn, *http.Response, error) {
	u, err := url.Parse(baseHTTPURL)
	if err != nil {
		return nil, nil, err
	}
	u.Scheme = "ws"
	u.Path = path
	u.RawQuery = rawQuery
	signHost := hostOverride
	if signHost == "" {
		signHost = u.Host
	}
	actionParam := ""
	switch path {
	case relayproto.PathData:
		if sessionID != "" {
			actionParam = "session=" + sessionID
		}
	case relayproto.PathConnect:
		if strings.Contains(rawQuery, "purpose=pair") {
			actionParam = "purpose=pair"
		} else {
			actionParam = "purpose=mux"
		}
	}
	hdr := make(http.Header)
	if err := relayproto.SignEdgeHeaders(hdr, token, signHost, http.MethodGet, path, nodeID, actionParam, time.Now()); err != nil {
		return nil, nil, err
	}
	opts := &websocket.DialOptions{
		HTTPHeader:      hdr,
		CompressionMode: websocket.CompressionDisabled,
	}
	if hostOverride != "" {
		opts.Host = hostOverride
	}
	return websocket.Dial(ctx, u.String(), opts)
}

func registerPCNode(t *testing.T, ctx context.Context, baseURL, token string, id *relayproto.Identity, hostForSign string) *websocket.Conn {
	t.Helper()
	ws, _, err := dialSignedWS(ctx, baseURL, relayproto.PathPC, "", token, id.NodeID, "", hostForSign)
	if err != nil {
		t.Fatalf("dial /v1/pc: %v", err)
	}
	_, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chal relayproto.ControlMsg
	if err := json.Unmarshal(raw, &chal); err != nil || chal.Type != "challenge" {
		t.Fatalf("unexpected challenge: %s err=%v", string(raw), err)
	}
	if hostForSign == "" {
		u, _ := url.Parse(baseURL)
		hostForSign = u.Host
	}
	msg := relayproto.BuildRegSignMessage(hostForSign, id.NodeID, chal.Nonce, chal.ServerTS)
	sig := ed25519.Sign(id.PrivateKey, msg)
	regBytes, _ := json.Marshal(relayproto.ControlMsg{
		Type:   "register",
		NodeID: id.NodeID,
		PubKey: base64.StdEncoding.EncodeToString(id.PublicKey),
		Sig:    base64.StdEncoding.EncodeToString(sig),
	})
	if err := ws.Write(ctx, websocket.MessageText, regBytes); err != nil {
		t.Fatalf("write register: %v", err)
	}
	_, raw2, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read registered: %v", err)
	}
	var regOK relayproto.ControlMsg
	if err := json.Unmarshal(raw2, &regOK); err != nil || regOK.Type != "registered" {
		t.Fatalf("expected registered, got %s", string(raw2))
	}
	return ws
}

func TestEdgeAuthSilent404AndReplayFailClosed(t *testing.T) {
	token := "0123456789abcdef0123456789abcdef"
	srv := NewRelayServer(ServerConfig{
		PublicHost:      "relay.example.com",
		Tokens:          []string{token},
		MaxNonceEntries: 2,
		MaxAuthFails:    3,
		BanDuration:     time.Minute,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	nodeID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	// 1. Unknown path -> silent 404 + Connection: close
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || len(body) != 0 {
		t.Fatalf("want silent 404, got %d body=%q", resp.StatusCode, string(body))
	}

	// 2. Host mismatch -> silent 404 (blocks IP scan & Host spoofing)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+relayproto.PathPC, nil)
	req.Host = "evil.example.com"
	_ = relayproto.SignEdgeHeaders(req.Header, token, req.Host, http.MethodGet, relayproto.PathPC, nodeID, "", time.Now())
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on wrong host, got %d", resp2.StatusCode)
	}

	// 3. Bad signature must NOT pollute nonce table (verify sig BEFORE inserting nonce)
	fixedNonce := "11111111111111111111111111111111"
	nowTS := time.Now().Unix()
	reqBad, _ := http.NewRequest(http.MethodGet, ts.URL+relayproto.PathConnect, nil)
	reqBad.Host = "relay.example.com"
	reqBad.Header.Set(relayproto.HeaderNode, nodeID)
	reqBad.Header.Set(relayproto.HeaderTs, "1700000000") // expired
	reqBad.Header.Set(relayproto.HeaderNonce, fixedNonce)
	reqBad.Header.Set(relayproto.HeaderSig, strings.Repeat("0", 64))
	rBad, _ := http.DefaultClient.Do(reqBad)
	rBad.Body.Close()
	if rBad.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404 on bad sig, got %d", rBad.StatusCode)
	}
	// Nonce should still be unused!
	if !srv.checkAndInsertNonce(fixedNonce, time.Unix(nowTS, 0)) {
		t.Fatal("failed auth polluted nonce table!")
	}
	// Replay same nonce must fail
	if srv.checkAndInsertNonce(fixedNonce, time.Unix(nowTS, 0)) {
		t.Fatal("replayed nonce was accepted!")
	}
	// Table has max 2 entries; insert 2nd valid nonce -> ok, 3rd -> fail-closed!
	if !srv.checkAndInsertNonce("22222222222222222222222222222222", time.Unix(nowTS, 0)) {
		t.Fatal("2nd nonce should succeed")
	}
	if srv.checkAndInsertNonce("33333333333333333333333333333333", time.Unix(nowTS, 0)) {
		t.Fatal("nonce table must fail-closed when full of unexpired entries")
	}
}

func TestMultiTokenRotationAndReloadSafety(t *testing.T) {
	dir := t.TempDir()
	tf := filepath.Join(dir, "relay.token")
	tok1 := "aaaaaaaaaaaaaaaa1111111111111111"
	tok2 := "bbbbbbbbbbbbbbbb2222222222222222"
	if err := os.WriteFile(tf, []byte("# comment\n"+tok1+"\n\n"+tok2+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	toks, err := loadTokensFromFile(tf)
	if err != nil || len(toks) != 2 {
		t.Fatalf("loadTokensFromFile got %v err=%v", toks, err)
	}

	srv := NewRelayServer(ServerConfig{Tokens: toks})
	// Invalid empty reload must fail and preserve previous tokens
	if err := srv.SetTokens([]string{"", "short"}); err == nil {
		t.Fatal("expected error when reloading empty/short tokens")
	}
	if len(srv.getTokens()) != 2 {
		t.Fatalf("previous tokens should be preserved, got %d", len(srv.getTokens()))
	}
}

func TestDomainBoundRegAndPointerSafeReplace(t *testing.T) {
	token := "0123456789abcdef0123456789abcdef"
	srv := NewRelayServer(ServerConfig{
		PublicHost: "relay-b.example.com",
		Tokens:     []string{token},
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	id, err := relayproto.GenerateIdentity("pc")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Cross-relay reflection attempt: PC signs for "relay-a.example.com", attacker forwards to "relay-b.example.com"
	wsRefl, _, err := dialSignedWS(ctx, ts.URL, relayproto.PathPC, "", token, id.NodeID, "", "relay-b.example.com")
	if err != nil {
		t.Fatal(err)
	}
	_, raw, _ := wsRefl.Read(ctx)
	var chal relayproto.ControlMsg
	_ = json.Unmarshal(raw, &chal)
	badMsg := relayproto.BuildRegSignMessage("relay-a.example.com", id.NodeID, chal.Nonce, chal.ServerTS)
	badReg, _ := json.Marshal(relayproto.ControlMsg{
		Type:   "register",
		NodeID: id.NodeID,
		PubKey: base64.StdEncoding.EncodeToString(id.PublicKey),
		Sig:    base64.StdEncoding.EncodeToString(ed25519.Sign(id.PrivateKey, badMsg)),
	})
	_ = wsRefl.Write(ctx, websocket.MessageText, badReg)
	_, _, rerr := wsRefl.Read(ctx)
	if rerr == nil {
		t.Fatal("cross-relay reflection signature should be rejected")
	}
	_ = wsRefl.CloseNow()

	// Legitimate C1 registers, then C2 replaces C1; C1 closing must NOT delete C2!
	c1 := registerPCNode(t, ctx, ts.URL, token, id, "relay-b.example.com")
	c2 := registerPCNode(t, ctx, ts.URL, token, id, "relay-b.example.com")
	defer c2.CloseNow()

	// C1 should receive CloseReplaced (4001)
	_, _, c1Err := c1.Read(ctx)
	if websocket.CloseStatus(c1Err) != relayproto.CloseReplaced {
		t.Fatalf("expected C1 closed with 4001 replaced, got %v", c1Err)
	}
	_ = c1.CloseNow()
	time.Sleep(80 * time.Millisecond)

	nodes, _, _ := srv.Stats()
	if nodes != 1 {
		t.Fatalf("expected 1 registered node (C2 preserved), got %d", nodes)
	}

	// Verify JSON ping/pong on C2
	pingBytes, _ := json.Marshal(relayproto.ControlMsg{Type: "ping", TS: 12345})
	if err := c2.Write(ctx, websocket.MessageText, pingBytes); err != nil {
		t.Fatal(err)
	}
	_, pongRaw, err := c2.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pong relayproto.ControlMsg
	if json.Unmarshal(pongRaw, &pong) != nil || pong.Type != "pong" || pong.TS != 12345 {
		t.Fatalf("unexpected pong: %s", string(pongRaw))
	}
}

func TestBridgeStreamingActiveNotKilledAndIdleTimeout(t *testing.T) {
	token := "0123456789abcdef0123456789abcdef"
	srv := NewRelayServer(ServerConfig{
		Tokens:         []string{token},
		IdleTimeout:    400 * time.Millisecond,
		PendingTimeout: 2 * time.Second,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	id, _ := relayproto.GenerateIdentity("pc")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pcCtrl := registerPCNode(t, ctx, ts.URL, token, id, "")
	defer pcCtrl.CloseNow()

	// PC control handler responds to incoming by dialing /v1/data
	pcDataCh := make(chan *websocket.Conn, 1)
	go func() {
		for {
			_, raw, err := pcCtrl.Read(ctx)
			if err != nil {
				return
			}
			var msg relayproto.ControlMsg
			if json.Unmarshal(raw, &msg) == nil && msg.Type == "incoming" {
				dws, _, derr := dialSignedWS(ctx, ts.URL, relayproto.PathData, "session="+msg.SessionID, token, id.NodeID, msg.SessionID, "")
				if derr == nil {
					pcDataCh <- dws
				}
			}
		}
	}()

	mobWS, _, err := dialSignedWS(ctx, ts.URL, relayproto.PathConnect, "purpose=mux", token, id.NodeID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer mobWS.CloseNow()
	pcWS := <-pcDataCh
	defer pcWS.CloseNow()

	// Both read ready frame
	_, mr, err := mobWS.Read(ctx)
	if err != nil || !strings.Contains(string(mr), `"ready"`) {
		t.Fatalf("mobile ready: %s err=%v", string(mr), err)
	}
	_, pr, err := pcWS.Read(ctx)
	if err != nil || !strings.Contains(string(pr), `"ready"`) {
		t.Fatalf("pc ready: %s err=%v", string(pr), err)
	}

	mobWS.SetReadLimit(relayproto.MaxDataReadLimit)
	pcWS.SetReadLimit(relayproto.MaxDataReadLimit)
	mConn := relayproto.NewChunkedConn(websocket.NetConn(ctx, mobWS, websocket.MessageBinary), relayproto.DataWriteChunkSize)
	pConn := relayproto.NewChunkedConn(websocket.NetConn(ctx, pcWS, websocket.MessageBinary), relayproto.DataWriteChunkSize)

	// Stream across 600ms (> 400ms IdleTimeout) in chunks to prove active download is NOT killed.
	payload := make([]byte, 80*1024) // > 64 KiB tests ChunkedConn splitting too
	_, _ = rand.Read(payload)
	var wg sync.WaitGroup
	wg.Add(1)
	var recv []byte
	go func() {
		defer wg.Done()
		buf := make([]byte, len(payload))
		for i := 0; i < 4; i++ {
			if _, err := io.ReadFull(pConn, buf); err != nil {
				t.Errorf("read chunk %d: %v", i, err)
				return
			}
			recv = append(recv, buf...)
		}
	}()
	for i := 0; i < 4; i++ {
		if _, err := mConn.Write(payload); err != nil {
			t.Fatalf("write chunk %d: %v", i, err)
		}
		time.Sleep(160 * time.Millisecond)
	}
	wg.Wait()
	if len(recv) != 4*len(payload) || !bytes.Equal(recv[:len(payload)], payload) {
		t.Fatalf("streamed payload mismatch: got %d bytes", len(recv))
	}

	// Now go truly idle for > 400ms and confirm watchdog cleanly closes bridge & decrements active count to 0.
	time.Sleep(650 * time.Millisecond)
	var b [1]byte
	if _, err := pConn.Read(b[:]); err == nil {
		t.Fatal("expected idle bridge to be closed by watchdog")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, pend, act := srv.Stats()
		if pend == 0 && act == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, pend, act := srv.Stats()
	t.Fatalf("expected 0 pending/active after idle close, got pending=%d active=%d", pend, act)
}

func TestLimitedListenerTrustedProxyExempt(t *testing.T) {
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer rawLn.Close()

	// Trusted 127.0.0.1/32 should NOT be capped at maxPerIP=2 (only capped at maxTotal=5)
	pfx := netip.MustParsePrefix("127.0.0.1/32")
	ll := newLimitedListener(rawLn, 5, 2, []netip.Prefix{pfx})

	accepted := make([]net.Conn, 0, 4)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for i := 0; i < 4; i++ {
			c, err := ll.Accept()
			if err != nil {
				return
			}
			accepted = append(accepted, c)
		}
	}()

	var clients []net.Conn
	for i := 0; i < 4; i++ {
		c, err := net.Dial("tcp", rawLn.Addr().String())
		if err != nil {
			t.Fatalf("trusted proxy dial %d failed: %v", i, err)
		}
		clients = append(clients, c)
	}
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for 4 trusted proxy connections to be accepted")
	}
	if len(accepted) != 4 {
		t.Fatalf("expected 4 accepted trusted connections, got %d", len(accepted))
	}
	for _, c := range clients {
		_ = c.Close()
	}
	for _, c := range accepted {
		_ = c.Close()
	}
}

func TestExtractClientIPRightMostUntrustedXFF(t *testing.T) {
	srv := NewRelayServer(ServerConfig{
		TrustedProxyCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("10.0.0.0/8")},
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/pc", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("X-Forwarded-For", "1.1.1.1, 203.0.113.9, 10.0.0.5")
	if got := srv.extractClientIP(req); got != "203.0.113.9" {
		t.Fatalf("want right-most untrusted 203.0.113.9, got %s", got)
	}

	// Untrusted direct caller cannot spoof XFF
	req2 := httptest.NewRequest(http.MethodGet, "/v1/pc", nil)
	req2.RemoteAddr = "198.51.100.7:12345"
	req2.Header.Set("X-Forwarded-For", "8.8.8.8")
	if got := srv.extractClientIP(req2); got != "198.51.100.7" {
		t.Fatalf("untrusted caller spoofed XFF: got %s", got)
	}
}
