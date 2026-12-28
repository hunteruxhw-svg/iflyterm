package main

import (
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"
)

type brokerFrame struct {
	typ     byte
	data    []byte
	flushed chan struct{}
}

type remoteClient struct {
	conn      net.Conn
	send      chan brokerFrame
	readonly  bool
	clientID  string
	done      chan struct{}
	closeOnce sync.Once
}

func (c *remoteClient) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

type sessionBroker struct {
	ln          net.Listener
	token       string
	pid         uint32
	childPID    uint32
	title       string
	shell       string
	cwd         string
	startedAt   time.Time
	sessionPath string

	ring          *vtRingBuffer
	oscTracker    oscStateTracker
	queryStripper terminalQueryStripper
	pty         terminalPTY
	autoRetry   *autoRetryWatcher
	authWatcher *authPromptWatcher

	onLocalTitle func(title string)

	mu           sync.Mutex
	ptyWriteMu   sync.Mutex
	clients      map[*remoteClient]struct{}
	resizeOwner  *remoteClient
	localCols    uint16
	localRows    uint16
	lastActivity time.Time
	closed       bool
}

func newSessionBroker(p terminalPTY, title, shell, cwd string, localCols, localRows uint16) (*sessionBroker, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen local broker: %w", err)
	}
	now := time.Now()
	tok := randomHexToken(32)
	b := &sessionBroker{
		ln:           ln,
		token:        tok,
		pid:          uint32(os.Getpid()),
		childPID:     p.ChildPID(),
		title:        title,
		shell:        shell,
		cwd:          cwd,
		startedAt:    now,
		lastActivity: now,
		ring:         newVTRingBuffer(8 * 1024 * 1024),
		pty:          p,
		clients:      make(map[*remoteClient]struct{}),
		localCols:    localCols,
		localRows:    localRows,
	}
	sf := SessionFile{
		PID:       b.pid,
		ChildPID:  b.childPID,
		Addr:      ln.Addr().String(),
		Token:     tok,
		Title:     title,
		Shell:     shell,
		Cwd:       cwd,
		StartedAt: now,
	}
	sp, err := writeSessionFile(sf)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	b.sessionPath = sp
	b.autoRetry = newAutoRetryWatcher(
		int(localCols), int(localRows),
		defaultAutoRetryConfig(),
		func() bool {
			if !hasProcessInTree(b.childPID, "agy") {
				return false
			}
			if b.pty.EchoState() == "disabled" {
				return false
			}
			if b.authWatcher != nil && b.authWatcher.HasActivePrompt() {
				return false
			}
			return true
		},
		func(data []byte) error {
			b.TouchActivity()
			b.ptyWriteMu.Lock()
			defer b.ptyWriteMu.Unlock()
			_, err := b.pty.Write(data)
			return err
		},
		func(st AutoRetryState) {
			b.broadcastRetryState(st)
		},
	)
	b.autoRetry.SetAtomicSendHook(func(prompt []byte, enterDelay time.Duration, enter []byte) error {
		b.TouchActivity()
		b.ptyWriteMu.Lock()
		defer b.ptyWriteMu.Unlock()
		if b.pty.EchoState() == "disabled" || (b.authWatcher != nil && b.authWatcher.HasActivePrompt()) {
			return errors.New("skipped auto-retry while terminal is waiting for secret input")
		}
		if len(prompt) > 0 {
			if _, err := b.pty.Write(prompt); err != nil {
				return err
			}
		}
		if enterDelay > 0 {
			time.Sleep(enterDelay)
		}
		if len(enter) > 0 {
			if _, err := b.pty.Write(enter); err != nil {
				return err
			}
		}
		return nil
	})
	b.authWatcher = newAuthPromptWatcher(
		b.pid,
		func() ([]string, int, int) {
			if b.autoRetry != nil {
				return b.autoRetry.SnapshotScreenLines()
			}
			return nil, 0, 0
		},
		func() string {
			return b.pty.EchoState()
		},
		func() string {
			return findForegroundProcess(b.childPID, b.shell)
		},
	)
	go b.acceptLoop()
	return b, nil
}

func (b *sessionBroker) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	clients := make([]*remoteClient, 0, len(b.clients))
	for c := range b.clients {
		clients = append(clients, c)
	}
	b.clients = make(map[*remoteClient]struct{})
	b.mu.Unlock()

	_ = b.ln.Close()
	if b.autoRetry != nil {
		b.autoRetry.Close()
	}
	if b.authWatcher != nil {
		b.authWatcher.Close()
	}
	for _, c := range clients {
		c.close()
	}
	if b.sessionPath != "" {
		_ = os.Remove(b.sessionPath)
	}
}

func (b *sessionBroker) TouchActivity() {
	b.mu.Lock()
	b.lastActivity = time.Now()
	b.mu.Unlock()
}

func (b *sessionBroker) SetLocalTitleHook(fn func(title string)) {
	b.mu.Lock()
	b.onLocalTitle = fn
	b.mu.Unlock()
}

func (b *sessionBroker) OnLocalInput(data []byte) {
	b.TouchActivity()
	if b.autoRetry != nil {
		b.autoRetry.OnUserInput(data)
	}
	if b.authWatcher != nil && isMeaningfulUserInput(data) {
		b.authWatcher.OnInput()
	}
}

// WriteLocalInput records local stdin activity and writes to the PTY under ptyWriteMu so
// interactive desktop keystrokes never interleave with atomic auto-retry or remote writes.
func (b *sessionBroker) WriteLocalInput(data []byte) error {
	b.OnLocalInput(data)
	b.ptyWriteMu.Lock()
	defer b.ptyWriteMu.Unlock()
	_, err := b.pty.Write(data)
	return err
}

func (b *sessionBroker) currentBaseTitle() string {
	dynTitle, _ := b.oscTracker.State()
	if dynTitle != "" {
		return dynTitle
	}
	return b.title
}

func (b *sessionBroker) broadcastRetryState(st AutoRetryState) {
	b.mu.Lock()
	titleHook := b.onLocalTitle
	clients := make([]*remoteClient, 0, len(b.clients))
	for c := range b.clients {
		clients = append(clients, c)
	}
	b.mu.Unlock()

	if titleHook != nil {
		base := b.currentBaseTitle()
		switch st.Status {
		case "counting":
			titleHook(fmt.Sprintf("⏳ %ds后重试(%d/%d) · %s", st.RemainingSec, st.Attempt, st.MaxAttempts, base))
		case "retrying":
			titleHook(fmt.Sprintf("↻ 重试中(%d/%d) · %s", st.Attempt, st.MaxAttempts, base))
		default:
			titleHook(base)
		}
	}

	if len(clients) == 0 {
		return
	}
	payload, err := json.Marshal(st)
	if err != nil {
		return
	}
	frame := brokerFrame{typ: msgRetryState, data: payload}
	for _, c := range clients {
		select {
		case c.send <- frame:
		default:
			select {
			case <-c.send:
			default:
			}
			select {
			case c.send <- frame:
			default:
			}
		}
	}
}

func (b *sessionBroker) OnLocalResize(cols, rows uint16) {
	b.mu.Lock()
	b.localCols = cols
	b.localRows = rows
	hasRemoteOwner := b.resizeOwner != nil
	b.mu.Unlock()

	if !hasRemoteOwner {
		_ = b.pty.Resize(cols, rows)
		if b.autoRetry != nil {
			b.autoRetry.Resize(int(cols), int(rows))
		}
	}
}

func (b *sessionBroker) SnapshotInfo() SessionInfo {
	cols, rows := b.pty.Size()
	b.mu.Lock()
	viewers := len(b.clients)
	lastAct := b.lastActivity
	b.mu.Unlock()

	dynTitle, dynCwd := b.oscTracker.State()
	title := dynTitle
	if title == "" {
		title = b.title
	}
	cwd := dynCwd
	if cwd == "" {
		cwd = queryProcessCwd(b.childPID)
	}
	if cwd == "" {
		cwd = b.cwd
	}

	fg := findForegroundProcess(b.childPID, b.shell)
	var retryPtr *AutoRetryState
	if b.autoRetry != nil {
		st := b.autoRetry.State()
		if st.Active() {
			retryPtr = &st
		}
	}
	return SessionInfo{
		PID:              b.pid,
		ChildPID:         b.childPID,
		Addr:             b.ln.Addr().String(),
		Title:            title,
		Shell:            b.shell,
		Foreground:       fg,
		Cwd:              cwd,
		Cols:             cols,
		Rows:             rows,
		Viewers:          viewers,
		StartedAt:        b.startedAt,
		LastActivity:     lastAct,
		AutoRetryCapable: true,
		SnapLimitCapable: true,
		SecretCapable:    true,
		AutoRetry:        retryPtr,
	}
}

// Broadcast sends mirrored output to the ring buffer and all attached remote clients.
// It is strictly non-blocking so a slow remote client can NEVER stall the local terminal.
func (b *sessionBroker) Broadcast(raw []byte) {
	if len(raw) == 0 {
		return
	}
	b.oscTracker.Feed(raw)
	filtered := b.queryStripper.Filter(raw)
	if len(filtered) == 0 {
		return
	}
	b.ring.Write(filtered)
	if b.autoRetry != nil {
		b.autoRetry.Feed(filtered)
	}
	if b.authWatcher != nil {
		b.authWatcher.OnOutput()
	}
	b.TouchActivity()

	b.mu.Lock()
	if len(b.clients) == 0 {
		b.mu.Unlock()
		return
	}
	clients := make([]*remoteClient, 0, len(b.clients))
	for c := range b.clients {
		clients = append(clients, c)
	}
	b.mu.Unlock()

	cp := make([]byte, len(filtered))
	copy(cp, filtered)
	frame := brokerFrame{typ: msgOut, data: cp}
	for _, c := range clients {
		select {
		case c.send <- frame:
		default:
			// Slow remote client: drop oldest buffered chunk to keep latency bounded.
			select {
			case <-c.send:
			default:
			}
			select {
			case c.send <- frame:
			default:
			}
		}
	}
}

func (b *sessionBroker) acceptLoop() {
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			return
		}
		go b.handleConn(conn)
	}
}

func (b *sessionBroker) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	typ, payload, err := readFrame(conn)
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	if typ == msgInfoReq {
		if subtle.ConstantTimeCompare(payload, []byte(b.token)) != 1 {
			_ = writeFrame(conn, msgAuthErr, []byte("invalid token"))
			return
		}
		infoBytes, _ := json.Marshal(b.SnapshotInfo())
		_ = writeFrame(conn, msgInfoResp, infoBytes)
		return
	}

	if typ != msgAuth {
		_ = writeFrame(conn, msgAuthErr, []byte("expected auth"))
		return
	}
	var req authRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		_ = writeFrame(conn, msgAuthErr, []byte("bad auth payload"))
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(b.token)) != 1 {
		_ = writeFrame(conn, msgAuthErr, []byte("invalid token"))
		return
	}

	client := &remoteClient{
		conn:     conn,
		send:     make(chan brokerFrame, 256),
		readonly: req.ReadOnly,
		clientID: req.Client,
		done:     make(chan struct{}),
	}

	// Register client and grab initial snapshot atomically enough to avoid missing output.
	var snap []byte
	if !req.NoSnap && !req.NoOut {
		snap = b.ring.SnapshotLimit(req.MaxSnapBytes)
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if !req.NoOut {
		b.clients[client] = struct{}{}
	}
	b.mu.Unlock()

	defer func() {
		client.close()
		b.mu.Lock()
		delete(b.clients, client)
		needRestore := false
		localCols, localRows := b.localCols, b.localRows
		if b.resizeOwner == client {
			b.resizeOwner = nil
			needRestore = true
		}
		b.mu.Unlock()
		if needRestore {
			_ = b.pty.Resize(localCols, localRows)
			if b.autoRetry != nil {
				b.autoRetry.Resize(int(localCols), int(localRows))
			}
		}
	}()

	infoBytes, _ := json.Marshal(b.SnapshotInfo())
	if err := writeFrame(conn, msgAuthOK, infoBytes); err != nil {
		return
	}
	if len(snap) > 0 {
		// Chunk snapshots well below maxFrameSize (4MB) because vtRingBuffer holds up to 8MB.
		const snapChunkBytes = 1024 * 1024
		for off := 0; off < len(snap); off += snapChunkBytes {
			end := off + snapChunkBytes
			if end > len(snap) {
				end = len(snap)
			}
			if err := writeFrame(conn, msgOut, snap[off:end]); err != nil {
				return
			}
		}
	}
	if !req.NoOut && b.autoRetry != nil {
		if st := b.autoRetry.State(); st.Active() {
			if stBytes, merr := json.Marshal(st); merr == nil {
				if err := writeFrame(conn, msgRetryState, stBytes); err != nil {
					return
				}
			}
		}
	}

	// Writer goroutine for outbound mirrored data.
	go func() {
		for {
			select {
			case <-client.done:
				return
			case fr := <-client.send:
				err := writeFrame(conn, fr.typ, fr.data)
				if fr.flushed != nil {
					close(fr.flushed)
				}
				if err != nil {
					client.close()
					return
				}
			}
		}
	}()

	// Reader loop for inbound remote input / control messages.
	for {
		mtyp, mpay, err := readFrame(conn)
		if err != nil {
			return
		}
		switch mtyp {
		case msgIn:
			b.mu.Lock()
			ro := client.readonly
			b.mu.Unlock()
			if !ro && len(mpay) > 0 {
				b.TouchActivity()
				if b.autoRetry != nil {
					b.autoRetry.OnUserInput(mpay)
				}
				if b.authWatcher != nil && isMeaningfulUserInput(mpay) {
					b.authWatcher.OnInput()
				}
				b.ptyWriteMu.Lock()
				_, werr := b.pty.Write(mpay)
				b.ptyWriteMu.Unlock()
				clear(mpay)
				if werr != nil {
					return
				}
			} else {
				clear(mpay)
			}
		case msgSecretIn:
			sendSecretResp := func(status string) {
				timer := time.NewTimer(2 * time.Second)
				select {
				case client.send <- brokerFrame{typ: msgSecretResp, data: []byte(status)}:
				case <-client.done:
				case <-timer.C:
				}
				timer.Stop()
			}
			b.mu.Lock()
			ro := client.readonly
			b.mu.Unlock()
			if ro || len(mpay) < 2 {
				clear(mpay)
				sendSecretResp("rejected")
				continue
			}
			requireEchoDisabled := (mpay[0] & 1) != 0
			secretBytes := mpay[1:]
			b.ptyWriteMu.Lock()
			if requireEchoDisabled {
				if st := b.pty.EchoState(); st != "disabled" {
					b.ptyWriteMu.Unlock()
					clear(mpay)
					sendSecretResp("echo_confirm_required:" + st)
					continue
				}
			}
			_, werr := b.pty.Write(secretBytes)
			b.ptyWriteMu.Unlock()
			clear(mpay)
			if werr != nil {
				flushed := make(chan struct{})
				timer := time.NewTimer(500 * time.Millisecond)
				select {
				case client.send <- brokerFrame{typ: msgSecretResp, data: []byte("write_error"), flushed: flushed}:
					select {
					case <-flushed:
					case <-client.done:
					case <-timer.C:
					}
				case <-client.done:
				case <-timer.C:
				}
				timer.Stop()
				return
			}
			b.TouchActivity()
			if b.autoRetry != nil {
				b.autoRetry.OnUserInput([]byte("\r"))
			}
			if b.authWatcher != nil {
				b.authWatcher.OnInput()
			}
			sendSecretResp("ok")
		case msgRetryCtrl:
			b.mu.Lock()
			ro := client.readonly
			b.mu.Unlock()
			if !ro && b.autoRetry != nil {
				switch string(mpay) {
				case "cancel":
					b.autoRetry.Cancel()
				case "retry_now":
					b.autoRetry.RetryNow()
				}
			}
		case msgResize:
			if len(mpay) == 4 {
				cols := binary.BigEndian.Uint16(mpay[0:2])
				rows := binary.BigEndian.Uint16(mpay[2:4])
				b.mu.Lock()
				b.resizeOwner = client
				b.mu.Unlock()
				_ = b.pty.Resize(cols, rows)
				if b.autoRetry != nil {
					b.autoRetry.Resize(int(cols), int(rows))
				}
			}
		case msgRestoreSize:
			b.mu.Lock()
			localCols, localRows := b.localCols, b.localRows
			if b.resizeOwner == client {
				b.resizeOwner = nil
			}
			b.mu.Unlock()
			_ = b.pty.Resize(localCols, localRows)
			if b.autoRetry != nil {
				b.autoRetry.Resize(int(localCols), int(localRows))
			}
		case msgSetMode:
			if len(mpay) >= 1 {
				b.mu.Lock()
				client.readonly = mpay[0] != 0
				b.mu.Unlock()
			}
		case msgPing:
			timer := time.NewTimer(2 * time.Second)
			select {
			case client.send <- brokerFrame{typ: msgPong, data: mpay}:
			case <-client.done:
			case <-timer.C:
			}
			timer.Stop()
		}
	}
}
