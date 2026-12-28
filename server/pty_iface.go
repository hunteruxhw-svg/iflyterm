package main

import (
	"os"
	"strings"
)

// terminalPTY abstracts a platform pseudo-terminal (Windows ConPTY or Unix PTY).
type terminalPTY interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(cols, rows uint16) error
	Size() (uint16, uint16)
	Close() error
	ChildPID() uint32
	WaitExit() int
	EchoState() string // "disabled" | "enabled" | "unknown"
}

// setEnvDedup replaces or appends env vars cleanly without leaving duplicate keys
// (critical on POSIX where getenv() returns the first matching entry).
func setEnvDedup(base []string, overrides map[string]string, caseInsensitive bool) []string {
	normKey := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}
	drop := make(map[string]bool, len(overrides))
	for k := range overrides {
		drop[normKey(k)] = true
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && drop[normKey(k)] {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func cleanEnvWithoutMirror() []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(kv), "WT_MIRROR_ACTIVE=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// baseNameAnyOS returns the final path segment regardless of whether '/' or '\\' was used.
func baseNameAnyOS(p string) string {
	s := strings.TrimRight(strings.TrimSpace(p), `/\`)
	if s == "" {
		return ""
	}
	idx := strings.LastIndexAny(s, `/\`)
	if idx >= 0 {
		return s[idx+1:]
	}
	return s
}
