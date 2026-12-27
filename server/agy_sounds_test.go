package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestPromoteRunStateForActivity(t *testing.T) {
	if got := promoteRunStateForActivity("idle", 0, 1); got != "running" {
		t.Fatalf("expected idle + running subagent -> running, got %q", got)
	}
	if got := promoteRunStateForActivity("idle", 2, 0); got != "running" {
		t.Fatalf("expected idle + running bg task -> running, got %q", got)
	}
	if got := promoteRunStateForActivity("needs_review", 1, 2); got != "needs_review" {
		t.Fatalf("expected needs_review preserved, got %q", got)
	}
	if got := promoteRunStateForActivity("error", 1, 1); got != "error" {
		t.Fatalf("expected error preserved, got %q", got)
	}
	if got := promoteRunStateForActivity("idle", 0, 0); got != "idle" {
		t.Fatalf("expected idle + 0 activity -> idle, got %q", got)
	}

	// Daemon tasks must not be counted as blocking/running turn activity.
	tasks := []AgyBgTask{
		{TaskID: "t1", Status: "running", IsDaemon: true},
		{TaskID: "t2", Status: "running", IsDaemon: false},
		{TaskID: "t3", Status: "done", IsDaemon: false},
	}
	if got := countRunningTasks(tasks); got != 1 {
		t.Fatalf("expected 1 non-daemon running task, got %d", got)
	}

	// Stale non-daemon tasks with empty StartedAt & missing LogPath must expire via transcriptMod fallback.
	oldMod := time.Now().Add(-15 * time.Minute)
	staleTasks := []AgyBgTask{
		{TaskID: "stale", Status: "running", IsDaemon: false},
		{TaskID: "daemon", Status: "running", IsDaemon: true},
	}
	refreshTaskLogStats(staleTasks, oldMod)
	for _, st := range staleTasks {
		if st.TaskID == "stale" && st.Status != "done" {
			t.Fatalf("expected stale non-daemon task to expire to done, got %q", st.Status)
		}
		if st.TaskID == "daemon" && st.Status != "running" {
			t.Fatalf("expected daemon task to remain running, got %q", st.Status)
		}
	}

	// Non-agy providers must fast-skip with zero tasks/subagents.
	ts := newTelemetryStore()
	if rt, rs := ts.getActivityCounts("claude:abc12345"); rt != 0 || rs != 0 {
		t.Fatalf("expected non-agy provider to return (0,0), got (%d,%d)", rt, rs)
	}
}
