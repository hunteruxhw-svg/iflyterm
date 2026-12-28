package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"wt-mirror/internal/relaydir"
	"wt-mirror/internal/relayproto"
)

func makeTestPassport(t *testing.T, issuerPriv ed25519.PrivateKey, sub, tier, scope, bindNode, jti string, maxHosts int, iat, exp int64) string {
	t.Helper()
	tok, _, err := relayproto.IssuePassport(issuerPriv, relayproto.PassportPayload{
		V:        1,
		Kid:      "k1",
		JTI:      jti,
		Sub:      sub,
		Tier:     tier,
		Scope:    scope,
		BindNode: bindNode,
		MaxHosts: maxHosts,
		IAT:      iat,
		EXP:      exp,
	}, nil)
	if err != nil {
		t.Fatalf("IssuePassport: %v", err)
	}
	return tok
}

func registerPCV2(t *testing.T, ctx context.Context, baseURL, token string, id *relayproto.Identity, hostForSign, hostLabel string, rebind bool) (*websocket.Conn, relayproto.ControlMsg, websocket.StatusCode) {
	t.Helper()
	ws, resp, err := dialSignedWS(ctx, baseURL, relayproto.PathPC, "", token, id.NodeID, "", hostForSign)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("dial /v1/pc failed (http=%d): %v", code, err)
	}
	_, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chal relayproto.ControlMsg
	if err := json.Unmarshal(raw, &chal); err != nil || chal.Type != "challenge" {
		t.Fatalf("unexpected challenge: %s err=%v", string(raw), err)
	}
	signHost := hostForSign
	if signHost == "" {
		u, _ := url.Parse(baseURL)
		signHost = u.Host
	}
	msg := relayproto.BuildRegSignMessageV2(signHost, id.NodeID, chal.Nonce, chal.ServerTS, rebind)
	sig := ed25519.Sign(id.PrivateKey, msg)
	regBytes, _ := json.Marshal(relayproto.ControlMsg{
		Type:      "register",
		NodeID:    id.NodeID,
		PubKey:    base64.StdEncoding.EncodeToString(id.PublicKey),
		Sig:       base64.StdEncoding.EncodeToString(sig),
		RegVer:    2,
		Rebind:    rebind,
		HostLabel: hostLabel,
	})
	if err := ws.Write(ctx, websocket.MessageText, regBytes); err != nil {
		t.Fatalf("write register: %v", err)
	}
	_, raw2, err := ws.Read(ctx)
	if err != nil {
		return nil, relayproto.ControlMsg{}, websocket.CloseStatus(err)
	}
	var res relayproto.ControlMsg
	_ = json.Unmarshal(raw2, &res)
	if res.Type == "registered" {
		return ws, res, 0
	}
	// Read close frame after error frame
	_, _, cerr := ws.Read(ctx)
	_ = ws.CloseNow()
	return nil, res, websocket.CloseStatus(cerr)
}

func doSignedHTTP(t *testing.T, baseURL, hostOverride, method, path, token, nodeID string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	signHost := hostOverride
	if signHost != "" {
		req.Host = hostOverride
	} else {
		u, _ := url.Parse(baseURL)
		signHost = u.Host
	}
	if err := relayproto.SignEdgeHeaders(req.Header, token, signHost, method, path, nodeID, "", time.Now()); err != nil {
		t.Fatalf("SignEdgeHeaders: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, path, err)
	}
	return resp
}

func TestFree3HostQuotaTombstoneRebindAndActiveKick(t *testing.T) {
	issuerPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x11}, 32))
	issuerPub := issuerPriv.Public().(ed25519.PublicKey)
	stateDir := t.TempDir()

	srv := NewRelayServer(ServerConfig{
		PublicHost:    "relay.ifly.qzz.io",
		StateDir:      stateDir,
		IssuerPubKeys: map[string]ed25519.PublicKey{"k1": issuerPub},
		MaxNodes:      16,
		PublicMaxNodes: 12,
		IdleTimeout:   5 * time.Second,
	})
	defer srv.FlushState()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	now := time.Now().Unix()
	freeTok := makeTestPassport(t, issuerPriv, "gh:1001", relayproto.TierFree, relayproto.ScopeFull, "", "0000000000000001", 3, now-60, now+3600)
	mobTok := makeTestPassport(t, issuerPriv, "gh:1001", relayproto.TierFree, relayproto.ScopeFull, "", "0000000000000002", 3, now-60, now+3600)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Bind 3 PCs -> all succeed
	ids := make([]*relayproto.Identity, 4)
	conns := make([]*websocket.Conn, 3)
	for i := 0; i < 4; i++ {
		id, err := relayproto.GenerateIdentity("pc")
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	for i := 0; i < 3; i++ {
		ws, msg, code := registerPCV2(t, ctx, ts.URL, freeTok, ids[i], "relay.ifly.qzz.io", "PC-Host-"+string(rune('A'+i)), false)
		if ws == nil || msg.Type != "registered" {
			t.Fatalf("PC %d register failed: msg=%+v code=%v", i, msg, code)
		}
		conns[i] = ws
		defer ws.CloseNow()
	}

	// 4th PC -> rejected with host_limit_reached (Close 4009)
	ws4, errMsg4, close4 := registerPCV2(t, ctx, ts.URL, freeTok, ids[3], "relay.ifly.qzz.io", "PC-Host-D", false)
	if ws4 != nil || errMsg4.Code != "host_limit_reached" || close4 != relayproto.CloseHostLimit {
		t.Fatalf("expected 4th PC rejected with 4009 host_limit_reached, got ws=%v msg=%+v close=%v", ws4, errMsg4, close4)
	}

	// GET /v1/bindings lists 3 hosts with host_label under "bindings" key (matching PC & Android clients)
	respB := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, mobTok, relayproto.ZeroNodeID)
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/bindings status=%d", respB.StatusCode)
	}
	rawBindings, _ := io.ReadAll(respB.Body)
	respB.Body.Close()
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawBindings, &rawMap); err != nil {
		t.Fatalf("decode raw bindings map: %v", err)
	}
	if _, hasLegacyNodes := rawMap["nodes"]; hasLegacyNodes {
		t.Fatalf("GET /v1/bindings must use 'bindings' key, not 'nodes': %s", string(rawBindings))
	}
	var bindResp struct {
		OK       bool              `json:"ok"`
		MaxHosts int               `json:"max_hosts"`
		Bindings []bindingItemResp `json:"bindings"`
	}
	if err := json.Unmarshal(rawBindings, &bindResp); err != nil {
		t.Fatalf("decode bindings response: %v", err)
	}
	if !bindResp.OK || bindResp.MaxHosts != 3 || len(bindResp.Bindings) != 3 {
		t.Fatalf("unexpected bindings response: %+v", bindResp)
	}

	// Establish active data bridge to PC 0 so we verify unbind kicks BOTH control & active data!
	mobReady := make(chan *websocket.Conn, 1)
	go func() {
		mws, _, merr := dialSignedWS(ctx, ts.URL, relayproto.PathConnect, "purpose=mux", mobTok, ids[0].NodeID, "", "relay.ifly.qzz.io")
		if merr == nil {
			mobReady <- mws
		}
	}()
	_, incRaw, err := conns[0].Read(ctx)
	if err != nil {
		t.Fatalf("PC 0 read incoming: %v", err)
	}
	var inc relayproto.ControlMsg
	_ = json.Unmarshal(incRaw, &inc)
	if inc.Type != "incoming" {
		t.Fatalf("expected incoming, got %s", string(incRaw))
	}
	pcDataWS, _, err := dialSignedWS(ctx, ts.URL, relayproto.PathData, "session="+inc.SessionID, freeTok, ids[0].NodeID, inc.SessionID, "relay.ifly.qzz.io")
	if err != nil {
		t.Fatalf("PC 0 dial /v1/data: %v", err)
	}
	defer pcDataWS.CloseNow()
	mobWS := <-mobReady
	defer mobWS.CloseNow()
	_, _, _ = pcDataWS.Read(ctx) // ready
	_, _, _ = mobWS.Read(ctx)    // ready

	// Unbind PC 0 from mobile -> must kick control (4010) AND active bridge!
	respU := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodPost, relayproto.PathUnbind, mobTok, ids[0].NodeID)
	if respU.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/unbind status=%d", respU.StatusCode)
	}
	var unbindResp struct {
		OK             bool `json:"ok"`
		WasBound       bool `json:"was_bound"`
		KickedSessions int  `json:"kicked_sessions"`
	}
	_ = json.NewDecoder(respU.Body).Decode(&unbindResp)
	respU.Body.Close()
	if !unbindResp.OK || !unbindResp.WasBound || unbindResp.KickedSessions != 1 {
		t.Fatalf("unexpected unbind response: %+v", unbindResp)
	}

	// Verify active data bridge is immediately severed
	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	if _, _, berr := mobWS.Read(readCtx); berr == nil {
		t.Fatal("expected active bridge mobileWS to be closed immediately after unbind")
	}
	readCancel()

	// Verify unbind of unknown node_id returns was_bound=false with ZERO disk write
	bPath := filepath.Join(stateDir, "bindings.json")
	stBefore, err := os.Stat(bPath)
	if err != nil {
		t.Fatalf("bindings.json should exist after sync flush: %v", err)
	}
	respU2 := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodPost, relayproto.PathUnbind, mobTok, "ffffffffffffffffffffffffffffffff")
	var unbindResp2 struct {
		WasBound bool `json:"was_bound"`
	}
	_ = json.NewDecoder(respU2.Body).Decode(&unbindResp2)
	respU2.Body.Close()
	if unbindResp2.WasBound {
		t.Fatal("expected was_bound=false for unknown node")
	}
	stAfter, _ := os.Stat(bPath)
	if !stAfter.ModTime().Equal(stBefore.ModTime()) {
		t.Fatal("was_bound=false must NOT rewrite bindings.json")
	}

	// Old PC 0 background reconnect WITHOUT rebind=true -> rejected by tombstone (Close 4010)!
	ws0Retry, errMsg0, close0 := registerPCV2(t, ctx, ts.URL, freeTok, ids[0], "relay.ifly.qzz.io", "PC-Host-A", false)
	if ws0Retry != nil || errMsg0.Code != "unbound" || close0 != relayproto.CloseUnbound {
		t.Fatalf("expected tombstoned PC rejected with 4010 unbound, got ws=%v msg=%+v close=%v", ws0Retry, errMsg0, close0)
	}

	// Now 4th PC binds cleanly into the freed slot!
	ws4OK, msg4OK, _ := registerPCV2(t, ctx, ts.URL, freeTok, ids[3], "relay.ifly.qzz.io", "PC-Host-D", false)
	if ws4OK == nil || msg4OK.Type != "registered" {
		t.Fatalf("expected 4th PC to succeed after unbinding PC 0")
	}
	ws4OK.CloseNow()

	// Unbind PC 1, then explicit Rebind=true on PC 0 clears tombstone and succeeds!
	respU3 := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodPost, relayproto.PathUnbind, mobTok, ids[1].NodeID)
	respU3.Body.Close()
	ws0Rebind, msg0Rebind, _ := registerPCV2(t, ctx, ts.URL, freeTok, ids[0], "relay.ifly.qzz.io", "PC-Host-A-Reborn", true)
	if ws0Rebind == nil || msg0Rebind.Type != "registered" {
		t.Fatalf("expected explicit rebind=true to clear tombstone and succeed")
	}
	ws0Rebind.CloseNow()
}

func TestVIPReservationNonceIsolationAndOracleElimination(t *testing.T) {
	issuerPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x22}, 32))
	issuerPub := issuerPriv.Public().(ed25519.PublicKey)
	staticVIPTok := "vip_static_token_0123456789abcdef"

	srv := NewRelayServer(ServerConfig{
		PublicHost:         "relay.ifly.qzz.io",
		Tokens:             []string{staticVIPTok},
		StaticVIPOwnerSub:  "gh:999999",
		IssuerPubKeys:      map[string]ed25519.PublicKey{"k1": issuerPub},
		MaxNodes:           3,
		PublicMaxNodes:     1, // 2 slots hard-reserved for VIP!
		MaxNonceEntries:    5, // small free nonce table to test fail-closed isolation
		MaxVIPNonceEntries: 10,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	now := time.Now().Unix()
	freeA := makeTestPassport(t, issuerPriv, "gh:2001", relayproto.TierFree, relayproto.ScopeFull, "", "1000000000000001", 3, now-60, now+3600)
	freeB := makeTestPassport(t, issuerPriv, "gh:2002", relayproto.TierFree, relayproto.ScopeFull, "", "1000000000000002", 3, now-60, now+3600)
	vipMode2 := makeTestPassport(t, issuerPriv, "gh:999999", relayproto.TierVIP, relayproto.ScopeFull, "", "1000000000000003", 0, now-60, now+3600)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	idA, _ := relayproto.GenerateIdentity("pcA")
	idB, _ := relayproto.GenerateIdentity("pcB")
	idVIP, _ := relayproto.GenerateIdentity("pcVIP")

	// 1. Free A takes the 1 public slot -> Free B gets busy -> VIP STILL connects using reserved pool!
	wsA, _, _ := registerPCV2(t, ctx, ts.URL, freeA, idA, "relay.ifly.qzz.io", "Free-A", false)
	if wsA == nil {
		t.Fatal("Free A failed to register")
	}
	defer wsA.CloseNow()

	wsB, msgB, closeB := registerPCV2(t, ctx, ts.URL, freeB, idB, "relay.ifly.qzz.io", "Free-B", false)
	if wsB != nil || msgB.Code != "busy" || closeB != relayproto.CloseBusy {
		t.Fatalf("expected Free B rejected by public pool cap, got ws=%v msg=%+v close=%v", wsB, msgB, closeB)
	}

	wsVIP, msgVIP, _ := registerPCV2(t, ctx, ts.URL, vipMode2, idVIP, "relay.ifly.qzz.io", "Author-VIP", false)
	if wsVIP == nil || msgVIP.Type != "registered" {
		t.Fatalf("VIP must succeed even when public pool is full!")
	}
	defer wsVIP.CloseNow()

	// 2. Cross-account online Oracle check: Free A probing VIP's online node_id MUST get 4012 not_bound (NOT pc_offline or busy)
	mws, _, merr := dialSignedWS(ctx, ts.URL, relayproto.PathConnect, "purpose=mux", freeA, idVIP.NodeID, "", "relay.ifly.qzz.io")
	if merr != nil {
		t.Fatalf("dial /v1/connect for oracle test: %v", merr)
	}
	_, rawErr, _ := mws.Read(ctx)
	var oMsg relayproto.ControlMsg
	_ = json.Unmarshal(rawErr, &oMsg)
	_, _, cerr := mws.Read(ctx)
	mws.CloseNow()
	if oMsg.Code != "not_bound" || websocket.CloseStatus(cerr) != relayproto.CloseNotBound {
		t.Fatalf("expected 4012 not_bound (no presence oracle), got msg=%+v close=%v", oMsg, websocket.CloseStatus(cerr))
	}

	// 3. pair_only scope boundary: rejected on /v1/bindings, /v1/unbind, /v1/connect?purpose=mux, and wrong bind_node
	pairOnlyTok := makeTestPassport(t, issuerPriv, "gh:2001", relayproto.TierFree, relayproto.ScopePairOnly, idA.NodeID, "1000000000000009", 3, now-10, now+300)
	if r := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, pairOnlyTok, relayproto.ZeroNodeID); r.StatusCode != http.StatusNotFound {
		t.Fatalf("pair_only must be rejected on /v1/bindings, got %d", r.StatusCode)
	}
	if r := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodPost, relayproto.PathUnbind, pairOnlyTok, idA.NodeID); r.StatusCode != http.StatusNotFound {
		t.Fatalf("pair_only must be rejected on /v1/unbind, got %d", r.StatusCode)
	}
	if _, respMux, errMux := dialSignedWS(ctx, ts.URL, relayproto.PathConnect, "purpose=mux", pairOnlyTok, idA.NodeID, "", "relay.ifly.qzz.io"); errMux == nil || (respMux != nil && respMux.StatusCode != http.StatusNotFound) {
		t.Fatalf("pair_only must be rejected on purpose=mux")
	}

	// 4. Exhaust freeNonces (max=5) -> VIP static & VIP Mode 2 still work because vipNonces is physically isolated!
	for i := 0; i < 6; i++ {
		_ = srv.freeNonces.checkAndInsert("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"+string(rune('a'+i)), "gh:9000", 60, time.Now())
	}
	if rFree := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, freeA, relayproto.ZeroNodeID); rFree.StatusCode != http.StatusNotFound {
		t.Fatalf("expected free request fail-closed when freeNonces full, got %d", rFree.StatusCode)
	}
	// Static VIP & Mode 2 VIP still succeed!
	if rVIP1 := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, staticVIPTok, relayproto.ZeroNodeID); rVIP1.StatusCode != http.StatusOK {
		t.Fatalf("Mode 1 static VIP must remain unaffected when freeNonces full, got %d", rVIP1.StatusCode)
	}
	if rVIP2 := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, vipMode2, relayproto.ZeroNodeID); rVIP2.StatusCode != http.StatusOK {
		t.Fatalf("Mode 2 VIP must remain unaffected when freeNonces full, got %d", rVIP2.StatusCode)
	}

	// 5. VIP unbind kicks its own online VIP node even though VIP isn't persisted in BindingStore
	rVIPUnbind := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodPost, relayproto.PathUnbind, staticVIPTok, idVIP.NodeID)
	if rVIPUnbind.StatusCode != http.StatusOK {
		t.Fatalf("VIP unbind status=%d", rVIPUnbind.StatusCode)
	}
	rVIPUnbind.Body.Close()
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
	_, errRaw, verr := wsVIP.Read(rctx)
	if verr == nil {
		// First frame is JSON error frame {"type":"error","code":"unbound"}, next read must be closed.
		var km relayproto.ControlMsg
		_ = json.Unmarshal(errRaw, &km)
		if km.Code != "unbound" {
			t.Fatalf("expected unbound error frame on VIP kick, got %s", string(errRaw))
		}
		_, _, verr = wsVIP.Read(rctx)
	}
	rcancel()
	if verr == nil {
		t.Fatal("expected online VIP control conn to be kicked on VIP unbind")
	}
}

func TestRevocationsKickAndHardExpiryFailClosed(t *testing.T) {
	issuerPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x31}, 32))
	revPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x32}, 32))
	staticVIPTok := "vip_static_token_abcdef0123456789"

	var clockUnix atomic.Int64
	clockUnix.Store(time.Now().Unix())
	nowFn := func() time.Time { return time.Unix(clockUnix.Load(), 0) }

	srv := NewRelayServer(ServerConfig{
		PublicHost:        "relay.ifly.qzz.io",
		Tokens:            []string{staticVIPTok},
		IssuerPubKeys:     map[string]ed25519.PublicKey{"k1": issuerPriv.Public().(ed25519.PublicKey)},
		RevocationPubKeys: map[string]ed25519.PublicKey{"r1": revPriv.Public().(ed25519.PublicKey)},
		RevocationsURL:    "https://auth.ifly.qzz.io/v1/revocations.json", // enables fail-closed guard
		NowFn:             nowFn,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	now := clockUnix.Load()
	freeTok := makeTestPassport(t, issuerPriv, "gh:3001", relayproto.TierFree, relayproto.ScopeFull, "", "2000000000000001", 3, now-60, now+7200)

	// Before any revocation list is loaded -> Free fails closed (404), Mode 1 static VIP still passes!
	if r := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, freeTok, relayproto.ZeroNodeID); r.StatusCode != http.StatusNotFound {
		t.Fatalf("expected free fail-closed before revocations loaded, got %d", r.StatusCode)
	}
	if r := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, staticVIPTok, relayproto.ZeroNodeID); r.StatusCode != http.StatusOK {
		t.Fatalf("expected static VIP allowed even before revocations loaded, got %d", r.StatusCode)
	}

	// Apply valid revocations serial=1 (valid for 2h) -> Free passes!
	rawRev1, _ := relaydir.SignRevocations(revPriv, "r1", relaydir.RevocationsPayload{
		Version:   1,
		Serial:    1,
		IssuedAt:  now,
		ExpiresAt: now + 7200,
	})
	if err := srv.Trust().ApplyRevocationsBytes(rawRev1); err != nil {
		t.Fatalf("ApplyRevocationsBytes serial=1: %v", err)
	}
	if r := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, freeTok, relayproto.ZeroNodeID); r.StatusCode != http.StatusOK {
		t.Fatalf("expected free allowed after valid revocations loaded, got %d", r.StatusCode)
	}

	// Register Free PC, then push serial=2 revoking sub_revoked_before == cert.IAT -> immediate kick!
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id1, _ := relayproto.GenerateIdentity("pcRev")
	ws1, _, _ := registerPCV2(t, ctx, ts.URL, freeTok, id1, "relay.ifly.qzz.io", "Rev-PC", false)
	if ws1 == nil {
		t.Fatal("register free PC failed")
	}
	defer ws1.CloseNow()

	rawRev2, _ := relaydir.SignRevocations(revPriv, "r1", relaydir.RevocationsPayload{
		Version:          1,
		Serial:           2,
		IssuedAt:         now,
		ExpiresAt:        now + 7200,
		SubRevokedBefore: map[string]int64{"gh:3001": now - 60}, // exact equality iat <= revoked_before MUST revoke!
	})
	if err := srv.Trust().ApplyRevocationsBytes(rawRev2); err != nil {
		t.Fatalf("ApplyRevocationsBytes serial=2: %v", err)
	}
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
	_, kickRaw, kerr := ws1.Read(rctx)
	if kerr == nil {
		var km relayproto.ControlMsg
		_ = json.Unmarshal(kickRaw, &km)
		if km.Code != "revoked" {
			t.Fatalf("expected revoked error frame, got %s", string(kickRaw))
		}
		_, _, kerr = ws1.Read(rctx)
	}
	rcancel()
	if kerr == nil {
		t.Fatal("expected PC control conn to be kicked immediately on sub_revoked_before update")
	}
	if r := doSignedHTTP(t, ts.URL, "relay.ifly.qzz.io", http.MethodGet, relayproto.PathBindings, freeTok, relayproto.ZeroNodeID); r.StatusCode != http.StatusNotFound {
		t.Fatalf("expected revoked free cert rejected, got %d", r.StatusCode)
	}
}

func TestReviewFixesNonceLeakRevokedKidAndPartialReload(t *testing.T) {
	// 1. Nonce table: overwriting an expired nonce must decrement previous sub's perSubCount
	nt := newNonceTable(100)
	t0 := time.Unix(1735190000, 0)
	for i := 0; i < 65; i++ {
		ts := t0.Add(time.Duration(i) * 140 * time.Second)
		if res := nt.checkAndInsert("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "gh:5001", 60, ts); res != nonceOK {
			t.Fatalf("iter %d: overwriting expired nonce leaked perSubCount (res=%v)", i, res)
		}
	}
	// Verify 121s timestamp boundary is still covered by 130s nonce TTL (no 1s replay gap)
	if res := nt.checkAndInsert("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "gh:5001", 60, t0); res != nonceOK {
		t.Fatalf("initial insert failed: %v", res)
	}
	if res := nt.checkAndInsert("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "gh:5001", 60, t0.Add(125*time.Second)); res != nonceReplay {
		t.Fatalf("expected replay within 130s TTL, got %v", res)
	}

	// 2. Partial reload with nil localRev must preserve existing localRev
	primaryPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x51}, 32))
	issuerPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x52}, 32))
	revPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x53}, 32))
	roots := relaydir.Roots{Keys: map[string]ed25519.PublicKey{relaydir.SignerPrimary: primaryPriv.Public().(ed25519.PublicKey)}}

	srv := NewRelayServer(ServerConfig{
		PublicHost:        "relay.ifly.qzz.io",
		Roots:             roots,
		IssuerPubKeys:     map[string]ed25519.PublicKey{"k1": issuerPriv.Public().(ed25519.PublicKey)},
		RevocationPubKeys: map[string]ed25519.PublicKey{"r1": revPriv.Public().(ed25519.PublicKey)},
		RevocationsURL:    "https://auth.ifly.qzz.io/v1/revocations.json",
		LocalRevocations:  LocalRevocations{Subs: map[string]bool{"gh:banned": true}},
	})
	srv.Trust().SetFileKeys(map[string]ed25519.PublicKey{"k1": issuerPriv.Public().(ed25519.PublicKey)}, nil, nil)
	if !srv.Trust().IsRevoked("gh:banned", "", 0) {
		t.Fatal("SetFileKeys(nil localRev) wiped existing local revocations!")
	}

	// 3. Directory revoking k1 and r1 must kick live k1 connections AND invalidate r1 revState
	now := time.Now().Unix()
	rawRev, _ := relaydir.SignRevocations(revPriv, "r1", relaydir.RevocationsPayload{
		Version:   1,
		Serial:    1,
		IssuedAt:  now,
		ExpiresAt: now + 3600,
	})
	if err := srv.Trust().ApplyRevocationsBytes(rawRev); err != nil {
		t.Fatalf("ApplyRevocationsBytes: %v", err)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()
	freeTok := makeTestPassport(t, issuerPriv, "gh:6001", relayproto.TierFree, relayproto.ScopeFull, "", "3000000000000001", 3, now-60, now+3600)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id1, _ := relayproto.GenerateIdentity("pcKid")
	ws1, _, _ := registerPCV2(t, ctx, ts.URL, freeTok, id1, "relay.ifly.qzz.io", "Kid-PC", false)
	if ws1 == nil {
		t.Fatal("register PC failed")
	}
	defer ws1.CloseNow()

	// Publish signed directory revoking both k1 and r1
	dirBytes, err := relaydir.SignDirectory(primaryPriv, relaydir.SignerPrimary, relaydir.DirectoryPayload{
		Version:           1,
		Serial:            1,
		IssuedAt:          now,
		ExpiresAt:         now + 86400,
		Policy:            relaydir.PolicyPreferDefault,
		DefaultNode:       "main",
		IssuerPubKeys:     map[string]string{},
		RevocationPubKeys: map[string]string{},
		RevokedKids:       []string{"k1", "r1"},
		Nodes: []relaydir.RelayNodeEntry{
			{ID: "main", Name: "Official", Region: "global", URL: relaydir.DefaultOfficialRelayURL, Status: relaydir.StatusActive, Weight: 100, Official: true},
		},
	})
	if err != nil {
		t.Fatalf("SignDirectory: %v", err)
	}
	if err := srv.Trust().ApplyDirectoryBytes(dirBytes); err != nil {
		t.Fatalf("ApplyDirectoryBytes: %v", err)
	}

	// Live k1 PC connection MUST be kicked immediately
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
	_, kickRaw, kerr := ws1.Read(rctx)
	if kerr == nil {
		var km relayproto.ControlMsg
		_ = json.Unmarshal(kickRaw, &km)
		if km.Code != "revoked" {
			t.Fatalf("expected revoked error frame, got %s", string(kickRaw))
		}
		_, _, kerr = ws1.Read(rctx)
	}
	rcancel()
	if kerr == nil {
		t.Fatal("expected live k1 connection to be kicked when k1 is added to revoked_kids")
	}
	// Cached r1 revState MUST be invalidated (hard-expired fail-closed until new kid signs)
	if !srv.Trust().IsRevocationsHardExpired(time.Now()) {
		t.Fatal("expected revState signed by newly revoked r1 to be invalidated")
	}
}

func TestCorruptBindingsBackupAndMidChallengeRevocationTOCTOU(t *testing.T) {
	dir := t.TempDir()
	corruptPath := filepath.Join(dir, "bindings.json")
	if err := os.WriteFile(corruptPath, []byte("{corrupt json!!!"), 0o600); err != nil {
		t.Fatalf("write corrupt bindings.json: %v", err)
	}

	issuerPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x61}, 32))
	revPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x62}, 32))
	issuerPub := issuerPriv.Public().(ed25519.PublicKey)
	revPub := revPriv.Public().(ed25519.PublicKey)
	now := time.Now().Unix()

	srv := NewRelayServer(ServerConfig{
		PublicHost:        "relay.ifly.qzz.io",
		StateDir:          dir,
		Logger:            log.New(io.Discard, "", 0),
		IssuerPubKeys:     map[string]ed25519.PublicKey{"k1": issuerPub},
		RevocationPubKeys: map[string]ed25519.PublicKey{"r1": revPub},
		RevocationsURL:    "https://auth.ifly.qzz.io/v1/revocations.json",
	})
	defer srv.FlushState()

	// Verify corrupt bindings.json was backed up and store still retains bindingsPath.
	matches, _ := filepath.Glob(filepath.Join(dir, "bindings.json.corrupt-*"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 corrupt backup file, got %v", matches)
	}
	if srv.bindings == nil || srv.bindings.filePath != corruptPath {
		t.Fatalf("expected binding store to retain filePath=%s, got %+v", corruptPath, srv.bindings)
	}

	// Setup trust & test TOCTOU revocation during /v1/pc challenge window.
	rev0, _ := relaydir.SignRevocations(revPriv, "r1", relaydir.RevocationsPayload{
		Version: 1, Serial: 1, IssuedAt: now, ExpiresAt: now + 3600,
	})
	if err := srv.Trust().ApplyRevocationsBytes(rev0); err != nil {
		t.Fatalf("ApplyRevocationsBytes v1: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	pcTok := makeTestPassport(t, issuerPriv, "gh:999001", relayproto.TierFree, relayproto.ScopeFull, "", "aabbccdd00000001", 3, now-60, now+3600)
	id, err := relayproto.GenerateIdentity("pc-toctou")
	if err != nil {
		t.Fatalf("GenerateIdentity: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := dialSignedWS(ctx, ts.URL, relayproto.PathPC, "", pcTok, id.NodeID, "", "relay.ifly.qzz.io")
	if err != nil {
		t.Fatalf("dial /v1/pc: %v", err)
	}
	defer ws.CloseNow()

	// Read challenge, THEN revoke JTI BEFORE sending register response!
	_, chalRaw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chal relayproto.ControlMsg
	_ = json.Unmarshal(chalRaw, &chal)

	rev1, _ := relaydir.SignRevocations(revPriv, "r1", relaydir.RevocationsPayload{
		Version: 1, Serial: 2, IssuedAt: now, ExpiresAt: now + 3600,
		RevokedJTIs: []string{"aabbccdd00000001"},
	})
	if err := srv.Trust().ApplyRevocationsBytes(rev1); err != nil {
		t.Fatalf("ApplyRevocationsBytes v2: %v", err)
	}

	regMsg := relayproto.BuildRegSignMessageV2("relay.ifly.qzz.io", id.NodeID, chal.Nonce, chal.ServerTS, false)
	regSig := ed25519.Sign(id.PrivateKey, regMsg)
	regBytes, _ := json.Marshal(relayproto.ControlMsg{
		Type:      "register",
		RegVer:    2,
		NodeID:    id.NodeID,
		PubKey:    base64.StdEncoding.EncodeToString(id.PublicKey),
		HostLabel: "PC-TOCTOU",
		Sig:       base64.StdEncoding.EncodeToString(regSig),
	})
	_ = ws.Write(ctx, websocket.MessageText, regBytes)

	_, respRaw, rerr := ws.Read(ctx)
	if rerr == nil {
		var resp relayproto.ControlMsg
		_ = json.Unmarshal(respRaw, &resp)
		if resp.Code != "revoked" {
			t.Fatalf("expected revoked error frame after mid-challenge revocation, got %s", string(respRaw))
		}
	}
	srv.stateMu.Lock()
	_, stillRegistered := srv.nodes[id.NodeID]
	srv.stateMu.Unlock()
	if stillRegistered {
		t.Fatal("revoked PC must NOT be admitted into s.nodes after mid-challenge revocation")
	}
}


