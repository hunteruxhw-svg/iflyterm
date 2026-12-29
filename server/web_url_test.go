package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestBuildWebAccessURLsWildcardAndLAN(t *testing.T) {
	// 1. 0.0.0.0 with allowLAN=true expands to loopback + Tailscale + up to 3 RFC1918 LAN IPs.
	urls := buildWebAccessURLsWithEnv(webURLBuildOpts{
		Addrs:    []string{"0.0.0.0:7681"},
		Port:     7681,
		Token:    "tok123",
		NoAuth:   false,
		AllowLAN: true,
	}, "100.64.10.2", []string{"192.168.1.10", "10.0.0.5", "172.16.0.8", "192.168.2.9"})

	if len(urls) != 5 {
		t.Fatalf("expected 5 expanded urls (1 local + 1 ts + 3 lan), got %d: %+v", len(urls), urls)
	}
	if urls[0].Scope != "local" || urls[0].URL != "http://127.0.0.1:7681/?token=tok123" || !urls[0].Reachable {
		t.Fatalf("unexpected local url: %+v", urls[0])
	}
	if urls[1].Scope != "tailscale" || urls[1].URL != "http://100.64.10.2:7681/?token=tok123" {
		t.Fatalf("unexpected tailscale url: %+v", urls[1])
	}
	if urls[2].Scope != "lan" || urls[2].URL != "http://192.168.1.10:7681/?token=tok123" {
		t.Fatalf("unexpected lan url: %+v", urls[2])
	}

	// 2. --no-token strips token even when NoAuth=false.
	redacted := buildWebAccessURLsWithEnv(webURLBuildOpts{
		Addrs:        []string{"0.0.0.0:7681"},
		Port:         7681,
		Token:        "secret-token-xyz",
		NoAuth:       false,
		AllowLAN:     false,
		NoToken:      true,
		TerminalMode: true,
		PID:          4242,
	}, "", nil)
	if len(redacted) != 1 {
		t.Fatalf("expected 1 local url, got %+v", redacted)
	}
	if strings.Contains(redacted[0].URL, "secret-token-xyz") {
		t.Fatalf("redacted url must not leak token: %s", redacted[0].URL)
	}
	if redacted[0].URL != "http://127.0.0.1:7681/terminal?pid=4242" {
		t.Fatalf("unexpected terminal pid url: %s", redacted[0].URL)
	}
}

func TestBuildWebAccessURLsGatesAndIPv6(t *testing.T) {
	// 1. Explicit LAN IP without --allow-lan must be marked unreachable and never picked by --open.
	lanBlocked := buildWebAccessURLsWithEnv(webURLBuildOpts{
		Addrs:    []string{"192.168.1.50:7681"},
		Port:     7681,
		NoAuth:   true,
		AllowLAN: false,
	}, "", nil)
	if len(lanBlocked) != 1 || lanBlocked[0].Reachable {
		t.Fatalf("explicit LAN bind without --allow-lan must be unreachable: %+v", lanBlocked)
	}
	if _, ok := pickOpenableWebURL(lanBlocked); ok {
		t.Fatal("pickOpenableWebURL must not pick an unreachable 403 LAN url")
	}

	// 2. IPv6 loopback uses proper bracket formatting; IPv6 ULA is marked unreachable.
	v6 := buildWebAccessURLsWithEnv(webURLBuildOpts{
		Addrs:    []string{"[::1]:7681", "[fd7a:115c:a1e0::1]:7681"},
		Port:     7681,
		NoAuth:   true,
		AllowLAN: true,
	}, "", nil)
	if len(v6) != 2 {
		t.Fatalf("expected 2 ipv6 entries, got %+v", v6)
	}
	if v6[0].URL != "http://[::1]:7681/" || !v6[0].Reachable || v6[0].Scope != "local" {
		t.Fatalf("unexpected ipv6 loopback entry: %+v", v6[0])
	}
	if v6[1].URL != "http://[fd7a:115c:a1e0::1]:7681/" || v6[1].Reachable {
		t.Fatalf("ipv6 ULA must be marked unreachable: %+v", v6[1])
	}
	chosen, ok := pickOpenableWebURL(v6)
	if !ok || chosen.URL != "http://[::1]:7681/" {
		t.Fatalf("expected ipv6 loopback to be chosen, got %+v (%v)", chosen, ok)
	}
}

func TestValidateExternalWebURL(t *testing.T) {
	good := []string{
		"http://127.0.0.1:7681/",
		"http://127.0.0.1:7681/?pid=123&token=abcdef",
		"https://term.example.com/terminal?pid=1",
		"http://[::1]:7681/",
	}
	for _, u := range good {
		if err := validateExternalWebURL(u); err != nil {
			t.Fatalf("expected valid url %q, got err: %v", u, err)
		}
	}
	bad := []string{
		"",
		"file:///C:/Windows/win.ini",
		"javascript:alert(1)",
		"http://user:pass@127.0.0.1:7681/",
		"http://127.0.0.1:7681/a b",
		"http://127.0.0.1:7681/\"calc\"",
		`http://\evil.com/`,
		"http://127.0.0.1:7681/\ncalc",
	}
	for _, u := range bad {
		if err := validateExternalWebURL(u); err == nil {
			t.Fatalf("expected invalid url %q to be rejected", u)
		}
	}
}

func TestRunWebURLCLIArgValidation(t *testing.T) {
	if code := runWebURLCLI([]string{"--current", "--pid", "123"}); code != 2 {
		t.Fatalf("--current + --pid should exit 2, got %d", code)
	}
	if code := runWebURLCLI([]string{"--current", "--pid=123"}); code != 2 {
		t.Fatalf("--current + --pid=123 should exit 2, got %d", code)
	}
	if code := runWebURLCLI([]string{"--pid=notanumber"}); code != 2 {
		t.Fatalf("invalid --pid= should exit 2, got %d", code)
	}
	if code := runWebURLCLI([]string{"--pid", "notanumber"}); code != 2 {
		t.Fatalf("invalid --pid should exit 2, got %d", code)
	}
	if code := runWebURLCLI([]string{"--pid"}); code != 2 {
		t.Fatalf("missing --pid value should exit 2, got %d", code)
	}
	if code := runWebURLCLI([]string{"--unknown-flag"}); code != 2 {
		t.Fatalf("unknown flag should exit 2, got %d", code)
	}
}

func TestPickOpenablePriorityAndRedactedFailureHint(t *testing.T) {
	// Priority: reachable local > reachable tailscale > reachable lan
	candidates := []webAccessURL{
		{Scope: "lan", URL: "http://192.168.1.10:7681/", Reachable: true},
		{Scope: "tailscale", URL: "http://100.64.1.2:7681/", Reachable: true},
		{Scope: "local", URL: "http://127.0.0.1:7681/", Reachable: true},
	}
	chosen, ok := pickOpenableWebURL(candidates)
	if !ok || chosen.Scope != "local" {
		t.Fatalf("expected local priority, got %+v (%v)", chosen, ok)
	}

	// Without local, prefer first reachable (in listed order)
	noLocal := []webAccessURL{
		{Scope: "lan", URL: "http://192.168.1.10:7681/", Reachable: false},
		{Scope: "tailscale", URL: "http://100.64.1.2:7681/", Reachable: true},
		{Scope: "lan", URL: "http://10.0.0.5:7681/", Reachable: true},
	}
	chosen2, ok2 := pickOpenableWebURL(noLocal)
	if !ok2 || chosen2.Scope != "tailscale" {
		t.Fatalf("expected reachable tailscale, got %+v (%v)", chosen2, ok2)
	}

	// --no-token --open failure path must NEVER leak plaintext token to stderr
	secretURL := "http://127.0.0.1:7681/?token=supersecret48hex"
	hintRedacted := formatOpenBrowserFailureHint(secretURL, true, true)
	if strings.Contains(hintRedacted, "supersecret48hex") || !strings.Contains(hintRedacted, "iflyterm url") {
		t.Fatalf("redacted failure hint leaked token or missed guidance: %q", hintRedacted)
	}
	hintJSON := formatOpenBrowserFailureHint(secretURL, false, true)
	if !strings.Contains(hintJSON, secretURL) {
		t.Fatalf("non-redacted json failure hint should show url, got %q", hintJSON)
	}

	// Empty build result must be non-nil slice so JSON encodes [] instead of null
	empty := buildWebAccessURLsWithEnv(webURLBuildOpts{Addrs: []string{"   "}}, "", nil)
	if empty == nil {
		t.Fatal("expected non-nil empty slice for JSON encoding")
	}

	// Loopback-only addrs should skip Tailscale lookup
	if addrsNeedTailscaleLookup([]string{"127.0.0.1:7681", "[::1]:7681"}) {
		t.Fatal("loopback-only addrs should not trigger Tailscale lookup")
	}
	if !addrsNeedTailscaleLookup([]string{"0.0.0.0:7681"}) {
		t.Fatal("wildcard addr must trigger Tailscale lookup")
	}
}

func TestPrintWebAccessURLsRedactedGuidance(t *testing.T) {
	urls := buildWebAccessURLsWithEnv(webURLBuildOpts{
		Addrs:   []string{"127.0.0.1:7681"},
		Port:    7681,
		Token:   "super-secret-token-value-123456",
		NoAuth:  false,
		NoToken: true,
	}, "", nil)
	var buf bytes.Buffer
	printWebAccessURLs(&buf, urls, webURLPrintOpts{
		NoAuth:        false,
		RedactedToken: true,
		ShowTermHint:  true,
	})
	out := buf.String()
	if strings.Contains(out, "super-secret-token-value-123456") || strings.Contains(out, "?token=") {
		t.Fatalf("redacted startup output must never leak plaintext token: %q", out)
	}
	if !strings.Contains(out, "iflyterm url --open") || !strings.Contains(out, "iflyterm url") {
		t.Fatalf("redacted startup output should guide user to iflyterm url: %q", out)
	}
}
