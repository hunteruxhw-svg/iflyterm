package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStripTerminalQueries(t *testing.T) {
	in := []byte("你好\x1b[32mgreen\x1b[0m" +
		"\x1b[6nA\x1b[cB\x1b[>0cC\x1b[=0c" +
		"\x1b[?2026$pD\x1b[4$p" +
		"\x1b[>0qE\x1b[?uF\x1b[14t\x1b[18tG" +
		"\x1b]11;?\x07H\x1b]10;?\x1b\\I\x1b]4;0;?\x07J" +
		"\x1bP+q544e\x1b\\K\x1bP$qm\x1b\\L")
	got := stripTerminalQueries(in)
	want := []byte("你好\x1b[32mgreen\x1b[0mABCDEFGHIJKL")
	if !bytes.Equal(got, want) {
		t.Fatalf("stripTerminalQueries mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	// Stateful chunk-split DECRQM (\x1b[?2026$p split across reads) must also be stripped cleanly
	// while normal mode toggles (\x1b[?2026h / \x1b[?2026l) and titles pass through untouched.
	var stripper terminalQueryStripper
	p1 := stripper.Filter([]byte("start\x1b[?2026h\x1b[?20"))
	p2 := stripper.Filter([]byte("26$p\x1b]0;MyTitle\x07end\x1b[?2026l"))
	combined := string(p1) + string(p2)
	wantCombined := "start\x1b[?2026h\x1b]0;MyTitle\x07end\x1b[?2026l"
	if combined != wantCombined {
		t.Fatalf("terminalQueryStripper chunk-split mismatch:\ngot:  %q\nwant: %q", combined, wantCombined)
	}
}

func TestVTRingBufferAltScreen(t *testing.T) {
	r := newVTRingBuffer(1024)
	r.Write([]byte("old scrollback line 1\r\nold line 2\r\n"))
	r.Write([]byte("\x1b[?1049hFULLSCREEN_TUI_FRAME"))
	snap := r.Snapshot()
	if !bytes.Contains(snap, []byte("\x1b[?1049h")) || !bytes.Contains(snap, []byte("FULLSCREEN_TUI_FRAME")) {
		t.Fatalf("unexpected alt-screen snapshot: %q", snap)
	}
	if bytes.Contains(snap, []byte("old scrollback")) {
		t.Fatalf("snapshot should start from alt-screen enter, got: %q", snap)
	}
	r.Write([]byte("\x1b[?1049lback to normal"))
	snap2 := r.Snapshot()
	if !bytes.Contains(snap2, []byte("back to normal")) {
		t.Fatalf("expected normal output in snapshot, got: %q", snap2)
	}
	if !bytes.HasPrefix(snap2, []byte("\x1b[0m\x1b]8;;\x1b\\")) {
		t.Fatalf("expected SGR/OSC8 reset prefix in snapshot, got: %q", snap2[:20])
	}
}

func TestVTRingBufferSnapshotLimitAndTrimTail(t *testing.T) {
	r := newVTRingBuffer(256 * 1024)
	r.Write([]byte("boot\r\n"))
	r.Write(seqAltEnter1)
	for i := 0; i < 400; i++ {
		r.Write([]byte("line-content-中文输出-0123456789\r\n"))
	}
	full := r.Snapshot()
	limited := r.SnapshotLimit(2048)
	if len(limited) >= len(full) {
		t.Fatalf("expected SnapshotLimit(2048) < full (%d vs %d)", len(limited), len(full))
	}
	if len(limited) > 2048+64 {
		t.Fatalf("SnapshotLimit exceeded budget: %d", len(limited))
	}
	if !bytes.HasPrefix(limited, []byte("\x1b[0m\x1b]8;;\x1b\\\x1b[?1049h")) {
		t.Fatalf("expected reset + alt-screen prefix, got: %q", limited[:32])
	}
	if !bytes.Contains(limited, []byte("line-content-中文输出-0123456789")) {
		t.Fatalf("expected tail content preserved")
	}

	// Verify trimVTSnapshotTail mirrors alt-screen & normal-screen behavior for legacy brokers.
	trimmedAlt := trimVTSnapshotTail(full, 1024)
	if len(trimmedAlt) > 1024+64 {
		t.Fatalf("trimVTSnapshotTail exceeded budget: %d", len(trimmedAlt))
	}
	if !bytes.HasPrefix(trimmedAlt, []byte("\x1b[0m\x1b]8;;\x1b\\\x1b[?1049h")) {
		t.Fatalf("expected alt-screen prefix after tail trim, got: %q", trimmedAlt[:32])
	}

	r.Write(seqAltExit1)
	r.Write([]byte("normal-tail-line\r\n"))
	normalFull := r.Snapshot()
	trimmedNormal := trimVTSnapshotTail(normalFull, 1024)
	if bytes.HasPrefix(trimmedNormal, []byte("\x1b[0m\x1b]8;;\x1b\\\x1b[?1049h")) {
		t.Fatalf("did not expect alt-screen prefix after exiting alt-screen")
	}
	if !bytes.Contains(trimmedNormal, []byte("normal-tail-line")) {
		t.Fatalf("expected normal tail line preserved")
	}

	// Verify alignTrimmedVTStart skips partial CSI/OSC tail when no newline exists within 512 bytes.
	partialCSI := append([]byte("38;2;255;0;0mgarbled\x1b[1;1Hclean-tui-cell"), bytes.Repeat([]byte("X"), 600)...)
	aligned := alignTrimmedVTStart(partialCSI)
	if !bytes.HasPrefix(aligned, []byte("\x1b[1;1Hclean-tui-cell")) {
		t.Fatalf("expected alignTrimmedVTStart to advance to ESC boundary, got: %q", aligned[:32])
	}

	// Verify UTF-8 continuation bytes without newline or ESC are skipped cleanly.
	midUTF8 := append([]byte{0x80, 0xA0}, []byte("中文安全边界")...)
	alignedUTF8 := alignTrimmedVTStart(midUTF8)
	if string(alignedUTF8) != "中文安全边界" {
		t.Fatalf("expected clean UTF-8 boundary, got: %q", alignedUTF8)
	}
}

func TestIsRedundantShellLaunch(t *testing.T) {
	if !isRedundantShellLaunch("pwsh", "", "pwsh.exe") {
		t.Fatalf("expected pwsh inside pwsh.exe to be redundant")
	}
	if !isRedundantShellLaunch("pwsh.exe", "", `D:\Program Files\PowerShell\7\pwsh.exe`) {
		t.Fatalf("expected pwsh.exe inside full path pwsh.exe to be redundant")
	}
	if !isRedundantShellLaunch("zsh", "", "/bin/zsh") {
		t.Fatalf("expected zsh inside /bin/zsh to be redundant")
	}
	if isRedundantShellLaunch(`C:\custom\pwsh.exe`, "", `D:\Program Files\PowerShell\7\pwsh.exe`) {
		t.Fatalf("explicit different path to same shell name must not be treated as redundant")
	}
	if !isRedundantShellLaunch(`D:\Program Files\PowerShell\7\pwsh.exe`, "", `D:\Program Files\PowerShell\7\pwsh.exe`) {
		t.Fatalf("exact matching explicit shell path should be redundant")
	}
	if isRedundantShellLaunch("pwsh", "-NoProfile", "pwsh.exe") {
		t.Fatalf("command with args must not be treated as redundant")
	}
	if isRedundantShellLaunch("cmd", "", "pwsh.exe") {
		t.Fatalf("different shell cmd inside pwsh.exe must not be redundant")
	}
	if isRedundantShellLaunch("agxy", "", "pwsh.exe") {
		t.Fatalf("CLI agxy inside pwsh.exe must not be redundant")
	}
}

func TestOSCStateTracker(t *testing.T) {
	var tr oscStateTracker
	// Feed split across chunks: OSC 0 with BEL, OSC 2 with ST, OSC 9;9 CWD.
	tr.Feed([]byte("hello \x1b]0;✦ First"))
	tr.Feed([]byte(" Title\x07world"))
	title, cwd := tr.State()
	if title != "✦ First Title" || cwd != "" {
		t.Fatalf("unexpected state 1: title=%q cwd=%q", title, cwd)
	}
	tr.Feed([]byte("\x1b]2;Second Title\x1b\\\x1b]9;9;C:\\workspace\\demo\x07"))
	title, cwd = tr.State()
	if title != "Second Title" || cwd != `C:\workspace\demo` {
		t.Fatalf("unexpected state 2: title=%q cwd=%q", title, cwd)
	}
	// OSC 7 standard POSIX CWD notification (macOS Terminal.app / iTerm2 / zsh / bash)
	tr.Feed([]byte("\x1b]7;file://macbook.local/Users/dev/my%20project\x07"))
	_, cwd = tr.State()
	if cwd != "/Users/dev/my project" {
		t.Fatalf("unexpected OSC 7 cwd: %q", cwd)
	}
}

func TestWebLinkSanitizer(t *testing.T) {
	var san webLinkSanitizer
	// File link split across chunks + SGR 4 underline -> file OSC 8 and underline stripped, color preserved.
	c1 := san.Filter([]byte("\x1b[34m\x1b]8;id=abc;file:///C:/workspace/a.ts"))
	c2 := san.Filter([]byte("\x1b\\\x1b[4ma.ts\x1b[m\x1b]8;;\x1b\\ and "))
	// HTTP URL link -> OSC 8 preserved intact!
	c3 := san.Filter([]byte("\x1b[94m\x1b]8;id=xyz;https://example.com\x1b\\https://example.com\x1b[m\x1b]8;;\x1b\\"))
	got := string(c1) + string(c2) + string(c3)
	if strings.Contains(got, "file:///") {
		t.Fatalf("expected file:// OSC 8 to be stripped, got: %q", got)
	}
	if strings.Contains(got, "\x1b[4ma.ts") {
		t.Fatalf("expected underline on file link to be stripped, got: %q", got)
	}
	if !strings.Contains(got, "a.ts") {
		t.Fatalf("expected file path text preserved, got: %q", got)
	}
	if !strings.Contains(got, "\x1b]8;id=xyz;https://example.com\x1b\\") {
		t.Fatalf("expected https:// OSC 8 preserved, got: %q", got)
	}
}

func TestEndToEndConPTYBrokerMirror(t *testing.T) {
	var cmdArgs []string
	var shellName string
	var echoLine []byte
	if runtime.GOOS == "windows" {
		cmdArgs = []string{"cmd.exe", "/Q", "/K", "prompt $G"}
		shellName = "cmd.exe"
		echoLine = []byte("echo WT_MIRROR_E2E_OK\r\n")
	} else {
		cmdArgs = []string{"/bin/sh"}
		shellName = "sh"
		echoLine = []byte("echo WT_MIRROR_E2E_OK\n")
	}
	pty, err := startTerminalPTY(cmdArgs, "", 100, 30)
	if err != nil {
		t.Fatalf("startTerminalPTY failed: %v", err)
	}
	defer pty.Close()

	broker, err := newSessionBroker(pty, "test", shellName, ".", 100, 30)
	if err != nil {
		t.Fatalf("newSessionBroker failed: %v", err)
	}
	defer broker.Close()

	go func() {
		buf := make([]byte, 8192)
		for {
			n, rerr := pty.Read(buf)
			if n > 0 {
				broker.Broadcast(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Connect as a remote viewer and interact.
	conn, err := net.DialTimeout("tcp", broker.ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial broker failed: %v", err)
	}
	defer conn.Close()

	authBytes, _ := json.Marshal(authRequest{Token: broker.token, ReadOnly: false, Client: "test"})
	if err := writeFrame(conn, msgAuth, authBytes); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	typ, resp, err := readFrame(conn)
	if err != nil || typ != msgAuthOK {
		t.Fatalf("auth failed: typ=%d err=%v resp=%s", typ, err, string(resp))
	}

	// Test resize and restore.
	var sz [4]byte
	binary.BigEndian.PutUint16(sz[0:2], 80)
	binary.BigEndian.PutUint16(sz[2:4], 24)
	if err := writeFrame(conn, msgResize, sz[:]); err != nil {
		t.Fatalf("write resize: %v", err)
	}
	if err := writeFrame(conn, msgIn, echoLine); err != nil {
		t.Fatalf("write input: %v", err)
	}

	deadline := time.Now().Add(6 * time.Second)
	var captured strings.Builder
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		ft, fp, rerr := readFrame(conn)
		if rerr != nil {
			continue
		}
		if ft == msgOut {
			captured.Write(fp)
			if strings.Contains(captured.String(), "WT_MIRROR_E2E_OK") {
				break
			}
		}
	}
	if !strings.Contains(captured.String(), "WT_MIRROR_E2E_OK") {
		t.Fatalf("did not observe echoed output from mirrored ConPTY; got: %q", captured.String())
	}

	// Restore local size on disconnect.
	_ = conn.Close()
	time.Sleep(150 * time.Millisecond)
	cols, rows := pty.Size()
	if cols != 100 || rows != 30 {
		t.Fatalf("expected local size restored to 100x30 after disconnect, got %dx%d", cols, rows)
	}
}
