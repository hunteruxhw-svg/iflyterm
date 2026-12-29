package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
)

const sigPrefix = "iflyterm-ed25519-v1:"
const maxSignFileBytes = 2 * 1024 * 1024
const maxSigFileBytes = 1024

func main() {
	if len(os.Args) == 4 && os.Args[1] == "-verify" {
		if err := runVerify(os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && !strings.HasPrefix(os.Args[1], "-") {
		if err := runSign(os.Args[1], os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	fmt.Fprintf(os.Stderr, "usage:\n  %s <input-file> <output-sig-file>\n  %s -verify <input-file> <sig-file>\n", os.Args[0], os.Args[0])
	os.Exit(2)
}

func loadSeedFromEnv() ([]byte, error) {
	rawSeed := strings.TrimSpace(os.Getenv("RELEASE_SIGNING_KEY"))
	if rawSeed == "" {
		return nil, fmt.Errorf("RELEASE_SIGNING_KEY environment variable is required")
	}
	seed, err := base64.StdEncoding.DecodeString(rawSeed)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 in RELEASE_SIGNING_KEY: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("RELEASE_SIGNING_KEY decoded length=%d, want %d", len(seed), ed25519.SeedSize)
	}
	return seed, nil
}

func loadVerifyPubKeyFromEnv() (ed25519.PublicKey, error) {
	if rawPub := strings.TrimSpace(os.Getenv("RELEASE_VERIFY_PUBKEY")); rawPub != "" {
		pub, err := base64.StdEncoding.DecodeString(rawPub)
		if err != nil {
			return nil, fmt.Errorf("invalid base64 in RELEASE_VERIFY_PUBKEY: %w", err)
		}
		if len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("RELEASE_VERIFY_PUBKEY decoded length=%d, want %d", len(pub), ed25519.PublicKeySize)
		}
		return ed25519.PublicKey(pub), nil
	}
	seed, err := loadSeedFromEnv()
	if err != nil {
		return nil, err
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return priv.Public().(ed25519.PublicKey), nil
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if fi.Size() <= 0 || fi.Size() > maxBytes {
		return nil, fmt.Errorf("%s size=%d out of allowed bounds (1..%d)", path, fi.Size(), maxBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(data)) <= 0 || int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s actual length=%d out of allowed bounds (1..%d)", path, len(data), maxBytes)
	}
	return data, nil
}

func signData(seed, data []byte) (string, ed25519.PublicKey, error) {
	if len(seed) != ed25519.SeedSize {
		return "", nil, fmt.Errorf("seed length=%d, want %d", len(seed), ed25519.SeedSize)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	sig := ed25519.Sign(priv, data)
	if !ed25519.Verify(pub, data, sig) {
		return "", nil, fmt.Errorf("self-verification of generated Ed25519 signature failed")
	}
	return sigPrefix + base64.StdEncoding.EncodeToString(sig) + "\n", pub, nil
}

func verifyData(pub ed25519.PublicKey, data []byte, sigText string) error {
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("public key length=%d, want %d", len(pub), ed25519.PublicKeySize)
	}
	trimmed := strings.TrimSpace(sigText)
	if !strings.HasPrefix(trimmed, sigPrefix) {
		return fmt.Errorf("signature missing required prefix %q", sigPrefix)
	}
	rawB64 := strings.TrimSpace(strings.TrimPrefix(trimmed, sigPrefix))
	sig, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil {
		return fmt.Errorf("invalid base64 in signature: %w", err)
	}
	if len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("signature decoded length=%d, want %d", len(sig), ed25519.SignatureSize)
	}
	if !ed25519.Verify(pub, data, sig) {
		return fmt.Errorf("Ed25519 signature verification failed")
	}
	return nil
}

func runSign(inPath, outPath string) error {
	seed, err := loadSeedFromEnv()
	if err != nil {
		return err
	}
	data, err := readBoundedFile(inPath, maxSignFileBytes)
	if err != nil {
		return err
	}
	line, pub, err := signData(seed, data)
	if err != nil {
		return err
	}
	if err := os.WriteFile(outPath, []byte(line), 0644); err != nil {
		return fmt.Errorf("write %s: %w", outPath, err)
	}
	fmt.Printf("Signed %s -> %s (pubkey=%s)\n", inPath, outPath, base64.StdEncoding.EncodeToString(pub))
	return nil
}

func runVerify(inPath, sigPath string) error {
	pub, err := loadVerifyPubKeyFromEnv()
	if err != nil {
		return err
	}
	data, err := readBoundedFile(inPath, maxSignFileBytes)
	if err != nil {
		return err
	}
	sigBytes, err := readBoundedFile(sigPath, maxSigFileBytes)
	if err != nil {
		return err
	}
	if err := verifyData(pub, data, string(sigBytes)); err != nil {
		return err
	}
	fmt.Printf("Verified %s against %s (pubkey=%s)\n", inPath, sigPath, base64.StdEncoding.EncodeToString(pub))
	return nil
}
