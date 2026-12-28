package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"wt-mirror/internal/relaydir"
	"wt-mirror/internal/relayproto"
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

func readSingleLineFromStdin() (string, error) {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 16*1024))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line != "" {
			return line, nil
		}
	}
	return "", errors.New("标准输入为空")
}

func resolveRelayTokenInput(explicitToken, tokenFile string, tokenStdin, prompt bool) (string, error) {
	if tokenStdin {
		return readSingleLineFromStdin()
	}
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

func runInteractiveDeviceAuth(ctx context.Context, authURL string) (*DevicePollResp, error) {
	cli := newRelayAuthClient(authURL, nil)
	start, err := cli.DeviceStart(ctx)
	if err != nil {
		return nil, fmt.Errorf("初始化设备授权失败: %w", err)
	}

	cleanCode := relayproto.SanitizeMetadata(start.UserCode, 32)
	cleanURI := relayproto.SanitizeMetadata(start.VerificationURI, 256)
	parsedURI, perr := url.Parse(cleanURI)
	if perr != nil || parsedURI.Host == "" || parsedURI.User != nil ||
		(parsedURI.Scheme != "https" && !(parsedURI.Scheme == "http" && isLoopbackHostname(parsedURI.Hostname()))) {
		return nil, fmt.Errorf("服务端返回的授权链接不安全: %q", cleanURI)
	}

	fmt.Fprintln(os.Stderr, "==========================================")
	fmt.Fprintln(os.Stderr, "  iFlyTerm 官方公网中转首次登录")
	fmt.Fprintln(os.Stderr, "==========================================")
	fmt.Fprintf(os.Stderr, "授权码   : %s\n", cleanCode)
	fmt.Fprintf(os.Stderr, "授权链接 : %s\n", cleanURI)
	if qr, qerr := renderTerminalQR(cleanURI); qerr == nil {
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "手机扫描下方二维码（已有账号用 iFlyTerm App「扫一扫」直接批准；新用户用浏览器打开）：")
		fmt.Fprint(os.Stderr, qr)
	}
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "任选以下方式完成授权（有效期 10 分钟）：")
	fmt.Fprintln(os.Stderr, "  1) 新用户：用浏览器打开上方链接，登录 GitHub 并给 kegechen/iflyterm 点 Star")
	fmt.Fprintln(os.Stderr, "  2) 已有账号：用已登录的 iFlyTerm 手机 App「扫一扫」直接批准，或在「中转名额管理 → 账号操作」手动输入授权码")
	fmt.Fprintln(os.Stderr, "  3) 有邀请码：按 Ctrl+C 取消，改用 iflyterm pair --relay --invite <邀请码>")
	fmt.Fprintln(os.Stderr, "==========================================")
	fmt.Fprintln(os.Stderr, "正在等待授权完成...")

	interval := time.Duration(start.Interval) * time.Second
	if interval < 3*time.Second {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(start.ExpiresIn) * time.Second)
	if start.ExpiresIn <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		pollCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		res, perr := cli.DevicePoll(pollCtx, start.DeviceCode)
		cancel()
		if perr != nil {
			var apiErr *AuthAPIError
			if errors.As(perr, &apiErr) && (apiErr.Code == "expired_token" || apiErr.Code == "already_consumed" || apiErr.Status == 403) {
				return nil, perr
			}
			continue
		}
		switch res.Status {
		case "ok":
			if !relayproto.IsPassportToken(res.Passport) {
				return nil, errors.New("服务端返回的通行证格式无效")
			}
			if fp, perr := relayproto.ParseFullPassport(res.Passport); perr != nil || fp.Payload.Scope != relayproto.ScopeFull || time.Now().Unix() >= fp.Payload.EXP {
				return nil, errors.New("服务端返回的通行证无效或已过期")
			}
			fmt.Fprintf(os.Stderr, "[OK] 已领取官方中转通行证（账号=%s, 等级=%s）\n", res.Sub, res.Tier)
			return res, nil
		case "slow_down":
			interval += 2 * time.Second
		case "authorization_pending":
		}
	}
	return nil, errors.New("设备授权超时（10 分钟），请重新执行")
}

func printBoundHostsGuidance(relayURL, token string) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	resp, err := RelayListBindings(ctx, relayURL, token, nil)
	if err != nil || resp == nil {
		fmt.Fprintln(os.Stderr, "提示：可在手机 App「中转名额管理」或执行 iflyterm relay hosts 查看并解绑旧主机。")
		return
	}
	fmt.Fprintln(os.Stderr, "\n当前账号已绑定的主机列表：")
	fmt.Fprintf(os.Stderr, "%-34s %-20s %-6s %-19s\n", "节点ID (node_id)", "主机名", "在线", "最近活跃")
	fmt.Fprintln(os.Stderr, strings.Repeat("-", 84))
	for _, b := range resp.Bindings {
		onStr := "离线"
		if b.Online {
			onStr = "在线"
		}
		lastStr := "-"
		if b.LastSeen > 0 {
			lastStr = time.Unix(b.LastSeen, 0).Local().Format("2006-01-02 15:04:05")
		}
		fmt.Fprintf(os.Stderr, "%-34s %-20s %-6s %-19s\n", b.NodeID, b.HostLabel, onStr, lastStr)
	}
	fmt.Fprintln(os.Stderr, "\n解绑任一旧主机后重新运行配对：")
	fmt.Fprintln(os.Stderr, "  iflyterm relay unbind <node_id>")
	fmt.Fprintln(os.Stderr, "  iflyterm pair --relay --wait")
}

func runRelayPairCLI(args []string) int {
	var (
		relayURL    string
		relayToken  string
		tokenFile   string
		tokenStdin  bool
		inviteCode  string
		inviteStdin bool
		authURL     string
		ttl         = 5 * time.Minute
		waitPair    bool
		asJSON      bool
		promptTok   bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		val := ""
		hasEq := false
		if strings.HasPrefix(arg, "--") {
			if eq := strings.IndexByte(arg, '='); eq > 0 {
				val = arg[eq+1:]
				arg = arg[:eq]
				hasEq = true
			}
		}
		nextVal := func(flagName string, rejectDashPrefix bool) (string, bool) {
			var raw string
			if hasEq {
				raw = strings.TrimSpace(val)
			} else {
				if i+1 >= len(args) {
					fmt.Fprintf(os.Stderr, "错误：%s 缺少参数值\n", flagName)
					return "", false
				}
				if rejectDashPrefix && strings.HasPrefix(args[i+1], "-") {
					fmt.Fprintf(os.Stderr, "错误：%s 缺少参数值（紧跟参数 %q；如值确实以 '-' 开头请使用 %s=<值>）\n", flagName, args[i+1], flagName)
					return "", false
				}
				i++
				raw = strings.TrimSpace(args[i])
			}
			if raw == "" {
				fmt.Fprintf(os.Stderr, "错误：%s 缺少参数值\n", flagName)
				return "", false
			}
			return raw, true
		}
		switch arg {
		case "-h", "--help":
			if hasEq {
				fmt.Fprintf(os.Stderr, "错误：参数 %s 不接受赋值: %q\n", arg, args[i])
				return 2
			}
			fmt.Println("用法: iflyterm pair --relay [--invite <邀请码>|--invite-stdin] [--relay-url wss://...] [--auth-url https://...] [--relay-token <令牌>|--relay-token-file <路径>|--token-stdin|--prompt-token] [--ttl 5m] [--wait|-w] [--json]")
			return 0
		case "--relay":
			if hasEq {
				fmt.Fprintf(os.Stderr, "错误：参数 --relay 不接受赋值: %q\n", args[i])
				return 2
			}
		case "--json":
			if hasEq {
				fmt.Fprintf(os.Stderr, "错误：参数 --json 不接受赋值: %q\n", args[i])
				return 2
			}
			asJSON = true
		case "--wait", "-w":
			if hasEq {
				fmt.Fprintf(os.Stderr, "错误：参数 %s 不接受赋值: %q\n", arg, args[i])
				return 2
			}
			waitPair = true
		case "--prompt-token":
			if hasEq {
				fmt.Fprintf(os.Stderr, "错误：参数 --prompt-token 不接受赋值: %q\n", args[i])
				return 2
			}
			promptTok = true
		case "--token-stdin":
			if hasEq {
				fmt.Fprintf(os.Stderr, "错误：参数 --token-stdin 不接受赋值: %q\n", args[i])
				return 2
			}
			tokenStdin = true
		case "--invite-stdin":
			if hasEq {
				fmt.Fprintf(os.Stderr, "错误：参数 --invite-stdin 不接受赋值: %q\n", args[i])
				return 2
			}
			inviteStdin = true
		case "--relay-url":
			v, ok := nextVal("--relay-url", true)
			if !ok {
				return 2
			}
			relayURL = v
		case "--auth-url":
			v, ok := nextVal("--auth-url", true)
			if !ok {
				return 2
			}
			authURL = strings.TrimRight(v, "/")
		case "--relay-token":
			v, ok := nextVal("--relay-token", false)
			if !ok {
				return 2
			}
			relayToken = v
		case "--relay-token-file":
			v, ok := nextVal("--relay-token-file", false)
			if !ok {
				return 2
			}
			tokenFile = v
		case "--invite":
			v, ok := nextVal("--invite", true)
			if !ok {
				return 2
			}
			inviteCode = v
		case "--ttl":
			v, ok := nextVal("--ttl", true)
			if !ok {
				return 2
			}
			d, err := time.ParseDuration(v)
			if err != nil || d < 30*time.Second || d > 30*time.Minute {
				fmt.Fprintf(os.Stderr, "错误：--ttl 必须为 30s..30m 之间的时长（收到: %q）\n", v)
				return 2
			}
			ttl = d
		default:
			fmt.Fprintf(os.Stderr, "错误：未知参数: %q（请检查拼写，或运行 iflyterm pair --relay --help 查看可用参数）\n", args[i])
			return 2
		}
	}

	if inviteStdin {
		c, err := readSingleLineFromStdin()
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取邀请码失败: %v\n", err)
			return 1
		}
		inviteCode = c
	}

	tok, err := resolveRelayTokenInput(relayToken, tokenFile, tokenStdin, promptTok)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取中转令牌失败: %v\n", err)
		return 1
	}

	if _, alive := waitLiveAdminInfo(3 * time.Second); !alive {
		fmt.Fprintln(os.Stderr, "错误：iFlyTerm web 守护进程未运行。")
		if runtime.GOOS == "windows" {
			fmt.Fprintln(os.Stderr, "请先启动服务（例如计划任务 iFlyTerm-Web 或 iflyterm web-daemon start --no-auth），再执行 pair --relay。")
		} else {
			fmt.Fprintln(os.Stderr, "请先启动服务（例如 iflyterm web-daemon start --no-auth 或 systemd/launchd 服务），再执行 pair --relay。")
		}
		return 1
	}

	existingCfg, _ := loadRelayConfig()
	effAuthURL := authURL
	if effAuthURL == "" {
		effAuthURL = existingCfg.EffectiveAuthURL()
	}

	// 1) Explicit invite code redemption (pre-check custom --relay-url before consuming one-time code)
	if inviteCode != "" {
		if relayURL != "" && !IsOfficialRelayURL(relayURL) {
			fmt.Fprintln(os.Stderr, "错误：--invite 仅适用于官方公网中转，不能与非官方 --relay-url 混用（邀请码未被消费）。")
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		resp, rerr := newRelayAuthClient(effAuthURL, nil).RedeemInvite(ctx, inviteCode)
		cancel()
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "邀请码兑换失败: %v\n", rerr)
			return 1
		}
		if fp, perr := relayproto.ParseFullPassport(resp.Passport); perr != nil || fp.Payload.Scope != relayproto.ScopeFull || time.Now().Unix() >= fp.Payload.EXP {
			fmt.Fprintln(os.Stderr, "邀请码兑换失败: 服务端返回的通行证格式无效或已过期")
			return 1
		}
		tok = resp.Passport
		if relayURL == "" {
			relayURL = relaydir.DefaultOfficialRelayURL
		}
		fmt.Fprintf(os.Stderr, "[OK] 邀请码兑换成功（账号=%s, 等级=%s）\n", resp.Sub, resp.Tier)
	}

	// 2) Official default zero-config device auth when no self-hosted --relay-url and no existing token
	targetRelayURL := relayURL
	if targetRelayURL == "" {
		targetRelayURL = existingCfg.RelayURL
	}
	if targetRelayURL == "" {
		targetRelayURL = relaydir.DefaultOfficialRelayURL
	}
	needDeviceAuth := false
	if tok == "" && existingCfg.RelayToken == "" && relayURL == "" && IsOfficialRelayURL(targetRelayURL) {
		needDeviceAuth = true
	} else if tok == "" && relayproto.IsPassportToken(existingCfg.RelayToken) && IsOfficialRelayURL(targetRelayURL) {
		if fp, perr := relayproto.ParseFullPassport(existingCfg.RelayToken); perr == nil && time.Now().Unix() >= fp.Payload.EXP {
			// Try silent refresh first (in case another device renewed the same sub)
			rctx, rcancel := context.WithTimeout(context.Background(), 8*time.Second)
			if ref, rerr := newRelayAuthClient(effAuthURL, nil).RefreshPassport(rctx, existingCfg.RelayToken); rerr == nil && ref != nil && relayproto.IsPassportToken(ref.Passport) {
				tok = ref.Passport
				fmt.Fprintln(os.Stderr, "[OK] 已从云端同步最新续期通行证。")
			} else {
				fmt.Fprintln(os.Stderr, "[提示] 当前中转通行证已过期，启动重新登录流程...")
				needDeviceAuth = true
			}
			rcancel()
		}
	}

	if needDeviceAuth {
		polled, derr := runInteractiveDeviceAuth(context.Background(), effAuthURL)
		if derr != nil {
			fmt.Fprintf(os.Stderr, "官方中转登录失败: %v\n", derr)
			return 1
		}
		tok = polled.Passport
		if relayURL == "" {
			relayURL = relaydir.DefaultOfficialRelayURL
		}
	}

	reqBody := map[string]any{
		"relay_url":   relayURL,
		"relay_token": tok,
		"auth_url":    authURL,
		"ttl_sec":     int(ttl.Seconds()),
	}
	var res PairStartResult
	if _, err := callRelayAdmin(http.MethodPost, "/admin/relay/pair/start", reqBody, &res, 20*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "启动公网加密中转配对失败: %v\n", err)
		var adminErr *AdminAPIError
		if errors.As(err, &adminErr) && adminErr.Code == "host_limit_reached" {
			effTok := tok
			if effTok == "" {
				effTok = existingCfg.RelayToken
			}
			if effTok != "" {
				printBoundHostsGuidance(targetRelayURL, effTok)
			}
		}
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
		fmt.Printf("电脑指纹   : %s\n", shortFingerprint(res.PCFP, 12, 12))
		fmt.Printf("有效期至   : %s（一次性消费，失败 5 次自动作废）\n", res.ExpiresAt.Local().Format("15:04:05"))
		fmt.Printf("授权库路径 : %s\n", authorizedDevicesPath())
		fmt.Println()
		fmt.Println("使用 iFlyTerm 手机 App「+ → 扫码添加主机」扫描下方二维码，或复制配对链接粘贴完成配对：")
		if qr, qerr := renderTerminalQR(res.PairURI); qerr == nil {
			fmt.Println()
			fmt.Print(qr)
		}
		fmt.Println()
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
			fmt.Fprintf(os.Stderr, "\n[OK] 配对成功！已授权设备：%s (%s) 指纹=%s\n",
				d.DeviceName, d.DeviceID, shortFingerprint(d.DeviceFP, 10, 10))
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

func applyRelayConfigUpdate(cfg RelayConfig, rebind bool) int {
	if err := allowPassportForRelayURL(cfg.RelayURL, cfg.RelayToken); err != nil {
		fmt.Fprintf(os.Stderr, "配置被拒绝: %v\n", err)
		return 1
	}
	if _, alive := readLiveAdminInfo(); alive {
		req := map[string]any{
			"enabled":  cfg.Enabled,
			"rebind":   rebind,
			"wait_sec": 10,
		}
		if cfg.RelayURL != "" {
			req["relay_url"] = cfg.RelayURL
		}
		if cfg.RelayToken != "" {
			req["relay_token"] = cfg.RelayToken
		}
		if cfg.AuthURL != "" {
			req["auth_url"] = cfg.AuthURL
		}
		var st RelayStatusSnapshot
		if _, err := callRelayAdmin(http.MethodPost, "/admin/relay/reload", req, &st, 15*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "热更新配置失败: %v\n", err)
			var adminErr *AdminAPIError
			if errors.As(err, &adminErr) && adminErr.Code == "host_limit_reached" && cfg.RelayToken != "" {
				printBoundHostsGuidance(cfg.EffectiveRelayURL(), cfg.RelayToken)
			}
			return 1
		}
		fmt.Printf("已保存并热加载中转配置（enabled=%v, connected=%v, url=%s）\n", st.Enabled, st.Connected, st.RelayURL)
		return 0
	}
	if err := saveRelayConfig(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "保存配置失败: %v\n", err)
		return 1
	}
	fmt.Printf("已保存到 %s（当前 web 守护进程未运行，下次启动后生效）。\n", relayConfigPath())
	return 0
}

func runRelayCLI(args []string) int {
	if len(args) == 0 {
		fmt.Println("用法:")
		fmt.Println("  iflyterm relay status [--json]                                         查看公网中转隧道状态")
		fmt.Println("  iflyterm relay login [--invite <码>|--transfer <码>|--token-stdin]     登录/切换官方中转通行证")
		fmt.Println("  iflyterm relay hosts [--json]                                          查看云端已绑定主机名额")
		fmt.Println("  iflyterm relay unbind <node_id|self>                                   主动解绑指定主机并释放名额")
		fmt.Println("  iflyterm relay transfer                                                生成 5 分钟转移码供其他电脑登录")
		fmt.Println("  iflyterm relay refresh [--invite <码>]                                 同步续期通行证")
		fmt.Println("  iflyterm relay config --url wss://... [--token-file <f>] [--disable]   保存并热加载自建中转配置")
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
			if relayproto.IsPassportToken(cfg.RelayToken) {
				if fp, err := relayproto.ParseFullPassport(cfg.RelayToken); err == nil {
					st.PassportSub = fp.Payload.Sub
					st.PassportTier = fp.Payload.Tier
					st.PassportExp = fp.Payload.EXP
				}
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
		if st.PassportSub != "" {
			expStr := time.Unix(st.PassportExp, 0).Local().Format("2006-01-02 15:04")
			fmt.Printf("官方账号   : %s (%s, 有效期至 %s)\n", st.PassportSub, st.PassportTier, expStr)
		}
		fmt.Printf("活跃会话数 : %d\n", st.ActiveSessions)
		fmt.Printf("已登记设备 : %d\n", st.DevicesCount)
		if st.LastError != "" {
			fmt.Printf("最近错误   : %s\n", st.LastError)
		}
		return 0

	case "login":
		var (
			inviteCode    string
			inviteStdin   bool
			transferCode  string
			transferStdin bool
			tokenFile     string
			tokenStdin    bool
			relayURL      string
			authURL       string
		)
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--invite-stdin":
				inviteStdin = true
			case "--transfer-stdin":
				transferStdin = true
			case "--token-stdin":
				tokenStdin = true
			case "--invite":
				if i+1 < len(args) {
					inviteCode = strings.TrimSpace(args[i+1])
					i++
				}
			case "--transfer":
				if i+1 < len(args) {
					transferCode = strings.TrimSpace(args[i+1])
					i++
				}
			case "--token-file":
				if i+1 < len(args) {
					tokenFile = strings.TrimSpace(args[i+1])
					i++
				}
			case "--url", "--relay-url":
				if i+1 < len(args) {
					relayURL = strings.TrimSpace(args[i+1])
					i++
				}
			case "--auth-url":
				if i+1 < len(args) {
					authURL = strings.TrimRight(strings.TrimSpace(args[i+1]), "/")
					i++
				}
			}
		}
		cfg, _ := loadRelayConfig()
		if authURL != "" {
			cfg.AuthURL = authURL
		}
		effAuth := cfg.EffectiveAuthURL()
		var newTok string
		var err error
		switch {
		case tokenStdin:
			newTok, err = readSingleLineFromStdin()
		case tokenFile != "":
			newTok, err = readFirstTokenFromFile(tokenFile)
		case inviteStdin || inviteCode != "":
			if inviteStdin {
				inviteCode, err = readSingleLineFromStdin()
			}
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				resp, rerr := newRelayAuthClient(effAuth, nil).RedeemInvite(ctx, inviteCode)
				cancel()
				if rerr != nil {
					err = rerr
				} else if fp, perr := relayproto.ParseFullPassport(resp.Passport); perr != nil || fp.Payload.Scope != relayproto.ScopeFull || time.Now().Unix() >= fp.Payload.EXP {
					err = errors.New("服务端返回的通行证无效或已过期")
				} else {
					newTok = resp.Passport
					fmt.Printf("[OK] 邀请码兑换成功（账号=%s, 等级=%s）\n", resp.Sub, resp.Tier)
				}
			}
		case transferStdin || transferCode != "":
			if transferStdin {
				transferCode, err = readSingleLineFromStdin()
			}
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				resp, rerr := newRelayAuthClient(effAuth, nil).RedeemTransfer(ctx, transferCode)
				cancel()
				if rerr != nil {
					err = rerr
				} else if fp, perr := relayproto.ParseFullPassport(resp.Passport); perr != nil || fp.Payload.Scope != relayproto.ScopeFull || time.Now().Unix() >= fp.Payload.EXP {
					err = errors.New("服务端返回的通行证无效或已过期")
				} else {
					newTok = resp.Passport
					fmt.Printf("[OK] 转移码登录成功（账号=%s, 等级=%s）\n", resp.Sub, resp.Tier)
				}
			}
		default:
			polled, derr := runInteractiveDeviceAuth(context.Background(), effAuth)
			if derr != nil {
				err = derr
			} else {
				newTok = polled.Passport
			}
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "登录失败: %v\n", err)
			return 1
		}
		if relayproto.IsPassportToken(newTok) {
			dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = newRelayAuthClient(effAuth, nil).SyncDirectory(dctx)
			dcancel()
		}
		cfg.Enabled = true
		cfg.RelayToken = newTok
		if relayURL != "" {
			cfg.RelayURL = relayURL
		} else if cfg.RelayURL == "" || (relayproto.IsPassportToken(newTok) && !IsOfficialRelayURL(cfg.RelayURL)) {
			cfg.RelayURL = relaydir.DefaultOfficialRelayURL
		}
		if err := allowPassportForRelayURL(cfg.RelayURL, cfg.RelayToken); err != nil {
			fmt.Fprintf(os.Stderr, "配置被拒绝: %v\n", err)
			return 1
		}
		return applyRelayConfigUpdate(cfg, true)

	case "hosts":
		asJSON := len(args) > 1 && args[1] == "--json"
		cfg, err := loadRelayConfig()
		if err != nil || cfg.RelayToken == "" {
			fmt.Fprintln(os.Stderr, "尚未配置中转通行证，请先执行 iflyterm relay login。")
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := RelayListBindings(ctx, cfg.EffectiveRelayURL(), cfg.RelayToken, nil)
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "查询云端绑定主机失败: %v\n", err)
			return 1
		}
		if asJSON {
			b, _ := json.MarshalIndent(resp, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		limitStr := "不限"
		if resp.MaxHosts > 0 {
			limitStr = fmt.Sprintf("%d/%d 台", len(resp.Bindings), resp.MaxHosts)
		}
		fmt.Printf("账号: %s | 等级: %s | 已绑定: %s\n", resp.Sub, resp.Tier, limitStr)
		if len(resp.Bindings) == 0 {
			fmt.Println("当前没有已绑定主机。")
			return 0
		}
		fmt.Printf("%-34s %-20s %-6s %-19s\n", "节点ID (node_id)", "主机名", "在线", "最近活跃")
		fmt.Println(strings.Repeat("-", 84))
		for _, b := range resp.Bindings {
			onStr := "离线"
			if b.Online {
				onStr = "在线"
			}
			lastStr := "-"
			if b.LastSeen > 0 {
				lastStr = time.Unix(b.LastSeen, 0).Local().Format("2006-01-02 15:04:05")
			}
			fmt.Printf("%-34s %-20s %-6s %-19s\n", b.NodeID, b.HostLabel, onStr, lastStr)
		}
		return 0

	case "unbind":
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			fmt.Fprintln(os.Stderr, "用法: iflyterm relay unbind <node_id|self>")
			return 1
		}
		cfg, err := loadRelayConfig()
		if err != nil || cfg.RelayToken == "" {
			fmt.Fprintln(os.Stderr, "尚未配置中转通行证。")
			return 1
		}
		target := strings.TrimSpace(args[1])
		if strings.EqualFold(target, "self") {
			id, ierr := loadOrCreatePCIdentity()
			if ierr != nil {
				fmt.Fprintf(os.Stderr, "读取本机节点ID失败: %v\n", ierr)
				return 1
			}
			target = id.NodeID
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, uerr := RelayUnbindHost(ctx, cfg.EffectiveRelayURL(), cfg.RelayToken, target, nil)
		cancel()
		if uerr != nil {
			fmt.Fprintf(os.Stderr, "解绑失败: %v\n", uerr)
			return 1
		}
		fmt.Printf("[OK] 已解绑主机 %s（was_bound=%v, kicked_sessions=%d）\n", target, resp.WasBound, resp.KickedSessions)
		return 0

	case "transfer":
		cfg, err := loadRelayConfig()
		if err != nil || !relayproto.IsPassportToken(cfg.RelayToken) {
			fmt.Fprintln(os.Stderr, "当前未登录官方 ift1 通行证，请先执行 iflyterm relay login。")
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, derr := newRelayAuthClient(cfg.EffectiveAuthURL(), nil).DelegatePC(ctx, cfg.RelayToken)
		cancel()
		if derr != nil {
			fmt.Fprintf(os.Stderr, "生成跨机转移码失败: %v\n", derr)
			return 1
		}
		fmt.Println("==========================================")
		fmt.Printf("  一次性转移码（%d 秒内有效）: %s\n", resp.ExpiresIn, resp.TransferCode)
		fmt.Println("==========================================")
		fmt.Printf("在另一台电脑运行：\n  iflyterm relay login --transfer %s\n", resp.TransferCode)
		return 0

	case "refresh":
		var inviteCode string
		for i := 1; i < len(args); i++ {
			if args[i] == "--invite" && i+1 < len(args) {
				inviteCode = strings.TrimSpace(args[i+1])
				i++
			}
		}
		cfg, err := loadRelayConfig()
		if err != nil || !relayproto.IsPassportToken(cfg.RelayToken) {
			fmt.Fprintln(os.Stderr, "当前未登录官方 ift1 通行证。")
			return 1
		}
		cli := newRelayAuthClient(cfg.EffectiveAuthURL(), nil)
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		var resp *PassportIssueResp
		if inviteCode != "" {
			resp, err = cli.RenewInvite(ctx, cfg.RelayToken, inviteCode)
		} else {
			resp, err = cli.RefreshPassport(ctx, cfg.RelayToken)
			if err != nil {
				// Fallback to auto-renew if account hasn't been renewed on another device yet
				if resp2, err2 := cli.AutoRenewPassport(ctx, cfg.RelayToken); err2 == nil {
					resp, err = resp2, nil
				}
			}
		}
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "刷新通行证失败: %v\n", err)
			return 1
		}
		if resp == nil || !relayproto.IsPassportToken(resp.Passport) {
			fmt.Fprintln(os.Stderr, "刷新通行证失败: 服务端未返回有效通行证")
			return 1
		}
		if _, perr := relayproto.ParseFullPassport(resp.Passport); perr != nil {
			fmt.Fprintf(os.Stderr, "刷新通行证失败: 返回通行证格式无效 (%v)\n", perr)
			return 1
		}
		cfg.RelayToken = resp.Passport
		fmt.Printf("[OK] 通行证已更新（账号=%s, 等级=%s, 有效期至 %s）\n",
			resp.Sub, resp.Tier, time.Unix(resp.EXP, 0).Local().Format("2006-01-02 15:04"))
		return applyRelayConfigUpdate(cfg, false)

	case "config":
		var (
			relayURL   string
			relayToken string
			tokenFile  string
			tokenStdin bool
			clearToken bool
			authURL    string
			disable    bool
			promptTok  bool
		)
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--disable":
				disable = true
			case "--clear-token":
				clearToken = true
			case "--prompt-token":
				promptTok = true
			case "--token-stdin":
				tokenStdin = true
			case "--url", "--relay-url":
				if i+1 < len(args) {
					relayURL = strings.TrimSpace(args[i+1])
					i++
				}
			case "--auth-url":
				if i+1 < len(args) {
					authURL = strings.TrimRight(strings.TrimSpace(args[i+1]), "/")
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
		tok, err := resolveRelayTokenInput(relayToken, tokenFile, tokenStdin, promptTok)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取令牌失败: %v\n", err)
			return 1
		}
		cfg, _ := loadRelayConfig()
		cfg.Enabled = !disable
		if relayURL != "" {
			cfg.RelayURL = relayURL
		}
		if clearToken {
			cfg.RelayToken = ""
		} else if tok != "" {
			cfg.RelayToken = tok
		}
		if authURL != "" {
			cfg.AuthURL = authURL
		}
		if err := allowPassportForRelayURL(cfg.RelayURL, cfg.RelayToken); err != nil {
			fmt.Fprintf(os.Stderr, "配置被拒绝: %v\n", err)
			return 1
		}
		return applyRelayConfigUpdate(cfg, false)

	default:
		fmt.Fprintf(os.Stderr, "未知子命令: relay %s\n", args[0])
		return 1
	}
}

func shortFingerprint(fp string, head, tail int) string {
	if len(fp) <= head+tail+3 {
		return fp
	}
	return fp[:head] + "..." + fp[len(fp)-tail:]
}
