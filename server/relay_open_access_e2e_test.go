package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"wt-mirror/internal/relayproto"
)

func TestPCOpenAccessPairTicketDelegateMobileAndAutoRenew(t *testing.T) {
	t.Setenv("IFLYTERM_STATE_DIR", t.TempDir())
	allowLoopbackPassportForTest = true
	defer func() { allowLoopbackPassportForTest = false }()

	issuerSeed := bytes.Repeat([]byte{0x51}, ed25519.SeedSize)
	issuerPriv := ed25519.NewKeyFromSeed(issuerSeed)
	baseNow := time.Unix(1735190000, 0)

	pcPassport, _, err := relayproto.IssuePassport(issuerPriv, relayproto.PassportPayload{
		V:        1,
		Kid:      "k1",
		JTI:      "1111111111111111",
		Sub:      "gh:424242",
		Tier:     relayproto.TierFree,
		Scope:    relayproto.ScopeFull,
		MaxHosts: 3,
		IAT:      baseNow.Unix(),
		EXP:      baseNow.Add(90 * 24 * time.Hour).Unix(),
	}, nil)
	if err != nil {
		t.Fatalf("IssuePassport pc failed: %v", err)
	}

	var delegateCalls atomic.Int32
	var failFirstDelegate atomic.Bool
	failFirstDelegate.Store(true)

	// Mock auth.ifly.qzz.io server verifying canonical_auth_v1 headers
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		certHdr := r.Header.Get(relayproto.HeaderCert)
		pc, perr := relayproto.ParsePassportCertHeader(certHdr)
		if perr != nil {
			http.Error(w, `{"code":"invalid_cert"}`, http.StatusUnauthorized)
			return
		}
		var ts int64
		_ = json.Unmarshal([]byte(r.Header.Get(relayproto.HeaderTs)), &ts)
		if !relayproto.VerifyAuthV1Sig(pc.UserPub, r.Header.Get(relayproto.HeaderSig), r.Host, r.Method, r.URL.Path, raw, ts, r.Header.Get(relayproto.HeaderNonce)) {
			http.Error(w, `{"code":"invalid_sig"}`, http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/auth/pair-ticket":
			var req struct {
				NodeID string `json:"node_id"`
			}
			_ = json.Unmarshal(raw, &req)
			pt, _, _ := relayproto.IssuePassport(issuerPriv, relayproto.PassportPayload{
				V:        1,
				Kid:      "k1",
				JTI:      "2222222222222222",
				Sub:      pc.Payload.Sub,
				Tier:     pc.Payload.Tier,
				Scope:    relayproto.ScopePairOnly,
				BindNode: req.NodeID,
				MaxHosts: pc.Payload.MaxHosts,
				IAT:      baseNow.Unix(),
				EXP:      baseNow.Add(5 * time.Minute).Unix(),
			}, nil)
			_ = json.NewEncoder(w).Encode(PairTicketResp{PairTicket: pt, ExpiresIn: 300})
		case "/v1/auth/delegate-mobile":
			delegateCalls.Add(1)
			if failFirstDelegate.Swap(false) {
				http.Error(w, `{"code":"temp_error","error":"simulated failure"}`, http.StatusBadGateway)
				return
			}
			mobPass, _, _ := relayproto.IssuePassport(issuerPriv, relayproto.PassportPayload{
				V:        1,
				Kid:      "k1",
				JTI:      "3333333333333333",
				Sub:      pc.Payload.Sub,
				Tier:     pc.Payload.Tier,
				Scope:    relayproto.ScopeFull,
				MaxHosts: pc.Payload.MaxHosts,
				IAT:      baseNow.Unix(),
				EXP:      pc.Payload.EXP,
			}, nil)
			_ = json.NewEncoder(w).Encode(PassportIssueResp{Passport: mobPass, Sub: pc.Payload.Sub, Tier: pc.Payload.Tier, EXP: pc.Payload.EXP})
		case "/v1/auth/auto-renew":
			newPass, _, _ := relayproto.IssuePassport(issuerPriv, relayproto.PassportPayload{
				V:        1,
				Kid:      "k1",
				JTI:      "4444444444444444",
				Sub:      pc.Payload.Sub,
				Tier:     pc.Payload.Tier,
				Scope:    relayproto.ScopeFull,
				MaxHosts: pc.Payload.MaxHosts,
				IAT:      baseNow.Add(10 * 24 * time.Hour).Unix(),
				EXP:      baseNow.Add(100 * 24 * time.Hour).Unix(),
			}, nil)
			_ = json.NewEncoder(w).Encode(PassportIssueResp{Passport: newPass, Sub: pc.Payload.Sub, Tier: pc.Payload.Tier, EXP: baseNow.Add(100 * 24 * time.Hour).Unix()})
		default:
			http.NotFound(w, r)
		}
	}))
	defer authSrv.Close()

	// 1) Mock relay rejecting registration with Close 4009 host_limit_reached -> WaitRegistered wakes immediately!
	var regVerGot atomic.Int32
	var rebindGot atomic.Bool
	var rejectLimit atomic.Bool
	rejectLimit.Store(true)

	var pcCtrlMu sync.Mutex
	var pcCtrlWS *websocket.Conn
	var incomingCh = make(chan string, 4)
	var dataReadyMu sync.Mutex
	var pendingMobWS *websocket.Conn

	relaySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx := r.Context()
		switch r.URL.Path {
		case relayproto.PathPC:
			chal, _ := json.Marshal(relayproto.ControlMsg{
				Type:     "challenge",
				Nonce:    strings.Repeat("a", 64),
				ServerTS: baseNow.Unix(),
			})
			_ = ws.Write(ctx, websocket.MessageText, chal)
			_, raw, rerr := ws.Read(ctx)
			if rerr != nil {
				return
			}
			var reg relayproto.ControlMsg
			_ = json.Unmarshal(raw, &reg)
			regVerGot.Store(int32(reg.RegVer))
			rebindGot.Store(reg.Rebind)

			if rejectLimit.Load() {
				errFrame, _ := json.Marshal(relayproto.ControlMsg{
					Type:       "error",
					Code:       "host_limit_reached",
					MaxHosts:   3,
					BoundCount: 3,
				})
				_ = ws.Write(ctx, websocket.MessageText, errFrame)
				_ = ws.Close(relayproto.CloseHostLimit, "host_limit_reached")
				return
			}
			okFrame, _ := json.Marshal(relayproto.ControlMsg{Type: "registered", HeartbeatSec: 25})
			_ = ws.Write(ctx, websocket.MessageText, okFrame)
			pcCtrlMu.Lock()
			pcCtrlWS = ws
			pcCtrlMu.Unlock()

			for {
				select {
				case sid := <-incomingCh:
					inc, _ := json.Marshal(relayproto.ControlMsg{Type: "incoming", SessionID: sid, Purpose: "pair"})
					_ = ws.Write(ctx, websocket.MessageText, inc)
				case <-ctx.Done():
					return
				}
			}
		case relayproto.PathData:
			ready, _ := json.Marshal(relayproto.ControlMsg{Type: "ready"})
			_ = ws.Write(ctx, websocket.MessageText, ready)
			dataReadyMu.Lock()
			mob := pendingMobWS
			dataReadyMu.Unlock()
			if mob == nil {
				return
			}
			// Bridge binary frames between mob and pc
			done := make(chan struct{}, 2)
			go func() {
				for {
					mt, b, e := ws.Read(ctx)
					if e != nil {
						done <- struct{}{}
						return
					}
					_ = mob.Write(ctx, mt, b)
				}
			}()
			go func() {
				for {
					mt, b, e := mob.Read(ctx)
					if e != nil {
						done <- struct{}{}
						return
					}
					_ = ws.Write(ctx, mt, b)
				}
			}()
			<-done
		case relayproto.PathConnect:
			dataReadyMu.Lock()
			pendingMobWS = ws
			dataReadyMu.Unlock()
			ready, _ := json.Marshal(relayproto.ControlMsg{Type: "ready"})
			_ = ws.Write(ctx, websocket.MessageText, ready)
			incomingCh <- strings.Repeat("b", 32)
			<-ctx.Done()
		}
	}))
	defer relaySrv.Close()

	wsRelayURL := "wss://" + strings.TrimPrefix(relaySrv.URL, "https://") + "/v1"
	mgr, err := NewRelayManager(nil, relaySrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone())
	if err != nil {
		t.Fatalf("NewRelayManager failed: %v", err)
	}
	defer mgr.Stop()

	var clockMu sync.Mutex
	curNow := baseNow
	mgr.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	cfg := RelayConfig{
		Enabled:    true,
		RelayURL:   wsRelayURL,
		RelayToken: pcPassport,
		AuthURL:    authSrv.URL,
	}
	_ = saveRelayConfig(cfg)

	// Verify instant wakeup on Close 4009 host_limit_reached (must NOT wait 10s!)
	t0 := time.Now()
	mgr.StartOrReloadWithRebind(cfg, true)
	werr := mgr.WaitRegistered(10 * time.Second)
	if time.Since(t0) > 3*time.Second {
		t.Fatalf("WaitRegistered took too long on terminal 4009: %v", time.Since(t0))
	}
	var rce *RelayConnectError
	if !errors.As(werr, &rce) || rce.Code != "host_limit_reached" || rce.MaxHosts != 3 {
		t.Fatalf("expected host_limit_reached RelayConnectError, got %v", werr)
	}
	if regVerGot.Load() != 2 || !rebindGot.Load() {
		t.Fatalf("expected RegVer=2 Rebind=true, got ver=%d rebind=%v", regVerGot.Load(), rebindGot.Load())
	}

	// Allow registration and verify StartPairing emits pt= (NEVER rt=)
	rejectLimit.Store(false)
	mgr.StartOrReloadWithRebind(cfg, false)
	if err := mgr.WaitRegistered(5 * time.Second); err != nil {
		t.Fatalf("WaitRegistered failed: %v", err)
	}

	pairRes, err := mgr.StartPairing(5 * time.Minute)
	if err != nil {
		t.Fatalf("StartPairing failed: %v", err)
	}
	parsedURI, err := url.Parse(pairRes.PairURI)
	if err != nil {
		t.Fatalf("parse pair URI failed: %v", err)
	}
	if parsedURI.Query().Get("rt") != "" {
		t.Fatalf("ift1 pairing URI must NEVER contain rt=")
	}
	if !relayproto.IsPassportToken(parsedURI.Query().Get("pt")) {
		t.Fatalf("expected pt= pair_only ticket in URI, got %q", parsedURI.Query().Get("pt"))
	}

	// Helper to run one mobile pair attempt over inner TLS 1.3 ALPN tailterm-pair/1
	mobID, err := relayproto.LoadOrCreateIdentity(t.TempDir()+"/mob.key", t.TempDir()+"/mob.crt", "mob")
	if err != nil {
		t.Fatalf("create mobile identity: %v", err)
	}
	doMobilePair := func() relayproto.PairResp {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cURL, _, _ := relayproto.BuildRelayWSURL(wsRelayURL, relayproto.PathConnect, "purpose=pair")
		ws, _, derr := websocket.Dial(ctx, cURL, &websocket.DialOptions{HTTPClient: relaySrv.Client()})
		if derr != nil {
			t.Fatalf("mob dial connect failed: %v", derr)
		}
		defer ws.CloseNow()
		_, _, _ = ws.Read(ctx) // ready
		rawConn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
		tlsConn := tls.Client(rawConn, &tls.Config{
			MinVersion:             tls.VersionTLS13,
			MaxVersion:             tls.VersionTLS13,
			SessionTicketsDisabled: true,
			InsecureSkipVerify:     true,
			Certificates:           []tls.Certificate{mobID.Cert},
			NextProtos:             []string{relayproto.ALPNPair},
		})
		if herr := tlsConn.HandshakeContext(ctx); herr != nil {
			t.Fatalf("inner pair TLS handshake failed: %v", herr)
		}
		defer tlsConn.Close()
		cs := tlsConn.ConnectionState()
		cb, _ := cs.ExportKeyingMaterial(relayproto.PairCBLabel, nil, 32)
		proof, _ := relayproto.ComputePairProof(pairRes.Code, cb, pairRes.PCFP, mobID.SPKIFP)
		_ = relayproto.WriteLenJSON(tlsConn, relayproto.PairReq{
			Version:      1,
			Proof:        proof,
			DeviceName:   "Pixel-Test",
			NeedPassport: true,
		}, relayproto.MaxPairFrameSize)
		var resp relayproto.PairResp
		if rerr := relayproto.ReadLenJSON(tlsConn, &resp, relayproto.MaxPairFrameSize); rerr != nil {
			t.Fatalf("read PairResp failed: %v", rerr)
		}
		return resp
	}

	// 1st attempt: delegate-mobile fails -> MUST return delegate_failed and NOT consume pair code!
	resp1 := doMobilePair()
	if resp1.OK || resp1.ErrorCode != "delegate_failed" {
		t.Fatalf("expected delegate_failed on 1st attempt, got %+v", resp1)
	}
	if st := mgr.PairStatus(); st.Consumed || !st.Active {
		t.Fatalf("pair code must remain active after delegate_failed, got %+v", st)
	}

	// Wait 1.1s for 1/sec rate-limit window, then 2nd attempt succeeds with RelayPassport!
	time.Sleep(1100 * time.Millisecond)
	resp2 := doMobilePair()
	if !resp2.OK || !relayproto.IsPassportToken(resp2.RelayPassport) {
		t.Fatalf("expected OK with delegated RelayPassport on 2nd attempt, got %+v", resp2)
	}
	if delegateCalls.Load() != 2 {
		t.Fatalf("expected 2 delegate calls, got %d", delegateCalls.Load())
	}

	// Verify background auto-renew updates token on disk & memory after 10 days
	clockMu.Lock()
	curNow = baseNow.Add(10 * 24 * time.Hour)
	clockMu.Unlock()
	mgr.tryAutoRenewOnce(context.Background())

	saved, _ := loadRelayConfig()
	if saved.RelayToken == pcPassport || !relayproto.IsPassportToken(saved.RelayToken) {
		t.Fatalf("expected auto-renewed passport saved to disk")
	}
	fpNew, err := relayproto.ParseFullPassport(saved.RelayToken)
	if err != nil || fpNew.Payload.JTI != "4444444444444444" {
		t.Fatalf("unexpected renewed passport JTI: %v", err)
	}

	// Suppress unused pcCtrlWS warning
	pcCtrlMu.Lock()
	_ = pcCtrlWS
	pcCtrlMu.Unlock()
}

func TestAllowPassportForRelayURLAndBindingsContract(t *testing.T) {
	t.Setenv("IFLYTERM_STATE_DIR", t.TempDir())

	issuerPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x62}, ed25519.SeedSize))
	now := time.Now().UTC()
	tok, _, err := relayproto.IssuePassport(issuerPriv, relayproto.PassportPayload{
		V:        1,
		Kid:      "k1",
		JTI:      "5555555555555555",
		Sub:      "gh:778899",
		Tier:     relayproto.TierFree,
		Scope:    relayproto.ScopeFull,
		MaxHosts: 3,
		IAT:      now.Unix(),
		EXP:      now.Add(24 * time.Hour).Unix(),
	}, nil)
	if err != nil {
		t.Fatalf("IssuePassport failed: %v", err)
	}

	// Official URL allowed; third-party URL blocked; static token allowed on third-party URL.
	if err := allowPassportForRelayURL("wss://relay-term.ifly.qzz.io:18445/v1", tok); err != nil {
		t.Fatalf("official URL should allow ift1 passport: %v", err)
	}
	if err := allowPassportForRelayURL("wss://evil.example.com/v1", tok); err == nil {
		t.Fatalf("third-party URL must reject ift1 passport")
	}
	if err := allowPassportForRelayURL("wss://custom.example.com/v1", "static-secret-token"); err != nil {
		t.Fatalf("static token should be allowed for custom relay: %v", err)
	}

	// Verify RelayListBindings blocks non-official relay without even dialing.
	if _, err := RelayListBindings(context.Background(), "wss://evil.example.com/v1", tok, nil); err == nil {
		t.Fatalf("RelayListBindings must reject ift1 passport toward non-official relay")
	}
	if _, err := RelayUnbindHost(context.Background(), "wss://evil.example.com/v1", tok, strings.Repeat("a", 32), nil); err == nil {
		t.Fatalf("RelayUnbindHost must reject ift1 passport toward non-official relay")
	}

	// Contract test: RelayListBindings decodes "bindings" key matching RelayServer /v1/bindings output.
	allowLoopbackPassportForTest = true
	defer func() { allowLoopbackPassportForTest = false }()
	var gotPath string
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":        true,
			"sub":       "gh:778899",
			"tier":      "free",
			"max_hosts": 3,
			"bindings": []map[string]any{
				{
					"node_id":    strings.Repeat("b", 32),
					"host_label": "Workstation-1",
					"online":     true,
					"bound_at":   1735190000,
					"last_seen":  1735190100,
				},
			},
		})
	}))
	defer ts.Close()

	wsURL := "wss" + strings.TrimPrefix(ts.URL, "https")
	resp, err := RelayListBindings(context.Background(), wsURL, tok, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("RelayListBindings failed: %v", err)
	}
	if gotPath != relayproto.PathBindings || !resp.OK || resp.MaxHosts != 3 || len(resp.Bindings) != 1 || resp.Bindings[0].HostLabel != "Workstation-1" {
		t.Fatalf("unexpected RelayListBindings response: path=%s resp=%+v", gotPath, resp)
	}
}
