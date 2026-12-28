package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSemverAndDevComparison(t *testing.T) {
	if !isNewerSemver("v0.5.2", "v0.5.1") {
		t.Fatalf("expected v0.5.2 > v0.5.1")
	}
	if !isNewerSemver("0.6.0", "0.5.9") {
		t.Fatalf("expected 0.6.0 > 0.5.9")
	}
	if !isNewerSemver("v1.0.0", "v0.9.9") {
		t.Fatalf("expected v1.0.0 > v0.9.9")
	}
	if isNewerSemver("v0.5.1", "v0.5.1") {
		t.Fatalf("same version must not be newer")
	}
	if isNewerSemver("v0.5.0", "v0.5.1") {
		t.Fatalf("older version must not be newer")
	}
	if isNewerSemver("v0.5.2", "dev") {
		t.Fatalf("dev version must not trigger auto-semver newer")
	}
	if isSafeReleaseTag("v9.9.9-../../../../evil") || isSafeReleaseTag("v0.5.2/../../x") {
		t.Fatalf("path traversal tag must be rejected")
	}
	if !isSafeReleaseTag("v0.5.2") || !isSafeReleaseTag("0.5.2") {
		t.Fatalf("valid release tags should pass isSafeReleaseTag")
	}
	if !isDevVersion("dev") || !isDevVersion("dev-5170008") || isDevVersion("v0.5.2") {
		t.Fatalf("unexpected isDevVersion results")
	}
}

func TestNormalizeHTTPSProxyPrefixAndTiers(t *testing.T) {
	goodCases := map[string]string{
		"":                        "",
		"direct":                  "",
		"none":                    "",
		"gh.ifly.qzz.io":          "https://gh.ifly.qzz.io/",
		"https://gh.ifly.qzz.io":  "https://gh.ifly.qzz.io/",
		"https://gh.ifly.qzz.io/": "https://gh.ifly.qzz.io/",
	}
	for raw, want := range goodCases {
		got, ok := normalizeHTTPSProxyPrefix(raw)
		if !ok || got != want {
			t.Fatalf("normalizeHTTPSProxyPrefix(%q) = (%q, %v), want (%q, true)", raw, got, ok, want)
		}
	}

	badCases := []string{
		"http://gh.ifly.qzz.io/",
		"ftp://gh.ifly.qzz.io/",
		"file:///etc/passwd",
		"https://user:pass@gh.ifly.qzz.io/",
		"https://gh.ifly.qzz.io/?q=1",
		"https://gh.ifly.qzz.io/#frag",
		"https://gh.ifly.qzz.io/\n",
		"https://bad host/",
	}
	for _, raw := range badCases {
		if got, ok := normalizeHTTPSProxyPrefix(raw); ok {
			t.Fatalf("expected %q to be rejected, got %q", raw, got)
		}
	}

	tiers, err := buildUpdateProxyTiers("https://gh.ifly.qzz.io/")
	if err != nil {
		t.Fatal(err)
	}
	if len(tiers) < 3 {
		t.Fatalf("expected at least 3 tiers (primary, public, direct), got %d", len(tiers))
	}
	if !tiers[0].TrustedForMetadata || tiers[0].Prefix != "https://gh.ifly.qzz.io/" {
		t.Fatalf("tier 0 must be trusted primary proxy, got %+v", tiers[0])
	}
	for _, tier := range tiers[1 : len(tiers)-1] {
		if tier.TrustedForMetadata {
			t.Fatalf("public proxy %+v must NOT be trusted for metadata/SHA256", tier)
		}
	}
	last := tiers[len(tiers)-1]
	if !last.TrustedForMetadata || last.Prefix != "" {
		t.Fatalf("final tier must be trusted direct GitHub, got %+v", last)
	}
}

func TestParseReleaseAPIJSONAndSHA256Sums(t *testing.T) {
	payload := `{
		"tag_name": "v0.5.2",
		"body": "fix stuff",
		"assets": [
			{
				"name": "iFlyTerm-server-v0.5.2-windows-amd64.zip",
				"browser_download_url": "https://github.com/kegechen/iflyterm/releases/download/v0.5.2/iFlyTerm-server-v0.5.2-windows-amd64.zip",
				"size": 12345
			},
			{
				"name": "iFlyTerm-server-v0.5.2-linux-arm64.tar.gz",
				"browser_download_url": "https://github.com/kegechen/iflyterm/releases/download/v0.5.2/iFlyTerm-server-v0.5.2-linux-arm64.tar.gz",
				"size": 12345
			},
			{
				"name": "SHA256SUMS.txt",
				"browser_download_url": "https://github.com/kegechen/iflyterm/releases/download/v0.5.2/SHA256SUMS.txt",
				"size": 256
			},
			{
				"name": "SHA256SUMS.txt.sig",
				"browser_download_url": "https://github.com/kegechen/iflyterm/releases/download/v0.5.2/SHA256SUMS.txt.sig",
				"size": 110
			}
		]
	}`
	relWin, err := parseReleaseAPIJSON([]byte(payload), "test", "windows", "amd64")
	if err != nil {
		t.Fatalf("parseReleaseAPIJSON(windows) failed: %v", err)
	}
	if relWin.AssetName != "iFlyTerm-server-v0.5.2-windows-amd64.zip" {
		t.Fatalf("unexpected asset: %+v", relWin)
	}
	relLin, err := parseReleaseAPIJSON([]byte(payload), "test", "linux", "arm64")
	if err != nil {
		t.Fatalf("parseReleaseAPIJSON(linux/arm64) failed: %v", err)
	}
	if relLin.AssetName != "iFlyTerm-server-v0.5.2-linux-arm64.tar.gz" {
		t.Fatalf("unexpected linux asset: %+v", relLin)
	}

	// Spoofed non-official download URL must be rejected.
	spoofed := strings.ReplaceAll(payload, "https://github.com/kegechen/iflyterm/releases/download/", "https://evil.example.com/dl/")
	if _, err := parseReleaseAPIJSON([]byte(spoofed), "test", "windows", "amd64"); err == nil {
		t.Fatalf("expected spoofed download URL to be rejected")
	}

	// Path traversal inside download URL must be rejected.
	traversalURL := "https://github.com/kegechen/iflyterm/releases/download/v0.5.2/../../../../../attacker/repo/releases/download/v1/x.zip"
	if isValidReleaseAssetURL(traversalURL, "v0.5.2", "x.zip") {
		t.Fatalf("expected path traversal URL to be rejected")
	}

	// Path traversal inside tag_name must be rejected.
	badTagPayload := strings.ReplaceAll(payload, `"v0.5.2"`, `"v9.9.9-../../../../evil"`)
	if _, err := parseReleaseAPIJSON([]byte(badTagPayload), "test", "windows", "amd64"); err == nil {
		t.Fatalf("expected path traversal tag_name to be rejected")
	}

	wantHash := strings.Repeat("a1", 32)
	sums := "# checksums\n" + wantHash + "  *iFlyTerm-server-v0.5.2-windows-amd64.zip\n" +
		"not-a-valid-hash  iFlyTerm-server-v0.5.2-linux-arm64.tar.gz\n"
	gotHash, ok := parseSHA256Sums(sums, "iFlyTerm-server-v0.5.2-windows-amd64.zip")
	if !ok || gotHash != wantHash {
		t.Fatalf("parseSHA256Sums failed: got (%q, %v), want %q", gotHash, ok, wantHash)
	}
	if _, ok := parseSHA256Sums(sums, "iFlyTerm-server-v0.5.2-linux-arm64.tar.gz"); ok {
		t.Fatalf("invalid hex digest must be rejected")
	}
}

func TestUpdateHTTPRedirectAndFailClosedFallback(t *testing.T) {
	// 1. HTTPS -> HTTP downgrade redirect must be rejected by CheckRedirect.
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("insecure"))
	}))
	defer plainSrv.Close()

	tlsRedirectSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainSrv.URL+"/downgraded", http.StatusFound)
	}))
	defer tlsRedirectSrv.Close()

	checkClient := newUpdateHTTPClient(5 * time.Second)
	checkClient.Transport = tlsRedirectSrv.Client().Transport
	if resp, err := checkClient.Get(tlsRedirectSrv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected HTTPS->HTTP redirect downgrade to be rejected")
	}

	// 2. fetchLatestServerReleaseWithClient must NEVER call TrustedForMetadata=false tiers.
	var untrustedHits atomic.Int32
	untrustedSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		untrustedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer untrustedSrv.Close()

	goodZipBytes := []byte("verified-archive-payload-v0.5.2")
	goodSum := sha256.Sum256(goodZipBytes)
	goodHex := hex.EncodeToString(goodSum[:])

	testPub, testPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	origPub := updateReleasePubKeyB64
	updateReleasePubKeyB64 = base64.StdEncoding.EncodeToString(testPub)
	defer func() { updateReleasePubKeyB64 = origPub }()

	sumsPayload := []byte(goodHex + "  iFlyTerm-server-v0.5.2-windows-amd64.zip\n")
	sigPayload := []byte(updateReleaseSignPrefix + base64.StdEncoding.EncodeToString(ed25519.Sign(testPriv, sumsPayload)) + "\n")

	trustedSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			_, _ = w.Write([]byte(`{
				"tag_name": "v0.5.2",
				"assets": [
					{"name":"iFlyTerm-server-v0.5.2-windows-amd64.zip","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.2/iFlyTerm-server-v0.5.2-windows-amd64.zip","size":31},
					{"name":"SHA256SUMS.txt","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.2/SHA256SUMS.txt","size":120},
					{"name":"SHA256SUMS.txt.sig","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.2/SHA256SUMS.txt.sig","size":110}
				]
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS.txt") {
			_, _ = w.Write(sumsPayload)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS.txt.sig") {
			_, _ = w.Write(sigPayload)
			return
		}
		_, _ = w.Write(goodZipBytes)
	}))
	defer trustedSrv.Close()

	// Bad mirror returns tampered bytes; fallback trusted mirror returns valid bytes.
	tamperedSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tampered-evil-bytes"))
	}))
	defer tamperedSrv.Close()

	// Share TLS test transport that accepts httptest certs (using trustedSrv client).
	// Each httptest TLS server has its own cert, so test fetch with trustedSrv and download fallback via custom RoundTripper.
	metaTiers := []updateProxyTier{
		{Prefix: untrustedSrv.URL + "/", Label: "untrusted", TrustedForMetadata: false},
		{Prefix: trustedSrv.URL + "/", Label: "trusted", TrustedForMetadata: true},
	}
	metaClient := newUpdateHTTPClient(5 * time.Second)
	metaClient.Transport = trustedSrv.Client().Transport
	rel, err := fetchLatestServerReleaseWithClient(context.Background(), metaClient, updateReleaseAPIURL, metaTiers, "windows", "amd64")
	if err != nil {
		t.Fatalf("fetchLatestServerReleaseWithClient failed: %v", err)
	}
	if untrustedHits.Load() != 0 {
		t.Fatalf("untrusted public proxy must never be queried for release metadata, hits=%d", untrustedHits.Load())
	}
	if rel.ExpectedSHA256 != goodHex {
		t.Fatalf("expected sha %s, got %s", goodHex, rel.ExpectedSHA256)
	}

	// 3. downloadAndVerifyArchiveWithClient: tier 0 serves tampered payload -> rejected -> falls back to tier 1.
	var dlAttempt atomic.Int32
	multiSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if dlAttempt.Add(1) == 1 {
			_, _ = w.Write([]byte("corrupted-or-tampered-zip"))
			return
		}
		_, _ = w.Write(goodZipBytes)
	}))
	defer multiSrv.Close()

	dlClient := newUpdateHTTPClient(5 * time.Second)
	dlClient.Transport = multiSrv.Client().Transport
	destZip := filepath.Join(t.TempDir(), "dl.zip")
	dlTiers := []updateProxyTier{
		{Prefix: multiSrv.URL + "/bad/", Label: "bad-mirror"},
		{Prefix: multiSrv.URL + "/good/", Label: "good-mirror"},
	}
	via, err := downloadAndVerifyArchiveWithClient(context.Background(), dlClient, rel, dlTiers, destZip, nil)
	if err != nil {
		t.Fatalf("expected fallback to good-mirror to succeed, got err=%v", err)
	}
	if via != "good-mirror" {
		t.Fatalf("expected via=good-mirror, got %q", via)
	}

	// All tiers failing SHA-256 must leave no partial file behind.
	allBadDest := filepath.Join(t.TempDir(), "fail.zip")
	allBadTiers := []updateProxyTier{{Prefix: tamperedSrv.URL + "/", Label: "tampered"}}
	badClient := newUpdateHTTPClient(5 * time.Second)
	badClient.Transport = tamperedSrv.Client().Transport
	if _, err := downloadAndVerifyArchiveWithClient(context.Background(), badClient, rel, allBadTiers, allBadDest, nil); err == nil {
		t.Fatalf("expected tampered archive to fail SHA-256 verification")
	}
	if _, err := os.Stat(allBadDest); !os.IsNotExist(err) {
		t.Fatalf("failed download must not leave unverified file behind")
	}
}

func TestVerifySHA256SumsEd25519Signature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	origPub := updateReleasePubKeyB64
	updateReleasePubKeyB64 = base64.StdEncoding.EncodeToString(pub)
	defer func() { updateReleasePubKeyB64 = origPub }()

	sums := []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  iFlyTerm-server-v0.5.4-windows-amd64.zip\n")
	sig := []byte(updateReleaseSignPrefix + base64.StdEncoding.EncodeToString(ed25519.Sign(priv, sums)) + "\n")

	if err := verifySHA256SumsSignature(sums, sig); err != nil {
		t.Fatalf("expected valid signature to verify, got %v", err)
	}

	tampered := []byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  iFlyTerm-server-v0.5.4-windows-amd64.zip\n")
	if err := verifySHA256SumsSignature(tampered, sig); err == nil {
		t.Fatal("expected tampered SHA256SUMS.txt to fail Ed25519 verification")
	}

	if err := verifySHA256SumsSignature(sums, []byte("bad-prefix:AAAA")); err == nil {
		t.Fatal("expected malformed signature prefix to fail")
	}

	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	updateReleasePubKeyB64 = base64.StdEncoding.EncodeToString(otherPub)
	if err := verifySHA256SumsSignature(sums, sig); err == nil {
		t.Fatal("expected signature from mismatched key to fail")
	}

	// End-to-end fetchLatestServerReleaseWithClient Fail-Closed cases:
	// 1. Missing SHA256SUMS.txt.sig asset in release JSON
	updateReleasePubKeyB64 = base64.StdEncoding.EncodeToString(pub)
	noSigAssetSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"tag_name": "v0.5.4",
			"assets": [
				{"name":"iFlyTerm-server-v0.5.4-windows-amd64.zip","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.4/iFlyTerm-server-v0.5.4-windows-amd64.zip","size":100},
				{"name":"SHA256SUMS.txt","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.4/SHA256SUMS.txt","size":120}
			]
		}`))
	}))
	defer noSigAssetSrv.Close()
	c1 := newUpdateHTTPClient(5 * time.Second)
	c1.Transport = noSigAssetSrv.Client().Transport
	if _, err := fetchLatestServerReleaseWithClient(context.Background(), c1, updateReleaseAPIURL, []updateProxyTier{{Prefix: noSigAssetSrv.URL + "/", Label: "t", TrustedForMetadata: true}}, "windows", "amd64"); err == nil {
		t.Fatal("expected missing SHA256SUMS.txt.sig asset to fail closed")
	}

	// 2. SHA256SUMS.txt.sig returns HTTP 404
	missingSigFileSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			_, _ = w.Write([]byte(`{
				"tag_name": "v0.5.4",
				"assets": [
					{"name":"iFlyTerm-server-v0.5.4-windows-amd64.zip","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.4/iFlyTerm-server-v0.5.4-windows-amd64.zip","size":100},
					{"name":"SHA256SUMS.txt","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.4/SHA256SUMS.txt","size":120},
					{"name":"SHA256SUMS.txt.sig","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.4/SHA256SUMS.txt.sig","size":110}
				]
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS.txt") {
			_, _ = w.Write(sums)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer missingSigFileSrv.Close()
	c2 := newUpdateHTTPClient(5 * time.Second)
	c2.Transport = missingSigFileSrv.Client().Transport
	if _, err := fetchLatestServerReleaseWithClient(context.Background(), c2, updateReleaseAPIURL, []updateProxyTier{{Prefix: missingSigFileSrv.URL + "/", Label: "t", TrustedForMetadata: true}}, "windows", "amd64"); err == nil {
		t.Fatal("expected HTTP 404 on SHA256SUMS.txt.sig to fail closed")
	}

	// 3. Proxy tampers with SHA256SUMS.txt while serving original .sig
	tamperedProxySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			_, _ = w.Write([]byte(`{
				"tag_name": "v0.5.4",
				"assets": [
					{"name":"iFlyTerm-server-v0.5.4-windows-amd64.zip","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.4/iFlyTerm-server-v0.5.4-windows-amd64.zip","size":100},
					{"name":"SHA256SUMS.txt","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.4/SHA256SUMS.txt","size":120},
					{"name":"SHA256SUMS.txt.sig","browser_download_url":"https://github.com/kegechen/iflyterm/releases/download/v0.5.4/SHA256SUMS.txt.sig","size":110}
				]
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS.txt") {
			_, _ = w.Write(tampered)
			return
		}
		_, _ = w.Write(sig)
	}))
	defer tamperedProxySrv.Close()
	c3 := newUpdateHTTPClient(5 * time.Second)
	c3.Transport = tamperedProxySrv.Client().Transport
	if _, err := fetchLatestServerReleaseWithClient(context.Background(), c3, updateReleaseAPIURL, []updateProxyTier{{Prefix: tamperedProxySrv.URL + "/", Label: "t", TrustedForMetadata: true}}, "windows", "amd64"); err == nil {
		t.Fatal("expected tampered SHA256SUMS.txt to fail closed in fetchLatestServerReleaseWithClient")
	}
}

func TestExtractBinaryFromZipAndTarGz(t *testing.T) {
	tmp := t.TempDir()
	binContent := []byte("fake-iflyterm-binary-payload-v0.5.2")
	sum := sha256.Sum256(binContent)
	wantSHA := hex.EncodeToString(sum[:])

	// 1. ZIP archive with decoy traversal entry + real root iflyterm.exe.
	zipPath := filepath.Join(tmp, "bundle.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	if w, err := zw.Create("../iflyterm.exe"); err == nil {
		_, _ = w.Write([]byte("evil-traversal"))
	}
	if w, err := zw.Create("nested/iflyterm.exe"); err == nil {
		_, _ = w.Write([]byte("evil-nested"))
	}
	w, err := zw.Create("iflyterm.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(binContent); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = zf.Close()

	outZipBin := filepath.Join(tmp, "extracted.exe")
	gotSHA, err := extractBinaryFromArchive(zipPath, "zip", "iflyterm.exe", outZipBin)
	if err != nil {
		t.Fatalf("extractBinaryFromArchive(zip) failed: %v", err)
	}
	if gotSHA != wantSHA {
		t.Fatalf("zip extracted sha mismatch: got %s, want %s", gotSHA, wantSHA)
	}

	// Legacy tailterm.exe inside older ZIP releases must also extract cleanly when upgrading.
	legacyZipPath := filepath.Join(tmp, "legacy.zip")
	lzf, err := os.Create(legacyZipPath)
	if err != nil {
		t.Fatal(err)
	}
	lzw := zip.NewWriter(lzf)
	lw, err := lzw.Create("tailterm.exe")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = lw.Write(binContent)
	_ = lzw.Close()
	_ = lzf.Close()
	if legacySHA, err := extractBinaryFromArchive(legacyZipPath, "zip", "iflyterm.exe", filepath.Join(tmp, "legacy.exe")); err != nil || legacySHA != wantSHA {
		t.Fatalf("legacy tailterm.exe fallback extraction failed: err=%v sha=%s", err, legacySHA)
	}

	// 2. tar.gz archive with symlink decoy + real ./iflyterm entry.
	tgzPath := filepath.Join(tmp, "bundle.tar.gz")
	tf, err := os.Create(tgzPath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(tf)
	tw := tar.NewWriter(gw)
	_ = tw.WriteHeader(&tar.Header{
		Name:     "iflyterm",
		Typeflag: tar.TypeSymlink,
		Linkname: "/etc/passwd",
		Mode:     0755,
	})
	if err := tw.WriteHeader(&tar.Header{
		Name:     "./iflyterm",
		Typeflag: tar.TypeReg,
		Size:     int64(len(binContent)),
		Mode:     0755,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binContent); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = tf.Close()

	outTgzBin := filepath.Join(tmp, "extracted-unix")
	gotSHA, err = extractBinaryFromArchive(tgzPath, "targz", "iflyterm", outTgzBin)
	if err != nil {
		t.Fatalf("extractBinaryFromArchive(targz) failed: %v", err)
	}
	if gotSHA != wantSHA {
		t.Fatalf("targz extracted sha mismatch: got %s, want %s", gotSHA, wantSHA)
	}

	// Legacy ./tailterm inside older tar.gz releases must also extract cleanly.
	legacyTgzPath := filepath.Join(tmp, "legacy.tar.gz")
	ltf, err := os.Create(legacyTgzPath)
	if err != nil {
		t.Fatal(err)
	}
	lgw := gzip.NewWriter(ltf)
	ltw := tar.NewWriter(lgw)
	_ = ltw.WriteHeader(&tar.Header{Name: "./tailterm", Typeflag: tar.TypeReg, Size: int64(len(binContent)), Mode: 0755})
	_, _ = ltw.Write(binContent)
	_ = ltw.Close()
	_ = lgw.Close()
	_ = ltf.Close()
	if legacySHA, err := extractBinaryFromArchive(legacyTgzPath, "targz", "iflyterm", filepath.Join(tmp, "legacy-unix")); err != nil || legacySHA != wantSHA {
		t.Fatalf("legacy tar.gz tailterm fallback extraction failed: err=%v sha=%s", err, legacySHA)
	}
}

func TestStagedVerificationInstallAndLock(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("LOCALAPPDATA", tmp)
	t.Setenv("XDG_STATE_HOME", tmp)
	t.Setenv("IFLYTERM_STATE_DIR", filepath.Join(tmp, "state"))

	updDir := updatesDir()
	stagedPath := filepath.Join(updDir, "iflyterm-v0.5.2.exe")
	newData := []byte("new-version-binary-bytes")
	if err := os.WriteFile(stagedPath, newData, 0700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(newData)
	wantSHA := hex.EncodeToString(sum[:])
	meta := stagedUpdateMeta{
		Version:      "v0.5.2",
		BinaryPath:   stagedPath,
		BinarySHA256: wantSHA,
		AssetName:    "iFlyTerm-server-v0.5.2-windows-amd64.zip",
		AssetSHA256:  strings.Repeat("b2", 32),
		StagedAt:     time.Now().UTC(),
	}
	if !verifyStagedBinary(meta) {
		t.Fatalf("valid staged binary should pass verification")
	}

	// Path escape outside updatesDir or nested subdirectory must fail verification.
	outsidePath := filepath.Join(tmp, "outside.exe")
	_ = os.WriteFile(outsidePath, newData, 0700)
	escaped := meta
	escaped.BinaryPath = outsidePath
	if verifyStagedBinary(escaped) {
		t.Fatalf("staged binary outside updatesDir must be rejected")
	}
	nestedDir := filepath.Join(updDir, "sub")
	_ = os.MkdirAll(nestedDir, 0700)
	nestedPath := filepath.Join(nestedDir, "iflyterm-v0.5.2.exe")
	_ = os.WriteFile(nestedPath, newData, 0700)
	nestedMeta := meta
	nestedMeta.BinaryPath = nestedPath
	if verifyStagedBinary(nestedMeta) {
		t.Fatalf("nested subdirectory staged binary must be rejected")
	}

	// Tampered staged binary must fail Fail-Closed verification.
	tampered := meta
	tampered.BinarySHA256 = strings.Repeat("00", 32)
	if verifyStagedBinary(tampered) {
		t.Fatalf("tampered staged binary must fail SHA-256 check")
	}

	// installBinaryOverTarget must reject TOCTOU SHA-256 mismatch before touching targetExe.
	targetExe := filepath.Join(tmp, "bin", "wt-mirror.exe")
	if err := os.MkdirAll(filepath.Dir(targetExe), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetExe, []byte("old-binary"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := installBinaryOverTarget(stagedPath, strings.Repeat("ff", 32), targetExe); err == nil {
		t.Fatalf("installBinaryOverTarget must fail when SHA-256 does not match")
	}
	stillOld, _ := os.ReadFile(targetExe)
	if string(stillOld) != "old-binary" {
		t.Fatalf("targetExe must remain intact after failed SHA-256 check, got %q", string(stillOld))
	}

	// Valid SHA-256 install succeeds.
	if err := installBinaryOverTarget(stagedPath, wantSHA, targetExe); err != nil {
		t.Fatalf("installBinaryOverTarget failed: %v", err)
	}
	gotBytes, err := os.ReadFile(targetExe)
	if err != nil || string(gotBytes) != string(newData) {
		t.Fatalf("installed binary content mismatch: err=%v got=%q", err, string(gotBytes))
	}

	// Leftover .old backup cleanup on Windows (and user .bak files are preserved).
	if runtime.GOOS == "windows" {
		leftover := targetExe + ".old.20261227-080000"
		userBak := targetExe + ".bak.manual"
		_ = os.WriteFile(leftover, []byte("old"), 0600)
		_ = os.WriteFile(userBak, []byte("bak"), 0600)
		cleanupOldBackupBinaries(targetExe)
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Fatalf("expected leftover .old backup to be cleaned up")
		}
		if _, err := os.Stat(userBak); err != nil {
			t.Fatalf("user .bak file must NOT be deleted by updater")
		}
	}

	// OS-level non-blocking exclusive lock test.
	unlock, ok := acquireUpdateLock("test.lock")
	if !ok {
		t.Fatalf("first acquireUpdateLock should succeed")
	}
	if _, ok2 := acquireUpdateLock("test.lock"); ok2 {
		t.Fatalf("second concurrent acquireUpdateLock must fail while lock is held")
	}
	unlock()
	unlock3, ok3 := acquireUpdateLock("test.lock")
	if !ok3 {
		t.Fatalf("acquireUpdateLock should succeed after unlock")
	}
	unlock3()

	// stagedUpdateVersionForAPI caching & buildVersion comparison.
	origVer := buildVersion
	t.Cleanup(func() { buildVersion = origVer })
	buildVersion = "v0.5.1"
	rawMeta, _ := json.Marshal(meta)
	if err := atomicWriteFile(stagedMetaPath(), rawMeta); err != nil {
		t.Fatal(err)
	}
	if got := stagedUpdateVersionForAPI(); got != "v0.5.2" {
		t.Fatalf("stagedUpdateVersionForAPI = %q, want v0.5.2", got)
	}
	// Second call hits metadata cache cleanly.
	if got := stagedUpdateVersionForAPI(); got != "v0.5.2" {
		t.Fatalf("cached stagedUpdateVersionForAPI = %q, want v0.5.2", got)
	}
	buildVersion = "v0.5.2"
	if got := stagedUpdateVersionForAPI(); got != "" {
		t.Fatalf("stagedUpdateVersionForAPI when already on v0.5.2 = %q, want empty", got)
	}
}

func TestAutoApplyCommandFilterEnvAndRestartArgs(t *testing.T) {
	for _, skip := range []string{"", "upgrade", "update", "rollback", "version", "-v", "--version", "help", "hook", "mcp", "mcp-diag"} {
		if shouldAutoApplyOnCommand(skip) {
			t.Fatalf("shouldAutoApplyOnCommand(%q) must be false", skip)
		}
	}
	for _, apply := range []string{"run", "web", "web-daemon", "list", "attach", "pair"} {
		if !shouldAutoApplyOnCommand(apply) {
			t.Fatalf("shouldAutoApplyOnCommand(%q) must be true", apply)
		}
	}

	t.Setenv("IFLYTERM_AUTO_UPDATE", "0")
	if en, _ := isAutoUpdateEnabled(); en {
		t.Fatalf("IFLYTERM_AUTO_UPDATE=0 must disable auto update")
	}
	t.Setenv("IFLYTERM_AUTO_UPDATE", "force")
	if en, force := isAutoUpdateEnabled(); !en || !force {
		t.Fatalf("IFLYTERM_AUTO_UPDATE=force must enable forceOnDev")
	}

	deduped := envWithSetVar([]string{"FOO=1", updateReexecGuardEnv + "=0", "BAR=2"}, updateReexecGuardEnv, "1")
	count := 0
	for _, kv := range deduped {
		if strings.HasPrefix(kv, updateReexecGuardEnv+"=") {
			count++
			if kv != updateReexecGuardEnv+"=1" {
				t.Fatalf("unexpected guard value: %q", kv)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 deduplicated guard env entry, got %d (%v)", count, deduped)
	}

	args1 := buildWebRestartArgs(savedWebDaemonInfo{Args: []string{"--port", "8888", "--no-auth"}, Port: 7681})
	if strings.Join(args1, " ") != "--port 8888 --no-auth" {
		t.Fatalf("unexpected explicit restart args: %v", args1)
	}
	args2 := buildWebRestartArgs(savedWebDaemonInfo{Port: 7681, NoAuth: true})
	if strings.Join(args2, " ") != "--port 7681 --no-auth" {
		t.Fatalf("unexpected fallback restart args: %v", args2)
	}
}

func TestTriggerRemoteServerUpgradeAndStateNormalization(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("IFLYTERM_STATE_DIR", tmpDir)
	t.Setenv("IFLYTERM_AUTO_UPDATE", "1")

	origVer := buildVersion
	origSpawn := spawnDetachedUpgradeFn
	t.Cleanup(func() {
		buildVersion = origVer
		spawnDetachedUpgradeFn = origSpawn
	})

	// 1. Dev builds must be skipped automatically.
	buildVersion = "dev-abc1234"
	spawnCount := 0
	spawnDetachedUpgradeFn = func(targetExe string) (uint32, error) {
		spawnCount++
		return uint32(os.Getpid()), nil
	}
	if status, _, cur, _ := triggerRemoteServerUpgrade(false); status != "dev_skipped" || cur != "dev-abc1234" || spawnCount != 0 {
		t.Fatalf("dev build expected dev_skipped without spawn, got status=%q cur=%q spawns=%d", status, cur, spawnCount)
	}

	// 2. Disabled auto-update rejects automatic trigger, allows manual trigger.
	buildVersion = "v0.5.3"
	t.Setenv("IFLYTERM_AUTO_UPDATE", "0")
	if status, errMsg, _, _ := triggerRemoteServerUpgrade(false); status != "disabled" || errMsg == "" || spawnCount != 0 {
		t.Fatalf("auto trigger with IFLYTERM_AUTO_UPDATE=0 expected disabled, got status=%q err=%q spawns=%d", status, errMsg, spawnCount)
	}
	if status, errMsg, _, _ := triggerRemoteServerUpgrade(true); status != "started" || errMsg != "" || spawnCount != 1 {
		t.Fatalf("manual trigger with IFLYTERM_AUTO_UPDATE=0 expected started, got status=%q err=%q spawns=%d", status, errMsg, spawnCount)
	}
	// Reset state for subsequent checks.
	_ = os.Remove(remoteUpgradeStatePathReadOnly())

	// 3. Normal trigger starts detached helper and writes running state; concurrent call returns in_progress.
	t.Setenv("IFLYTERM_AUTO_UPDATE", "1")
	status, errMsg, cur, _ := triggerRemoteServerUpgrade(false)
	if status != "started" || errMsg != "" || cur != "v0.5.3" || spawnCount != 2 {
		t.Fatalf("expected started with 2 spawns, got status=%q err=%q cur=%q spawns=%d", status, errMsg, cur, spawnCount)
	}
	if st, _, _ := remoteUpgradeSummaryForAPI(); st != "running" {
		t.Fatalf("expected running summary, got %q", st)
	}
	if status2, _, _, _ := triggerRemoteServerUpgrade(false); status2 != "in_progress" || spawnCount != 2 {
		t.Fatalf("concurrent trigger expected in_progress without respawning, got status=%q spawns=%d", status2, spawnCount)
	}

	// 4. Stale running state (exceeded timeout, missing StartedAt, or PID=0 startup timeout) transitions to failed
	// and MUST NOT permanently deadlock subsequent retries in cooldown!
	now := time.Now().UTC()
	stale := remoteUpgradeState{
		State:       "running",
		FromVersion: "v0.5.3",
		PID:         uint32(os.Getpid()),
		StartedAt:   now.Add(-remoteUpgradeStaleTimeout - time.Minute),
	}
	norm, valid, recovered := normalizeRemoteUpgradeState(stale, "v0.5.3", now)
	if !valid || !recovered || norm.State != "failed" || norm.Error == "" {
		t.Fatalf("stale running state expected recovered failed, got valid=%v recovered=%v state=%+v", valid, recovered, norm)
	}
	saveRemoteUpgradeState(stale)
	if statusRetry, _, _, _ := triggerRemoteServerUpgrade(false); statusRetry != "started" || spawnCount != 3 {
		t.Fatalf("stale running state must allow immediate retry without cooldown deadlock, got status=%q spawns=%d", statusRetry, spawnCount)
	}

	// 4a. Corrupted running state with zero StartedAt recovers as failed.
	zeroStart := remoteUpgradeState{State: "running", FromVersion: "v0.5.3"}
	if nz, vz, rz := normalizeRemoteUpgradeState(zeroStart, "v0.5.3", now); !vz || !rz || nz.State != "failed" {
		t.Fatalf("zero StartedAt running state expected recovered failed, got valid=%v recovered=%v state=%+v", vz, rz, nz)
	}

	// 4b. PID == 0 running state beyond startup timeout transitions to failed.
	pidZero := remoteUpgradeState{
		State:       "running",
		FromVersion: "v0.5.3",
		PID:         0,
		StartedAt:   now.Add(-remoteUpgradePIDStartupTimeout - 5*time.Second),
	}
	if n0, v0, r0 := normalizeRemoteUpgradeState(pidZero, "v0.5.3", now); !v0 || !r0 || n0.State != "failed" {
		t.Fatalf("pid=0 startup timeout expected recovered failed, got valid=%v recovered=%v state=%+v", v0, r0, n0)
	}

	// 4c. Succeeded within 30s grace period returns in_progress (no cooldown/double-spawn); beyond 30s transitions to failed.
	freshSucc := remoteUpgradeState{
		State:         "succeeded",
		FromVersion:   "v0.5.3",
		TargetVersion: "v0.6.0",
		StartedAt:     now.Add(-20 * time.Second),
		FinishedAt:    now.Add(-10 * time.Second),
	}
	saveRemoteUpgradeState(freshSucc)
	if stSucc, _, _, _ := triggerRemoteServerUpgrade(false); stSucc != "in_progress" || spawnCount != 3 {
		t.Fatalf("fresh succeeded within grace period expected in_progress, got %q spawns=%d", stSucc, spawnCount)
	}
	if stSuccM, _, _, _ := triggerRemoteServerUpgrade(true); stSuccM != "in_progress" || spawnCount != 3 {
		t.Fatalf("manual trigger during succeeded grace period expected in_progress, got %q spawns=%d", stSuccM, spawnCount)
	}
	staleSucc := remoteUpgradeState{
		State:         "succeeded",
		FromVersion:   "v0.5.3",
		TargetVersion: "v0.6.0",
		StartedAt:     now.Add(-2 * time.Minute),
		FinishedAt:    now.Add(-remoteUpgradeSucceededGrace - 10*time.Second),
	}
	if ns, vs, rs := normalizeRemoteUpgradeState(staleSucc, "v0.5.3", now); !vs || !rs || ns.State != "failed" {
		t.Fatalf("stale succeeded on old version expected failed, got valid=%v recovered=%v state=%+v", vs, rs, ns)
	}

	// 4d. up_to_date beyond 60s cooldown (still within 6h TTL) returns up_to_date for auto trigger without respawning.
	saveRemoteUpgradeState(remoteUpgradeState{
		State:         "up_to_date",
		FromVersion:   "v0.5.3",
		TargetVersion: "v0.5.3",
		StartedAt:     now.Add(-6 * time.Minute),
		FinishedAt:    now.Add(-5 * time.Minute),
	})
	if stUtd, _, _, _ := triggerRemoteServerUpgrade(false); stUtd != "up_to_date" || spawnCount != 3 {
		t.Fatalf("auto trigger within 6h up_to_date TTL expected up_to_date without spawn, got %q spawns=%d", stUtd, spawnCount)
	}

	// 5. Recent failed state enforces cooldown on automatic triggers.
	saveRemoteUpgradeState(remoteUpgradeState{
		State:         "failed",
		FromVersion:   "v0.5.3",
		TargetVersion: "v0.6.0",
		Error:         "network unreachable",
		StartedAt:     now.Add(-10 * time.Second),
		FinishedAt:    now.Add(-5 * time.Second),
	})
	if st, target, e := remoteUpgradeSummaryForAPI(); st != "failed" || target != "v0.6.0" || e != "network unreachable" {
		t.Fatalf("unexpected failed summary: state=%q target=%q err=%q", st, target, e)
	}
	if status3, _, _, _ := triggerRemoteServerUpgrade(false); status3 != "cooldown" || spawnCount != 3 {
		t.Fatalf("expected cooldown on rapid auto retry, got status=%q spawns=%d", status3, spawnCount)
	}

	// 6. Once server boots on a newer version, old state clears automatically.
	buildVersion = "v0.6.0"
	if st, target, e := remoteUpgradeSummaryForAPI(); st != "" || target != "" || e != "" {
		t.Fatalf("upgraded server must clear old remote upgrade state, got state=%q target=%q err=%q", st, target, e)
	}
}

func TestServerUpgradeHTTPRouteValidation(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("IFLYTERM_STATE_DIR", tmpDir)
	t.Setenv("IFLYTERM_AUTO_UPDATE", "1")

	origVer := buildVersion
	origSpawn := spawnDetachedUpgradeFn
	t.Cleanup(func() {
		buildVersion = origVer
		spawnDetachedUpgradeFn = origSpawn
	})
	buildVersion = "v0.5.3"
	spawnDetachedUpgradeFn = func(targetExe string) (uint32, error) {
		return uint32(os.Getpid()), nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/server/upgrade", func(w http.ResponseWriter, r *http.Request) {
		handleServerUpgradeHTTP(w, r, func(http.ResponseWriter, *http.Request) bool { return true })
	})

	// GET -> 405
	reqGet := httptest.NewRequest(http.MethodGet, "/api/server/upgrade", nil)
	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/server/upgrade expected 405, got %d", recGet.Code)
	}

	// Malformed JSON -> 400
	reqBad := httptest.NewRequest(http.MethodPost, "/api/server/upgrade", strings.NewReader("{bad"))
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON expected 400, got %d", recBad.Code)
	}

	// Oversized body (> 4096 bytes) -> 413
	bigBody := `{"manual":false,"pad":"` + strings.Repeat("a", 5000) + `"}`
	reqBig := httptest.NewRequest(http.MethodPost, "/api/server/upgrade", strings.NewReader(bigBody))
	recBig := httptest.NewRecorder()
	mux.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body expected 413, got %d", recBig.Code)
	}

	// Valid POST -> 200 JSON with status=started
	reqOK := httptest.NewRequest(http.MethodPost, "/api/server/upgrade", strings.NewReader(`{"manual":true}`))
	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("valid POST expected 200, got %d: %s", recOK.Code, recOK.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(recOK.Body.Bytes(), &payload); err != nil {
		t.Fatalf("invalid JSON response: %v", err)
	}
	if payload["ok"] != true || payload["status"] != "started" || payload["current_version"] != "v0.5.3" {
		t.Fatalf("unexpected response payload: %+v", payload)
	}
}
