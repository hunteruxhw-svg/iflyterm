package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgyDraftStorePersistMigrateTombstoneAndClear(t *testing.T) {
	draftPath := filepath.Join(t.TempDir(), "agy-drafts.json")
	store := newAgyDraftStore(draftPath)

	// 1. Save draft for a blank live tab (pid:4201)
	d1, changed, err := store.Set("", 4201, "未发送的草稿内容")
	if err != nil || !changed {
		t.Fatalf("Set blank tab draft failed: changed=%v err=%v", changed, err)
	}
	if d1.Text != "未发送的草稿内容" || d1.UpdatedAt <= 0 {
		t.Fatalf("unexpected draft: %+v", d1)
	}

	// 2. Reload from disk and verify durability across restarts
	reloaded := newAgyDraftStore(draftPath)
	got := reloaded.Get("", 4201)
	if got.Text != "未发送的草稿内容" {
		t.Fatalf("expected persisted draft after reload, got %+v", got)
	}

	// 3. Blank tab promotes to canonical conversation -> automatic pid->conv migration
	convID := "11111111-2222-3333-4444-555555555555"
	migrated := reloaded.Get(convID, 4201)
	if migrated.Text != "未发送的草稿内容" {
		t.Fatalf("expected pid->conv migrated draft, got %+v", migrated)
	}
	if stalePID := reloaded.Get("", 4201); stalePID.Text != "" {
		t.Fatalf("expected old pid key removed after migration, got %+v", stalePID)
	}

	// 4. Clearing draft persists a monotonic UpdatedAt tombstone across restarts
	cleared, changed, err := reloaded.Set(convID, 4201, "")
	if err != nil || !changed {
		t.Fatalf("clear draft failed: changed=%v err=%v", changed, err)
	}
	if cleared.Text != "" || cleared.UpdatedAt <= migrated.UpdatedAt {
		t.Fatalf("expected cleared tombstone with monotonic timestamp > %d, got %+v", migrated.UpdatedAt, cleared)
	}
	reloadedAfterClear := newAgyDraftStore(draftPath)
	after := reloadedAfterClear.Get(convID, 4201)
	if after.Text != "" || after.UpdatedAt != cleared.UpdatedAt {
		t.Fatalf("expected persisted clear tombstone UpdatedAt=%d, got %+v", cleared.UpdatedAt, after)
	}

	// 5. Repeating clear on an already-cleared key is a no-op (changed == false)
	revBefore := reloadedAfterClear.Revision()
	if _, ch2, err := reloadedAfterClear.Set(convID, 0, ""); err != nil || ch2 {
		t.Fatalf("expected no-op clear to return changed=false, got changed=%v err=%v", ch2, err)
	}
	if reloadedAfterClear.Revision() != revBefore {
		t.Fatalf("no-op clear must not bump revision")
	}

	// 6. Reject oversized draft (> 64 KiB)
	if _, _, err := reloadedAfterClear.Set(convID, 0, strings.Repeat("a", maxDraftTextBytes+1)); err == nil {
		t.Fatal("expected oversized draft to be rejected")
	}
}

func TestAgyDraftStalePIDAndMarkTabCleared(t *testing.T) {
	draftPath := filepath.Join(t.TempDir(), "agy-drafts.json")
	drafts := newAgyDraftStore(draftPath)
	mgr := newAgyManager()
	mgr.setOnTabCleared(func(wtPID uint32) {
		drafts.ClearByPID(wtPID)
	})

	const pid uint32 = 8801
	convA := "11111111-2222-3333-4444-555555555555"

	// Invalid convID must be rejected rather than falling through to pid.
	if _, _, err := resolveDraftTarget(mgr, "../../bad-id", pid, func(uint32) string { return "" }); err == nil {
		t.Fatal("expected invalid conversation_id to return error")
	}

	// Simulate tab 8801 previously bound to convA, then /clear'd into a fresh blank tab with its own draft.
	mgr.markTabCleared(pid)
	if _, _, err := drafts.Set("", pid, "新空白标签的草稿"); err != nil {
		t.Fatal(err)
	}

	// Stale client calling resolveDraftTarget(convA, 8801) MUST NOT get pid=8801 back,
	// so convA operations cannot steal or delete pid:8801's draft!
	gotCID, gotPID, err := resolveDraftTarget(mgr, convA, pid, func(uint32) string { return "" })
	if err != nil {
		t.Fatalf("resolveDraftTarget failed: %v", err)
	}
	if gotCID != convA || gotPID != 0 {
		t.Fatalf("expected (convA, 0) for cleared/switched stale PID, got (%q, %d)", gotCID, gotPID)
	}
	if _, _, err := drafts.Set(gotCID, gotPID, "旧对话草稿"); err != nil {
		t.Fatal(err)
	}
	if blankDraft := drafts.Get("", pid); blankDraft.Text != "新空白标签的草稿" {
		t.Fatalf("stale convA write must not clobber blank tab draft, got %+v", blankDraft)
	}

	// Calling markTabCleared(pid) must trigger ClearByPID(pid) via callback.
	mgr.markTabCleared(pid)
	if clearedBlank := drafts.Get("", pid); clearedBlank.Text != "" || clearedBlank.UpdatedAt <= 0 {
		t.Fatalf("expected markTabCleared to clear pid draft with tombstone, got %+v", clearedBlank)
	}

	// Resuming an older conversation with an existing draft onto that cleared PID
	// MUST NOT overwrite convA's draft with the blank tab's newer empty tombstone!
	if resumed := drafts.Get(convA, pid); resumed.Text != "旧对话草稿" {
		t.Fatalf("cleared pid tombstone must not wipe existing conv draft, got %+v", resumed)
	}
}

func TestAgyDraftHTTPRoutes(t *testing.T) {
	draftPath := filepath.Join(t.TempDir(), "agy-drafts.json")
	drafts := newAgyDraftStore(draftPath)
	mgr := newAgyManager()
	mux := http.NewServeMux()
	registerAgyDraftRoutes(mux, mgr, drafts, func(w http.ResponseWriter, r *http.Request) bool { return true }, func(uint32) string { return "" })

	convID := "claude:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	// POST save draft for a historical conversation (no bound PID required)
	body, _ := json.Marshal(map[string]any{
		"conversation_id": convID,
		"pid":             0,
		"text":            "帮我检查一下 @#c6ac 的结论",
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/agy/draft", bytes.NewReader(body))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/agy/draft returned %d: %s", rec.Code, rec.Body.String())
	}

	// GET draft back
	recGet := httptest.NewRecorder()
	reqGet := httptest.NewRequest(http.MethodGet, "/api/agy/draft?conversation_id="+convID, nil)
	mux.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /api/agy/draft returned %d", recGet.Code)
	}
	var got struct {
		OK             bool   `json:"ok"`
		DraftText      string `json:"draft_text"`
		DraftUpdatedAt int64  `json:"draft_updated_at"`
	}
	if err := json.Unmarshal(recGet.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.OK || got.DraftText != "帮我检查一下 @#c6ac 的结论" || got.DraftUpdatedAt <= 0 {
		t.Fatalf("unexpected GET draft response: %+v", got)
	}

	// DELETE clears draft with persisted tombstone
	recDel := httptest.NewRecorder()
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/agy/draft?conversation_id="+convID, nil)
	mux.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE /api/agy/draft returned %d", recDel.Code)
	}
	if d := drafts.Get(convID, 0); d.Text != "" || d.UpdatedAt <= got.DraftUpdatedAt {
		t.Fatalf("expected clear tombstone UpdatedAt > %d after DELETE, got %+v", got.DraftUpdatedAt, d)
	}
}
