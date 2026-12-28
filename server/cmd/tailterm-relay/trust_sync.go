package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"wt-mirror/internal/relaydir"
	"wt-mirror/internal/relayproto"
)

// TrustStatusSnapshot exposes trust bundle & revocation sync health to the private admin dashboard.
type TrustStatusSnapshot struct {
	DirectorySerial       uint64 `json:"directory_serial"`
	RevocationsEnabled    bool   `json:"revocations_enabled"`
	RevocationsSerial     uint64 `json:"revocations_serial"`
	RevocationsExpiresAt  int64  `json:"revocations_expires_at,omitempty"`
	RevocationsExpired    bool   `json:"revocations_expired"`
	RevocationsLastSyncAt int64  `json:"revocations_last_sync_at,omitempty"`
	RevocationsLastError  string `json:"revocations_last_error,omitempty"`
	IssuerKeyCount        int    `json:"issuer_key_count"`
}

// LocalRevocations holds offline SIGHUP-reloadable emergency revocations from --revoked-file.
type LocalRevocations struct {
	JTIs      map[string]bool
	Subs      map[string]bool
	SubBefore map[string]int64
}

// TrustManager coordinates issuer/revocation public keys, offline root directory sync,
// signed revocation list sync with rollback protection, and hard-expiry Fail-Closed checks.
type TrustManager struct {
	mu sync.RWMutex

	roots             relaydir.Roots
	stateDir          string
	directoryURL      string
	revocationsURL    string
	requireRevocation bool
	httpClient        *http.Client
	logger            *log.Logger
	nowFn             func() time.Time
	onRevocationChg   func()

	// Static files (SIGHUP reloadable)
	fileIssuerPubs map[string]ed25519.PublicKey
	fileRevPubs    map[string]ed25519.PublicKey
	localRev       LocalRevocations

	// Dynamic signed envelopes
	dirState *relaydir.VerifiedDirectory
	revState *relaydir.VerifiedRevocations

	// Effective merged views (rebuilt atomically on any key/directory/revocation change)
	effIssuerPubs  map[string]ed25519.PublicKey
	effRevPubs     map[string]ed25519.PublicKey
	effRevokedKids map[string]bool
	epoch          uint64

	lastRevSyncAt int64
	lastRevErr    string

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type TrustConfig struct {
	Roots             relaydir.Roots
	StateDir          string
	DirectoryURL      string
	RevocationsURL    string
	IssuerPubKeys     map[string]ed25519.PublicKey
	RevocationPubKeys map[string]ed25519.PublicKey
	LocalRevocations  LocalRevocations
	HTTPClient        *http.Client
	Logger            *log.Logger
	NowFn             func() time.Time
	OnRevocationChg   func()
}

func NewTrustManager(cfg TrustConfig) *TrustManager {
	if cfg.NowFn == nil {
		cfg.NowFn = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stdout, "[iflyterm-relay] ", log.LstdFlags)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	tm := &TrustManager{
		roots:             cfg.Roots,
		stateDir:          strings.TrimSpace(cfg.StateDir),
		directoryURL:      strings.TrimSpace(cfg.DirectoryURL),
		revocationsURL:    strings.TrimSpace(cfg.RevocationsURL),
		requireRevocation: strings.TrimSpace(cfg.RevocationsURL) != "",
		httpClient:        cfg.HTTPClient,
		logger:            cfg.Logger,
		nowFn:             cfg.NowFn,
		onRevocationChg:   cfg.OnRevocationChg,
		fileIssuerPubs:    copyPubMap(cfg.IssuerPubKeys),
		fileRevPubs:       copyPubMap(cfg.RevocationPubKeys),
		localRev:          copyLocalRev(cfg.LocalRevocations),
	}
	tm.rebuildEffectiveLocked()
	tm.loadCachedEnvelopes()
	return tm
}

func copyPubMap(in map[string]ed25519.PublicKey) map[string]ed25519.PublicKey {
	out := make(map[string]ed25519.PublicKey, len(in))
	for k, v := range in {
		if len(v) == ed25519.PublicKeySize {
			out[k] = append(ed25519.PublicKey(nil), v...)
		}
	}
	return out
}

func copyLocalRev(in LocalRevocations) LocalRevocations {
	out := LocalRevocations{
		JTIs:      make(map[string]bool, len(in.JTIs)),
		Subs:      make(map[string]bool, len(in.Subs)),
		SubBefore: make(map[string]int64, len(in.SubBefore)),
	}
	for k, v := range in.JTIs {
		if v {
			out.JTIs[k] = true
		}
	}
	for k, v := range in.Subs {
		if v {
			out.Subs[k] = true
		}
	}
	for k, v := range in.SubBefore {
		if v > 0 {
			out.SubBefore[k] = v
		}
	}
	return out
}

func (tm *TrustManager) rebuildEffectiveLocked() {
	iss := copyPubMap(tm.fileIssuerPubs)
	rev := copyPubMap(tm.fileRevPubs)
	rk := make(map[string]bool)
	if tm.dirState != nil {
		for k, v := range tm.dirState.IssuerPubKeys {
			iss[k] = append(ed25519.PublicKey(nil), v...)
		}
		for k, v := range tm.dirState.RevocationPubKeys {
			rev[k] = append(ed25519.PublicKey(nil), v...)
		}
		for k, v := range tm.dirState.RevokedKids {
			if v {
				rk[k] = true
			}
		}
	}
	tm.effIssuerPubs = iss
	tm.effRevPubs = rev
	tm.effRevokedKids = rk
	// If the currently cached revocation list was signed by a newly revoked kid, invalidate it immediately!
	if tm.revState != nil && rk[tm.revState.Kid] {
		tm.logger.Printf("[WARN] invalidating cached revocations signed by newly revoked kid %q", tm.revState.Kid)
		tm.revState = nil
	}
	tm.epoch++
}

func (tm *TrustManager) dirCachePath() string {
	if tm.stateDir == "" {
		return ""
	}
	return filepath.Join(tm.stateDir, "directory.cache.json")
}

func (tm *TrustManager) revCachePath() string {
	if tm.stateDir == "" {
		return ""
	}
	return filepath.Join(tm.stateDir, "revocations.cache.json")
}

func (tm *TrustManager) loadCachedEnvelopes() {
	now := tm.nowFn()
	if p := tm.dirCachePath(); p != "" && len(tm.roots.Keys) > 0 {
		if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
			if vd, verr := relaydir.VerifyDirectory(raw, tm.roots, 0, nil, now, true); verr == nil {
				tm.mu.Lock()
				tm.dirState = vd
				tm.rebuildEffectiveLocked()
				tm.mu.Unlock()
			} else {
				tm.logger.Printf("[WARN] ignored invalid cached directory %s: %v", p, verr)
			}
		}
	}
	if p := tm.revCachePath(); p != "" {
		if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
			tm.mu.RLock()
			revPubs := copyPubMap(tm.effRevPubs)
			revKids := tm.copyRevokedKidsLocked()
			tm.mu.RUnlock()
			if vr, verr := relaydir.VerifyRevocations(raw, revPubs, revKids, 0, nil, now, true); verr == nil {
				tm.mu.Lock()
				tm.revState = vr
				tm.mu.Unlock()
			} else {
				tm.logger.Printf("[WARN] ignored invalid cached revocations %s: %v", p, verr)
			}
		}
	}
}

func (tm *TrustManager) copyRevokedKidsLocked() map[string]bool {
	out := make(map[string]bool, len(tm.effRevokedKids))
	for k, v := range tm.effRevokedKids {
		if v {
			out[k] = true
		}
	}
	return out
}

// Start performs independent short synchronous initial syncs (when remote URLs are configured)
// and launches the background 5-minute sync loop with fast exponential retry on failure.
func (tm *TrustManager) Start() {
	if tm.directoryURL == "" && tm.revocationsURL == "" {
		return
	}
	tm.mu.Lock()
	if tm.cancel != nil {
		tm.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	tm.cancel = cancel
	tm.mu.Unlock()

	if tm.directoryURL != "" && len(tm.roots.Keys) == 0 {
		tm.logger.Printf("[WARN] --directory-url is set (%s) but no offline root public keys are configured; directory sync is inactive", tm.directoryURL)
	}

	initFailed := false
	if tm.directoryURL != "" {
		dCtx, dCancel := context.WithTimeout(ctx, 5*time.Second)
		if err := tm.SyncDirectoryOnce(dCtx); err != nil {
			tm.logger.Printf("[WARN] initial directory sync failed: %v", err)
			initFailed = true
		}
		dCancel()
	}
	if tm.revocationsURL != "" {
		rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
		if err := tm.SyncRevocationsOnce(rCtx); err != nil {
			tm.logger.Printf("[WARN] initial revocations sync failed: %v", err)
			initFailed = true
		}
		rCancel()
	}

	tm.wg.Add(1)
	go func() {
		defer tm.wg.Done()
		retryBackoffs := []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, 5 * time.Minute}
		failStreak := 0
		if initFailed {
			failStreak = 1
		}
		for {
			wait := 5 * time.Minute
			if failStreak > 0 {
				idx := failStreak - 1
				if idx >= len(retryBackoffs) {
					idx = len(retryBackoffs) - 1
				}
				wait = retryBackoffs[idx]
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			anyErr := false
			if tm.directoryURL != "" {
				sctx, scancel := context.WithTimeout(ctx, 5*time.Second)
				if err := tm.SyncDirectoryOnce(sctx); err != nil {
					tm.logger.Printf("[WARN] directory sync failed: %v", err)
					anyErr = true
				}
				scancel()
			}
			if tm.revocationsURL != "" {
				sctx, scancel := context.WithTimeout(ctx, 5*time.Second)
				if err := tm.SyncRevocationsOnce(sctx); err != nil {
					tm.logger.Printf("[WARN] revocations sync failed: %v", err)
					anyErr = true
				}
				scancel()
			}
			if anyErr {
				failStreak++
			} else {
				failStreak = 0
			}
		}
	}()
}

func (tm *TrustManager) Stop() {
	tm.mu.Lock()
	cancel := tm.cancel
	tm.cancel = nil
	tm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	tm.wg.Wait()
}

func (tm *TrustManager) SyncDirectoryOnce(ctx context.Context) error {
	if tm.directoryURL == "" || len(tm.roots.Keys) == 0 {
		return nil
	}
	raw, err := relaydir.FetchHTTPSNoRedirect(ctx, tm.httpClient, tm.directoryURL, relaydir.MaxDirectoryRawSize)
	if err != nil {
		return err
	}
	return tm.ApplyDirectoryBytes(raw)
}

func (tm *TrustManager) ApplyDirectoryBytes(raw []byte) error {
	tm.mu.RLock()
	var prevSerial uint64
	var prevPayload []byte
	if tm.dirState != nil {
		prevSerial = tm.dirState.Payload.Serial
		prevPayload = tm.dirState.PayloadRaw
	}
	tm.mu.RUnlock()

	vd, err := relaydir.VerifyDirectory(raw, tm.roots, prevSerial, prevPayload, tm.nowFn(), false)
	if err != nil {
		return err
	}
	tm.mu.Lock()
	if tm.dirState != nil && vd.Payload.Serial < tm.dirState.Payload.Serial {
		tm.mu.Unlock()
		return fmt.Errorf("concurrent directory rollback rejected: %d < %d", vd.Payload.Serial, tm.dirState.Payload.Serial)
	}
	changed := tm.dirState == nil || tm.dirState.Payload.Serial != vd.Payload.Serial
	tm.dirState = vd
	tm.rebuildEffectiveLocked()
	tm.mu.Unlock()

	if p := tm.dirCachePath(); p != "" && changed {
		if err := relaydir.SaveEnvelopeAtomic(p, vd.EnvelopeRaw); err != nil {
			tm.logger.Printf("[WARN] save directory cache failed: %v", err)
		}
	}
	if changed && tm.onRevocationChg != nil {
		tm.onRevocationChg()
	}
	return nil
}

func (tm *TrustManager) SyncRevocationsOnce(ctx context.Context) error {
	if tm.revocationsURL == "" {
		return nil
	}
	raw, err := relaydir.FetchHTTPSNoRedirect(ctx, tm.httpClient, tm.revocationsURL, relaydir.MaxRevocationsRawSize)
	if err != nil {
		tm.mu.Lock()
		tm.lastRevErr = err.Error()
		tm.mu.Unlock()
		return err
	}
	if err := tm.ApplyRevocationsBytes(raw); err != nil {
		tm.mu.Lock()
		tm.lastRevErr = err.Error()
		tm.mu.Unlock()
		return err
	}
	return nil
}

func (tm *TrustManager) ApplyRevocationsBytes(raw []byte) error {
	tm.mu.RLock()
	revPubs := copyPubMap(tm.effRevPubs)
	revKids := tm.copyRevokedKidsLocked()
	var prevSerial uint64
	var prevPayload []byte
	if tm.revState != nil {
		prevSerial = tm.revState.Payload.Serial
		prevPayload = tm.revState.PayloadRaw
	}
	tm.mu.RUnlock()

	now := tm.nowFn()
	vr, err := relaydir.VerifyRevocations(raw, revPubs, revKids, prevSerial, prevPayload, now, false)
	if err != nil {
		return err
	}
	tm.mu.Lock()
	if tm.revState != nil && vr.Payload.Serial < tm.revState.Payload.Serial {
		tm.mu.Unlock()
		return fmt.Errorf("concurrent revocations rollback rejected: %d < %d", vr.Payload.Serial, tm.revState.Payload.Serial)
	}
	if tm.effRevokedKids[vr.Kid] {
		tm.mu.Unlock()
		return fmt.Errorf("revocations kid %q was revoked concurrently", vr.Kid)
	}
	changed := tm.revState == nil || tm.revState.Payload.Serial != vr.Payload.Serial
	tm.revState = vr
	tm.lastRevSyncAt = now.Unix()
	tm.lastRevErr = ""
	tm.epoch++
	tm.mu.Unlock()

	if p := tm.revCachePath(); p != "" && changed {
		if err := relaydir.SaveEnvelopeAtomic(p, vr.EnvelopeRaw); err != nil {
			tm.logger.Printf("[WARN] save revocations cache failed: %v", err)
		}
	}
	if changed && tm.onRevocationChg != nil {
		tm.onRevocationChg()
	}
	return nil
}

func (tm *TrustManager) SetFileKeys(issuerPubs, revPubs map[string]ed25519.PublicKey, localRev *LocalRevocations) {
	tm.mu.Lock()
	if issuerPubs != nil {
		tm.fileIssuerPubs = copyPubMap(issuerPubs)
	}
	if revPubs != nil {
		tm.fileRevPubs = copyPubMap(revPubs)
	}
	if localRev != nil {
		tm.localRev = copyLocalRev(*localRev)
	}
	tm.rebuildEffectiveLocked()
	tm.mu.Unlock()

	if tm.onRevocationChg != nil {
		tm.onRevocationChg()
	}
}

func (tm *TrustManager) Epoch() uint64 {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.epoch
}

func (tm *TrustManager) IsKidRevoked(kid string) bool {
	if kid == "" {
		return false
	}
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.effRevokedKids[kid]
}

func (tm *TrustManager) HasIssuerKeys() bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return len(tm.effIssuerPubs) > 0
}

func (tm *TrustManager) GetIssuerKey(kid string) (ed25519.PublicKey, bool) {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.effRevokedKids[kid] {
		return nil, false
	}
	pub, ok := tm.effIssuerPubs[kid]
	return pub, ok
}

// IsRevocationsHardExpired returns true when remote revocations are configured
// and either not yet loaded or past expires_at (Free pool MUST fail-closed).
func (tm *TrustManager) IsRevocationsHardExpired(now time.Time) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if !tm.requireRevocation {
		return false
	}
	return tm.revState == nil || tm.revState.IsExpired(now)
}

// IsRevoked checks whether a certificate (sub, jti, iat) is revoked via either dynamic
// signed revocations or local --revoked-file (using iat <= sub_revoked_before).
func (tm *TrustManager) IsRevoked(sub, jti string, iat int64) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.localRev.Subs[sub] || (jti != "" && tm.localRev.JTIs[jti]) {
		return true
	}
	if ts := tm.localRev.SubBefore[sub]; ts > 0 && iat > 0 && iat <= ts {
		return true
	}
	if tm.revState != nil {
		if tm.revState.RevokedSubs[sub] || (jti != "" && tm.revState.RevokedJTIs[jti]) {
			return true
		}
		if ts := tm.revState.SubRevokedBefore[sub]; ts > 0 && iat > 0 && iat <= ts {
			return true
		}
	}
	return false
}

func (tm *TrustManager) StatusSnapshot() TrustStatusSnapshot {
	now := tm.nowFn()
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	snap := TrustStatusSnapshot{
		RevocationsEnabled:    tm.requireRevocation,
		RevocationsLastSyncAt: tm.lastRevSyncAt,
		RevocationsLastError:  tm.lastRevErr,
		IssuerKeyCount:        len(tm.effIssuerPubs),
	}
	if tm.dirState != nil {
		snap.DirectorySerial = tm.dirState.Payload.Serial
	}
	if tm.revState != nil {
		snap.RevocationsSerial = tm.revState.Payload.Serial
		snap.RevocationsExpiresAt = tm.revState.Payload.ExpiresAt
		snap.RevocationsExpired = tm.revState.IsExpired(now)
	} else if tm.requireRevocation {
		snap.RevocationsExpired = true
	}
	return snap
}

// loadPubKeyFile loads lines of "kid:base64url_or_base64_32b_pubkey" (ignoring # comments and blanks).
func loadPubKeyFile(path string) (map[string]ed25519.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := make(map[string]ed25519.PublicKey)
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx <= 0 || idx >= len(line)-1 {
			continue
		}
		kid := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		var b []byte
		if decoded, err := base64.RawURLEncoding.Strict().DecodeString(val); err == nil && len(decoded) == ed25519.PublicKeySize {
			b = decoded
		} else if decoded, err := base64.StdEncoding.DecodeString(val); err == nil && len(decoded) == ed25519.PublicKeySize {
			b = decoded
		} else {
			return nil, fmt.Errorf("invalid ed25519 pubkey for kid %q in %s", kid, path)
		}
		out[kid] = ed25519.PublicKey(b)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("pubkey file %s contains no valid keys", path)
	}
	return out, nil
}

// loadLocalRevokedFile loads optional offline revocations (jti:<16hex>, sub:<sub>, before:<sub>:<unix>).
func loadLocalRevokedFile(path string) (LocalRevocations, error) {
	out := LocalRevocations{
		JTIs:      make(map[string]bool),
		Subs:      make(map[string]bool),
		SubBefore: make(map[string]int64),
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "jti:"):
			j := strings.TrimSpace(strings.TrimPrefix(line, "jti:"))
			if relayproto.IsLowerHex(j, 16) {
				out.JTIs[j] = true
			}
		case strings.HasPrefix(line, "sub:"):
			s := strings.TrimSpace(strings.TrimPrefix(line, "sub:"))
			if s != "" {
				out.Subs[s] = true
			}
		case strings.HasPrefix(line, "before:"):
			rest := strings.TrimPrefix(line, "before:")
			last := strings.LastIndexByte(rest, ':')
			if last > 0 && last < len(rest)-1 {
				sub := strings.TrimSpace(rest[:last])
				if ts, err := strconv.ParseInt(strings.TrimSpace(rest[last+1:]), 10, 64); err == nil && sub != "" && ts > 0 {
					if ts > out.SubBefore[sub] {
						out.SubBefore[sub] = ts
					}
				}
			}
		}
	}
	return out, nil
}
