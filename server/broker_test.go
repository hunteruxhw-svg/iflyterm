package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

type fakeBrokerPTYWriteEvent struct {
	data  []byte
	start time.Time
	end   time.Time
}

type fakeBrokerPTY struct {
	mu          sync.Mutex
	written     [][]byte
	writeEvents []fakeBrokerPTYWriteEvent
	writeDelay  func(idx int, p []byte) time.Duration
	writeErr    error
	echoState   string
	cols        uint16
	rows        uint16
}

func (f *fakeBrokerPTY) Read(p []byte) (int, error) { return 0, io.EOF }
func (f *fakeBrokerPTY) Write(p []byte) (int, error) {
	start := time.Now()
	f.mu.Lock()
	idx := len(f.written)
	delayFn := f.writeDelay
	werr := f.writeErr
	f.mu.Unlock()
	if werr != nil {
		return 0, werr
	}
	if delayFn != nil {
		if d := delayFn(idx, p); d > 0 {
			time.Sleep(d)
		}
	}
	end := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]byte(nil), p...)
	f.written = append(f.written, cp)
	f.writeEvents = append(f.writeEvents, fakeBrokerPTYWriteEvent{
		data:  cp,
		start: start,
		end:   end,
	})
	return len(p), nil
}
func (f *fakeBrokerPTY) Resize(cols, rows uint16) error {
	f.mu.Lock()
	f.cols, f.rows = cols, rows
	f.mu.Unlock()
	return nil
}
func (f *fakeBrokerPTY) Size() (uint16, uint16) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cols, f.rows
}
func (f *fakeBrokerPTY) Close() error    { return nil }
func (f *fakeBrokerPTY) ChildPID() uint32 { return 0 }
func (f *fakeBrokerPTY) WaitExit() int     { return 0 }
func (f *fakeBrokerPTY) EchoState() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.echoState != "" {
		return f.echoState
	}
	return "unknown"
}
func (f *fakeBrokerPTY) setEchoState(s string) {
	f.mu.Lock()
	f.echoState = s
	f.mu.Unlock()
}
func (f *fakeBrokerPTY) writesSnapshot() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []byte
	for _, chunk := range f.written {
		out = append(out, chunk...)
	}
	return out
}

func newTestBroker(t *testing.T, pty terminalPTY) *sessionBroker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	b := &sessionBroker{
		ln:           ln,
		token:        "test-broker-token",
		pid:          12345,
		title:        "test-tab",
		shell:        "sh",
		cwd:          ".",
		startedAt:    time.Now(),
		lastActivity: time.Now(),
		ring:         newVTRingBuffer(8 * 1024 * 1024),
		pty:          pty,
		clients:      make(map[*remoteClient]struct{}),
		localCols:    120,
		localRows:    30,
	}
	go b.acceptLoop()
	t.Cleanup(func() { b.Close() })
	return b
}

func TestSendToBrokerAddrDeliversAllChunksWithAck(t *testing.T) {
	pty := &fakeBrokerPTY{cols: 120, rows: 30}
	b := newTestBroker(t, pty)

	// Simulate concurrent PTY output while sendToBrokerAddr is running.
	stopOut := make(chan struct{})
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopOut:
				return
			case <-tick.C:
				b.Broadcast([]byte("live-output\r\n"))
			}
		}
	}()
	defer close(stopOut)

	pasted := []byte("\x1b[200~hello world\x1b[201~")
	submit := []byte("\r")
	if err := sendToBrokerAddr(b.ln.Addr().String(), b.token, pasted, submit); err != nil {
		t.Fatalf("sendToBrokerAddr failed: %v", err)
	}

	pty.mu.Lock()
	defer pty.mu.Unlock()
	if len(pty.written) != 2 {
		t.Fatalf("expected 2 PTY writes, got %d", len(pty.written))
	}
	if !bytes.Equal(pty.written[0], pasted) || !bytes.Equal(pty.written[1], submit) {
		t.Fatalf("unexpected PTY writes: %q, %q", pty.written[0], pty.written[1])
	}
}

func TestSendToBrokerAddrLegacyInterleavedMsgOut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var received [][]byte
	pingCount := 0
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		ft, _, err := readFrame(conn)
		if err != nil || ft != msgAuth {
			done <- errors.New("expected auth")
			return
		}
		if err := writeFrame(conn, msgAuthOK, []byte(`{}`)); err != nil {
			done <- err
			return
		}
		// Legacy broker sends interleaved msgOut and msgRetryState frames even to agy-chat clients
		// and handles multiple msgPing barriers on one connection until EOF.
		_ = writeFrame(conn, msgRetryState, []byte(`{"status":"idle"}`))
		for {
			typ, pay, err := readFrame(conn)
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
					done <- nil
					return
				}
				done <- err
				return
			}
			switch typ {
			case msgIn:
				received = append(received, pay)
				_ = writeFrame(conn, msgOut, []byte("echoed-output"))
			case msgPing:
				pingCount++
				_ = writeFrame(conn, msgOut, []byte("more-output-before-pong"))
				_ = writeFrame(conn, msgPong, pay)
			}
		}
	}()

	if err := sendToBrokerAddr(ln.Addr().String(), "tok", []byte("chunk1"), []byte("\r")); err != nil {
		t.Fatalf("sendToBrokerAddr failed on legacy broker: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("mock broker error: %v", err)
	}
	if len(received) != 2 || string(received[0]) != "chunk1" || string(received[1]) != "\r" {
		t.Fatalf("unexpected received chunks: %q", received)
	}
	if pingCount != 2 {
		t.Fatalf("expected 2 per-step msgPing barriers, got %d", pingCount)
	}
}

func TestSendToBrokerAddrFailsOnPTYWriteError(t *testing.T) {
	pty := &fakeBrokerPTY{cols: 120, rows: 30, writeErr: errors.New("broken pipe")}
	b := newTestBroker(t, pty)

	err := sendToBrokerAddr(b.ln.Addr().String(), b.token, []byte("hello"), []byte("\r"))
	if err == nil {
		t.Fatalf("expected error when PTY write fails, got nil")
	}
}

func TestBrokerLargeSnapshotChunked(t *testing.T) {
	pty := &fakeBrokerPTY{cols: 120, rows: 30}
	b := newTestBroker(t, pty)

	// Reproduce a long-running alt-screen TUI session whose Snapshot() exceeds maxFrameSize (4MB):
	// once \x1b[?1049h is recorded in lastResetSeq, Snapshot() returns from lastResetSeq onward.
	b.ring.Write([]byte("boot"))
	b.ring.Write(seqAltEnter1)
	const bodyBytes = 5*1024*1024 + 200*1024
	b.ring.Write(bytes.Repeat([]byte("A"), bodyBytes))
	expectedLen := len(b.ring.Snapshot())
	if expectedLen <= maxFrameSize {
		t.Fatalf("test setup error: snapshot len=%d should exceed maxFrameSize=%d", expectedLen, maxFrameSize)
	}

	conn, err := net.DialTimeout("tcp", b.ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	authBytes, _ := json.Marshal(authRequest{
		Token:    b.token,
		ReadOnly: true,
		NoSnap:   false,
		Client:   "test-viewer",
	})
	if err := writeFrame(conn, msgAuth, authBytes); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	ft, _, err := readFrame(conn)
	if err != nil || ft != msgAuthOK {
		t.Fatalf("expected msgAuthOK, got typ=%d err=%v", ft, err)
	}

	// Send ping right after auth; all snapshot chunks must arrive before msgPong.
	if err := writeFrame(conn, msgPing, []byte("end")); err != nil {
		t.Fatalf("write ping: %v", err)
	}

	var got int
	var chunks int
	for {
		typ, data, err := readFrame(conn)
		if err != nil {
			t.Fatalf("readFrame failed after %d bytes (%d chunks): %v", got, chunks, err)
		}
		if typ == msgOut {
			got += len(data)
			chunks++
		} else if typ == msgPong {
			break
		}
	}
	if got != expectedLen {
		t.Fatalf("expected %d snapshot bytes, got %d", expectedLen, got)
	}
	if chunks < 5 {
		t.Fatalf("expected >=5 chunked snapshot frames, got %d", chunks)
	}
}

func TestBrokerMaxSnapBytesCap(t *testing.T) {
	pty := &fakeBrokerPTY{cols: 120, rows: 30}
	b := newTestBroker(t, pty)

	b.ring.Write(seqAltEnter1)
	b.ring.Write(bytes.Repeat([]byte("hello-terminal-line\r\n"), 4000)) // ~84 KiB

	conn, err := net.DialTimeout("tcp", b.ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	const limitBytes = 8 * 1024
	authBytes, _ := json.Marshal(authRequest{
		Token:        b.token,
		ReadOnly:     true,
		NoSnap:       false,
		MaxSnapBytes: limitBytes,
		Client:       "test-mobile-viewer",
	})
	if err := writeFrame(conn, msgAuth, authBytes); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	if ft, _, err := readFrame(conn); err != nil || ft != msgAuthOK {
		t.Fatalf("expected msgAuthOK, got typ=%d err=%v", ft, err)
	}
	if err := writeFrame(conn, msgPing, []byte("snap_end")); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	var got []byte
	for {
		typ, data, err := readFrame(conn)
		if err != nil {
			t.Fatalf("readFrame failed: %v", err)
		}
		if typ == msgOut {
			got = append(got, data...)
		} else if typ == msgPong {
			break
		}
	}
	if len(got) == 0 || len(got) > limitBytes+64 {
		t.Fatalf("expected capped snapshot <= %d bytes, got %d", limitBytes+64, len(got))
	}
	if !bytes.HasPrefix(got, []byte("\x1b[0m\x1b]8;;\x1b\\\x1b[?1049h")) {
		t.Fatalf("expected reset+alt-screen prefix in capped broker snapshot")
	}
}

func TestSplitUTF8ChunksAndPostPasteDelay(t *testing.T) {
	// Mix ASCII, 3-byte CJK, and 4-byte emoji across multiple 1024-byte chunk boundaries.
	unit := "中文测试行🚀abcdef1234567890\n"
	longText := strings.Repeat(unit, 120)
	parts := splitUTF8Chunks(longText, maxBracketedPasteChunkBytes)
	if len(parts) < 3 {
		t.Fatalf("expected >=3 UTF-8 chunks, got %d", len(parts))
	}
	for i, part := range parts {
		if len(part) > maxBracketedPasteChunkBytes {
			t.Fatalf("chunk %d exceeded max bytes: %d > %d", i, len(part), maxBracketedPasteChunkBytes)
		}
		if !utf8.ValidString(part) {
			t.Fatalf("chunk %d broke UTF-8 boundary", i)
		}
	}
	if strings.Join(parts, "") != longText {
		t.Fatalf("reassembled chunks did not match original text")
	}

	// Verify tiny maxBytes < utf8.UTFMax still makes forward progress without splitting runes.
	tiny := splitUTF8Chunks("中🚀a", 2)
	if strings.Join(tiny, "") != "中🚀a" {
		t.Fatalf("tiny chunk split roundtrip mismatch: %q", tiny)
	}
	for i, part := range tiny {
		if !utf8.ValidString(part) {
			t.Fatalf("tiny chunk %d invalid UTF-8: %q", i, part)
		}
	}

	dShort := postPasteSubmitDelay(40, 0)
	dMedium := postPasteSubmitDelay(3500, 22)
	dHuge := postPasteSubmitDelay(65536, 500)
	if dShort != minPostPasteSubmitDelay {
		t.Fatalf("expected short delay=%v, got %v", minPostPasteSubmitDelay, dShort)
	}
	if dMedium <= dShort || dMedium >= maxPostPasteSubmitDelay {
		t.Fatalf("expected medium delay strictly between min and max, got %v", dMedium)
	}
	if dHuge != maxPostPasteSubmitDelay {
		t.Fatalf("expected huge delay clamped to %v, got %v", maxPostPasteSubmitDelay, dHuge)
	}

	// Verify invalid UTF-8 continuation bytes do not degrade into 1-byte chunks.
	invalid := string(bytes.Repeat([]byte{0x80}, 3000))
	invalidParts := splitUTF8Chunks(invalid, maxBracketedPasteChunkBytes)
	if len(invalidParts) != 3 {
		t.Fatalf("expected 3 chunks for 3000 invalid continuation bytes, got %d", len(invalidParts))
	}
	if strings.Join(invalidParts, "") != invalid {
		t.Fatalf("invalid-UTF8 chunk split did not preserve original bytes")
	}

	// Verify buildBracketedPasteSteps framing and empty-input boundaries.
	if got := buildBracketedPasteSteps("", nil); len(got) != 0 {
		t.Fatalf("expected 0 steps for empty text+submit, got %d", len(got))
	}
	if got := buildBracketedPasteSteps("", []byte("\r")); len(got) != 1 || string(got[0].data) != "\r" {
		t.Fatalf("expected submit-only step for empty text, got %+v", got)
	}
	single := buildBracketedPasteSteps("hi", []byte("\r"))
	if len(single) != 2 || string(single[0].data) != "\x1b[200~hi\x1b[201~" || string(single[1].data) != "\r" {
		t.Fatalf("unexpected single-chunk paste steps: %+v", single)
	}
	noSubmit := buildBracketedPasteSteps(strings.Repeat("a", maxBracketedPasteChunkBytes+10), nil)
	if len(noSubmit) != 2 || !bytes.HasPrefix(noSubmit[0].data, []byte("\x1b[200~")) || !bytes.HasSuffix(noSubmit[1].data, []byte("\x1b[201~")) {
		t.Fatalf("unexpected multi-chunk paste framing without submit: %+v", noSubmit)
	}

	// Verify sendAgyPrompt enforces maxDirectPromptBytes before touching any broker.
	if err := sendAgyPrompt(999999, strings.Repeat("a", maxDirectPromptBytes+1), false); err == nil {
		t.Fatalf("expected sendAgyPrompt to reject oversized payload")
	}
}

func TestSendStepsToBrokerAddrErrorClassification(t *testing.T) {
	// 1. Pre-write auth failure must NOT wrap ErrBrokerAckTimeout (safe for queue reinsert).
	pty := &fakeBrokerPTY{cols: 120, rows: 30}
	b := newTestBroker(t, pty)
	err := sendStepsToBrokerAddr(b.ln.Addr().String(), "wrong-token", brokerWriteStep{data: []byte("hi")})
	if err == nil || errors.Is(err, ErrBrokerAckTimeout) {
		t.Fatalf("expected plain auth error without ErrBrokerAckTimeout, got %v", err)
	}

	// 2. Disconnect after first msgIn was sent MUST wrap ErrBrokerAckTimeout (prevents double-send).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		_, _, _ = readFrame(conn) // msgAuth
		_ = writeFrame(conn, msgAuthOK, []byte(`{}`))
		_, _, _ = readFrame(conn) // first msgIn -> immediately drop before msgPong
	}()
	err = sendStepsToBrokerAddr(ln.Addr().String(), "tok",
		brokerWriteStep{data: []byte("part1"), waitAfter: 50 * time.Millisecond},
		brokerWriteStep{data: []byte("\r")},
	)
	if !errors.Is(err, ErrBrokerAckTimeout) {
		t.Fatalf("expected post-write disconnect to wrap ErrBrokerAckTimeout, got %v", err)
	}
}

func TestSendStepsToBrokerAddrWaitsForSlowPTYBeforeSubmitGap(t *testing.T) {
	// Simulate Windows ConPTY blocking WriteFile for 120ms on every paste chunk:
	// the post-paste submit settle delay MUST start only AFTER the final \x1b[201~ chunk
	// finishes PTY Write(), so trailing \r never arrives 0ms after the paste ends.
	pty := &fakeBrokerPTY{
		cols: 120,
		rows: 30,
		writeDelay: func(idx int, p []byte) time.Duration {
			if bytes.Equal(p, []byte("\r")) {
				return 0
			}
			return 120 * time.Millisecond
		},
	}
	b := newTestBroker(t, pty)

	lines := make([]string, 22)
	for i := range lines {
		lines[i] = "第" + strings.Repeat("长多行评审测试内容ABC123", 4)
	}
	payload := strings.Join(lines, "\n")
	steps := buildBracketedPasteSteps(payload, []byte("\r"))
	if len(steps) < 4 {
		t.Fatalf("expected >=4 steps for multi-KB multiline payload (len=%d), got %d", len(payload), len(steps))
	}

	if err := sendStepsToBrokerAddr(b.ln.Addr().String(), b.token, steps...); err != nil {
		t.Fatalf("sendStepsToBrokerAddr failed: %v", err)
	}

	pty.mu.Lock()
	defer pty.mu.Unlock()
	if len(pty.writeEvents) != len(steps) {
		t.Fatalf("expected %d PTY writes, got %d", len(steps), len(pty.writeEvents))
	}

	var pastedBuf bytes.Buffer
	for i := 0; i < len(pty.writeEvents)-1; i++ {
		chunk := pty.writeEvents[i].data
		if !utf8.Valid(chunk) {
			t.Fatalf("paste write %d produced invalid UTF-8", i)
		}
		pastedBuf.Write(chunk)
	}
	wantPasted := "\x1b[200~" + payload + "\x1b[201~"
	if pastedBuf.String() != wantPasted {
		t.Fatalf("reassembled paste mismatch: got %d bytes, want %d bytes", pastedBuf.Len(), len(wantPasted))
	}
	lastPasteEv := pty.writeEvents[len(pty.writeEvents)-2]
	submitEv := pty.writeEvents[len(pty.writeEvents)-1]
	if !bytes.Equal(submitEv.data, []byte("\r")) {
		t.Fatalf("expected final write to be CR, got %q", submitEv.data)
	}

	expectedWait := postPasteSubmitDelay(len(payload), strings.Count(payload, "\n"))
	actualGap := submitEv.start.Sub(lastPasteEv.end)
	// Allow modest scheduler jitter (-30ms) while proving the sleep ran strictly AFTER Write() returned.
	if actualGap < expectedWait-30*time.Millisecond {
		t.Fatalf("expected submit gap >= %v after slow PTY write finished, got %v", expectedWait-30*time.Millisecond, actualGap)
	}
}
