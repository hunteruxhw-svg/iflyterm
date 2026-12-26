package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type liveSession struct {
	File SessionFile
	Info SessionInfo
}

func querySessionInfo(sf SessionFile) (SessionInfo, error) {
	conn, err := net.DialTimeout("tcp", sf.Addr, 800*time.Millisecond)
	if err != nil {
		return SessionInfo{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(1500 * time.Millisecond))
	if err := writeFrame(conn, msgInfoReq, []byte(sf.Token)); err != nil {
		return SessionInfo{}, err
	}
	typ, payload, err := readFrame(conn)
	if err != nil {
		return SessionInfo{}, err
	}
	if typ != msgInfoResp {
		return SessionInfo{}, fmt.Errorf("unexpected response %d", typ)
	}
	var info SessionInfo
	if err := json.Unmarshal(payload, &info); err != nil {
		return SessionInfo{}, err
	}
	return info, nil
}

func listLiveSessions() []liveSession {
	files := loadLiveSessionFiles()
	if len(files) == 0 {
		return nil
	}
	results := make([]*liveSession, len(files))
	var wg sync.WaitGroup
	for i, sf := range files {
		wg.Add(1)
		go func(idx int, s SessionFile) {
			defer wg.Done()
			if info, err := querySessionInfo(s); err == nil {
				results[idx] = &liveSession{File: s, Info: info}
			}
		}(i, sf)
	}
	wg.Wait()
	out := make([]liveSession, 0, len(files))
	for _, r := range results {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out
}

func formatAgo(t time.Time) string {
	d := time.Since(t)
	if d < time.Second {
		return "刚刚"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds前", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm前", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh前", int(d.Hours()))
}

func printSessionList(sessions []liveSession) {
	if len(sessions) == 0 {
		fmt.Println("当前没有正在镜像的终端会话。请先在本机 Windows Terminal 打开镜像标签页。")
		return
	}
	fmt.Printf("%-4s %-7s %-30s %-10s %-6s %-8s %s\n", "编号", "PID", "终端标题 / 进程", "尺寸", "观看者", "活跃", "工作目录")
	fmt.Println(strings.Repeat("-", 96))
	for i, s := range sessions {
		label := s.Info.Title
		if label == "" || strings.EqualFold(label, s.Info.Shell) {
			label = s.Info.Foreground
		}
		runes := []rune(label)
		if len(runes) > 28 {
			label = string(runes[:27]) + "…"
		}
		fmt.Printf("[%2d] %-7d %-30s %3dx%-3d    %-6d %-8s %s\n",
			i+1,
			s.Info.PID,
			label,
			s.Info.Cols, s.Info.Rows,
			s.Info.Viewers,
			formatAgo(s.Info.LastActivity),
			s.Info.Cwd,
		)
	}
}

func runAttach(args []string) int {
	readOnly := false
	syncSize := false
	target := ""

	for _, a := range args {
		switch a {
		case "--readonly", "-r":
			readOnly = true
		case "--sync-size", "-s":
			syncSize = true
		default:
			if !strings.HasPrefix(a, "-") && target == "" {
				target = a
			}
		}
	}

	sessions := listLiveSessions()
	if len(sessions) == 0 {
		fmt.Println("当前没有可连接的终端会话。")
		return 1
	}

	var chosen *liveSession
	if target != "" {
		if num, err := strconv.Atoi(target); err == nil {
			// Try exact PID match first, then 1-based index.
			for i := range sessions {
				if int(sessions[i].Info.PID) == num {
					chosen = &sessions[i]
					break
				}
			}
			if chosen == nil && num >= 1 && num <= len(sessions) {
				chosen = &sessions[num-1]
			}
		} else {
			low := strings.ToLower(target)
			for i := range sessions {
				if strings.Contains(strings.ToLower(sessions[i].Info.Foreground), low) ||
					strings.Contains(strings.ToLower(sessions[i].Info.Cwd), low) ||
					strings.Contains(strings.ToLower(sessions[i].Info.Title), low) {
					chosen = &sessions[i]
					break
				}
			}
		}
		if chosen == nil {
			fmt.Printf("未找到匹配的会话: %s\n", target)
			printSessionList(sessions)
			return 1
		}
	} else if len(sessions) == 1 {
		chosen = &sessions[0]
	} else {
		printSessionList(sessions)
		fmt.Print("\n请输入编号连接 (直接回车选 1, q 退出): ")
		reader := bufio.NewReader(os.Stdin)
		line, _ := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if strings.EqualFold(line, "q") {
			return 0
		}
		idx := 1
		if line != "" {
			n, err := strconv.Atoi(line)
			if err != nil || n < 1 || n > len(sessions) {
				fmt.Println("无效编号。")
				return 1
			}
			idx = n
		}
		chosen = &sessions[idx-1]
	}

	conn, err := net.DialTimeout("tcp", chosen.File.Addr, 3*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接会话失败: %v\n", err)
		return 1
	}
	defer conn.Close()

	authPayload, _ := json.Marshal(authRequest{
		Token:    chosen.File.Token,
		ReadOnly: readOnly,
		Client:   "ssh-attach",
	})
	if err := writeFrame(conn, msgAuth, authPayload); err != nil {
		fmt.Fprintf(os.Stderr, "认证发送失败: %v\n", err)
		return 1
	}
	typ, resp, err := readFrame(conn)
	if err != nil || typ != msgAuthOK {
		fmt.Fprintf(os.Stderr, "认证失败: %v (%s)\n", err, string(resp))
		return 1
	}

	var writeMu sync.Mutex
	sendFrame := func(t byte, p []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeFrame(conn, t, p)
	}

	modeText := "交互"
	if readOnly {
		modeText = "只读"
	}
	fmt.Printf("\x1b[2J\x1b[H\x1b[90m[wt-mirror] 已连接 PID=%d (%s) | 模式:%s | 快捷键: Ctrl+] 再按 d断开 / r切换只读 / s切换同步尺寸\x1b[0m\r\n",
		chosen.Info.PID, chosen.Info.Foreground, modeText)

	restoreConsole, _ := enterRawConsole()
	defer func() {
		if syncSize {
			_ = sendFrame(msgRestoreSize, nil)
		}
		restoreConsole()
		fmt.Print("\x1b[0m\r\n[wt-mirror] 已断开连接（本机终端会话保持运行）。\r\n")
	}()

	sendCurrentSize := func() {
		cols, rows, ok := getConsoleSize()
		if !ok {
			return
		}
		var b [4]byte
		binary.BigEndian.PutUint16(b[0:2], cols)
		binary.BigEndian.PutUint16(b[2:4], rows)
		_ = sendFrame(msgResize, b[:])
	}

	if syncSize {
		sendCurrentSize()
	}

	done := make(chan struct{})
	var closeOnce sync.Once
	finish := func() {
		closeOnce.Do(func() {
			close(done)
			_ = conn.Close()
		})
	}

	// Watch local SSH terminal resize when syncSize is active.
	go func() {
		var lastCols, lastRows uint16
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if !syncSize {
					continue
				}
				c, r, ok := getConsoleSize()
				if ok && (c != lastCols || r != lastRows) {
					lastCols, lastRows = c, r
					sendCurrentSize()
				}
			}
		}
	}()

	// Reader: broker -> local stdout.
	go func() {
		defer finish()
		for {
			ftyp, payload, err := readFrame(conn)
			if err != nil {
				return
			}
			if ftyp == msgOut && len(payload) > 0 {
				_, _ = os.Stdout.Write(payload)
			} else if ftyp == msgRetryState && len(payload) > 0 {
				var st AutoRetryState
				if json.Unmarshal(payload, &st) == nil {
					switch st.Status {
					case "counting":
						_, _ = fmt.Fprintf(os.Stdout, "\x1b]0;⏳ %ds后重试(%d/%d) - wt-mirror\x07", st.RemainingSec, st.Attempt, st.MaxAttempts)
					case "retrying":
						_, _ = fmt.Fprintf(os.Stdout, "\x1b]0;↻ 重试中(%d/%d) - wt-mirror\x07", st.Attempt, st.MaxAttempts)
					default:
						_, _ = fmt.Fprintf(os.Stdout, "\x1b]0;%s - wt-mirror\x07", chosen.Info.Title)
					}
				}
			}
		}
	}()

	// Writer: local stdin -> broker (with Ctrl+] remote-only escape prefix).
	buf := make([]byte, 4096)
	escPending := false
	for {
		n, err := os.Stdin.Read(buf)
		if n > 0 {
			var toSend []byte
			for i := 0; i < n; i++ {
				ch := buf[i]
				if escPending {
					escPending = false
					switch ch {
					case 'd', 'D':
						finish()
						return 0
					case 'r', 'R':
						readOnly = !readOnly
						var flag byte
						if readOnly {
							flag = 1
							fmt.Print("\r\n\x1b[93m[wt-mirror] 已切换为只读模式\x1b[0m\r\n")
						} else {
							fmt.Print("\r\n\x1b[92m[wt-mirror] 已切换为交互模式\x1b[0m\r\n")
						}
						_ = sendFrame(msgSetMode, []byte{flag})
					case 's', 'S':
						syncSize = !syncSize
						if syncSize {
							sendCurrentSize()
							fmt.Print("\r\n\x1b[96m[wt-mirror] 已接管终端尺寸（断开自动恢复）\x1b[0m\r\n")
						} else {
							_ = sendFrame(msgRestoreSize, nil)
							fmt.Print("\r\n\x1b[96m[wt-mirror] 已恢复本机终端原尺寸\x1b[0m\r\n")
						}
					case 0x1d:
						toSend = append(toSend, 0x1d)
					default:
						// Unknown escape combo: forward literal Ctrl+] and char.
						toSend = append(toSend, 0x1d, ch)
					}
					continue
				}
				if ch == 0x1d {
					escPending = true
					continue
				}
				toSend = append(toSend, ch)
			}
			if len(toSend) > 0 && !readOnly {
				if werr := sendFrame(msgIn, toSend); werr != nil {
					break
				}
			}
		}
		if err != nil {
			if err != io.EOF {
				break
			}
			break
		}
		select {
		case <-done:
			return 0
		default:
		}
	}
	finish()
	return 0
}
