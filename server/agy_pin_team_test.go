package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgyPinStorePersistenceMigrationAndHTTP(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agy-pins.json")
	store := newAgyPinStore(path)

	// Pin a blank tab by PID, then bind it to a convID and verify automatic migration.
	pinned, pat := store.Set("", 4201, true)
	if !pinned || pat <= 0 {
		t.Fatalf("expected pin on pid 4201, got pinned=%v pat=%d", pinned, pat)
	}
	convID := "11111111-1111-1111-1111-111111111111"
	gotPin, gotAt := store.Get(convID, 4201)
	if !gotPin || gotAt != pat {
		t.Fatalf("expected migrated pin on convID, got pinned=%v pat=%d (want %d)", gotPin, gotAt, pat)
	}
	// Reload from disk to confirm persistence.
	reloaded := newAgyPinStore(path)
	if ok, at := reloaded.Get(convID, 0); !ok || at != pat {
		t.Fatalf("reloaded store missing migrated pin: ok=%v at=%d", ok, at)
	}

	// Unpin removes entry and persists cleanly.
	if ok, _ := reloaded.Set(convID, 4201, false); ok {
		t.Fatalf("expected unpin to return false")
	}
	reloaded2 := newAgyPinStore(path)
	if ok, _ := reloaded2.Get(convID, 4201); ok {
		t.Fatalf("expected unpinned session to stay unpinned after reload")
	}

	// HTTP route validation.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/agy/pin", func(w http.ResponseWriter, r *http.Request) {
		handleAgyPinHTTP(w, r, func(http.ResponseWriter, *http.Request) bool { return true }, nil, reloaded2, nil)
	})

	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/agy/pin", nil))
	if recGet.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET expected 405, got %d", recGet.Code)
	}

	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, "/api/agy/pin", strings.NewReader(`{"conversation_id":"../bad","pinned":true}`)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid convID expected 400, got %d", recBad.Code)
	}

	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, httptest.NewRequest(http.MethodPost, "/api/agy/pin", strings.NewReader(`{"conversation_id":"`+convID+`","pinned":true}`)))
	if recOK.Code != http.StatusOK {
		t.Fatalf("valid POST expected 200, got %d: %s", recOK.Code, recOK.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(recOK.Body.Bytes(), &resp); err != nil || resp["pinned"] != true {
		t.Fatalf("unexpected pin response: err=%v body=%s", err, recOK.Body.String())
	}

	// Body > 8 KiB must return 413 Request Entity Too Large.
	bigBody := `{"conversation_id":"` + convID + `","pinned":true,"pad":"` + strings.Repeat("x", 9000) + `"}`
	recBig := httptest.NewRecorder()
	mux.ServeHTTP(recBig, httptest.NewRequest(http.MethodPost, "/api/agy/pin", strings.NewReader(bigBody)))
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body expected 413, got %d", recBig.Code)
	}

	// PruneDeadPIDs cleans up orphaned pid:* keys whose processes are no longer alive.
	reloaded2.Set("", 999991, true)
	reloaded2.PruneDeadPIDs(map[uint32]bool{})
	if ok, _ := reloaded2.Get("", 999991); ok {
		t.Fatalf("expected dead PID 999991 pin to be pruned")
	}

	// Stale reqPID bound to a different conversation/cleared tab must NOT delete another tab's blank pin.
	mgr := &agyManager{
		bindingsByWT: map[uint32]agyBinding{
			5555: {ConversationID: "22222222-2222-2222-2222-222222222222", Cleared: true},
		},
	}
	reloaded2.Set("", 5555, true)
	muxWithMgr := http.NewServeMux()
	muxWithMgr.HandleFunc("/api/agy/pin", func(w http.ResponseWriter, r *http.Request) {
		handleAgyPinHTTP(w, r, func(http.ResponseWriter, *http.Request) bool { return true }, mgr, reloaded2, nil)
	})
	recStale := httptest.NewRecorder()
	muxWithMgr.ServeHTTP(recStale, httptest.NewRequest(http.MethodPost, "/api/agy/pin", strings.NewReader(`{"conversation_id":"`+convID+`","pid":5555,"pinned":false}`)))
	if recStale.Code != http.StatusOK {
		t.Fatalf("stale pid unpin expected 200, got %d", recStale.Code)
	}
	if ok, _ := reloaded2.Get("", 5555); !ok {
		t.Fatalf("blank pin on tab PID 5555 must NOT be deleted when unpinning unrelated convID")
	}
}

func TestSortAgyTabsAndConversations(t *testing.T) {
	tabs := []AgyTabSummary{
		{WTPID: 100, HasAgy: true, LastActiveAt: 1000},
		{WTPID: 200, HasAgy: true, LastActiveAt: 3000},
		{WTPID: 300, HasAgy: true, LastActiveAt: 500, Pinned: true, PinnedAt: 10},
		{WTPID: 400, HasAgy: true, LastActiveAt: 2000, Pinned: true, PinnedAt: 5},
		{WTPID: 500, HasAgy: false, LastActiveAt: 9999},
	}
	sortAgyTabs(tabs)
	wantPIDs := []uint32{400, 300, 200, 100, 500}
	for i, w := range wantPIDs {
		if tabs[i].WTPID != w {
			t.Fatalf("tab[%d] = PID %d, want %d (full=%+v)", i, tabs[i].WTPID, w, tabs)
		}
	}

	convs := []AgyConversationSummary{
		{ConversationID: "a", LastActiveAt: 1000},
		{ConversationID: "b", LastActiveAt: 5000},
		{ConversationID: "c", LastActiveAt: 200, Pinned: true, PinnedAt: 1},
	}
	sortAgyConversations(convs)
	if convs[0].ConversationID != "c" || convs[1].ConversationID != "b" || convs[2].ConversationID != "a" {
		t.Fatalf("unexpected conversation order: %+v", convs)
	}
}

func TestTeamTrackerStrictSquadIsolationAndGating(t *testing.T) {
	now := time.Now()
	cidA := "aaaa1111-1111-4111-8111-111111111111" // #aaaa
	cidB := "bbbb2222-2222-4222-8222-222222222222" // #bbbb
	cidC := "cccc3333-3333-4333-8333-333333333333" // #cccc
	cidD := "dddd4444-4444-4444-8444-444444444444" // #dddd
	cidE := "eeee5555-5555-4555-8555-555555555555" // #eeee

	tabs := []AgyTabSummary{
		{WTPID: 1, HasAgy: true, ConversationID: cidA},
		{WTPID: 2, HasAgy: true, ConversationID: cidB},
		{WTPID: 3, HasAgy: true, ConversationID: cidC},
		{WTPID: 4, HasAgy: true, ConversationID: cidD},
		{WTPID: 5, HasAgy: true, ConversationID: cidE},
	}

	tracker := newAgyTeamTracker()

	// 1. Single casual @#xxxx mention MUST NOT form a squad.
	tracker.IngestPromptSignals(cidA, "", "参考一下 @#eeee 的思路", tabs, now)
	if teams := tracker.ComputeTeams(tabs, now); len(teams) != 0 {
		t.Fatalf("single casual mention must not form a squad, got %+v", teams)
	}

	// 1b. Multiline text with unclosed '[' followed later by 'from #eeee' must NOT false-trigger strong edge.
	tracker.IngestPromptSignals(cidA, "", "[note\nnext line from #eeee should not match", tabs, now)
	if teams := tracker.ComputeTeams(tabs, now); len(teams) != 0 {
		t.Fatalf("multiline header must not false-trigger strong edge, got %+v", teams)
	}

	// 2. Squad 1: A <-> B via strong cross-session delivery header (case-insensitive From).
	tracker.IngestPromptSignals(cidB, "", "[Cross-session review | From #aaaa (wt_pid=1)]\n请评审", tabs, now)
	// Squad 2: C <-> D via bidirectional @#xxxx mention (completely disjoint from A-B!).
	tracker.IngestPromptSignals(cidC, "", "请 @#dddd 看一下这个改动", tabs, now)
	tracker.IngestPromptSignals(cidD, "", "收到 @#cccc 马上看", tabs, now)

	teams := tracker.ComputeTeams(tabs, now)
	if len(teams) != 4 {
		t.Fatalf("expected exactly 4 members across 2 disjoint squads (excluding E), got %d: %+v", len(teams), teams)
	}
	if teams[cidE] != nil {
		t.Fatalf("cidE must not be in any squad")
	}

	tA, tB, tC, tD := teams[cidA], teams[cidB], teams[cidC], teams[cidD]
	if tA.TeamID != tB.TeamID || tA.MemberCount != 2 {
		t.Fatalf("A and B must form a 2-person squad, got A=%+v B=%+v", tA, tB)
	}
	if tC.TeamID != tD.TeamID || tC.MemberCount != 2 {
		t.Fatalf("C and D must form a 2-person squad, got C=%+v D=%+v", tC, tD)
	}
	if tA.TeamID == tC.TeamID {
		t.Fatalf("disjoint squads {A,B} and {C,D} must NOT merge! both got %q", tA.TeamID)
	}
	if tA.ColorIndex == tC.ColorIndex {
		t.Fatalf("two concurrent squads must have distinct ColorIndex, both got %d", tA.ColorIndex)
	}
	if len(tA.DirectPeers) != 1 || tA.DirectPeers[0] != "#bbbb" {
		t.Fatalf("expected A direct peer #bbbb, got %+v", tA.DirectPeers)
	}
	if len(tC.DirectPeers) != 1 || tC.DirectPeers[0] != "#dddd" {
		t.Fatalf("expected C direct peer #dddd, got %+v", tC.DirectPeers)
	}

	// 3. TTL expiry (>30m) cleanly dissolves squads.
	if expired := tracker.ComputeTeams(tabs, now.Add(teamEdgeTTL+time.Minute)); len(expired) != 0 {
		t.Fatalf("expired squads must dissolve, got %+v", expired)
	}
}

func TestTeamTrackerColdHydrateAndShortCodeCollision(t *testing.T) {
	boot := time.Now()
	cidA := "1234aaaa-1111-4111-8111-111111111111" // #1234
	cidB := "5678bbbb-2222-4222-8222-222222222222" // #5678
	cidC := "1234cccc-3333-4333-8333-333333333333" // #1234 (collides with cidA!)
	cidD := "9999dddd-4444-4444-8444-444444444444" // #9999

	tracker := newAgyTeamTracker()
	tracker.bootAt = boot

	// 1. Undated items must be skipped; post-boot single mention must NOT be double-counted into 2.
	tabsAB := []AgyTabSummary{
		{WTPID: 1, HasAgy: true, ConversationID: cidA},
		{WTPID: 2, HasAgy: true, ConversationID: cidB},
	}
	postBootTS := boot.Add(2 * time.Second)
	tracker.IngestPromptSignals(cidA, "", "随口提一下 @#5678", tabsAB, postBootTS)
	tracker.HydrateColdActiveTabs(tabsAB, func(cid string) []AgyChatItem {
		if cid == cidA {
			return []AgyChatItem{
				{Seq: 1, Role: "user", Content: "[跨会话验收 | 来自 #5678]", CreatedAt: ""},
				{Seq: 2, Role: "user", Content: "随口提一下 @#5678", CreatedAt: postBootTS.UTC().Format(time.RFC3339Nano)},
			}
		}
		return nil
	}, postBootTS)
	if teams := tracker.ComputeTeams(tabsAB, postBootTS); len(teams) != 0 {
		t.Fatalf("undated/post-boot items must not form squad or double-count, got %+v", teams)
	}

	// 2. Late teammate arrival: hydrate when only {cidA, cidD} exist, then cidB arrives later.
	preBootTS := boot.Add(-2 * time.Minute)
	tabsAD := []AgyTabSummary{
		{WTPID: 1, HasAgy: true, ConversationID: cidA},
		{WTPID: 4, HasAgy: true, ConversationID: cidD},
	}
	getItemsLate := func(cid string) []AgyChatItem {
		if cid == cidA {
			return []AgyChatItem{
				{Seq: 10, Role: "user", Content: "[跨会话验收 | 来自 #5678]", CreatedAt: preBootTS.UTC().Format(time.RFC3339)},
			}
		}
		return nil
	}
	tracker.HydrateColdActiveTabs(tabsAD, getItemsLate, boot)
	tabsABD := append(tabsAD, AgyTabSummary{WTPID: 2, HasAgy: true, ConversationID: cidB})
	tracker.HydrateColdActiveTabs(tabsABD, getItemsLate, boot)
	if teams := tracker.ComputeTeams(tabsABD, boot); teams[cidA] == nil || teams[cidB] == nil {
		t.Fatalf("expected late-arriving teammate B to hydrate cleanly, got %+v", teams)
	}

	// 3. Two independent squads whose minimum 4-char codes collide (#1234) MUST get distinct team_ids and colors.
	tracker2 := newAgyTeamTracker()
	tabs4 := []AgyTabSummary{
		{WTPID: 1, HasAgy: true, ConversationID: cidA},
		{WTPID: 2, HasAgy: true, ConversationID: cidB},
		{WTPID: 3, HasAgy: true, ConversationID: cidC},
		{WTPID: 4, HasAgy: true, ConversationID: cidD},
	}
	tracker2.RecordStrongEdge(cidA, cidB, boot)
	tracker2.RecordStrongEdge(cidC, cidD, boot)
	teams4 := tracker2.ComputeTeams(tabs4, boot)
	if teams4[cidA] == nil || teams4[cidC] == nil {
		t.Fatalf("expected both colliding-code squads to be present, got %+v", teams4)
	}
	if teams4[cidA].TeamID == teams4[cidC].TeamID {
		t.Fatalf("colliding squads must have distinct disambiguated team_id, both got %q", teams4[cidA].TeamID)
	}
	if teams4[cidA].ColorIndex == teams4[cidC].ColorIndex {
		t.Fatalf("colliding squads must have distinct ColorIndex, both got %d", teams4[cidA].ColorIndex)
	}
}

func TestAgyPinStorePruneDeadPIDs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agy-pins.json")
	store := newAgyPinStore(path)

	// Use an extremely high PID unlikely to be alive; verify PruneDeadPIDs cleans it while preserving live/conv pins.
	deadPID := uint32(999991)
	livePID := uint32(4202)
	convID := "22222222-2222-2222-2222-222222222222"
	store.Set("", deadPID, true)
	store.Set("", livePID, true)
	store.Set(convID, 0, true)

	store.PruneDeadPIDs(map[uint32]bool{livePID: true})
	if ok, _ := store.Get("", deadPID); ok && !isProcessAlive(deadPID) {
		t.Fatalf("expected dead pid pin %d to be pruned", deadPID)
	}
	if ok, _ := store.Get("", livePID); !ok {
		t.Fatalf("expected live pid pin %d to remain", livePID)
	}
	if ok, _ := store.Get(convID, 0); !ok {
		t.Fatalf("expected conv pin to remain")
	}
}
