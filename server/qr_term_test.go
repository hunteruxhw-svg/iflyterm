package main

import (
	"strings"
	"testing"
)

func TestRenderTerminalQRAuthorizeAndPairURI(t *testing.T) {
	authURL := "https://auth.ifly.qzz.io/authorize?code=ABCD-EFGH"
	qrAuth, err := renderTerminalQR(authURL)
	if err != nil {
		t.Fatalf("renderTerminalQR(authURL) failed: %v", err)
	}
	if !strings.ContainsAny(qrAuth, "█▀▄") {
		t.Fatalf("expected half-block QR glyphs in output")
	}

	// Simulate a full official pair URI (~460 bytes with pt=).
	pairURI := "iflyterm://pair?v=1&mode=relay&relay=wss%3A%2F%2Frelay-term.ifly.qzz.io%3A18445%2Fv1&node=0123456789abcdef0123456789abcdef&fp=" +
		strings.Repeat("a", 64) + "&code=" + strings.Repeat("b", 32) + "&pt=ift1." + strings.Repeat("x", 180) + "." + strings.Repeat("y", 86) + "&name=WorkPC"
	grid, err := encodeQRMatrix(pairURI)
	if err != nil {
		t.Fatalf("encodeQRMatrix(pairURI len=%d) failed: %v", len(pairURI), err)
	}
	// Verify top-left 7x7 finder pattern outer ring is dark.
	for i := 0; i < 7; i++ {
		if grid[0][i] != 1 || grid[6][i] != 1 || grid[i][0] != 1 || grid[i][6] != 1 {
			t.Fatalf("corrupted top-left finder pattern at i=%d", i)
		}
	}
	qrPair, err := renderTerminalQR(pairURI)
	if err != nil {
		t.Fatalf("renderTerminalQR(pairURI) failed: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(qrPair, "\n"), "\n")
	if len(lines) < 20 {
		t.Fatalf("expected compact multi-line QR output, got %d lines", len(lines))
	}
}
