package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

type pairInfo struct {
	TailscaleInstalled bool   `json:"tailscale_installed"`
	TailscaleState     string `json:"tailscale_state"`
	TailscaleIP        string `json:"tailscale_ip"`
	MagicDNS           string `json:"magic_dns"`
	Port               int    `json:"port"`
	Scheme             string `json:"scheme"` // "http" | "https"
	TargetAddr         string `json:"target_addr"`
	DirectURL          string `json:"direct_url"`
	PairURI            string `json:"pair_uri"`
}

func detectPairInfo(port int, scheme string) pairInfo {
	if port <= 0 {
		port = 7681
		if raw, err := os.ReadFile(filepath.Join(stateRootDir(), "web.json")); err == nil {
			var wi struct {
				Port int `json:"port"`
			}
			if json.Unmarshal(raw, &wi) == nil && wi.Port > 0 {
				port = wi.Port
			}
		}
	}
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if scheme != "https" {
		scheme = "http"
	}
	info := pairInfo{Port: port, Scheme: scheme}
	tsExe, err := exec.LookPath("tailscale")
	if err != nil {
		info.TailscaleState = "not_installed"
		return info
	}
	info.TailscaleInstalled = true

	out, err := exec.Command(tsExe, "status", "--json").Output()
	if err != nil || len(out) == 0 {
		info.TailscaleState = "unreachable"
		info.TailscaleIP = detectTailscaleIPv4()
		return info
	}
	var st struct {
		BackendState string `json:"BackendState"`
		Self         struct {
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if json.Unmarshal(out, &st) == nil {
		info.TailscaleState = st.BackendState
		info.MagicDNS = strings.TrimSuffix(strings.TrimSpace(st.Self.DNSName), ".")
		for _, ip := range st.Self.TailscaleIPs {
			if strings.Contains(ip, ".") {
				info.TailscaleIP = ip
				break
			}
		}
	}
	if info.TailscaleIP == "" {
		info.TailscaleIP = detectTailscaleIPv4()
	}
	if info.TailscaleIP != "" {
		if scheme == "http" {
			info.TargetAddr = fmt.Sprintf("http://%s:%d", info.TailscaleIP, port)
			info.DirectURL = fmt.Sprintf("http://%s:%d", info.TailscaleIP, port)
		} else {
			info.TargetAddr = fmt.Sprintf("%s:%d", info.TailscaleIP, port)
			if info.MagicDNS != "" {
				info.DirectURL = fmt.Sprintf("https://%s:%d", info.MagicDNS, port)
			} else {
				info.DirectURL = fmt.Sprintf("https://%s:%d", info.TailscaleIP, port)
			}
		}
	}
	if info.TargetAddr != "" {
		q := url.Values{}
		q.Set("addr", info.TargetAddr)
		if scheme == "https" && info.MagicDNS != "" {
			q.Set("host", info.MagicDNS)
		}
		if info.DirectURL != "" {
			q.Set("direct", info.DirectURL)
		}
		info.PairURI = "tailterm://pair?" + q.Encode()
	}
	return info
}

func runPairInfo(args []string) int {
	for _, a := range args {
		if a == "--relay" {
			return runRelayPairCLI(args)
		}
	}
	port := 0
	asJSON := false
	scheme := "http"
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			asJSON = true
		case "--https":
			scheme = "https"
		case "--http":
			scheme = "http"
		case "--port", "-p":
			if i+1 < len(args) {
				if v, err := strconv.Atoi(args[i+1]); err == nil && v > 0 && v < 65536 {
					port = v
				}
				i++
			}
		}
	}
	info := detectPairInfo(port, scheme)
	if asJSON {
		b, _ := json.MarshalIndent(info, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Println("==========================================")
	fmt.Println("  TailTerm 手机端配对信息")
	fmt.Println("==========================================")
	if !info.TailscaleInstalled {
		switch runtime.GOOS {
		case "darwin":
			fmt.Println("Tailscale 状态 : 未安装（请先安装：brew install --cask tailscale 或从 App Store 安装）")
		case "linux":
			fmt.Println("Tailscale 状态 : 未安装（请先安装：curl -fsSL https://tailscale.com/install.sh | sh）")
		default:
			fmt.Println("Tailscale 状态 : 未安装（请先安装：winget install Tailscale.Tailscale）")
		}
		return 1
	}
	fmt.Printf("Tailscale 状态 : %s\n", info.TailscaleState)
	fmt.Printf("Tailscale IP   : %s\n", info.TailscaleIP)
	if info.MagicDNS != "" {
		fmt.Printf("MagicDNS 域名  : %s\n", info.MagicDNS)
	}
	fmt.Printf("传输协议       : %s（外层已由 Tailscale WireGuard 端到端加密）\n", strings.ToUpper(info.Scheme))
	fmt.Printf("目标地址       : %s\n", info.TargetAddr)
	fmt.Printf("网页直连地址   : %s\n", info.DirectURL)
	if info.PairURI != "" {
		fmt.Println()
		fmt.Println("复制下方配对链接，在 TailTerm 手机 App「连接设置 → 粘贴配对链接」一键配置：")
		fmt.Printf("  %s\n", info.PairURI)
	}
	fmt.Println("==========================================")
	return 0
}
