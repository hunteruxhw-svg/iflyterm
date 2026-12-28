package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	peerDefaultTTLSec    = 900   // 15 minutes
	peerMaxTTLSec        = 86400 // 24 hours
	peerTTLClockSkewMs   = 5000  // 5 seconds tolerance
	peerPingThrottleDur  = 30 * time.Second
	peerStateRetention   = 48 * time.Hour
	peerMaxTrackedReqs   = 512
	peerMaxSeenMsgIDs    = 2048
	peerMaxIDFieldLen    = 64
	peerStateStateOpen   = "OPEN"
	peerStateStateAcked  = "ACKED"
	peerStateStateDone   = "DONE"
	peerStateStateClosed = "CLOSED"
)

var (
	peerValidReqIDRe = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{1,63}$`)
	peerValidMsgIDRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	// Anchored at the start of the remaining first-line prefix; supports optional `@HH:MM` timestamp inside brackets.
	peerLeadingTagRe = regexp.MustCompile(`^(?i)\s*\[(?:(ACK|PING|DONE)\s+(REQ-[A-Za-z0-9][A-Za-z0-9_-]{1,59})|(REQ-[A-Za-z0-9][A-Za-z0-9_-]{1,59}))(?:\s+@[^\]\r\n]+)?\]`)
)

// PeerEnvelope carries optional structured collaboration metadata for idempotent,
// TTL-bounded, state-machine-gated inter-session messaging.
type PeerEnvelope struct {
	MsgID       string `json:"msg_id,omitempty"`
	ReqID       string `json:"req_id,omitempty"`
	Kind        string `json:"kind,omitempty"` // "req" | "ack" | "ping" | "done" | "note"
	CreatedAtMs int64  `json:"created_at_ms,omitempty"`
	TTLSec      int    `json:"ttl_sec,omitempty"`
	Seq         uint64 `json:"seq,omitempty"`
}

// PeerReqRecord tracks the durable lifecycle state of one cross-session request ID.
type PeerReqRecord struct {
	ReqID       string `json:"req_id"`
	State       string `json:"state"` // "OPEN" | "ACKED" | "DONE" | "CLOSED"
	LastKind    string `json:"last_kind,omitempty"`
	LastMsgID   string `json:"last_msg_id,omitempty"`
	Seq         uint64 `json:"seq"`
	SourceConv  string `json:"source_conversation_id,omitempty"`
	TargetConv  string `json:"target_conversation_id,omitempty"`
	TargetPID   uint32 `json:"target_pid,omitempty"`
	CreatedAtMs int64  `json:"created_at_ms"`
	UpdatedAtMs int64  `json:"updated_at_ms"`
	LastPingMs  int64  `json:"last_ping_ms,omitempty"`
}

// PeerGateDecision describes whether an inbound peer message should be delivered to the target PTY.
type PeerGateDecision struct {
	Allow      bool   `json:"allow"`
	Dropped    bool   `json:"dropped"`
	DropReason string `json:"drop_reason,omitempty"`
	ReqID      string `json:"req_id,omitempty"`
	State      string `json:"state,omitempty"`
	Seq        uint64 `json:"seq,omitempty"`
}

type peerReservation struct {
	msgID      string
	reqID      string
	kind       string
	nextState  string
	nextSeq    uint64
	isPing     bool
	sourceConv string
	targetConv string
	targetPID  uint32
	nowMs      int64
	finalized  bool
}

type peerCollabDiskState struct {
	Reqs       map[string]*PeerReqRecord `json:"reqs"`
	SeenMsgIDs map[string]int64          `json:"seen_msg_ids"`
}

type peerCollabStore struct {
	mu             sync.Mutex
	persistMu      sync.Mutex
	path           string
	reqs           map[string]*PeerReqRecord
	seenMsgIDs     map[string]int64
	inFlightMsgIDs map[string]struct{}
	inFlightReqIDs map[string]struct{}
	nowFn          func() time.Time
}

func newPeerCollabStore(statePath string) *peerCollabStore {
	if strings.TrimSpace(statePath) == "" {
		statePath = filepath.Join(stateRootDir(), "peer-collab-state.json")
	}
	s := &peerCollabStore{
		path:           statePath,
		reqs:           make(map[string]*PeerReqRecord),
		seenMsgIDs:     make(map[string]int64),
		inFlightMsgIDs: make(map[string]struct{}),
		inFlightReqIDs: make(map[string]struct{}),
		nowFn:          time.Now,
	}
	s.loadFromDisk()
	return s
}

func (s *peerCollabStore) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *peerCollabStore) loadFromDisk() {
	raw, err := os.ReadFile(s.path)
	if err != nil || len(raw) == 0 {
		return
	}
	var disk peerCollabDiskState
	// Fail-open on corrupt state file so daemon startup is never blocked.
	if err := json.Unmarshal(raw, &disk); err != nil {
		return
	}
	if disk.Reqs != nil {
		for k, v := range disk.Reqs {
			if v != nil && k != "" {
				s.reqs[k] = v
			}
		}
	}
	if disk.SeenMsgIDs != nil {
		for k, ts := range disk.SeenMsgIDs {
			if k != "" && ts > 0 {
				s.seenMsgIDs[k] = ts
			}
		}
	}
	s.pruneLocked(s.now().UnixMilli())
}

// persistSnapshot serializes disk writes via persistMu without holding s.mu across file I/O.
// Lock order is strictly persistMu -> mu so newer snapshots can never be overwritten by older ones.
func (s *peerCollabStore) persistSnapshot() {
	if s.path == "" {
		return
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	disk := peerCollabDiskState{
		Reqs:       make(map[string]*PeerReqRecord, len(s.reqs)),
		SeenMsgIDs: make(map[string]int64, len(s.seenMsgIDs)),
	}
	for k, v := range s.reqs {
		if v != nil {
			cp := *v
			disk.Reqs[k] = &cp
		}
	}
	for k, ts := range s.seenMsgIDs {
		disk.SeenMsgIDs[k] = ts
	}
	s.mu.Unlock()

	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0700)
	_ = atomicWriteFile(s.path, append(raw, '\n'))
}

func (s *peerCollabStore) pruneLocked(nowMs int64) {
	cutoff := nowMs - peerStateRetention.Milliseconds()
	for id, rec := range s.reqs {
		if rec == nil || rec.UpdatedAtMs < cutoff {
			delete(s.reqs, id)
		}
	}
	for mid, ts := range s.seenMsgIDs {
		if ts < cutoff {
			delete(s.seenMsgIDs, mid)
		}
	}
	if len(s.reqs) > peerMaxTrackedReqs {
		type reqItem struct {
			id       string
			terminal bool
			updated  int64
		}
		items := make([]reqItem, 0, len(s.reqs))
		for id, rec := range s.reqs {
			term := rec.State == peerStateStateDone || rec.State == peerStateStateClosed
			items = append(items, reqItem{id: id, terminal: term, updated: rec.UpdatedAtMs})
		}
		// Evict terminal oldest first, then oldest active.
		sort.Slice(items, func(i, j int) bool {
			if items[i].terminal != items[j].terminal {
				return items[i].terminal
			}
			return items[i].updated < items[j].updated
		})
		excess := len(s.reqs) - peerMaxTrackedReqs
		for i := 0; i < excess; i++ {
			delete(s.reqs, items[i].id)
		}
	}
	if len(s.seenMsgIDs) > peerMaxSeenMsgIDs {
		type msgItem struct {
			id string
			ts int64
		}
		items := make([]msgItem, 0, len(s.seenMsgIDs))
		for id, ts := range s.seenMsgIDs {
			items = append(items, msgItem{id: id, ts: ts})
		}
		sort.Slice(items, func(i, j int) bool {
			return items[i].ts < items[j].ts
		})
		excess := len(s.seenMsgIDs) - peerMaxSeenMsgIDs
		for i := 0; i < excess; i++ {
			delete(s.seenMsgIDs, items[i].id)
		}
	}
}

func newPeerMsgID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("m%x", time.Now().UnixNano())
	}
	return "msg_" + hex.EncodeToString(b[:])
}

func isPlaceholderReqID(reqID string) bool {
	u := strings.ToUpper(strings.TrimSpace(reqID))
	return strings.HasPrefix(u, "REQ-XXXX") || u == "REQ-0000-00"
}

func peerKindPrecedence(kind string) int {
	switch kind {
	case "req":
		return 1
	case "ping":
		return 2
	case "ack":
		return 3
	case "done":
		return 4
	default:
		return 0
	}
}

// extractLeadingPeerTag extracts anchored first-line collaboration bracket tags such as:
//   - "[REQ-aaaa-01] ..." -> ("REQ-AAAA-01", "req")
//   - "[ACK REQ-aaaa-01] [DONE REQ-aaaa-01] ..." -> ("REQ-AAAA-01", "done")
// Mid-body citations and placeholder IDs (e.g. REQ-XXXX-01) are intentionally ignored.
func extractLeadingPeerTag(text string) (reqID, kind string) {
	firstLine := text
	if idx := strings.IndexAny(firstLine, "\r\n"); idx >= 0 {
		firstLine = firstLine[:idx]
	}
	rem := firstLine
	for {
		loc := peerLeadingTagRe.FindStringSubmatchIndex(rem)
		if loc == nil {
			break
		}
		var tagKind, tagReq string
		if loc[2] >= 0 && loc[4] >= 0 {
			tagKind = strings.ToLower(rem[loc[2]:loc[3]])
			tagReq = strings.ToUpper(rem[loc[4]:loc[5]])
		} else if loc[6] >= 0 {
			tagKind = "req"
			tagReq = strings.ToUpper(rem[loc[6]:loc[7]])
		}
		if tagReq == "" || isPlaceholderReqID(tagReq) || len(tagReq) > peerMaxIDFieldLen {
			break
		}
		if reqID == "" {
			reqID = tagReq
			kind = tagKind
		} else if tagReq == reqID {
			if peerKindPrecedence(tagKind) > peerKindPrecedence(kind) {
				kind = tagKind
			}
		} else {
			// Adjacent bracket tag belongs to a different request ID; stop merging.
			break
		}
		rem = rem[loc[1]:]
	}
	return reqID, kind
}

// normalizeAndValidatePeerEnvelope validates an explicit PeerEnvelope (or extracts a leading
// first-line tag when envelope is omitted). Returns (nil, nil) for ordinary non-protocol messages.
func normalizeAndValidatePeerEnvelope(explicit *PeerEnvelope, text string, nowMs int64) (*PeerEnvelope, error) {
	if explicit == nil {
		reqID, kind := extractLeadingPeerTag(text)
		if reqID == "" {
			return nil, nil
		}
		return &PeerEnvelope{
			ReqID:       reqID,
			Kind:        kind,
			CreatedAtMs: nowMs,
			TTLSec:      peerDefaultTTLSec,
		}, nil
	}

	env := *explicit
	env.MsgID = strings.TrimSpace(env.MsgID)
	env.ReqID = strings.ToUpper(strings.TrimSpace(env.ReqID))
	env.Kind = strings.ToLower(strings.TrimSpace(env.Kind))

	if env.MsgID != "" {
		if len(env.MsgID) > peerMaxIDFieldLen || !peerValidMsgIDRe.MatchString(env.MsgID) {
			return nil, errors.New("invalid envelope msg_id")
		}
	}
	if env.ReqID != "" {
		if len(env.ReqID) > peerMaxIDFieldLen || !peerValidReqIDRe.MatchString(env.ReqID) || isPlaceholderReqID(env.ReqID) {
			return nil, errors.New("invalid envelope req_id")
		}
	}
	switch env.Kind {
	case "", "req", "ack", "ping", "done", "note":
	default:
		return nil, fmt.Errorf("invalid envelope kind: %s", env.Kind)
	}
	if env.TTLSec < 0 {
		return nil, errors.New("invalid envelope ttl_sec")
	}
	if env.CreatedAtMs < 0 {
		return nil, errors.New("invalid envelope created_at_ms")
	}

	// If caller supplied an envelope carrying msg_id/created_at_ms without explicit req_id/kind,
	// auto-extract any anchored leading first-line bracket tag from text.
	if env.ReqID == "" && env.Kind == "" {
		if tagReq, tagKind := extractLeadingPeerTag(text); tagReq != "" {
			env.ReqID = tagReq
			env.Kind = tagKind
		}
	} else if env.ReqID != "" && env.Kind == "" {
		if tagReq, tagKind := extractLeadingPeerTag(text); tagReq == env.ReqID && tagKind != "" {
			env.Kind = tagKind
		} else {
			env.Kind = "note"
		}
	} else if env.ReqID == "" && env.Kind != "" && env.Kind != "note" {
		return nil, errors.New("envelope req_id is required for kind " + env.Kind)
	}

	if env.Kind == "" {
		env.Kind = "note"
	}
	if env.CreatedAtMs == 0 {
		env.CreatedAtMs = nowMs
	}
	if env.TTLSec == 0 {
		env.TTLSec = peerDefaultTTLSec
	} else if env.TTLSec > peerMaxTTLSec {
		env.TTLSec = peerMaxTTLSec
	}

	if env.MsgID == "" && env.ReqID == "" {
		return nil, nil
	}
	return &env, nil
}

// EvaluateAndReserve checks msg_id idempotency, TTL freshness, and req_id state-machine
// legality, reserving in-flight ownership without holding the lock across PTY writes.
func (s *peerCollabStore) EvaluateAndReserve(
	env *PeerEnvelope,
	targetConv string,
	targetPID uint32,
	sourceConv string,
) (*peerReservation, PeerGateDecision) {
	if s == nil || env == nil {
		return nil, PeerGateDecision{Allow: true}
	}
	now := s.now()
	nowMs := now.UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(nowMs)

	// 1. In-flight concurrency guard.
	if env.MsgID != "" {
		if _, busy := s.inFlightMsgIDs[env.MsgID]; busy {
			return nil, PeerGateDecision{Allow: false, Dropped: true, DropReason: "in_flight_duplicate", ReqID: env.ReqID}
		}
		if _, seen := s.seenMsgIDs[env.MsgID]; seen {
			var curState string
			var curSeq uint64
			if rec := s.reqs[env.ReqID]; rec != nil {
				curState = rec.State
				curSeq = rec.Seq
			}
			return nil, PeerGateDecision{
				Allow:      false,
				Dropped:    true,
				DropReason: "duplicate_msg_id",
				ReqID:      env.ReqID,
				State:      curState,
				Seq:        curSeq,
			}
		}
	}
	if env.ReqID != "" && env.Kind != "note" {
		if _, busy := s.inFlightReqIDs[env.ReqID]; busy {
			var curState string
			var curSeq uint64
			if rec := s.reqs[env.ReqID]; rec != nil {
				curState = rec.State
				curSeq = rec.Seq
			}
			return nil, PeerGateDecision{
				Allow:      false,
				Dropped:    true,
				DropReason: "in_flight_duplicate",
				ReqID:      env.ReqID,
				State:      curState,
				Seq:        curSeq,
			}
		}
	}

	// 2. TTL expiration check (overflow-safe subtraction with 5s clock-skew tolerance).
	if env.CreatedAtMs > 0 && env.TTLSec > 0 {
		maxAgeMs := int64(env.TTLSec)*1000 + peerTTLClockSkewMs
		if nowMs > env.CreatedAtMs && nowMs-env.CreatedAtMs > maxAgeMs {
			var curState string
			var curSeq uint64
			if rec := s.reqs[env.ReqID]; rec != nil {
				curState = rec.State
				curSeq = rec.Seq
			}
			return nil, PeerGateDecision{
				Allow:      false,
				Dropped:    true,
				DropReason: "expired_ttl",
				ReqID:      env.ReqID,
				State:      curState,
				Seq:        curSeq,
			}
		}
	}

	resv := &peerReservation{
		msgID:      env.MsgID,
		reqID:      env.ReqID,
		kind:       env.Kind,
		sourceConv: strings.TrimSpace(sourceConv),
		targetConv: strings.TrimSpace(targetConv),
		targetPID:  targetPID,
		nowMs:      nowMs,
	}

	// 3. State-machine gating for protocol kinds (note only participates in msg_id + TTL checks).
	if env.ReqID != "" && env.Kind != "note" {
		rec := s.reqs[env.ReqID]
		curState := ""
		var curSeq uint64
		if rec != nil {
			curState = rec.State
			curSeq = rec.Seq
		}
		drop := func(reason string) (*peerReservation, PeerGateDecision) {
			return nil, PeerGateDecision{
				Allow:      false,
				Dropped:    true,
				DropReason: reason,
				ReqID:      env.ReqID,
				State:      curState,
				Seq:        curSeq,
			}
		}

		switch curState {
		case peerStateStateDone:
			return drop("already_done")
		case peerStateStateClosed:
			return drop("req_closed")
		}

		switch env.Kind {
		case "req":
			if curState == peerStateStateOpen {
				return drop("duplicate_req")
			}
			if curState == peerStateStateAcked {
				return drop("stale_state")
			}
			resv.nextState = peerStateStateOpen
		case "ack":
			if curState == peerStateStateAcked {
				return drop("stale_state")
			}
			resv.nextState = peerStateStateAcked
		case "ping":
			if rec != nil && rec.LastPingMs > 0 && nowMs-rec.LastPingMs < peerPingThrottleDur.Milliseconds() {
				return drop("ping_throttled")
			}
			if curState == "" {
				resv.nextState = peerStateStateOpen
			} else {
				resv.nextState = curState
			}
			resv.isPing = true
		case "done":
			resv.nextState = peerStateStateDone
		}
		resv.nextSeq = curSeq + 1
		s.inFlightReqIDs[env.ReqID] = struct{}{}
	}

	if env.MsgID != "" {
		s.inFlightMsgIDs[env.MsgID] = struct{}{}
	}

	return resv, PeerGateDecision{
		Allow: true,
		ReqID: resv.reqID,
		State: resv.nextState,
		Seq:   resv.nextSeq,
	}
}

func peerStateRank(state string) int {
	switch state {
	case peerStateStateOpen:
		return 1
	case peerStateStateAcked:
		return 2
	case peerStateStateDone:
		return 3
	case peerStateStateClosed:
		return 4
	default:
		return 0
	}
}

// Commit finalizes a reserved delivery into memory and disk after PTY write succeeds
// (or reaches ErrBrokerAckTimeout where bytes may already have been delivered).
// Idempotent: repeated Commit/Rollback calls on the same reservation are no-ops.
func (s *peerCollabStore) Commit(resv *peerReservation) {
	if s == nil || resv == nil {
		return
	}
	s.mu.Lock()
	if resv.finalized {
		s.mu.Unlock()
		return
	}
	resv.finalized = true

	if resv.msgID != "" {
		delete(s.inFlightMsgIDs, resv.msgID)
		s.seenMsgIDs[resv.msgID] = resv.nowMs
	}
	if resv.reqID != "" && resv.kind != "note" {
		delete(s.inFlightReqIDs, resv.reqID)
		rec := s.reqs[resv.reqID]
		if rec == nil {
			rec = &PeerReqRecord{
				ReqID:       resv.reqID,
				CreatedAtMs: resv.nowMs,
			}
			s.reqs[resv.reqID] = rec
		}
		// Never regress a concurrent terminal CloseReq/DONE transition, and keep monotonic Seq.
		if peerStateRank(resv.nextState) >= peerStateRank(rec.State) {
			rec.State = resv.nextState
			rec.LastKind = resv.kind
		}
		if resv.msgID != "" {
			rec.LastMsgID = resv.msgID
		}
		if resv.nextSeq > rec.Seq {
			rec.Seq = resv.nextSeq
		}
		if resv.sourceConv != "" {
			rec.SourceConv = resv.sourceConv
		}
		if resv.targetConv != "" {
			rec.TargetConv = resv.targetConv
		}
		if resv.targetPID != 0 {
			rec.TargetPID = resv.targetPID
		}
		if resv.nowMs > rec.UpdatedAtMs {
			rec.UpdatedAtMs = resv.nowMs
		}
		if resv.isPing && resv.nowMs > rec.LastPingMs {
			rec.LastPingMs = resv.nowMs
		}
	}
	s.pruneLocked(resv.nowMs)
	s.mu.Unlock()

	s.persistSnapshot()
}

// Rollback releases an in-flight reservation when PTY delivery fails prior to broker write.
// Idempotent: repeated Rollback calls (or Rollback after Commit) are no-ops.
func (s *peerCollabStore) Rollback(resv *peerReservation) {
	if s == nil || resv == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if resv.finalized {
		return
	}
	resv.finalized = true
	if resv.msgID != "" {
		delete(s.inFlightMsgIDs, resv.msgID)
	}
	if resv.reqID != "" && resv.kind != "note" {
		delete(s.inFlightReqIDs, resv.reqID)
	}
}

func (s *peerCollabStore) Get(reqID string) (*PeerReqRecord, bool) {
	if s == nil {
		return nil, false
	}
	id := strings.ToUpper(strings.TrimSpace(reqID))
	if id == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now().UnixMilli())
	rec := s.reqs[id]
	if rec == nil {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

func (s *peerCollabStore) List(activeOnly bool) []PeerReqRecord {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now().UnixMilli())
	out := make([]PeerReqRecord, 0, len(s.reqs))
	for _, rec := range s.reqs {
		if rec == nil {
			continue
		}
		if activeOnly && (rec.State == peerStateStateDone || rec.State == peerStateStateClosed) {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAtMs != out[j].UpdatedAtMs {
			return out[i].UpdatedAtMs > out[j].UpdatedAtMs
		}
		return out[i].ReqID < out[j].ReqID
	})
	return out
}

func (s *peerCollabStore) CloseReq(reqID string) (*PeerReqRecord, error) {
	if s == nil {
		return nil, errors.New("peer state store unavailable")
	}
	id := strings.ToUpper(strings.TrimSpace(reqID))
	if id == "" || len(id) > peerMaxIDFieldLen || !peerValidReqIDRe.MatchString(id) || isPlaceholderReqID(id) {
		return nil, errors.New("invalid req_id")
	}
	nowMs := s.now().UnixMilli()
	s.mu.Lock()
	s.pruneLocked(nowMs)
	rec := s.reqs[id]
	if rec == nil {
		rec = &PeerReqRecord{
			ReqID:       id,
			CreatedAtMs: nowMs,
		}
		s.reqs[id] = rec
	}
	rec.State = peerStateStateClosed
	rec.LastKind = "close"
	rec.Seq++
	rec.UpdatedAtMs = nowMs
	cp := *rec
	s.mu.Unlock()

	s.persistSnapshot()
	return &cp, nil
}
