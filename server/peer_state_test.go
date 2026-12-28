package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExtractLeadingPeerTagAnchoredAndPrecedence(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		wantReq  string
		wantKind string
	}{
		{"plain req", "[REQ-aaaa-01] hello", "REQ-AAAA-01", "req"},
		{"req with timestamp", "  [REQ-aaaa-02 @22:31] hello", "REQ-AAAA-02", "req"},
		{"ack tag", "[ACK REQ-aaaa-03] received", "REQ-AAAA-03", "ack"},
		{"merged ack+done prefers done", "[ACK REQ-aaaa-04] [DONE REQ-aaaa-04] all set", "REQ-AAAA-04", "done"},
		{"merged done+ack keeps done", "[DONE REQ-aaaa-05] [ACK REQ-aaaa-05] done", "REQ-AAAA-05", "done"},
		{"adjacent different req stops merge", "[DONE REQ-aaaa-06] [REQ-bbbb-01] next", "REQ-AAAA-06", "done"},
		{"mid-body citation ignored", "已修完你 [DONE REQ-aaaa-07] 提到的 2 处问题", "", ""},
		{"second-line tag ignored", "hello\n[DONE REQ-aaaa-08] body", "", ""},
		{"placeholder ignored", "[REQ-xxxx-01] template", "", ""},
		{"ordinary chat ignored", "please fix the build", "", ""},
	}
	for _, tc := range cases {
		reqID, kind := extractLeadingPeerTag(tc.text)
		if reqID != tc.wantReq || kind != tc.wantKind {
			t.Fatalf("%s: got (%q, %q), want (%q, %q)", tc.name, reqID, kind, tc.wantReq, tc.wantKind)
		}
	}
}

func TestNormalizeAndValidatePeerEnvelope(t *testing.T) {
	nowMs := int64(1700000000000)

	// Invalid kind rejected.
	if _, err := normalizeAndValidatePeerEnvelope(&PeerEnvelope{ReqID: "REQ-AAAA-01", Kind: "bogus"}, "hi", nowMs); err == nil {
		t.Fatal("expected invalid kind to fail")
	}
	// Oversized req_id rejected.
	if _, err := normalizeAndValidatePeerEnvelope(&PeerEnvelope{ReqID: "REQ-" + strings.Repeat("A", 62), Kind: "req"}, "hi", nowMs); err == nil {
		t.Fatal("expected oversized req_id to fail")
	}
	// Oversized msg_id rejected.
	if _, err := normalizeAndValidatePeerEnvelope(&PeerEnvelope{MsgID: strings.Repeat("m", 65), Kind: "note"}, "hi", nowMs); err == nil {
		t.Fatal("expected oversized msg_id to fail")
	}
	// Negative TTL or negative created_at_ms rejected.
	if _, err := normalizeAndValidatePeerEnvelope(&PeerEnvelope{MsgID: "m1", TTLSec: -1}, "hi", nowMs); err == nil {
		t.Fatal("expected negative ttl_sec to fail")
	}
	if _, err := normalizeAndValidatePeerEnvelope(&PeerEnvelope{MsgID: "m1", CreatedAtMs: -100}, "hi", nowMs); err == nil {
		t.Fatal("expected negative created_at_ms to fail")
	}
	// Protocol kind without req_id rejected.
	if _, err := normalizeAndValidatePeerEnvelope(&PeerEnvelope{Kind: "done"}, "hi", nowMs); err == nil {
		t.Fatal("expected kind=done without req_id to fail")
	}

	// Explicit envelope with only msg_id auto-extracts leading tag from text.
	env, err := normalizeAndValidatePeerEnvelope(&PeerEnvelope{MsgID: "msg_abc123"}, "[ACK REQ-aaaa-09] ok", nowMs)
	if err != nil || env == nil || env.ReqID != "REQ-AAAA-09" || env.Kind != "ack" || env.TTLSec != peerDefaultTTLSec {
		t.Fatalf("unexpected auto-extracted envelope: env=%+v err=%v", env, err)
	}

	// Ordinary message with nil envelope returns (nil, nil).
	if env, err := normalizeAndValidatePeerEnvelope(nil, "normal user message", nowMs); err != nil || env != nil {
		t.Fatalf("expected nil envelope for ordinary message, got env=%+v err=%v", env, err)
	}
}

func TestPeerCollabStoreStateMachineDedupTTLAndRollback(t *testing.T) {
	cur := time.Now().Truncate(time.Second)
	statePath := filepath.Join(t.TempDir(), "peer-collab-state.json")
	store := newPeerCollabStore(statePath)
	store.nowFn = func() time.Time { return cur }

	// 1. REQ -> OPEN (with rollback test first).
	envReq := &PeerEnvelope{MsgID: "msg_1", ReqID: "REQ-AAAA-01", Kind: "req", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}
	resv, dec := store.EvaluateAndReserve(envReq, "target-conv", 2001, "src-conv")
	if !dec.Allow || resv == nil || dec.State != peerStateStateOpen || dec.Seq != 1 {
		t.Fatalf("expected OPEN reservation, got dec=%+v resv=%+v", dec, resv)
	}

	// Concurrent in-flight request for same req_id or msg_id must be dropped.
	if _, dInFlight := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_1b", ReqID: "REQ-AAAA-01", Kind: "ack", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv"); dInFlight.Allow || dInFlight.DropReason != "in_flight_duplicate" {
		t.Fatalf("expected in_flight_duplicate while reserved, got %+v", dInFlight)
	}

	// Rollback allows clean retry with same msg_id + req_id.
	store.Rollback(resv)
	resv, dec = store.EvaluateAndReserve(envReq, "target-conv", 2001, "src-conv")
	if !dec.Allow || resv == nil {
		t.Fatalf("expected retry after rollback to succeed, got %+v", dec)
	}
	store.Commit(resv)

	// Duplicate msg_id dropped.
	if _, dDup := store.EvaluateAndReserve(envReq, "target-conv", 2001, "src-conv"); dDup.Allow || dDup.DropReason != "duplicate_msg_id" {
		t.Fatalf("expected duplicate_msg_id, got %+v", dDup)
	}

	// Duplicate req while OPEN dropped.
	if _, dDupReq := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_2", ReqID: "REQ-AAAA-01", Kind: "req", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv"); dDupReq.Allow || dDupReq.DropReason != "duplicate_req" {
		t.Fatalf("expected duplicate_req, got %+v", dDupReq)
	}

	// 2. ACK -> ACKED.
	resvAck, decAck := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_3", ReqID: "REQ-AAAA-01", Kind: "ack", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv")
	if !decAck.Allow || decAck.State != peerStateStateAcked || decAck.Seq != 2 {
		t.Fatalf("expected ACKED transition, got %+v", decAck)
	}
	store.Commit(resvAck)

	// Duplicate ACK while ACKED -> stale_state.
	if _, dStale := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_4", ReqID: "REQ-AAAA-01", Kind: "ack", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv"); dStale.Allow || dStale.DropReason != "stale_state" {
		t.Fatalf("expected stale_state on second ACK, got %+v", dStale)
	}

	// 3. PING allowed once, throttled within 30s, allowed after 31s.
	resvPing, decPing := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_5", ReqID: "REQ-AAAA-01", Kind: "ping", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv")
	if !decPing.Allow || decPing.State != peerStateStateAcked {
		t.Fatalf("expected first ping allowed, got %+v", decPing)
	}
	store.Commit(resvPing)
	cur = cur.Add(10 * time.Second)
	if _, dThrot := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_6", ReqID: "REQ-AAAA-01", Kind: "ping", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv"); dThrot.Allow || dThrot.DropReason != "ping_throttled" {
		t.Fatalf("expected ping_throttled within 30s, got %+v", dThrot)
	}
	cur = cur.Add(25 * time.Second)
	resvPing2, decPing2 := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_7", ReqID: "REQ-AAAA-01", Kind: "ping", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv")
	if !decPing2.Allow {
		t.Fatalf("expected ping allowed after 35s, got %+v", decPing2)
	}
	store.Commit(resvPing2)

	// 4. Expired TTL dropped (beyond 5s skew tolerance).
	if _, dExp := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_exp", ReqID: "REQ-AAAA-01", Kind: "done", CreatedAtMs: cur.Add(-610 * time.Second).UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv"); dExp.Allow || dExp.DropReason != "expired_ttl" {
		t.Fatalf("expected expired_ttl, got %+v", dExp)
	}

	// 5. DONE -> DONE; subsequent ACK/PING/DONE all dropped as already_done.
	resvDone, decDone := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_8", ReqID: "REQ-AAAA-01", Kind: "done", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv")
	if !decDone.Allow || decDone.State != peerStateStateDone {
		t.Fatalf("expected DONE transition, got %+v", decDone)
	}
	store.Commit(resvDone)
	for _, k := range []string{"req", "ack", "ping", "done"} {
		if _, dAfter := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_after_" + k, ReqID: "REQ-AAAA-01", Kind: k, CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv"); dAfter.Allow || dAfter.DropReason != "already_done" {
			t.Fatalf("expected already_done for kind=%s after DONE, got %+v", k, dAfter)
		}
	}

	// 6. note only performs msg_id + TTL check and does NOT alter req state.
	resvNote, decNote := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_note_1", ReqID: "REQ-AAAA-01", Kind: "note", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv")
	if !decNote.Allow {
		t.Fatalf("expected note allowed even after DONE, got %+v", decNote)
	}
	store.Commit(resvNote)
	if _, dNoteDup := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_note_1", ReqID: "REQ-AAAA-01", Kind: "note", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv"); dNoteDup.Allow || dNoteDup.DropReason != "duplicate_msg_id" {
		t.Fatalf("expected duplicate note msg_id dropped, got %+v", dNoteDup)
	}

	// 7. Persistence reload preserves DONE state & seenMsgIDs.
	store2 := newPeerCollabStore(statePath)
	store2.nowFn = func() time.Time { return cur }
	rec, ok := store2.Get("req-aaaa-01")
	if !ok || rec.State != peerStateStateDone {
		t.Fatalf("expected persisted DONE record on reload, got ok=%v rec=%+v", ok, rec)
	}
	if _, err := store2.CloseReq("REQ-AAAA-01"); err != nil {
		t.Fatalf("CloseReq failed: %v", err)
	}
	if _, dClosed := store2.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_closed_1", ReqID: "REQ-AAAA-01", Kind: "ping", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target-conv", 2001, "src-conv"); dClosed.Allow || dClosed.DropReason != "req_closed" {
		t.Fatalf("expected req_closed after CloseReq, got %+v", dClosed)
	}

	// 7b. 48h retention pruning evicts old records cleanly.
	cur = cur.Add(49 * time.Hour)
	if _, stillThere := store2.Get("REQ-AAAA-01"); stillThere {
		t.Fatal("expected >48h old record to be pruned")
	}

	// 8. Corrupt JSON fails open without panicking.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
	_ = os.WriteFile(corruptPath, []byte("{corrupt json"), 0600)
	storeCorrupt := newPeerCollabStore(corruptPath)
	if len(storeCorrupt.List(false)) != 0 {
		t.Fatal("expected empty store on corrupt JSON fail-open")
	}
}

func TestPeerCollabStoreCloseRaceIdempotencyAndTTLOverflow(t *testing.T) {
	cur := time.Now().Truncate(time.Second)
	store := newPeerCollabStore(filepath.Join(t.TempDir(), "peer-race.json"))
	store.nowFn = func() time.Time { return cur }

	// 1. CloseReq while a REQ reservation is in-flight: subsequent Commit must NOT resurrect CLOSED -> OPEN or lower Seq.
	resv1, dec1 := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_r1", ReqID: "REQ-RACE-01", Kind: "req", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target", 3001, "src")
	if !dec1.Allow || resv1 == nil {
		t.Fatalf("expected reservation allowed, got %+v", dec1)
	}
	closedRec, err := store.CloseReq("REQ-RACE-01")
	if err != nil || closedRec.State != peerStateStateClosed {
		t.Fatalf("CloseReq failed: rec=%+v err=%v", closedRec, err)
	}
	// Bump CloseReq once more so closed Seq > resv1.nextSeq.
	closedRec2, _ := store.CloseReq("REQ-RACE-01")
	store.Commit(resv1)
	afterRec, ok := store.Get("REQ-RACE-01")
	if !ok || afterRec.State != peerStateStateClosed || afterRec.Seq < closedRec2.Seq {
		t.Fatalf("in-flight Commit regressed CLOSED state or Seq: after=%+v closed2=%+v", afterRec, closedRec2)
	}

	// 2. Repeated Rollback / Commit on finalized reservation must NOT clear a newer reservation's in-flight lock.
	resvA, decA := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_idemp_a", ReqID: "REQ-IDEMP-01", Kind: "req", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target", 3001, "src")
	if !decA.Allow {
		t.Fatalf("expected resvA allowed, got %+v", decA)
	}
	store.Rollback(resvA)
	resvB, decB := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_idemp_b", ReqID: "REQ-IDEMP-01", Kind: "req", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target", 3001, "src")
	if !decB.Allow {
		t.Fatalf("expected resvB allowed after resvA rollback, got %+v", decB)
	}
	// Duplicate Rollback(resvA) must be a no-op and leave resvB's in-flight lock intact!
	store.Rollback(resvA)
	if _, dConcurrent := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_idemp_c", ReqID: "REQ-IDEMP-01", Kind: "ack", CreatedAtMs: cur.UnixMilli(), TTLSec: 600}, "target", 3001, "src"); dConcurrent.Allow || dConcurrent.DropReason != "in_flight_duplicate" {
		t.Fatalf("duplicate Rollback(resvA) cleared resvB in-flight lock: got %+v", dConcurrent)
	}
	store.Commit(resvB)

	// 3. Large future created_at_ms (e.g. MaxInt64) must not overflow TTL calculation into false expiration.
	resvMax, decMax := store.EvaluateAndReserve(&PeerEnvelope{MsgID: "msg_max_ts", ReqID: "REQ-OVERFLOW-01", Kind: "req", CreatedAtMs: (1 << 62), TTLSec: 600}, "target", 3001, "src")
	if !decMax.Allow || resvMax == nil {
		t.Fatalf("expected no int64 overflow false expiration, got %+v", decMax)
	}
	store.Rollback(resvMax)
}

func TestPeerReqHTTPRoutesAndSendEnvelopeGuard(t *testing.T) {
	t.Setenv("IFLYTERM_STATE_DIR", t.TempDir())
	mux := http.NewServeMux()
	mgr := registerAgyChatRoutes(t.Context(), mux, func(w http.ResponseWriter, r *http.Request) bool { return true }, func(uint32) string { return "" })

	// 1. Invalid envelope kind on /api/agy/send returns 400 Bad Request before target resolution.
	badBody := `{"pid":1234,"text":"hi","envelope":{"req_id":"REQ-AAAA-01","kind":"invalid_kind"}}`
	reqBad := httptest.NewRequest(http.MethodPost, "/api/agy/send", bytes.NewBufferString(badBody))
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid envelope kind, got %d (%s)", recBad.Code, recBad.Body.String())
	}

	// 2. Close a request via POST /api/agy/peer/req/close, verify GET /api/agy/peer/reqs & no mobile touch.
	reqClose := httptest.NewRequest(http.MethodPost, "/api/agy/peer/req/close", bytes.NewBufferString(`{"req_id":"req-bbbb-02"}`))
	reqClose.RemoteAddr = "100.64.0.9:51111"
	recClose := httptest.NewRecorder()
	mux.ServeHTTP(recClose, reqClose)
	if recClose.Code != http.StatusOK || recClose.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected 200 no-store on close, got %d cc=%q body=%s", recClose.Code, recClose.Header().Get("Cache-Control"), recClose.Body.String())
	}
	if mgr.authPrompts.HasActiveMobile() {
		t.Fatal("peer/req/close must NOT touch mobile activity")
	}

	reqGet := httptest.NewRequest(http.MethodGet, "/api/agy/peer/reqs?req_id=REQ-BBBB-02", nil)
	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK || !strings.Contains(recGet.Body.String(), `"state":"CLOSED"`) {
		t.Fatalf("expected CLOSED req in GET response, got %d %s", recGet.Code, recGet.Body.String())
	}

	reqActive := httptest.NewRequest(http.MethodGet, "/api/agy/peer/reqs?active=1", nil)
	recActive := httptest.NewRecorder()
	mux.ServeHTTP(recActive, reqActive)
	if recActive.Code != http.StatusOK || strings.Contains(recActive.Body.String(), "REQ-BBBB-02") {
		t.Fatalf("expected CLOSED req excluded from active=1 list, got %s", recActive.Body.String())
	}
}

func TestFormatPeerMessageWithEnvelopePrefix(t *testing.T) {
	ts := time.Date(2026, 12, 28, 22, 45, 0, 0, time.Local)
	gotReq := formatPeerMessageWithEnvelopePrefix("please review", &PeerEnvelope{ReqID: "REQ-AAAA-01", Kind: "req"}, ts)
	if gotReq != "[REQ-AAAA-01 @22:45] please review" {
		t.Fatalf("unexpected req prefix: %q", gotReq)
	}
	gotDone := formatPeerMessageWithEnvelopePrefix("LGTM", &PeerEnvelope{ReqID: "REQ-AAAA-01", Kind: "done"}, ts)
	if gotDone != "[DONE REQ-AAAA-01 @22:45] LGTM" {
		t.Fatalf("unexpected done prefix: %q", gotDone)
	}
	// Existing leading tag must NOT be duplicated.
	already := formatPeerMessageWithEnvelopePrefix("[DONE REQ-AAAA-01] LGTM", &PeerEnvelope{ReqID: "REQ-AAAA-01", Kind: "done"}, ts)
	if already != "[DONE REQ-AAAA-01] LGTM" {
		t.Fatalf("must not duplicate existing tag: %q", already)
	}
}
