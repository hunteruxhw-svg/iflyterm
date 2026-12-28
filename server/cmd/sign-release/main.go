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

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "usage: %s <input-file> <output-sig-file>\n", os.Args[0])
		os.Exit(2)
	}
	inPath := os.Args[1]
	outPath := os.Args[2]

	rawSeed := strings.TrimSpace(os.Getenv("RELEASE_SIGNING_KEY"))
	if rawSeed == "" {
		fmt.Fprintln(os.Stderr, "error: RELEASE_SIGNING_KEY environment variable is required")
		os.Exit(1)
	}
	seed, err := base64.StdEncoding.DecodeString(rawSeed)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid base64 in RELEASE_SIGNING_KEY: %v\n", err)
		os.Exit(1)
	}
	if len(seed) != ed25519.SeedSize {
		fmt.Fprintf(os.Stderr, "error: RELEASE_SIGNING_KEY decoded length=%d, want %d\n", len(seed), ed25519.SeedSize)
		os.Exit(1)
	}

	fi, err := os.Stat(inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: stat %s: %v\n", inPath, err)
		os.Exit(1)
	}
	if fi.Size() == 0 || fi.Size() > maxSignFileBytes {
		fmt.Fprintf(os.Stderr, "error: %s size=%d out of allowed bounds (1..%d)\n", inPath, fi.Size(), maxSignFileBytes)
		os.Exit(1)
	}
	data, err := os.ReadFile(inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: read %s: %v\n", inPath, err)
		os.Exit(1)
	}

	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	sig := ed25519.Sign(priv, data)
	if !ed25519.Verify(pub, data, sig) {
		fmt.Fprintln(os.Stderr, "error: self-verification of generated Ed25519 signature failed")
		os.Exit(1)
	}

	line := sigPrefix + base64.StdEncoding.EncodeToString(sig) + "\n"
	if err := os.WriteFile(outPath, []byte(line), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "error: write %s: %v\n", outPath, err)
		os.Exit(1)
	}
	fmt.Printf("Signed %s -> %s (pubkey=%s)\n", inPath, outPath, base64.StdEncoding.EncodeToString(pub))
}
