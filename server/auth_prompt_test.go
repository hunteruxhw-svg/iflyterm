package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseTerminalAuthPromptDetectsSecretAndOAuth(t *testing.T) {
	// 1. SSH password prompt
	p := parseTerminalAuthPrompt([]string{"$ ssh deploy@host.example", "deploy@host.example's password:"}, 1, 80, "disabled", "ssh")
	if p == nil || p.Kind != "pty_secret" || len(p.Fields) != 1 || p.Fields[0].Kind != "password" {
		t.Fatalf("expected ssh password prompt, got %+v", p)
	}
	if p.EchoState != "disabled" {
		t.Fatalf("expected echo_state=disabled, got %q", p.EchoState)
	}

	// 2. SSH host-key yes/no prompt
	hk := parseTerminalAuthPrompt([]string{"Are you sure you want to continue connecting (yes/no/[fingerprint])? "}, 0, 80, "enabled", "ssh")
	if hk == nil || hk.Kind != "pty_secret" || len(hk.Fields) != 1 || hk.Fields[0].Key != "answer" || hk.Fields[0].Kind != "text" {
		t.Fatalf("expected ssh host-key prompt, got %+v", hk)
	}

	// 3. CLI username / OTP prompts + buildAskpassPrompt priority ("Login password:" must stay password)
	u := parseTerminalAuthPrompt([]string{"cli login", "Username:"}, 1, 80, "enabled", "cli")
	if u == nil || u.Kind != "pty_secret" || u.Fields[0].Key != "username" || u.Fields[0].Kind != "text" {
		t.Fatalf("expected username prompt, got %+v", u)
	}
	otp := parseTerminalAuthPrompt([]string{"Enter verification code:"}, 0, 80, "enabled", "cli")
	if otp == nil || otp.Kind != "pty_secret" || otp.Fields[0].Kind != "otp" {
		t.Fatalf("expected otp prompt, got %+v", otp)
	}
	ap := buildAskpassPrompt(123, "GitHub login password:", "git", time.Now())
	if len(ap.Fields) != 1 || ap.Fields[0].Kind != "password" {
		t.Fatalf("expected password field for 'login password:', got %+v", ap.Fields)
	}

	// 4. Bare shell prompts and lookalike words (Path:/Pattern:/Ping:/Tokens:/Logins:) must NOT trigger false positives.
	for _, line := range []string{
		`PS D:\workspace>`, "user@devbox:~/repo$ ", "$ ", "# ", "> ",
		"Path:", "Pattern:", "Ping:", "Tokens:", "Logins:",
	} {
		if got := parseTerminalAuthPrompt([]string{line}, 0, 80, "enabled", "pwsh"); got != nil {
			t.Fatalf("non-auth line %q must not trigger auth prompt, got %+v", line, got)
		}
	}

	// 4b. Prompts containing URLs or Windows drive-letter paths MUST still match.
	gitPw := parseTerminalAuthPrompt([]string{"Password for 'https://github.com':"}, 0, 100, "disabled", "git")
	if gitPw == nil || gitPw.Kind != "pty_secret" || gitPw.Fields[0].Kind != "password" {
		t.Fatalf("expected git URL password prompt to match, got %+v", gitPw)
	}
	gitUser := parseTerminalAuthPrompt([]string{"Username for 'https://github.com':"}, 0, 100, "enabled", "git")
	if gitUser == nil || gitUser.Kind != "pty_secret" || gitUser.Fields[0].Kind != "text" {
		t.Fatalf("expected git URL username prompt to match, got %+v", gitUser)
	}
	sshKey := parseTerminalAuthPrompt([]string{`Enter passphrase for key 'C:\Users\alice\.ssh\id_rsa':`}, 0, 100, "disabled", "ssh")
	if sshKey == nil || sshKey.Kind != "pty_secret" || sshKey.Fields[0].Kind != "password" {
		t.Fatalf("expected Windows key-path passphrase prompt to match, got %+v", sshKey)
	}

	// 5. Multi-line soft-wrapped Wrangler Cloudflare OAuth URL (80-col terminal)
	fullURL := "https://dash.cloudflare.com/oauth2/auth?response_type=code&client_id=54d11594-84e4-41aa-b438-e81b8fa78ee7&redirect_uri=http%3A%2F%2Flocalhost%3A8976%2Foauth%2Fcallback&scope=account%3Aread&state=abc123xyz"
	wrapped := []string{
		"Opening a link in your default browser:",
		fullURL[:80],
		fullURL[80:160],
		fullURL[160:],
		"Waiting for callback...",
	}
	oa := parseTerminalAuthPrompt(wrapped, 4, 80, "unknown", "node")
	if oa == nil || oa.Kind != "oauth_handoff" {
		t.Fatalf("expected oauth_handoff for wrapped wrangler URL, got %+v", oa)
	}
	if oa.CallbackPort != 8976 || oa.CallbackPath != "/oauth/callback" || oa.AuthorizeURL != fullURL {
		t.Fatalf("unexpected wrangler oauth fields: port=%d path=%q url=%q", oa.CallbackPort, oa.CallbackPath, oa.AuthorizeURL)
	}

	// 6. GitHub CLI Device Code login
	ghLines := []string{
		"! First copy your one-time code: A1B2-C3D4",
		"Press Enter to open https://github.com/login/device in your browser...",
	}
	gh := parseTerminalAuthPrompt(ghLines, 1, 100, "unknown", "gh")
	if gh == nil || gh.Kind != "oauth_handoff" || gh.DeviceCode != "A1B2-C3D4" || gh.AuthorizeURL != "https://github.com/login/device" {
		t.Fatalf("expected gh device code oauth_handoff, got %+v", gh)
	}
}

func TestAuthPromptManagerAskpassLifecycleAndMobileGate(t *testing.T) {
	now := time.Unix(1700000000, 0)
	mgr := newAuthPromptManager(nil)
	mgr.nowFn = func() time.Time { return now }

	// Without active mobile client and force=false, OpenAskpass fails fast.
	if _, ok, err := mgr.OpenAskpass(context.Background(), 4242, "user@host's password:", "ssh", false); err != errNoActiveMobileClient || ok {
		t.Fatalf("expected errNoActiveMobileClient when idle, got ok=%v err=%v", ok, err)
	}

	// Touch mobile activity -> OpenAskpass registers prompt and waits for Submit.
	mgr.TouchMobileActivity()
	type res struct {
		secret []byte
		ok     bool
		err    error
	}
	doneCh := make(chan res, 1)
	go func() {
		sec, ok, err := mgr.OpenAskpass(context.Background(), 4242, "user@host's password:", "ssh", false)
		doneCh <- res{secret: sec, ok: ok, err: err}
	}()

	var active *PendingAuthPrompt
	for i := 0; i < 50; i++ {
		if active = mgr.GetForWT(4242); active != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if active == nil || active.Kind != "askpass" {
		t.Fatalf("expected active askpass prompt, got %+v", active)
	}

	// Empty submit must return 400 and NOT consume the live askpass prompt.
	if stBad, errBad := mgr.Submit(active.PromptID, 4242, false, false, map[string]string{"password": "\r\n"}, nil); stBad != http.StatusBadRequest || errBad == nil {
		t.Fatalf("expected 400 on empty askpass secret, got status=%d err=%v", stBad, errBad)
	}
	if mgr.GetForWT(4242) == nil {
		t.Fatalf("empty submit must not consume active askpass prompt")
	}

	// Submit secret with embedded CR/LF/ESC -> sanitized to single line.
	status, err := mgr.Submit(active.PromptID, 4242, false, false, map[string]string{
		"password": "my\r\nS3cr\x1b[31met!",
	}, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("Submit failed: status=%d err=%v", status, err)
	}
	got := <-doneCh
	if got.err != nil || !got.ok || string(got.secret) != "myS3cr[31met!" {
		t.Fatalf("unexpected askpass reply: ok=%v err=%v secret=%q", got.ok, got.err, string(got.secret))
	}

	// Replay same prompt_id must fail with 410 Gone.
	status2, err2 := mgr.Submit(active.PromptID, 4242, false, false, map[string]string{"password": "again"}, nil)
	if status2 != http.StatusGone || err2 == nil {
		t.Fatalf("expected 410 Gone on prompt replay, got status=%d err=%v", status2, err2)
	}

	// Cancel unblocks askpass cleanly.
	doneCh2 := make(chan res, 1)
	go func() {
		sec, ok, err := mgr.OpenAskpass(context.Background(), 4242, "Enter passphrase:", "ssh", false)
		doneCh2 <- res{secret: sec, ok: ok, err: err}
	}()
	active = nil
	for i := 0; i < 50; i++ {
		if active = mgr.GetForWT(4242); active != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if active == nil {
		t.Fatal("expected second askpass prompt")
	}
	if !mgr.Cancel(active.PromptID, 4242, false, nil) {
		t.Fatal("expected Cancel to return true")
	}
	got2 := <-doneCh2
	if got2.err != nil || got2.ok {
		t.Fatalf("expected canceled askpass ok=false err=nil, got ok=%v err=%v", got2.ok, got2.err)
	}
}

func TestAuthPromptManagerEchoGuardAndManualWrite(t *testing.T) {
	mgr := newAuthPromptManager(nil)

	// 1. EchoState == "unknown" (Windows ConPTY) must also require confirmEchoOn.
	pUnk := mgr.OpenBrokerEvent(7776, PendingAuthPrompt{
		Kind:       "pty_secret",
		Title:      "Password",
		SourceHint: "Password:",
		Fields:     []PendingAuthField{{Key: "password", Label: "密码", Kind: "password", Required: true}},
		EchoState:  "unknown",
	})
	var written [][]byte
	writer := func(pid uint32, b []byte, confirm bool) error {
		cp := make([]byte, len(b))
		copy(cp, b)
		written = append(written, cp)
		return nil
	}
	if status, err := mgr.Submit(pUnk.PromptID, 7776, false, false, map[string]string{"password": "secret"}, writer); status != http.StatusConflict || err != errAuthEchoConfirmReq {
		t.Fatalf("expected 409 for echo_state=unknown without confirm, got status=%d err=%v", status, err)
	}
	if mgr.GetForWT(7776) == nil {
		t.Fatal("409 echo_confirm_required must not consume prompt")
	}

	// 2. Live broker TOCTOU rejection (cached echo=disabled, broker reports errAuthEchoConfirmReq)
	// must NOT consume prompt and must flip prompt EchoState to enabled.
	pLive := mgr.OpenBrokerEvent(7777, PendingAuthPrompt{
		Kind:       "pty_secret",
		Title:      "Password",
		SourceHint: "Password:",
		Fields:     []PendingAuthField{{Key: "password", Label: "密码", Kind: "password", Required: true}},
		EchoState:  "disabled",
	})
	toctouWriter := func(pid uint32, b []byte, confirm bool) error {
		if !confirm {
			return errAuthEchoConfirmReq
		}
		return writer(pid, b, confirm)
	}
	if status, err := mgr.Submit(pLive.PromptID, 7777, false, false, map[string]string{"password": "p@ss\nword"}, toctouWriter); status != http.StatusConflict || err != errAuthEchoConfirmReq {
		t.Fatalf("expected 409 on live broker TOCTOU echo check, got status=%d err=%v", status, err)
	}
	if got := mgr.GetForWT(7777); got == nil || got.EchoState != "enabled" {
		t.Fatalf("expected prompt preserved with EchoState=enabled after TOCTOU, got %+v", got)
	}

	// Confirmed submit writes raw bytes + CR (no Bracketed Paste).
	status, err := mgr.Submit(pLive.PromptID, 7777, false, true, map[string]string{"password": "p@ss\nword"}, toctouWriter)
	if status != http.StatusOK || err != nil {
		t.Fatalf("confirmed submit failed: status=%d err=%v", status, err)
	}
	if len(written) != 1 || !bytes.Equal(written[0], []byte("p@ssword\r")) {
		t.Fatalf("expected raw secret + CR without bracketed paste, got %q", written)
	}

	// 3. Manual mode rejects dual-field blind write and supports concurrent access without data races.
	if st, merr := mgr.Submit("", 7778, true, true, map[string]string{"username": "u", "password": "p"}, writer); st != http.StatusBadRequest || merr == nil {
		t.Fatalf("expected 400 for multi-field manualMode, got st=%d err=%v", st, merr)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mgr.OpenBrokerEvent(7779, PendingAuthPrompt{
				Kind:      "pty_secret",
				Title:     "Password",
				Fields:    []PendingAuthField{{Key: "password", Label: "密码", Kind: "password", Required: true}},
				EchoState: "disabled",
			})
			_, _ = mgr.Submit("", 7779, true, true, map[string]string{"password": "pw"}, func(uint32, []byte, bool) error { return nil })
			mgr.ClearBrokerEvent(7779)
		}(i)
	}
	wg.Wait()
}

func TestAutoRetryDisabledStillUpdatesVirtualScreen(t *testing.T) {
	cfg := defaultAutoRetryConfig()
	cfg.Enabled = false
	w := newAutoRetryWatcher(80, 24, cfg, nil, nil, nil)
	defer w.Close()

	w.Feed([]byte("deploy@host.example's password: "))
	lines, curRow, cols := w.SnapshotScreenLines()
	if cols != 80 || len(lines) == 0 {
		t.Fatalf("expected non-empty screen snapshot when auto-retry is disabled, got cols=%d len=%d", cols, len(lines))
	}
	p := parseTerminalAuthPrompt(lines, curRow, cols, "disabled", "ssh")
	if p == nil || p.Kind != "pty_secret" {
		t.Fatalf("expected auth prompt detection even when WT_MIRROR_AUTO_RETRY=0, got %+v", p)
	}
}

func TestBrokerMsgSecretInAtomicEchoGate(t *testing.T) {
	pt := &fakeBrokerPTY{cols: 80, rows: 24, echoState: "enabled"}
	b := newTestBroker(t, pt)
	addr := b.ln.Addr().String()

	// Echo enabled + confirmEchoOn=false must be rejected atomically without touching PTY.
	if err := sendSecretToBrokerAddr(addr, b.token, []byte("topsecret\r"), false); err != errAuthEchoConfirmReq {
		t.Fatalf("expected errAuthEchoConfirmReq when echo=enabled, got %v", err)
	}
	if len(pt.writesSnapshot()) != 0 {
		t.Fatalf("PTY must receive zero bytes when echo check fails, got %q", pt.writesSnapshot())
	}

	// Switch echo to disabled -> confirmEchoOn=false now succeeds cleanly.
	pt.setEchoState("disabled")
	if err := sendSecretToBrokerAddr(addr, b.token, []byte("topsecret\r"), false); err != nil {
		t.Fatalf("expected secret write to succeed when echo=disabled, got %v", err)
	}
	if got := pt.writesSnapshot(); !bytes.Equal(got, []byte("topsecret\r")) {
		t.Fatalf("unexpected PTY bytes: %q", got)
	}
}

func TestForwardOAuthCallbackSSRFAndSingleUse(t *testing.T) {
	var gotHost, gotPath, gotQuery string
	var redirectHit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-target" {
			redirectHit = true
			w.WriteHeader(http.StatusOK)
			return
		}
		gotHost = r.Host
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		if r.URL.Query().Get("redir") == "1" {
			http.Redirect(w, r, "/redirect-target", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("A"), 32*1024))
	}))
	defer srv.Close()

	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	portNum, _ := strconv.Atoi(portStr)
	cbPort := uint16(portNum)

	mgr := newAuthPromptManager(nil)
	p := mgr.OpenBrokerEvent(8888, PendingAuthPrompt{
		Kind:         "oauth_handoff",
		Title:        "Wrangler Login",
		AuthorizeURL: "https://dash.cloudflare.com/oauth2/auth",
		CallbackPort: cbPort,
		CallbackPath: "/oauth/callback",
	})

	// SSRF / path-traversal / fragment / IPv4-mapped IPv6 / mismatch checks must fail without consuming prompt.
	badCases := []string{
		"https://localhost:" + portStr + "/oauth/callback?code=1",
		"http://evil.example:" + portStr + "/oauth/callback?code=1",
		"http://[::ffff:127.0.0.1]:" + portStr + "/oauth/callback?code=1",
		"http://localhost:9999/oauth/callback?code=1",
		"http://localhost:" + portStr + "/wrong/path?code=1",
		"http://localhost:" + portStr + "/oauth/../admin?code=1",
		"http://localhost:" + portStr + "/oauth/%2e%2e/admin?code=1",
		"http://localhost:" + portStr + "/oauth/callback?code=1#frag",
		"http://user@localhost:" + portStr + "/oauth/callback?code=1",
	}
	for _, bad := range badCases {
		st, _, berr := mgr.ForwardOAuthCallback(p.PromptID, 8888, bad, 7681, nil)
		if berr == nil || st < 400 {
			t.Fatalf("expected rejection for %q, got status=%d err=%v", bad, st, berr)
		}
	}
	// Self web port or forbidden broker port must be rejected.
	if st, _, ferr := mgr.ForwardOAuthCallback(p.PromptID, 8888, "http://localhost:"+portStr+"/oauth/callback?code=1", cbPort, nil); ferr == nil || st != http.StatusForbidden {
		t.Fatalf("expected 403 when target equals selfWebPort, got status=%d err=%v", st, ferr)
	}
	if st, _, ferr := mgr.ForwardOAuthCallback(p.PromptID, 8888, "http://localhost:"+portStr+"/oauth/callback?code=1", 7681, map[uint16]bool{cbPort: true}); ferr == nil || st != http.StatusForbidden {
		t.Fatalf("expected 403 when target in forbiddenPorts, got status=%d err=%v", st, ferr)
	}

	// Valid callback forwards once with Host: localhost:<port>, caps >16KB body, and consumes prompt.
	validURL := "http://localhost:" + portStr + "/oauth/callback?code=secret_code_123&state=xyz"
	st, msg, err := mgr.ForwardOAuthCallback(p.PromptID, 8888, validURL, 7681, nil)
	if err != nil || st != http.StatusOK || msg == "" {
		t.Fatalf("valid oauth callback failed: st=%d msg=%q err=%v", st, msg, err)
	}
	if gotHost != "localhost:"+portStr || gotPath != "/oauth/callback" || gotQuery != "code=secret_code_123&state=xyz" {
		t.Fatalf("unexpected forwarded request: host=%q path=%q query=%q", gotHost, gotPath, gotQuery)
	}

	// Replay must fail with 410 Gone.
	if st2, _, err2 := mgr.ForwardOAuthCallback(p.PromptID, 8888, validURL, 7681, nil); st2 != http.StatusGone || err2 == nil {
		t.Fatalf("expected 410 Gone on OAuth replay, got st=%d err=%v", st2, err2)
	}

	// 302 redirect must NOT be followed.
	pRedir := mgr.OpenBrokerEvent(8889, PendingAuthPrompt{
		Kind:         "oauth_handoff",
		Title:        "Redirect Test",
		AuthorizeURL: "https://dash.cloudflare.com/oauth2/auth",
		CallbackPort: cbPort,
		CallbackPath: "/oauth/callback",
	})
	st3, _, err3 := mgr.ForwardOAuthCallback(pRedir.PromptID, 8889, "http://localhost:"+portStr+"/oauth/callback?redir=1", 7681, nil)
	if err3 != nil || st3 != http.StatusFound {
		t.Fatalf("expected 302 without following redirect, got st=%d err=%v", st3, err3)
	}
	if redirectHit {
		t.Fatal("OAuth forwarder must NOT follow 30x redirects")
	}
}

func TestAuthPromptHTTPRoutes(t *testing.T) {
	mux := http.NewServeMux()
	checkAuth := func(w http.ResponseWriter, r *http.Request) bool { return true }
	mgr := registerAgyChatRoutes(context.Background(), mux, checkAuth, func(uint32) string { return "" })
	if mgr == nil || mgr.authPrompts == nil {
		t.Fatal("expected agyManager with authPrompts")
	}
	hookTok := readLocalHookToken()

	// 1. Relay-injected context must be rejected on internal auth-event hook.
	reqRelay := httptest.NewRequest(http.MethodPost, "/api/agy/internal/auth-event", strings.NewReader(`{"wt_pid":123,"action":"clear"}`))
	reqRelay.RemoteAddr = "127.0.0.1:54321"
	reqRelay.Header.Set("X-Hook-Token", hookTok)
	reqRelay = reqRelay.WithContext(context.WithValue(reqRelay.Context(), relayDeviceCtxKey, RelayAuthContext{DeviceID: "dev-test"}))
	recRelay := httptest.NewRecorder()
	mux.ServeHTTP(recRelay, reqRelay)
	if recRelay.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for relay context on internal hook, got %d", recRelay.Code)
	}

	// 2. Valid loopback internal auth-event opens prompt; GET /api/agy/auth/pending returns it with Cache-Control: no-store.
	openBody, _ := json.Marshal(map[string]any{
		"wt_pid": 9101,
		"action": "open",
		"prompt": PendingAuthPrompt{
			Kind:       "pty_secret",
			Title:      "SSH Password",
			SourceHint: "password:",
			Fields:     []PendingAuthField{{Key: "password", Label: "密码", Kind: "password", Required: true}},
			EchoState:  "unknown",
		},
	})
	reqOpen := httptest.NewRequest(http.MethodPost, "/api/agy/internal/auth-event", bytes.NewReader(openBody))
	reqOpen.RemoteAddr = "127.0.0.1:54321"
	reqOpen.Header.Set("X-Hook-Token", hookTok)
	recOpen := httptest.NewRecorder()
	mux.ServeHTTP(recOpen, reqOpen)
	if recOpen.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on auth-event open, got %d", recOpen.Code)
	}

	reqPend := httptest.NewRequest(http.MethodGet, "/api/agy/auth/pending?pid=9101", nil)
	recPend := httptest.NewRecorder()
	mux.ServeHTTP(recPend, reqPend)
	if recPend.Code != http.StatusOK || recPend.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected pending response: code=%d cc=%q", recPend.Code, recPend.Header().Get("Cache-Control"))
	}
	var pendResp struct {
		OK     bool               `json:"ok"`
		Prompt *PendingAuthPrompt `json:"pending_auth_prompt"`
	}
	if err := json.Unmarshal(recPend.Body.Bytes(), &pendResp); err != nil || !pendResp.OK || pendResp.Prompt == nil {
		t.Fatalf("expected pending prompt in JSON, got %q", recPend.Body.String())
	}

	// 3. Submit without confirmEchoOn on echo_state=unknown -> 409 echo_confirm_required.
	subBody, _ := json.Marshal(map[string]any{
		"prompt_id": pendResp.Prompt.PromptID,
		"wt_pid":    9101,
		"values":    map[string]string{"password": "pw"},
	})
	reqSub := httptest.NewRequest(http.MethodPost, "/api/agy/auth/submit", bytes.NewReader(subBody))
	recSub := httptest.NewRecorder()
	mux.ServeHTTP(recSub, reqSub)
	if recSub.Code != http.StatusConflict || !strings.Contains(recSub.Body.String(), "echo_confirm_required") {
		t.Fatalf("expected 409 echo_confirm_required, got %d %s", recSub.Code, recSub.Body.String())
	}

	// 4. Cancel clears pending prompt.
	canBody, _ := json.Marshal(map[string]any{
		"prompt_id": pendResp.Prompt.PromptID,
		"wt_pid":    9101,
	})
	reqCan := httptest.NewRequest(http.MethodPost, "/api/agy/auth/cancel", bytes.NewReader(canBody))
	recCan := httptest.NewRecorder()
	mux.ServeHTTP(recCan, reqCan)
	if recCan.Code != http.StatusOK {
		t.Fatalf("expected 200 on cancel, got %d", recCan.Code)
	}
	if mgr.authPrompts.GetForWT(9101) != nil {
		t.Fatal("expected prompt cleared after cancel")
	}
}

func TestDiscoverLocalWebPortChecksLivePID(t *testing.T) {
	t.Setenv("IFLYTERM_WEB_PORT", "")
	dir := t.TempDir()

	// Missing web.json -> must return 0 (no blind 7681 fallback).
	if got := discoverLocalWebPortFromDir(dir); got != 0 {
		t.Fatalf("expected 0 when web.json missing, got %d", got)
	}

	// Stale web.json with dead/invalid PID -> must return 0.
	stalePath := filepath.Join(dir, "web.json")
	if err := os.WriteFile(stalePath, []byte(`{"pid":9999999,"port":7681}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := discoverLocalWebPortFromDir(dir); got != 0 {
		t.Fatalf("expected 0 for dead PID in web.json, got %d", got)
	}
	if err := os.WriteFile(stalePath, []byte(`{"pid":0,"port":7681}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := discoverLocalWebPortFromDir(dir); got != 0 {
		t.Fatalf("expected 0 for zero PID in web.json, got %d", got)
	}

	// Live PID (current test process) -> returns configured port.
	liveJSON, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "port": 17681})
	if err := os.WriteFile(stalePath, liveJSON, 0600); err != nil {
		t.Fatal(err)
	}
	if got := discoverLocalWebPortFromDir(dir); got != 17681 {
		t.Fatalf("expected 17681 for live PID in web.json, got %d", got)
	}
}

func TestOAuthURLSpoofingAndShellPromptSuppression(t *testing.T) {
	// P1-1: Backslash/userinfo URL spoofing must never produce an oauth_handoff prompt.
	spoofCases := [][]string{
		{
			"Open browser:",
			`https://evil.com\@accounts.google.com/o/oauth2/auth?redirect_uri=http%3A%2F%2Flocalhost%3A8976%2Fcallback&state=s1`,
			"Waiting for callback...",
		},
		{
			"Open browser:",
			`https://user:pass@accounts.google.com/o/oauth2/auth?redirect_uri=http%3A%2F%2Flocalhost%3A8976%2Fcallback&state=s2`,
			"Waiting for callback...",
		},
		{
			"Open browser:",
			`https://@accounts.google.com/o/oauth2/auth?redirect_uri=http%3A%2F%2Flocalhost%3A8976%2Fcallback&state=s3`,
			"Waiting for callback...",
		},
		{
			"! First copy your one-time code: A1B2-C3D4",
			`Press Enter to open https://evil.com\@github.com/login/device in your browser...`,
		},
	}
	for idx, lines := range spoofCases {
		if got := parseTerminalAuthPrompt(lines, len(lines)-1, 120, "unknown", "node"); got != nil {
			t.Fatalf("spoof case %d must be rejected, got %+v", idx, got)
		}
	}

	// P2-2: Once terminal returns to an interactive shell prompt, scrollback OAuth URL must NOT re-trigger.
	afterOAuth := []string{
		"Opening https://dash.cloudflare.com/oauth2/auth?redirect_uri=http%3A%2F%2Flocalhost%3A8976%2Foauth%2Fcallback&state=done",
		"Successfully logged in.",
		`PS D:\workspace>`,
	}
	if got := parseTerminalAuthPrompt(afterOAuth, 2, 120, "enabled", "pwsh"); got != nil {
		t.Fatalf("shell prompt after OAuth must suppress scrollback OAuth URL, got %+v", got)
	}

	// P2-2: Canceled OAuth prompt is suppressed for the same signature, while a new state still opens.
	now := time.Unix(1700001000, 0)
	mgr := newAuthPromptManager(nil)
	mgr.nowFn = func() time.Time { return now }
	oauth1 := PendingAuthPrompt{
		Kind:         "oauth_handoff",
		Title:        "Login",
		AuthorizeURL: "https://dash.cloudflare.com/oauth2/auth?state=s1",
		CallbackHost: "localhost",
		CallbackPort: 8976,
		CallbackPath: "/oauth/callback",
	}
	opened := mgr.OpenBrokerEvent(9201, oauth1)
	if opened == nil {
		t.Fatal("expected initial oauth prompt to open")
	}
	if !mgr.Cancel(opened.PromptID, 9201, false, nil) {
		t.Fatal("expected cancel to succeed")
	}
	if reopen := mgr.OpenBrokerEvent(9201, oauth1); reopen != nil {
		t.Fatalf("canceled oauth signature must be suppressed, got %+v", reopen)
	}
	oauth2 := oauth1
	oauth2.AuthorizeURL = "https://dash.cloudflare.com/oauth2/auth?state=s2"
	if reopenNew := mgr.OpenBrokerEvent(9201, oauth2); reopenNew == nil {
		t.Fatal("new oauth signature must not be suppressed")
	}
}

func TestAuthPromptWatcherGenRace(t *testing.T) {
	inSnap := make(chan struct{})
	releaseSnap := make(chan struct{})
	w := newAuthPromptWatcher(
		9301,
		func() ([]string, int, int) {
			close(inSnap)
			<-releaseSnap
			return []string{"deploy@host's password:"}, 0, 80
		},
		func() string { return "disabled" },
		func() string { return "ssh" },
	)
	w.portFn = func() int { return 0 }
	w.tokenFn = func() string { return "" }
	defer w.Close()

	doneScan := make(chan struct{})
	go func() {
		defer close(doneScan)
		w.scanNow()
	}()
	<-inSnap
	// User input arrives while scanNow() is still executing snapFn/fgProcFn.
	w.OnInput()
	close(releaseSnap)
	<-doneScan

	if w.HasActivePrompt() {
		t.Fatal("stale scanNow() result after OnInput() must be discarded by generation guard")
	}
}

func TestPtySecretMultiFieldCancelRace(t *testing.T) {
	mgr := newAuthPromptManager(nil)
	p := mgr.OpenBrokerEvent(9401, PendingAuthPrompt{
		Kind:       "pty_secret",
		Title:      "Login",
		SourceHint: "Username:",
		Fields: []PendingAuthField{
			{Key: "username", Label: "用户名", Kind: "text", Required: true},
			{Key: "password", Label: "密码", Kind: "password", Required: true},
		},
		EchoState: "disabled",
	})
	if p == nil {
		t.Fatal("expected multi-field prompt to open")
	}
	firstWritten := make(chan struct{})
	var mu sync.Mutex
	var writes [][]byte
	writer := func(pid uint32, b []byte, confirm bool) error {
		mu.Lock()
		cp := make([]byte, len(b))
		copy(cp, b)
		writes = append(writes, cp)
		n := len(writes)
		mu.Unlock()
		if n == 1 {
			close(firstWritten)
		}
		return nil
	}

	statusCh := make(chan int, 1)
	go func() {
		st, _ := mgr.Submit(p.PromptID, 9401, false, false, map[string]string{
			"username": "alice",
			"password": "super-secret-password",
		}, writer)
		statusCh <- st
	}()

	<-firstWritten
	if !mgr.Cancel(p.PromptID, 9401, false, nil) {
		t.Fatal("expected Cancel to succeed during inter-field wait")
	}
	st := <-statusCh
	if st != http.StatusGone {
		t.Fatalf("expected 410 Gone when canceled mid-submit, got %d", st)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(writes) != 1 || string(writes[0]) != "alice\r" {
		t.Fatalf("second password field must NEVER be written after Cancel, got writes=%q", writes)
	}
}

func TestForwardOAuthCallbackHostAndListenPorts(t *testing.T) {
	var gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	portNum, _ := strconv.Atoi(portStr)
	cbPort := uint16(portNum)

	mgr := newAuthPromptManager(nil)
	p := mgr.OpenBrokerEvent(9501, PendingAuthPrompt{
		Kind:         "oauth_handoff",
		Title:        "Local Callback",
		AuthorizeURL: "https://accounts.google.com/o/oauth2/auth",
		CallbackHost: "127.0.0.1",
		CallbackPort: cbPort,
		CallbackPath: "/cb",
	})

	// P2-1: In-memory listenPorts must block forwarding even when selfWebPort=0 and forbiddenPorts=nil (Relay mode).
	mgr.SetListenPorts([]uint16{cbPort})
	if st, _, ferr := mgr.ForwardOAuthCallback(p.PromptID, 9501, "http://127.0.0.1:"+portStr+"/cb?code=1", 0, nil); st != http.StatusForbidden || ferr == nil {
		t.Fatalf("expected 403 when target port is in manager listenPorts, got st=%d err=%v", st, ferr)
	}

	// P2-6: Clear listenPorts and verify 127.0.0.1 Host header is preserved verbatim.
	mgr.SetListenPorts([]uint16{7681})
	st, _, ferr := mgr.ForwardOAuthCallback(p.PromptID, 9501, "http://127.0.0.1:"+portStr+"/cb?code=1", 0, nil)
	if st != http.StatusOK || ferr != nil {
		t.Fatalf("expected 200 forwarding 127.0.0.1 callback, got st=%d err=%v", st, ferr)
	}
	if gotHost != "127.0.0.1:"+portStr {
		t.Fatalf("expected Host header 127.0.0.1:%s, got %q", portStr, gotHost)
	}
}

func TestIsSafePrivateAskpassDir(t *testing.T) {
	tmp := t.TempDir()
	privDir := filepath.Join(tmp, "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !isSafePrivateAskpassDir(privDir) {
		t.Fatalf("expected 0700 directory %q to pass validation", privDir)
	}
	regFile := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if isSafePrivateAskpassDir(regFile) {
		t.Fatal("regular file must fail private askpass dir validation")
	}
	if runtime.GOOS != "windows" {
		worldDir := filepath.Join(tmp, "world")
		if err := os.Mkdir(worldDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(worldDir, 0o755)
		if isSafePrivateAskpassDir(worldDir) {
			t.Fatal("group/other accessible directory must fail Unix private askpass dir validation")
		}
		linkDir := filepath.Join(tmp, "link")
		if err := os.Symlink(privDir, linkDir); err == nil {
			if isSafePrivateAskpassDir(linkDir) {
				t.Fatal("symlink must fail Unix private askpass dir validation")
			}
		}
	}
}
