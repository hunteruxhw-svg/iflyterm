package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"
)

func readFirstTokenFromFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return line, nil
	}
	return "", fmt.Errorf("令牌文件 %s 中没有有效令牌", path)
}

func resolveRelayTokenInput(explicitToken, tokenFile string, prompt bool) (string, error) {
	if tokenFile != "" {
		return readFirstTokenFromFile(tokenFile)
	}
	if env := strings.TrimSpace(os.Getenv("IFLYTERM_RELAY_TOKEN")); env != "" {
		return env, nil
	}
	if env := strings.TrimSpace(os.Getenv("TAILTERM_RELAY_TOKEN")); env != "" {
		return env, nil
	}
	if explicitToken != "" {
		return strings.TrimSpace(explicitToken), nil
	}
	if prompt {
		fmt.Fprint(os.Stderr, "请输入中转访问令牌 (留空跳过): ")
		sc := bufio.NewScanner(os.Stdin)
		if sc.Scan() {
			return strings.TrimSpace(sc.Text()), nil
		}
	}
	return "", nil
}

func runRelayPairCLI(args []string) int {
	var (
		relayURL   string
		relayToken string
		tokenFile  string
		ttl        = 5 * time.Minute
		waitPair   bool
		asJSON     bool
		promptTok  bool
	)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--relay":
		case "--json":
			asJSON = true
		case "--wait", "-w":
			waitPair = true
		case "--prompt-token":
			promptTok = true
		case "--relay-url":
			if i+1 < len(args) {
				relayURL = strings.TrimSpace(args[i+1])
				i++
			}
		case "--relay-token":
			if i+1 < len(args) {
				relayToken = strings.TrimSpace(args[i+1])
				i++
			}
		case "--relay-token-file":
			if i+1 < len(args) {
				tokenFile = strings.TrimSpace(args[i+1])
				i++
			}
		case "--ttl":
			if i+1 < len(args) {
				if d, err := time.ParseDuration(args[i+1]); err == nil && d >= 30*time.Second && d <= 30*time.Minute {
					ttl = d
				}
				i++
			}
		}
	}

	tok, err := resolveRelayTokenInput(relayToken, tokenFile, promptTok)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取中转令牌失败: %v\n", err)
		return 1
	}

	if _, alive := readLiveAdminInfo(); !alive {
		fmt.Fprintln(os.Stderr, "错误：iFlyTerm web 守护进程未运行。")
		if runtime.GOOS == "windows" {
			fmt.Fprintln(os.Stderr, "请先启动服务（例如计划任务 iFlyTerm-Web 或 iflyterm web-daemon start --no-auth），再执行 pair --relay。")
		} else {
			fmt.Fprintln(os.Stderr, "请先启动服务（例如 iflyterm web-daemon start --no-auth 或 systemd/launchd 服务），再执行 pair --relay。")
		}
		return 1
	}

	reqBody := map[string]any{
		"relay_url":   relayURL,
		"relay_token": tok,
		"ttl_sec":     int(ttl.Seconds()),
	}
	var res PairStartResult
	if _, err := callRelayAdmin(http.MethodPost, "/admin/relay/pair/start", reqBody, &res, 15*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "启动公网加密中转配对失败: %v\n", err)
		return 1
	}

	if asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Println("==========================================")
		fmt.Println("  iFlyTerm 公网加密中转（E2EE）一次性配对")
		fmt.Println("==========================================")
		fmt.Printf("中转地址   : %s\n", res.RelayURL)
		fmt.Printf("电脑节点ID : %s\n", res.NodeID)
		fmt.Printf("电脑指纹   : %s...%s\n", res.PCFP[:12], res.PCFP[len(res.PCFP)-12:])
		fmt.Printf("有效期至   : %s（一次性消费，失败 5 次自动作废）\n", res.ExpiresAt.Local().Format("15:04:05"))
		fmt.Printf("授权库路径 : %s\n", authorizedDevicesPath())
		fmt.Println()
		fmt.Println("复制下方一次性配对链接，在 iFlyTerm 手机端「连接设置 → 粘贴配对链接」完成配对：")
		fmt.Printf("  %s\n", res.PairURI)
		fmt.Println("==========================================")
	}

	if !waitPair {
		return 0
	}

	fmt.Fprintln(os.Stderr, "等待手机完成端到端公钥配对中（Ctrl+C 取消等待）...")
	for {
		time.Sleep(1 * time.Second)
		var st PairStatusResult
		if _, err := callRelayAdmin(http.MethodGet, "/admin/relay/pair/status", nil, &st, 5*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "查询配对状态失败: %v\n", err)
			return 1
		}
		if st.Consumed && st.PairedDevice != nil {
			d := st.PairedDevice
			fmt.Fprintf(os.Stderr, "\n[OK] 配对成功！已授权设备：%s (%s) 指纹=%s...%s\n",
				d.DeviceName, d.DeviceID, d.DeviceFP[:10], d.DeviceFP[len(d.DeviceFP)-10:])
			return 0
		}
		if st.Locked {
			fmt.Fprintln(os.Stderr, "\n[FAILED] 配对失败次数过多（已锁定作废），请重新执行 pair --relay 生成新配对码。")
			return 1
		}
		if st.Expired || !st.Active {
			fmt.Fprintln(os.Stderr, "\n[EXPIRED] 配对码已过期，请重新执行 pair --relay。")
			return 1
		}
	}
}

func runDevicesCLI(args []string) int {
	if len(args) == 0 {
		fmt.Println("用法:")
		fmt.Println("  iflyterm devices list [--json]     列出所有已配对/已吊销的手机设备")
		fmt.Println("  iflyterm devices revoke <id|fp>    吊销指定设备并立即断开其活跃隧道")
		return 1
	}
	switch args[0] {
	case "list", "ls":
		asJSON := false
		for _, a := range args[1:] {
			if a == "--json" {
				asJSON = true
			}
		}
		var devices []*AuthorizedDevice
		if _, alive := readLiveAdminInfo(); alive {
			var resp struct {
				Devices []*AuthorizedDevice `json:"devices"`
			}
			if _, err := callRelayAdmin(http.MethodGet, "/admin/relay/devices", nil, &resp, 5*time.Second); err != nil {
				fmt.Fprintf(os.Stderr, "查询设备列表失败: %v\n", err)
				return 1
			}
			devices = resp.Devices
		} else {
			var err error
			devices, err = loadAuthorizedDevices()
			if err != nil {
				fmt.Fprintf(os.Stderr, "读取授权设备文件失败: %v\n", err)
				return 1
			}
		}
		if asJSON {
			b, _ := json.MarshalIndent(devices, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		fmt.Printf("授权设备文件: %s\n", authorizedDevicesPath())
		if len(devices) == 0 {
			fmt.Println("暂无已配对的公网中转设备。运行 iflyterm pair --relay 开始配对。")
			return 0
		}
		fmt.Printf("%-14s %-8s %-20s %-24s %-19s\n", "设备ID", "状态", "设备名", "SPKI指纹(摘要)", "配对时间")
		fmt.Println(strings.Repeat("-", 90))
		for _, d := range devices {
			st := "已授权"
			if d.Revoked {
				st = "已吊销"
			}
			fpShort := d.DeviceFP
			if len(fpShort) > 20 {
				fpShort = fpShort[:10] + "..." + fpShort[len(fpShort)-8:]
			}
			fmt.Printf("%-14s %-8s %-20s %-24s %-19s\n",
				d.DeviceID, st, d.DeviceName, fpShort, d.PairedAt.Local().Format("2006-01-02 15:04:05"))
		}
		return 0

	case "revoke", "rm":
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			fmt.Fprintln(os.Stderr, "用法: iflyterm devices revoke <device_id|device_fp前缀>")
			return 1
		}
		targetID := strings.TrimSpace(args[1])
		if _, alive := readLiveAdminInfo(); alive {
			var resp struct {
				OK     bool              `json:"ok"`
				Device *AuthorizedDevice `json:"device"`
			}
			if _, err := callRelayAdmin(http.MethodPost, "/admin/relay/devices/revoke", map[string]string{"id": targetID}, &resp, 8*time.Second); err != nil {
				fmt.Fprintf(os.Stderr, "吊销失败: %v\n", err)
				return 1
			}
			fmt.Printf("已吊销设备 %s (%s)，并立即断开其所有活跃中转隧道。\n", resp.Device.DeviceID, resp.Device.DeviceName)
			return 0
		}
		// Offline single-writer fallback with OS file lock.
		dev, err := revokeDeviceOffline(targetID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "吊销失败: %v\n", err)
			return 1
		}
		fmt.Printf("已吊销设备 %s (%s)（当前 web 守护进程未运行，已更新 %s）。\n", dev.DeviceID, dev.DeviceName, authorizedDevicesPath())
		return 0

	default:
		fmt.Fprintf(os.Stderr, "未知子命令: devices %s\n", args[0])
		return 1
	}
}

func runRelayCLI(args []string) int {
	if len(args) == 0 {
		fmt.Println("用法:")
		fmt.Println("  iflyterm relay status [--json]                                  查看公网中转隧道状态")
		fmt.Println("  iflyterm relay config --url wss://... [--token-file <f>] [--disable]  保存并热加载中转配置")
		return 1
	}
	switch args[0] {
	case "status":
		asJSON := len(args) > 1 && args[1] == "--json"
		var st RelayStatusSnapshot
		if _, alive := readLiveAdminInfo(); alive {
			if _, err := callRelayAdmin(http.MethodGet, "/admin/relay/status", nil, &st, 5*time.Second); err != nil {
				fmt.Fprintf(os.Stderr, "查询状态失败: %v\n", err)
				return 1
			}
		} else {
			cfg, _ := loadRelayConfig()
			id, _ := loadOrCreatePCIdentity()
			devs, _ := loadAuthorizedDevices()
			st = RelayStatusSnapshot{
				Enabled:      cfg.Enabled,
				Connected:    false,
				RelayURL:     cfg.RelayURL,
				DevicesCount: len(devs),
				LastError:    "iflyterm web daemon not running",
			}
			if id != nil {
				st.NodeID = id.NodeID
				st.PCFP = id.SPKIFP
			}
		}
		if asJSON {
			b, _ := json.MarshalIndent(st, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		fmt.Printf("中转启用   : %v\n", st.Enabled)
		fmt.Printf("在线状态   : %v\n", st.Connected)
		fmt.Printf("中转地址   : %s\n", st.RelayURL)
		fmt.Printf("电脑节点ID : %s\n", st.NodeID)
		fmt.Printf("电脑指纹   : %s\n", st.PCFP)
		fmt.Printf("活跃会话数 : %d\n", st.ActiveSessions)
		fmt.Printf("已登记设备 : %d\n", st.DevicesCount)
		if st.LastError != "" {
			fmt.Printf("最近错误   : %s\n", st.LastError)
		}
		return 0

	case "config":
		var (
			relayURL   string
			relayToken string
			tokenFile  string
			disable    bool
			promptTok  bool
		)
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--disable":
				disable = true
			case "--prompt-token":
				promptTok = true
			case "--url", "--relay-url":
				if i+1 < len(args) {
					relayURL = strings.TrimSpace(args[i+1])
					i++
				}
			case "--token", "--relay-token":
				if i+1 < len(args) {
					relayToken = strings.TrimSpace(args[i+1])
					i++
				}
			case "--token-file", "--relay-token-file":
				if i+1 < len(args) {
					tokenFile = strings.TrimSpace(args[i+1])
					i++
				}
			}
		}
		tok, err := resolveRelayTokenInput(relayToken, tokenFile, promptTok)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取令牌失败: %v\n", err)
			return 1
		}
		enabled := !disable
		if _, alive := readLiveAdminInfo(); alive {
			req := map[string]any{
				"enabled":  enabled,
				"wait_sec": 6,
			}
			if relayURL != "" {
				req["relay_url"] = relayURL
			}
			if tok != "" {
				req["relay_token"] = tok
			}
			var st RelayStatusSnapshot
			if _, err := callRelayAdmin(http.MethodPost, "/admin/relay/reload", req, &st, 12*time.Second); err != nil {
				fmt.Fprintf(os.Stderr, "热更新配置失败: %v\n", err)
				return 1
			}
			fmt.Printf("已保存并热加载中转配置（enabled=%v, connected=%v, url=%s）\n", st.Enabled, st.Connected, st.RelayURL)
			return 0
		}
		cfg, _ := loadRelayConfig()
		cfg.Enabled = enabled
		if relayURL != "" {
			cfg.RelayURL = relayURL
		}
		if tok != "" {
			cfg.RelayToken = tok
		}
		if err := saveRelayConfig(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "保存配置失败: %v\n", err)
			return 1
		}
		fmt.Printf("已保存到 %s（当前 web 守护进程未运行，下次启动后生效）。\n", relayConfigPath())
		return 0

	default:
		fmt.Fprintf(os.Stderr, "未知子命令: relay %s\n", args[0])
		return 1
	}
}
