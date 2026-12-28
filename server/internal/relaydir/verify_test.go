package relaydir

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"
)

func TestDirectorySignVerifyAndRollback(t *testing.T) {
	primaryPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x01}, 32))
	backupPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x02}, 32))
	issuerPub := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x03}, 32)).Public().(ed25519.PublicKey)
	revPub := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x04}, 32)).Public().(ed25519.PublicKey)

	roots := Roots{
		Keys: map[string]ed25519.PublicKey{
			SignerPrimary: primaryPriv.Public().(ed25519.PublicKey),
			SignerBackup:  backupPriv.Public().(ed25519.PublicKey),
		},
	}

	now := time.Unix(1735190000, 0)
	p1 := DirectoryPayload{
		Version:     1,
		Serial:      1,
		IssuedAt:    now.Unix(),
		ExpiresAt:   now.Add(30 * 24 * time.Hour).Unix(),
		Policy:      PolicyPreferDefault,
		DefaultNode: "main",
		IssuerPubKeys: map[string]string{
			"k1": base64.RawURLEncoding.EncodeToString(issuerPub),
		},
		RevocationPubKeys: map[string]string{
			"r1": base64.RawURLEncoding.EncodeToString(revPub),
		},
		Nodes: []RelayNodeEntry{
			{ID: "main", Name: "Official", Region: "global", URL: DefaultOfficialRelayURL, Status: StatusActive, Weight: 100, Official: true},
		},
	}
	env1, err := SignDirectory(primaryPriv, SignerPrimary, p1)
	if err != nil {
		t.Fatalf("SignDirectory: %v", err)
	}
	v1, err := VerifyDirectory(env1, roots, 0, nil, now.Add(time.Minute), false)
	if err != nil {
		t.Fatalf("VerifyDirectory v1: %v", err)
	}
	if !IsOfficialRelayURL("wss://relay.ifly.qzz.io/v1", v1) {
		t.Fatal("expected official relay url match")
	}
	if IsOfficialRelayURL("wss://evil.example.com/v1", v1) {
		t.Fatal("unexpected official match for evil relay")
	}

	// Same serial + identical bytes allowed
	if _, err := VerifyDirectory(env1, roots, v1.Payload.Serial, v1.PayloadRaw, now.Add(time.Minute), false); err != nil {
		t.Fatalf("identical serial/payload should pass: %v", err)
	}

	// Same serial with empty prevPayloadRaw MUST fail-closed (no equivocation allowed)
	if _, err := VerifyDirectory(env1, roots, v1.Payload.Serial, nil, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected same serial with nil prevPayloadRaw to fail-closed")
	}

	// Overflowing int64 nanosecond duration (>292 years) MUST be rejected
	pOverflow := p1
	pOverflow.Serial = 99
	pOverflow.ExpiresAt = p1.IssuedAt + 9223372037
	envOverflow, _ := SignDirectory(primaryPriv, SignerPrimary, pOverflow)
	if _, err := VerifyDirectory(envOverflow, roots, 0, nil, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected int64 duration overflow directory lifetime to fail")
	}

	// Same serial + different payload rejected
	p1Tampered := p1
	p1Tampered.Policy = PolicyFastest
	env1Tampered, _ := SignDirectory(primaryPriv, SignerPrimary, p1Tampered)
	if _, err := VerifyDirectory(env1Tampered, roots, v1.Payload.Serial, v1.PayloadRaw, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected same serial with different payload to fail")
	}

	// Serial 2 signed by backup root succeeds
	p2 := p1
	p2.Serial = 2
	p2.RevokedKids = []string{"k0"}
	env2, err := SignDirectory(backupPriv, SignerBackup, p2)
	if err != nil {
		t.Fatalf("SignDirectory p2: %v", err)
	}
	v2, err := VerifyDirectory(env2, roots, v1.Payload.Serial, v1.PayloadRaw, now.Add(time.Minute), false)
	if err != nil {
		t.Fatalf("VerifyDirectory v2: %v", err)
	}
	if !v2.RevokedKids["k0"] {
		t.Fatal("expected k0 in RevokedKids")
	}

	// Rollback to serial 1 rejected
	if _, err := VerifyDirectory(env1, roots, v2.Payload.Serial, v2.PayloadRaw, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected rollback to serial 1 to fail")
	}

	// Bad node URLs rejected
	for _, badURL := range []string{
		"ws://relay.ifly.qzz.io/v1",
		"wss://127.0.0.1/v1",
		"wss://10.0.0.1/v1",
		"wss://user:pass@relay.ifly.qzz.io/v1",
		"wss://relay.ifly.qzz.io/v1?foo=bar",
		"wss://relay.ifly.qzz.io/other",
	} {
		if err := ValidateOfficialRelayURL(badURL); err == nil {
			t.Fatalf("ValidateOfficialRelayURL(%q) should fail", badURL)
		}
	}
}

func TestRevocationsSignVerifyAndRollback(t *testing.T) {
	revPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x05}, 32))
	revPub := revPriv.Public().(ed25519.PublicKey)
	revPubs := map[string]ed25519.PublicKey{"r1": revPub}

	now := time.Unix(1735190000, 0)
	rp1 := RevocationsPayload{
		Version:          1,
		Serial:           10,
		IssuedAt:         now.Unix(),
		ExpiresAt:        now.Add(24 * time.Hour).Unix(),
		RevokedJTIs:      []string{"0123456789abcdef"},
		RevokedSubs:      []string{"gh:999"},
		SubRevokedBefore: map[string]int64{"gh:123": now.Unix() - 100},
	}
	raw1, err := SignRevocations(revPriv, "r1", rp1)
	if err != nil {
		t.Fatalf("SignRevocations: %v", err)
	}
	vr1, err := VerifyRevocations(raw1, revPubs, nil, 0, nil, now.Add(time.Minute), false)
	if err != nil {
		t.Fatalf("VerifyRevocations: %v", err)
	}
	if !vr1.RevokedJTIs["0123456789abcdef"] || !vr1.RevokedSubs["gh:999"] || vr1.SubRevokedBefore["gh:123"] != now.Unix()-100 {
		t.Fatal("revocation maps mismatch")
	}

	// Revoked kid rejected
	if _, err := VerifyRevocations(raw1, revPubs, map[string]bool{"r1": true}, 0, nil, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected revoked kid to be rejected")
	}

	// Same serial with changed set rejected
	rp1Changed := rp1
	rp1Changed.RevokedJTIs = nil
	raw1Changed, _ := SignRevocations(revPriv, "r1", rp1Changed)
	if _, err := VerifyRevocations(raw1Changed, revPubs, nil, vr1.Payload.Serial, vr1.PayloadRaw, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected same serial with mutated list to fail")
	}

	// Same serial with empty prevPayloadRaw MUST fail-closed
	if _, err := VerifyRevocations(raw1, revPubs, nil, vr1.Payload.Serial, nil, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected same serial revocations with nil prevPayloadRaw to fail-closed")
	}

	// Overflowing int64 nanosecond duration (>292 years) MUST be rejected
	rpOverflow := rp1
	rpOverflow.Serial = 99
	rpOverflow.ExpiresAt = rp1.IssuedAt + 9223372037
	rawOverflow, _ := SignRevocations(revPriv, "r1", rpOverflow)
	if _, err := VerifyRevocations(rawOverflow, revPubs, nil, 0, nil, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected int64 duration overflow revocations lifetime to fail")
	}

	// Lifetime > 24h rejected
	rpLong := rp1
	rpLong.Serial = 11
	rpLong.ExpiresAt = now.Add(25 * time.Hour).Unix()
	rawLong, _ := SignRevocations(revPriv, "r1", rpLong)
	if _, err := VerifyRevocations(rawLong, revPubs, nil, vr1.Payload.Serial, vr1.PayloadRaw, now.Add(time.Minute), false); err == nil {
		t.Fatal("expected >24h revocation lifetime to fail")
	}

	// Expired rejected when allowExpired=false, accepted with IsExpired=true when allowExpired=true
	if _, err := VerifyRevocations(raw1, revPubs, nil, 0, nil, now.Add(25*time.Hour), false); err == nil {
		t.Fatal("expected expired revocations to fail")
	}
	vrExp, err := VerifyRevocations(raw1, revPubs, nil, 0, nil, now.Add(25*time.Hour), true)
	if err != nil || !vrExp.IsExpired(now.Add(25*time.Hour)) {
		t.Fatalf("expected allowExpired to succeed and report IsExpired=true, err=%v", err)
	}
}

func TestBuiltinDualRootsValid(t *testing.T) {
	roots := BuiltinRoots()
	for _, signer := range []string{SignerPrimary, SignerBackup} {
		pub := roots.Keys[signer]
		if len(pub) != ed25519.PublicKeySize {
			t.Fatalf("builtin root %q invalid len=%d", signer, len(pub))
		}
	}
	if bytes.Equal(roots.Keys[SignerPrimary], roots.Keys[SignerBackup]) {
		t.Fatal("primary and backup builtin roots must be distinct")
	}
}
