package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type fakeBrokerPTY struct {
	mu       sync.Mutex
	written  [][]byte
	writeErr error
	cols     uint16
	rows     uint16
}

func (f *fakeBrokerPTY) Read(p []byte) (int, error) { return 0, io.EOF }
func (f *fakeBrokerPTY) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	cp := append([]byte(nil), p...)
	f.written = append(f.written, cp)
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
func (f *fakeBrokerPTY) WaitExit() int   { return 0 }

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
		// Legacy broker sends interleaved msgOut and msgRetryState frames even to agy-chat clients.
		_ = writeFrame(conn, msgRetryState, []byte(`{"status":"idle"}`))
		for {
			typ, pay, err := readFrame(conn)
			if err != nil {
				done <- err
				return
			}
			switch typ {
			case msgIn:
				received = append(received, pay)
				_ = writeFrame(conn, msgOut, []byte("echoed-output"))
			case msgPing:
				_ = writeFrame(conn, msgOut, []byte("more-output-before-pong"))
				_ = writeFrame(conn, msgPong, pay)
				done <- nil
				return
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
