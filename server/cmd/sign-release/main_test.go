package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestSignAndVerifyRoundTrip(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	seedB64 := base64.StdEncoding.EncodeToString(seed)

	dir := t.TempDir()
	inPath := filepath.Join(dir, "SHA256SUMS.txt")
	sigPath := filepath.Join(dir, "SHA256SUMS.txt.sig")
	payload := []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  iFlyTerm-v0.8.0-arm64-release.apk\n")
	if err := os.WriteFile(inPath, payload, 0644); err != nil {
		t.Fatalf("write input: %v", err)
	}

	t.Setenv("RELEASE_SIGNING_KEY", seedB64)
	t.Setenv("RELEASE_VERIFY_PUBKEY", "")

	if err := runSign(inPath, sigPath); err != nil {
		t.Fatalf("runSign failed: %v", err)
	}
	if err := runVerify(inPath, sigPath); err != nil {
		t.Fatalf("runVerify failed with RELEASE_SIGNING_KEY: %v", err)
	}

	// Verify with explicit RELEASE_VERIFY_PUBKEY only (without private seed)
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	t.Setenv("RELEASE_SIGNING_KEY", "")
	t.Setenv("RELEASE_VERIFY_PUBKEY", base64.StdEncoding.EncodeToString(pub))
	if err := runVerify(inPath, sigPath); err != nil {
		t.Fatalf("runVerify failed with RELEASE_VERIFY_PUBKEY: %v", err)
	}

	// Tampered payload must fail closed
	tamperedPath := filepath.Join(dir, "SHA256SUMS-tampered.txt")
	if err := os.WriteFile(tamperedPath, append(payload, 'x'), 0644); err != nil {
		t.Fatalf("write tampered input: %v", err)
	}
	if err := runVerify(tamperedPath, sigPath); err == nil {
		t.Fatalf("expected verification error on tampered payload")
	}

	// Wrong prefix must fail closed
	badSigPath := filepath.Join(dir, "bad.sig")
	if err := os.WriteFile(badSigPath, []byte("wrong-prefix:AAAA\n"), 0644); err != nil {
		t.Fatalf("write bad sig: %v", err)
	}
	if err := runVerify(inPath, badSigPath); err == nil {
		t.Fatalf("expected verification error on wrong prefix")
	}

	// Wrong key must fail closed
	otherSeed := make([]byte, ed25519.SeedSize)
	otherSeed[0] = 0xff
	otherPub := ed25519.NewKeyFromSeed(otherSeed).Public().(ed25519.PublicKey)
	t.Setenv("RELEASE_VERIFY_PUBKEY", base64.StdEncoding.EncodeToString(otherPub))
	if err := runVerify(inPath, sigPath); err == nil {
		t.Fatalf("expected verification error with wrong public key")
	}
}
