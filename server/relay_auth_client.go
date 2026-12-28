package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wt-mirror/internal/relaydir"
	"wt-mirror/internal/relayproto"
)

const (
	authDefaultHTTPTimeout = 10 * time.Second
	autoRenewBaseInterval  = 7 * 24 * time.Hour
	autoRenewJitterWindow  = 48 * time.Hour
	autoRenewEarlyMargin   = 30 * 24 * time.Hour
	autoRenewMinAge        = 24 * time.Hour
)

// AuthAPIError represents a structured error response from auth.ifly.qzz.io.
type AuthAPIError struct {
	Status  int
	Code    string
	Message string
}

func (e *AuthAPIError) Error() string {
	msg := relayproto.RedactSecrets(strings.TrimSpace(e.Message))
	if e.Code != "" && msg != "" {
		return fmt.Sprintf("%s (%s)", msg, e.Code)
	}
	if msg != "" {
		return msg
	}
	if e.Code != "" {
		return fmt.Sprintf("auth error: %s (HTTP %d)", e.Code, e.Status)
	}
	return fmt.Sprintf("auth HTTP %d", e.Status)
}

type DeviceStartResp struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type DevicePollResp struct {
	Status   string `json:"status"`
	Interval int    `json:"interval,omitempty"`
	Passport string `json:"passport,omitempty"`
	Sub      string `json:"sub,omitempty"`
	Tier     string `json:"tier,omitempty"`
	MaxHosts int    `json:"max_hosts,omitempty"`
	IAT      int64  `json:"iat,omitempty"`
	EXP      int64  `json:"exp,omitempty"`
	JTI      string `json:"jti,omitempty"`
}

type PassportIssueResp struct {
	Passport  string `json:"passport"`
	Sub       string `json:"sub"`
	Tier      string `json:"tier"`
	Scope     string `json:"scope,omitempty"`
	MaxHosts  int    `json:"max_hosts"`
	IAT       int64  `json:"iat"`
	EXP       int64  `json:"exp"`
	JTI       string `json:"jti"`
	AutoRenew bool   `json:"auto_renew,omitempty"`
	Degraded  bool   `json:"degraded,omitempty"`
}

type PairTicketResp struct {
	PairTicket string `json:"pair_ticket"`
	ExpiresIn  int    `json:"expires_in"`
	IAT        int64  `json:"iat"`
	EXP        int64  `json:"exp"`
	JTI        string `json:"jti"`
}

type DelegatePCResp struct {
	TransferCode string `json:"transfer_code"`
	ExpiresIn    int    `json:"expires_in"`
	Sub          string `json:"sub"`
}

type RelayBindingItem struct {
	NodeID    string `json:"node_id"`
	HostLabel string `json:"host_label"`
	Online    bool   `json:"online"`
	BoundAt   int64  `json:"bound_at"`
	LastSeen  int64  `json:"last_seen"`
}

type RelayBindingsResp struct {
	OK       bool               `json:"ok"`
	Sub      string             `json:"sub"`
	Tier     string             `json:"tier"`
	MaxHosts int                `json:"max_hosts"`
	Bindings []RelayBindingItem `json:"bindings"`
	// LegacyNodes keeps backward compatibility with older relays returning "nodes".
	LegacyNodes []RelayBindingItem `json:"nodes,omitempty"`
}

type RelayUnbindResp struct {
	OK             bool `json:"ok"`
	WasBound       bool `json:"was_bound"`
	KickedSessions int  `json:"kicked_sessions"`
}

// RelayAuthClient talks to auth.ifly.qzz.io over HTTPS without following redirects.
type RelayAuthClient struct {
	BaseURL    string
	HTTPClient *http.Client
	NowFn      func() time.Time
}

func newRelayAuthClient(baseURL string, httpClient *http.Client) *RelayAuthClient {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		if env := strings.TrimRight(strings.TrimSpace(os.Getenv("IFLYTERM_AUTH_URL")), "/"); env != "" {
			u = env
		} else {
			u = relaydir.DefaultAuthBaseURL
		}
	}
	cli := httpClient
	if cli == nil {
		cli = &http.Client{
			Timeout: authDefaultHTTPTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &RelayAuthClient{
		BaseURL:    u,
		HTTPClient: cli,
		NowFn:      time.Now,
	}
}

func isLoopbackHostname(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func validateAuthBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid auth url: %q", raw)
	}
	if u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return nil, fmt.Errorf("auth url must not contain userinfo, query, or fragment: %q", raw)
	}
	if u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("auth url must not contain a custom path: %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" {
		if !(scheme == "http" && isLoopbackHostname(u.Hostname())) {
			return nil, fmt.Errorf("auth url must use https:// for non-loopback host: %q", raw)
		}
	}
	if !isLoopbackHostname(u.Hostname()) {
		defU, derr := url.Parse(relaydir.DefaultAuthBaseURL)
		if derr != nil || relayproto.CanonicalHost(u.Host) != relayproto.CanonicalHost(defU.Host) {
			return nil, fmt.Errorf("auth url host %q is not the official auth server (%s)", u.Host, relaydir.DefaultAuthBaseURL)
		}
	}
	return u, nil
}

func verifyPassportIssuerIfDirAvailable(token string) error {
	fp, err := relayproto.ParseFullPassport(token)
	if err != nil {
		return err
	}
	roots := relaydir.BuiltinRoots()
	if len(roots.Keys) == 0 {
		return nil
	}
	raw, err := os.ReadFile(relayDirectoryCachePath())
	if err != nil || len(raw) == 0 {
		return nil
	}
	vd, err := relaydir.VerifyDirectory(raw, roots, 0, nil, time.Now(), true)
	if err != nil || len(vd.IssuerPubKeys) == 0 {
		return nil
	}
	if !relayproto.VerifyIssuerSig(&fp.ParsedCert, vd.IssuerPubKeys, vd.RevokedKids) {
		return fmt.Errorf("passport issuer signature invalid or kid %q untrusted/revoked", fp.Payload.Kid)
	}
	return nil
}

func validateAuthEndpointPath(p string) error {
	if !strings.HasPrefix(p, "/v1/") {
		return fmt.Errorf("invalid auth endpoint path: %q", p)
	}
	if strings.Contains(p, "//") || strings.ContainsAny(p, " \t\r\n?#@") {
		return fmt.Errorf("unsafe auth endpoint path: %q", p)
	}
	return nil
}

func (c *RelayAuthClient) doJSON(ctx context.Context, method, path string, body any, passport string, out any) error {
	if err := validateAuthEndpointPath(path); err != nil {
		return err
	}
	baseU, err := validateAuthBaseURL(c.BaseURL)
	if err != nil {
		return err
	}
	var rawBody []byte
	if body != nil {
		var err error
		rawBody, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	fullURL := strings.TrimRight(baseU.String(), "/") + path
	u, err := url.Parse(fullURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid auth url: %q", fullURL)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if passport != "" {
		now := time.Now()
		if c.NowFn != nil {
			now = c.NowFn()
		}
		if err := relayproto.SignAuthHeaders(req.Header, passport, relayproto.CanonicalHost(u.Host), method, u.Path, rawBody, now); err != nil {
			return fmt.Errorf("sign auth request: %w", err)
		}
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respRaw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errObj struct {
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		_ = json.Unmarshal(respRaw, &errObj)
		return &AuthAPIError{
			Status:  resp.StatusCode,
			Code:    errObj.Code,
			Message: errObj.Error,
		}
	}
	if out != nil && len(respRaw) > 0 {
		if err := json.Unmarshal(respRaw, out); err != nil {
			return fmt.Errorf("decode auth response: %w", err)
		}
	}
	return nil
}

func (c *RelayAuthClient) DeviceStart(ctx context.Context) (*DeviceStartResp, error) {
	var out DeviceStartResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/device/start", map[string]any{}, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) DevicePoll(ctx context.Context, deviceCode string) (*DevicePollResp, error) {
	var out DevicePollResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/device/poll", map[string]any{"device_code": deviceCode}, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) RedeemInvite(ctx context.Context, code string) (*PassportIssueResp, error) {
	var out PassportIssueResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/invite/redeem", map[string]any{"code": code}, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) RenewInvite(ctx context.Context, passport, code string) (*PassportIssueResp, error) {
	var out PassportIssueResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/invite/renew", map[string]any{"code": code}, passport, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) RefreshPassport(ctx context.Context, passport string) (*PassportIssueResp, error) {
	var out PassportIssueResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/refresh", map[string]any{}, passport, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) AutoRenewPassport(ctx context.Context, passport string) (*PassportIssueResp, error) {
	var out PassportIssueResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/auto-renew", map[string]any{}, passport, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) RequestPairTicket(ctx context.Context, passport, nodeID string) (*PairTicketResp, error) {
	var out PairTicketResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/pair-ticket", map[string]any{"node_id": nodeID}, passport, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) DelegateMobile(ctx context.Context, passport string) (*PassportIssueResp, error) {
	var out PassportIssueResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/delegate-mobile", map[string]any{}, passport, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) DelegatePC(ctx context.Context, passport string) (*DelegatePCResp, error) {
	var out DelegatePCResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/delegate-pc", map[string]any{}, passport, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) RedeemTransfer(ctx context.Context, code string) (*PassportIssueResp, error) {
	var out PassportIssueResp
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/transfer/redeem", map[string]any{"code": code}, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RelayAuthClient) RevokeAll(ctx context.Context, passport string) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/auth/revoke-all", map[string]any{}, passport, nil)
}

// ============================================================================
// Relay Management HTTP APIs (GET /v1/bindings, POST /v1/unbind)
// ============================================================================

func buildRelayHTTPURL(relayURL, endpointPath string) (string, string, string, error) {
	wsURL, urlPath, err := relayproto.BuildRelayWSURL(relayURL, endpointPath, "")
	if err != nil {
		return "", "", "", err
	}
	u, err := url.Parse(wsURL)
	if err != nil {
		return "", "", "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	canonHost := relayproto.CanonicalHost(u.Host)
	return u.String(), urlPath, canonHost, nil
}

func relayManagementHTTPClient(outerTLS *tls.Config) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if outerTLS != nil {
		tr.TLSClientConfig = outerTLS.Clone()
	}
	return &http.Client{
		Timeout:   8 * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func RelayListBindings(ctx context.Context, relayURL, token string, outerTLS *tls.Config) (*RelayBindingsResp, error) {
	if err := allowPassportForRelayURL(relayURL, token); err != nil {
		return nil, err
	}
	httpURL, urlPath, canonHost, err := buildRelayHTTPURL(relayURL, relayproto.PathBindings)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpURL, nil)
	if err != nil {
		return nil, err
	}
	if err := relayproto.SignEdgeHeaders(req.Header, token, canonHost, http.MethodGet, urlPath, relayproto.ZeroNodeID, "", time.Now()); err != nil {
		return nil, err
	}
	cli := relayManagementHTTPClient(outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("query bindings failed: HTTP %d", resp.StatusCode)
	}
	var out RelayBindingsResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if len(out.Bindings) == 0 && len(out.LegacyNodes) > 0 {
		out.Bindings = out.LegacyNodes
	}
	out.LegacyNodes = nil
	return &out, nil
}

func RelayUnbindHost(ctx context.Context, relayURL, token, nodeID string, outerTLS *tls.Config) (*RelayUnbindResp, error) {
	if err := allowPassportForRelayURL(relayURL, token); err != nil {
		return nil, err
	}
	nodeID = strings.ToLower(strings.TrimSpace(nodeID))
	if !relayproto.IsLowerHex(nodeID, 32) {
		return nil, errors.New("invalid node_id")
	}
	httpURL, urlPath, canonHost, err := buildRelayHTTPURL(relayURL, relayproto.PathUnbind)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpURL, nil)
	if err != nil {
		return nil, err
	}
	if err := relayproto.SignEdgeHeaders(req.Header, token, canonHost, http.MethodPost, urlPath, nodeID, "", time.Now()); err != nil {
		return nil, err
	}
	cli := relayManagementHTTPClient(outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unbind failed: HTTP %d", resp.StatusCode)
	}
	var out RelayUnbindResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ============================================================================
// Official Directory Cache & Weekly Deterministic Auto-Renew Jitter
// ============================================================================

func relayDirectoryCachePath() string {
	return filepath.Join(stateRootDir(), "directory.cache.json")
}

// allowLoopbackPassportForTest may ONLY be toggled inside unit tests using local httptest relay servers.
var allowLoopbackPassportForTest bool

func isLoopbackRelayURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return isLoopbackHostname(u.Hostname())
}

// allowPassportForRelayURL enforces domain isolation so official ift1 passports
// are never signed or sent toward third-party / self-hosted relay servers.
func allowPassportForRelayURL(relayURL, token string) error {
	if !relayproto.IsPassportToken(token) {
		return nil
	}
	effURL := strings.TrimSpace(relayURL)
	if effURL == "" {
		effURL = relaydir.DefaultOfficialRelayURL
	}
	if IsOfficialRelayURL(effURL) {
		return nil
	}
	if allowLoopbackPassportForTest && isLoopbackRelayURL(effURL) {
		return nil
	}
	return errors.New("官方中转通行证（ift1）仅允许用于官方中转节点；切换至自建中转时请清除或替换为自建令牌")
}

var pcDirSyncMu sync.Mutex

// SyncDirectory fetches /v1/directory.json from the auth server, verifies it against
// embedded dual-root keys with anti-rollback protection, and atomically caches it at 0600.
func (c *RelayAuthClient) SyncDirectory(ctx context.Context) (*relaydir.VerifiedDirectory, error) {
	u, err := validateAuthBaseURL(c.BaseURL)
	if err != nil {
		return nil, err
	}
	roots := relaydir.BuiltinRoots()
	if len(roots.Keys) == 0 {
		return nil, errors.New("no embedded directory root keys")
	}
	dirURL := strings.TrimRight(u.String(), "/") + "/v1/directory.json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dirURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch directory failed: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, relaydir.MaxDirectoryRawSize+1))
	if err != nil {
		return nil, err
	}

	pcDirSyncMu.Lock()
	defer pcDirSyncMu.Unlock()

	now := time.Now()
	if c.NowFn != nil {
		now = c.NowFn()
	}
	cachePath := relayDirectoryCachePath()
	var vd *relaydir.VerifiedDirectory
	err = withRelayStoreLock(func() error {
		var prevSerial uint64
		var prevPayloadRaw []byte
		if oldRaw, rerr := os.ReadFile(cachePath); rerr == nil && len(oldRaw) > 0 {
			if oldVD, verr := relaydir.VerifyDirectory(oldRaw, roots, 0, nil, now, true); verr == nil {
				prevSerial = oldVD.Payload.Serial
				prevPayloadRaw = oldVD.PayloadRaw
			}
		}
		var verr error
		vd, verr = relaydir.VerifyDirectory(raw, roots, prevSerial, prevPayloadRaw, now, false)
		if verr != nil {
			return verr
		}
		_ = os.MkdirAll(filepath.Dir(cachePath), 0o700)
		return atomicWriteFile(cachePath, raw)
	})
	if err != nil {
		return vd, err
	}
	return vd, nil
}

// IsOfficialRelayURL returns true if relayURL is a valid public wss:// URL matching
// the cold-start default official relay or an official=true node in a verified cached directory.
func IsOfficialRelayURL(relayURL string) bool {
	if err := relaydir.ValidateOfficialRelayURL(relayURL); err != nil {
		return false
	}
	var vd *relaydir.VerifiedDirectory
	roots := relaydir.BuiltinRoots()
	if len(roots.Keys) > 0 {
		if raw, err := os.ReadFile(relayDirectoryCachePath()); err == nil {
			if parsed, verr := relaydir.VerifyDirectory(raw, roots, 0, nil, time.Now(), false); verr == nil {
				vd = parsed
			}
		}
	}
	return relaydir.IsOfficialRelayURL(relayURL, vd)
}

// DeterministicRenewDelay returns 7d + deterministic jitter in [0, 48h) derived from nodeID.
func DeterministicRenewDelay(nodeID string) time.Duration {
	sum := sha256.Sum256([]byte("iflyterm-auto-renew-jitter:" + strings.ToLower(strings.TrimSpace(nodeID))))
	v := binary.BigEndian.Uint64(sum[:8])
	jitterSec := v % uint64(autoRenewJitterWindow/time.Second)
	return autoRenewBaseInterval + time.Duration(jitterSec)*time.Second
}

// ShouldAutoRenew decides whether an ift1 passport is due for silent background renewal.
func ShouldAutoRenew(p *relayproto.ParsedPassport, nodeID string, now time.Time) bool {
	if p == nil || p.Payload.Scope != relayproto.ScopeFull {
		return false
	}
	nowSec := now.Unix()
	if nowSec >= p.Payload.EXP {
		return false
	}
	age := time.Duration(nowSec-p.Payload.IAT) * time.Second
	if age < autoRenewMinAge {
		return false
	}
	rem := time.Duration(p.Payload.EXP-nowSec) * time.Second
	if rem < autoRenewEarlyMargin {
		return true
	}
	return age >= DeterministicRenewDelay(nodeID)
}
