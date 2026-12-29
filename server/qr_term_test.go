package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRenderTerminalQRAuthorizeAndPairURI(t *testing.T) {
	authURL := "https://auth.ifly.qzz.io/authorize?code=ABCD-EFGH"
	qrAuth, gridAuth, colsAuth, rowsAuth, err := renderTerminalQRInfo(authURL)
	if err != nil {
		t.Fatalf("renderTerminalQRInfo(authURL) failed: %v", err)
	}
	if !strings.ContainsAny(qrAuth, "█▀▄") {
		t.Fatalf("expected half-block QR glyphs in output")
	}
	if qrQuietZoneForSize(len(gridAuth)) != 2 {
		t.Fatalf("expected compact auth QR (n=%d) to use qz=2", len(gridAuth))
	}
	if colsAuth != len(gridAuth)+4+2 || rowsAuth != (len(gridAuth)+4+1)/2 {
		t.Fatalf("unexpected auth QR dimensions: cols=%d rows=%d n=%d", colsAuth, rowsAuth, len(gridAuth))
	}

	// Simulate a full official pair URI (~460 bytes with pt=).
	pairURI := "iflyterm://pair?v=1&mode=relay&relay=wss%3A%2F%2Frelay-term.ifly.qzz.io%3A18445%2Fv1&node=0123456789abcdef0123456789abcdef&fp=" +
		strings.Repeat("a", 64) + "&code=" + strings.Repeat("b", 32) + "&pt=ift1." + strings.Repeat("x", 180) + "." + strings.Repeat("y", 86) + "&name=WorkPC"
	qrPair, grid, colsPair, rowsPair, err := renderTerminalQRInfo(pairURI)
	if err != nil {
		t.Fatalf("renderTerminalQRInfo(pairURI len=%d) failed: %v", len(pairURI), err)
	}
	// Verify top-left 7x7 finder pattern outer ring is dark.
	for i := 0; i < 7; i++ {
		if grid[0][i] != 1 || grid[6][i] != 1 || grid[i][0] != 1 || grid[i][6] != 1 {
			t.Fatalf("corrupted top-left finder pattern at i=%d", i)
		}
	}
	if qrQuietZoneForSize(len(grid)) != 1 {
		t.Fatalf("expected large relay QR (n=%d) to tighten to qz=1", len(grid))
	}
	if colsPair != len(grid)+2+2 || rowsPair != (len(grid)+2+1)/2 {
		t.Fatalf("unexpected relay QR dimensions: cols=%d rows=%d n=%d", colsPair, rowsPair, len(grid))
	}
	lines := strings.Split(strings.TrimSuffix(qrPair, "\n"), "\n")
	if len(lines) != rowsPair || len(lines) < 20 {
		t.Fatalf("expected %d QR lines, got %d", rowsPair, len(lines))
	}
}

func TestQRFitsTerminalBounds(t *testing.T) {
	if !qrFitsTerminal(75, 37, 0, 0, 4) {
		t.Fatal("unknown terminal size should default to fits=true")
	}
	if !qrFitsTerminal(75, 37, 120, 41, 4) {
		t.Fatal("exact boundary 37+4 == 41 should fit")
	}
	if qrFitsTerminal(75, 37, 120, 30, 4) {
		t.Fatal("37-row relay QR must not fit in 30-row terminal")
	}
	if qrFitsTerminal(75, 37, 70, 50, 4) {
		t.Fatal("75-col QR must not fit in 70-col terminal")
	}
	if !qrFitsTerminal(35, 17, 80, 24, 4) {
		t.Fatal("compact auth QR (35x17) should fit in 80x24 terminal")
	}
}

func TestRenderQRSVGAndEphemeralServerSecurity(t *testing.T) {
	grid, err := encodeQRMatrix("iflyterm://pair?v=1&direct=http%3A%2F%2F192.168.1.10%3A7681&name=Demo")
	if err != nil {
		t.Fatalf("encodeQRMatrix failed: %v", err)
	}
	htmlDoc := renderBrowserQRHTML(grid, browserQRPageOptions{
		Title:          `Test <script>alert(1)</script>`,
		Subtitle:       `Sub "quote" & tag`,
		HighlightLabel: "授权码",
		HighlightValue: "ABCD-1234",
		DisplayLink:    "iflyterm://pair?a=1&b=<2>",
	})
	if strings.Contains(htmlDoc, "<script>") {
		t.Fatal("HTML must escape script tags in dynamic title")
	}
	if !strings.Contains(htmlDoc, "<svg ") || !strings.Contains(htmlDoc, `shape-rendering="crispEdges"`) {
		t.Fatal("expected inline crisp SVG QR in rendered HTML")
	}
	if !strings.Contains(htmlDoc, "ABCD-1234") {
		t.Fatal("expected highlight value in HTML")
	}

	srv, err := startEphemeralQRServer(htmlDoc)
	if err != nil {
		t.Fatalf("startEphemeralQRServer failed: %v", err)
	}
	defer srv.Close()

	if !strings.HasPrefix(srv.URL, "http://127.0.0.1:") || !strings.Contains(srv.URL, "/qr/") {
		t.Fatalf("unexpected ephemeral QR URL: %q", srv.URL)
	}

	client := &http.Client{Timeout: 3 * time.Second}

	// Wrong path must return 404.
	wrongURL := srv.URL[:strings.Index(srv.URL, "/qr/")] + "/qr/00000000000000000000000000000000"
	resp404, err := client.Get(wrongURL)
	if err != nil {
		t.Fatalf("GET wrong path failed: %v", err)
	}
	_ = resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for wrong nonce, got %d", resp404.StatusCode)
	}

	// POST to valid path must return 405.
	resp405, err := client.Post(srv.URL, "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatalf("POST valid path failed: %v", err)
	}
	_ = resp405.Body.Close()
	if resp405.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST, got %d", resp405.StatusCode)
	}

	// Valid GET must return 200 with strict security headers and mark fetched.
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET valid path failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("expected Cache-Control: no-store, got %q", resp.Header.Get("Cache-Control"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options: nosniff, got %q", resp.Header.Get("X-Content-Type-Options"))
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("expected strict CSP, got %q", resp.Header.Get("Content-Security-Policy"))
	}
	if !strings.Contains(string(bodyBytes), "<svg ") {
		t.Fatal("expected SVG body from ephemeral QR server")
	}
	if !srv.WaitFetched(context.Background(), 200*time.Millisecond, 1*time.Millisecond) {
		t.Fatal("expected WaitFetched to report true after GET")
	}

	// Close shuts down cleanly and is idempotent.
	srv.Close()
	srv.Close()
}

func TestPresentPairingQRSmallScreenAutoBrowserAndFallbacks(t *testing.T) {
	pairURI := "iflyterm://pair?v=1&mode=relay&relay=wss%3A%2F%2Frelay-term.ifly.qzz.io%3A18445%2Fv1&node=0123456789abcdef0123456789abcdef&fp=" +
		strings.Repeat("a", 64) + "&code=" + strings.Repeat("b", 32) + "&pt=ift1." + strings.Repeat("x", 180) + "." + strings.Repeat("y", 86) + "&name=WorkPC"

	// 1) Small desktop terminal (120x30) + relay QR -> auto-opens browser SVG QR and waits for fetch.
	var out1, errOut1 bytes.Buffer
	openedURL := ""
	cleanup1 := presentPairingQR(qrPresentationOptions{
		Out:              &out1,
		ErrOut:           &errOut1,
		Mode:             qrModeAuto,
		Payload:          pairURI,
		Title:            "中转扫码配对",
		DisplayLink:      pairURI,
		ReserveRows:      4,
		KeepAlive:        false,
		detectTermSizeFn: func() (int, int, bool) { return 120, 30, true },
		hasDesktopEnvFn:  func() bool { return true },
		openBrowserFn: func(u string) error {
			openedURL = u
			go func() {
				resp, err := http.Get(u)
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
		fetchTimeout: 2 * time.Second,
		fetchGrace:   10 * time.Millisecond,
	})
	cleanup1()
	if openedURL == "" {
		t.Fatal("expected small terminal to auto-open browser QR")
	}
	if !strings.Contains(out1.String(), "[小屏自适应]") {
		t.Fatalf("expected small-screen auto notice, got: %s", out1.String())
	}
	if strings.ContainsAny(out1.String(), "█▀▄") {
		t.Fatal("should not dump terminal half-blocks when browser QR opened cleanly")
	}

	// 2) Narrow headless SSH pane (60x50) -> refuses to dump wrapped unreadable half-blocks.
	var out2, errOut2 bytes.Buffer
	cleanup2 := presentPairingQR(qrPresentationOptions{
		Out:              &out2,
		ErrOut:           &errOut2,
		Mode:             qrModeAuto,
		Payload:          pairURI,
		ReserveRows:      4,
		detectTermSizeFn: func() (int, int, bool) { return 60, 50, true },
		hasDesktopEnvFn:  func() bool { return false },
	})
	cleanup2()
	if strings.ContainsAny(out2.String(), "█▀▄") {
		t.Fatal("narrow terminal must not dump wrapped half-blocks in auto mode")
	}
	if !strings.Contains(out2.String(), "当前终端宽度不足") {
		t.Fatalf("expected narrow-width warning, got: %s", out2.String())
	}

	// 3) Forced --term-qr prints half-blocks even on small terminal.
	var out3, errOut3 bytes.Buffer
	cleanup3 := presentPairingQR(qrPresentationOptions{
		Out:              &out3,
		ErrOut:           &errOut3,
		Mode:             qrModeTerm,
		Payload:          pairURI,
		ReserveRows:      4,
		detectTermSizeFn: func() (int, int, bool) { return 60, 24, true },
		hasDesktopEnvFn:  func() bool { return true },
		openBrowserFn: func(string) error {
			t.Fatal("--term-qr must not launch browser")
			return nil
		},
	})
	cleanup3()
	if !strings.ContainsAny(out3.String(), "█▀▄") {
		t.Fatal("expected --term-qr to render terminal half-block QR")
	}

	// 4) Browser launch failure gracefully falls back to terminal QR when width fits.
	var out4, errOut4 bytes.Buffer
	cleanup4 := presentPairingQR(qrPresentationOptions{
		Out:              &out4,
		ErrOut:           &errOut4,
		Mode:             qrModeAuto,
		Payload:          pairURI,
		ReserveRows:      4,
		detectTermSizeFn: func() (int, int, bool) { return 120, 30, true },
		hasDesktopEnvFn:  func() bool { return true },
		openBrowserFn: func(string) error {
			return errors.New("browser unavailable")
		},
	})
	cleanup4()
	if !strings.Contains(errOut4.String(), "已回退到终端显示") {
		t.Fatalf("expected fallback notice on stderr, got: %s", errOut4.String())
	}
	if !strings.ContainsAny(out4.String(), "█▀▄") {
		t.Fatal("expected fallback to render terminal QR when width fits")
	}
}
