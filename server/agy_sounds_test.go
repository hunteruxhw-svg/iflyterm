package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestSoundPackDiscoveryAndSafeFileServing(t *testing.T) {
	tmp := t.TempDir()
	peonDir := filepath.Join(tmp, "peon-ping")
	packDir := filepath.Join(peonDir, "packs", "demo_pack")
	soundsDir := filepath.Join(packDir, "sounds")
	if err := os.MkdirAll(soundsDir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(tmp, "empty-claude"))
	t.Setenv("IFLYTERM_PEON_DIR", peonDir)

	if err := os.WriteFile(filepath.Join(peonDir, "config.json"), []byte(`{"default_pack":"demo_pack","volume":0.6}`), 0644); err != nil {
		t.Fatal(err)
	}
	manifest := `{
		"cesp_version": "1.0",
		"name": "demo_pack",
		"display_name": "Demo Voice Pack",
		"language": "en",
		"categories": {
			"task.complete": {
				"sounds": [
					{"file": "sounds/done.mp3", "label": "Work complete!"},
					{"file": "../secret.txt", "label": "Blocked traversal"}
				]
			},
			"input.required": {
				"sounds": [
					{"file": "sounds/wait.wav", "label": "Need input"}
				]
			},
			"user.spam": {
				"sounds": [
					{"file": "sounds/spam.mp3", "label": "Ignored non-core category"}
				]
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(packDir, "openpeon.json"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(soundsDir, "done.mp3"), []byte("ID3-fake-mp3-data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(soundsDir, "wait.wav"), []byte("RIFF-fake-wav"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(soundsDir, "spam.mp3"), []byte("ID3-spam"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peonDir, "packs", "secret.txt"), []byte("top-secret"), 0644); err != nil {
		t.Fatal(err)
	}

	store := newSoundPackStore()
	resp := store.list(true)
	if !resp.Available || resp.DefaultPack != "demo_pack" || len(resp.Packs) != 1 {
		t.Fatalf("unexpected sound packs response: %+v", resp)
	}
	p := resp.Packs[0]
	if p.DisplayName != "Demo Voice Pack" {
		t.Fatalf("unexpected display name: %q", p.DisplayName)
	}
	if len(p.Categories["task.complete"]) != 1 || p.Categories["task.complete"][0].File != "sounds/done.mp3" {
		t.Fatalf("expected only safe done.mp3 in task.complete, got %+v", p.Categories["task.complete"])
	}
	if len(p.Categories["input.required"]) != 1 {
		t.Fatalf("expected wait.wav in input.required, got %+v", p.Categories["input.required"])
	}
	if _, hasSpam := p.Categories["user.spam"]; hasSpam {
		t.Fatalf("expected non-core category user.spam to be excluded")
	}

	// Verify HTTP serving for valid clip.
	req := httptest.NewRequest(http.MethodGet, "/api/agy/sound-file?pack=demo_pack&file=sounds/done.mp3", nil)
	rec := httptest.NewRecorder()
	serveSoundFileHTTP(rec, req, store)
	if rec.Code != http.StatusOK || rec.Body.String() != "ID3-fake-mp3-data" {
		t.Fatalf("expected 200 and audio body, got code=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("expected audio/mpeg content-type, got %q", ct)
	}

	// Verify traversal and non-audio files are blocked.
	for _, badURL := range []string{
		"/api/agy/sound-file?pack=demo_pack&file=../secret.txt",
		"/api/agy/sound-file?pack=..&file=config.json",
		"/api/agy/sound-file?pack=demo_pack&file=openpeon.json",
		"/api/agy/sound-file?pack=demo_pack&file=/etc/passwd",
	} {
		badReq := httptest.NewRequest(http.MethodGet, badURL, nil)
		badRec := httptest.NewRecorder()
		serveSoundFileHTTP(badRec, badReq, store)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", badURL, badRec.Code)
		}
	}

	// Verify nonexistent pack returns 404.
	missingReq := httptest.NewRequest(http.MethodGet, "/api/agy/sound-file?pack=no_such_pack&file=sounds/done.mp3", nil)
	missingRec := httptest.NewRecorder()
	serveSoundFileHTTP(missingRec, missingReq, store)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent pack, got %d", missingRec.Code)
	}

	// Verify 0-byte and >2MB files are rejected.
	if err := os.WriteFile(filepath.Join(soundsDir, "empty.mp3"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(soundsDir, "huge.mp3"), make([]byte, maxSoundFileBytes+1), 0644); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"sounds/empty.mp3", "sounds/huge.mp3"} {
		r := httptest.NewRequest(http.MethodGet, "/api/agy/sound-file?pack=demo_pack&file="+f, nil)
		rec := httptest.NewRecorder()
		serveSoundFileHTTP(rec, r, store)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid size file %s, got %d", f, rec.Code)
		}
	}

	// Verify symlink escape is rejected (when OS permits creating symlinks).
	escapeLink := filepath.Join(soundsDir, "escape.mp3")
	if err := os.Symlink(filepath.Join(peonDir, "packs", "secret.txt"), escapeLink); err == nil {
		r := httptest.NewRequest(http.MethodGet, "/api/agy/sound-file?pack=demo_pack&file=sounds/escape.mp3", nil)
		rec := httptest.NewRecorder()
		serveSoundFileHTTP(rec, r, store)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for symlink escape, got %d", rec.Code)
		}
	}
}

func TestPromoteRunStateForSubagents(t *testing.T) {
	if got := promoteRunStateForSubagents("idle", 1); got != "running" {
		t.Fatalf("expected idle + running subagent -> running, got %q", got)
	}
	if got := promoteRunStateForSubagents("needs_review", 2); got != "needs_review" {
		t.Fatalf("expected needs_review preserved, got %q", got)
	}
	if got := promoteRunStateForSubagents("error", 1); got != "error" {
		t.Fatalf("expected error preserved, got %q", got)
	}
	if got := promoteRunStateForSubagents("idle", 0); got != "idle" {
		t.Fatalf("expected idle + 0 subagents -> idle, got %q", got)
	}
}
