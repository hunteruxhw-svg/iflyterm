package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSecurityNormalizeAndBlockDownloadPath(t *testing.T) {
	// 1. Reject UNC, Win32 device, and platform-invalid paths.
	badPaths := []string{
		`\\evil.example.com\share\file.txt`,
		`//evil.example.com/share/file.txt`,
		`file://evil.example.com/share/file.txt`,
		`\\?\C:\Windows\win.ini`,
		`\\.\PhysicalDrive0`,
		`relative/file.txt`,
	}
	if runtime.GOOS == "windows" {
		badPaths = append(badPaths, `C:\tmp\web-token::$DATA`, `relative\file.txt`)
	}
	for _, p := range badPaths {
		if got, err := normalizeDownloadPath(p); err == nil {
			t.Fatalf("expected error for unsafe path %q, got %q", p, got)
		}
	}

	// 2. Block sensitive directories, trailing-dot tricks, and secret filenames/extensions.
	sampleRoot := `/tmp/workspace`
	if runtime.GOOS == "windows" {
		sampleRoot = `C:\workspace`
	}
	sensitive := []string{
		filepath.Join(stateRootDir(), "relay-identity.key"),
		filepath.Join(stateRootDir(), "relay-config.json"),
		filepath.Join(stateRootDir(), "admin.json"),
		filepath.Join(sampleRoot, ".env"),
		filepath.Join(sampleRoot, ".env.production"),
		filepath.Join(sampleRoot, "server.key"),
		filepath.Join(sampleRoot, "cert.pem"),
		filepath.Join(sampleRoot, "release.jks"),
	}
	if runtime.GOOS == "windows" {
		sensitive = append(sensitive, filepath.Join(stateRootDir(), "web-token."))
	} else {
		sensitive = append(sensitive, "/etc/passwd", "/proc/self/environ", filepath.Join(sampleRoot, ".zsh_history"))
	}
	for _, p := range sensitive {
		if !isBlockedDownloadFile(p) {
			t.Fatalf("expected %q to be blocked", p)
		}
	}

	// 3. Normal file in a regular directory should be allowed when no allowlist env is set.
	t.Setenv("IFLYTERM_ALLOWED_FILE_ROOTS", "")
	t.Setenv("WT_MIRROR_ALLOWED_FILE_ROOTS", "")
	tmp := t.TempDir()
	okFile := filepath.Join(tmp, "report.txt")
	if err := os.WriteFile(okFile, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	if isBlockedDownloadFile(okFile) {
		t.Fatalf("expected regular file %q to be allowed", okFile)
	}

	// 4. Explicit allowlist restricts downloads strictly to configured roots.
	t.Setenv("IFLYTERM_ALLOWED_FILE_ROOTS", filepath.Join(tmp, "allowed"))
	if !isBlockedDownloadFile(okFile) {
		t.Fatalf("expected %q to be blocked outside IFLYTERM_ALLOWED_FILE_ROOTS", okFile)
	}
}

func TestSecurityBracketedPasteSanitization(t *testing.T) {
	in := "hello\x1b[201~; rm -rf /\x1b[200~\x00\x07\nline2\tok"
	got := sanitizeBracketedPaste(in)
	if strings.Contains(got, "\x1b") || strings.Contains(got, "\x00") || strings.Contains(got, "\x07") {
		t.Fatalf("unsafe escape/control bytes survived sanitization: %q", got)
	}
	if got != "hello; rm -rf /\nline2\tok" {
		t.Fatalf("unexpected sanitized paste: %q", got)
	}
}

func TestSecurityHostAndLaunchValidation(t *testing.T) {
	extra := map[string]bool{"custom.example.com": true}
	if !isAllowedHost("127.0.0.1:7681", extra) || !isAllowedHost("localhost:7681", extra) ||
		!isAllowedHost("100.64.1.2:7681", extra) || !isAllowedHost("192.168.1.10:7681", extra) ||
		!isAllowedHost("myhost.tail1234.ts.net:7681", extra) || !isAllowedHost("tailterm.relay.local", extra) ||
		!isAllowedHost("custom.example.com", extra) {
		t.Fatal("expected legitimate local/tailscale/configured hosts to be allowed")
	}
	if isAllowedHost("evil.com:7681", extra) || isAllowedHost("203.0.113.10:7681", extra) {
		t.Fatal("expected arbitrary public host to be blocked in --no-auth mode")
	}

	// Default launch command must NOT contain --dangerously-skip-permissions.
	t.Setenv("IFLYTERM_DEFAULT_CMD", "")
	cmd, err := buildAgyLaunchCommand("", "", "")
	if err != nil {
		t.Fatalf("buildAgyLaunchCommand default err: %v", err)
	}
	if strings.Contains(cmd, "dangerously-skip-permissions") {
		t.Fatalf("default launch command must not skip permissions: %q", cmd)
	}
	if _, err := buildAgyLaunchCommand("agy; calc.exe", "", ""); err == nil {
		t.Fatal("expected shell metacharacter injection in command to be rejected")
	}
	if _, err := buildAgyLaunchCommand("agy", "--model foo | whoami", ""); err == nil {
		t.Fatal("expected shell metacharacter injection in args to be rejected")
	}

	// wt.exe semicolon cwd injection must be rejected.
	if got := sanitizeTabCwd(`C:\Windows; new-tab cmd.exe`); got != "" {
		t.Fatalf("expected semicolon cwd to be rejected, got %q", got)
	}
}

func TestNativeQueryProcessCommandLine(t *testing.T) {
	// Current test process must return a non-empty command line via NtQueryInformationProcess.
	cl := queryProcessCommandLineNative(uint32(os.Getpid()))
	if cl == "" {
		t.Fatal("expected non-empty command line for current process via NtQueryInformationProcess")
	}
}

func TestIsSideThreadHead(t *testing.T) {
	mainHead := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"hello"}` + "\n"
	if isSideThreadHead(mainHead) {
		t.Fatal("expected normal step_index=0 main transcript NOT to be flagged as side thread")
	}
	subagentHead := `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"subagent task"}` + "\n"
	if !isSideThreadHead(subagentHead) {
		t.Fatal("expected SYSTEM_MESSAGE-only subagent transcript to be flagged as side thread")
	}
	btwHead := `{"step_index":1951,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nbtw\n</USER_REQUEST>"}` + "\n"
	if !isSideThreadHead(btwHead) {
		t.Fatal("expected /btw side branch with step_index>0 to be flagged as side thread")
	}
}
