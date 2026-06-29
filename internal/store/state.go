package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// SessionState tracks per-session progress and Feishu doc linkage.
//
// In v2 (daily docs), DocToken/DocURL/TitleHint/SummarizedCount are vestigial
// for sessions created under v1 — those docs are left in place and no longer
// appended to. LastEventIdx/LastMtime are still advanced so incremental
// detection and feedback-loop skipping keep working.
type SessionState struct {
	SessionID        string    `json:"session_id"`
	ProjectDir       string    `json:"project_dir,omitempty"`
	Cwd              string    `json:"cwd,omitempty"`
	TitleHint        string    `json:"title_hint,omitempty"`
	FirstSeen        time.Time `json:"first_seen,omitempty"`
	LastMtime        time.Time `json:"last_mtime,omitempty"`
	LastEventIdx     int       `json:"last_event_idx"`
	DocToken         string    `json:"doc_token,omitempty"`
	DocURL           string    `json:"doc_url,omitempty"`
	LastSummarizedAt time.Time `json:"last_summarized_at,omitempty"`
	SummarizedCount  int       `json:"summarized_count"`
	LastError        string    `json:"last_error,omitempty"`
	// FeedbackLoop marks a session as the summarizer's own `claude -p` call
	// (its first user message matches the prompt signature). Such sessions are
	// excluded from daily buckets.
	FeedbackLoop bool `json:"feedback_loop,omitempty"`
}

// DailyDocState tracks one per-day Feishu document (v2 daily mode).
type DailyDocState struct {
	Date              string    `json:"date"`              // YYYY-MM-DD (local)
	DocToken          string    `json:"doc_token,omitempty"`
	DocURL            string    `json:"doc_url,omitempty"`
	Hash              string    `json:"hash,omitempty"` // sha256 of the summarized transcript; skip overwrite when unchanged
	LastRegeneratedAt time.Time `json:"last_regenerated_at,omitempty"`
	SummarizedCount   int       `json:"summarized_count"`
}

// State is the persisted on-disk state.
type State struct {
	Version        int                       `json:"version"`
	LastRunAt      time.Time                 `json:"last_run_at,omitempty"`
	Sessions       map[string]SessionState   `json:"sessions"`
	DailyDocs      map[string]DailyDocState  `json:"daily_docs,omitempty"`       // v2: date -> doc
	DailyFirstDate string                    `json:"daily_first_date,omitempty"` // v2: first day daily mode ran (YYYY-MM-DD)
}

// Store is a JSON-backed key-value store for session state.
// It is safe for concurrent use.
type Store struct {
	path  string
	mu    sync.Mutex
	state State
	dirty bool
}

const currentVersion = 2

// Load reads the state file. Missing file returns an empty store (no error).
func Load(path string) (*Store, error) {
	s := &Store{path: path, state: State{
		Version:   currentVersion,
		Sessions:  map[string]SessionState{},
		DailyDocs: map[string]DailyDocState{},
	}}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("read state %s: %w", path, err)
	}
	if len(data) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return nil, fmt.Errorf("parse state %s: %w", path, err)
	}
	s.migrate()
	return s, nil
}

// migrate normalizes an on-disk state to currentVersion. v1 -> v2 keeps the
// existing per-session map (and its old doc tokens, now vestigial) and seeds
// the v2 daily-doc structures.
func (s *Store) migrate() {
	if s.state.Sessions == nil {
		s.state.Sessions = map[string]SessionState{}
	}
	if s.state.DailyDocs == nil {
		s.state.DailyDocs = map[string]DailyDocState{}
	}
	if s.state.Version == 0 {
		s.state.Version = currentVersion
	}
	if s.state.Version < currentVersion {
		// v1 -> v2: nothing to copy, just init v2 fields (already done above).
		s.state.Version = currentVersion
	}
}

// Get returns session state and a found flag.
func (s *Store) Get(sessionID string) (SessionState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.state.Sessions[sessionID]
	return v, ok
}

// Upsert merges partial state for a session. New sessions are created with
// FirstSeen set if missing.
func (s *Store) Upsert(sessionID string, mutate func(SessionState) SessionState) SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.state.Sessions[sessionID]
	if cur.SessionID == "" {
		cur.SessionID = sessionID
	}
	if cur.FirstSeen.IsZero() {
		cur.FirstSeen = time.Now()
	}
	cur = mutate(cur)
	s.state.Sessions[sessionID] = cur
	s.dirty = true
	return cur
}

// SetLastError records an error message on a session entry.
func (s *Store) SetLastError(sessionID string, errMsg string) {
	s.Upsert(sessionID, func(ss SessionState) SessionState {
		ss.LastError = errMsg
		return ss
	})
}

// MarkRun stamps the LastRunAt timestamp.
func (s *Store) MarkRun(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.LastRunAt = t
	s.dirty = true
}

// Snapshot returns a deep-ish copy of the current state.
func (s *Store) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := State{
		Version:        s.state.Version,
		LastRunAt:      s.state.LastRunAt,
		Sessions:       make(map[string]SessionState, len(s.state.Sessions)),
		DailyDocs:      make(map[string]DailyDocState, len(s.state.DailyDocs)),
		DailyFirstDate: s.state.DailyFirstDate,
	}
	for k, v := range s.state.Sessions {
		out.Sessions[k] = v
	}
	for k, v := range s.state.DailyDocs {
		out.DailyDocs[k] = v
	}
	return out
}

// GetDailyDoc returns a daily-doc entry and a found flag.
func (s *Store) GetDailyDoc(date string) (DailyDocState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.state.DailyDocs[date]
	return v, ok
}

// UpsertDailyDoc merges a daily-doc entry. New entries set Date if missing.
func (s *Store) UpsertDailyDoc(date string, mutate func(DailyDocState) DailyDocState) DailyDocState {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.state.DailyDocs[date]
	if cur.Date == "" {
		cur.Date = date
	}
	cur = mutate(cur)
	s.state.DailyDocs[date] = cur
	s.dirty = true
	return cur
}

// SetDailyFirstDate records the first date daily mode ran, only if unset.
func (s *Store) SetDailyFirstDate(date string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.DailyFirstDate == "" {
		s.state.DailyFirstDate = date
		s.dirty = true
	}
}

// GetDailyFirstDate returns the recorded first daily-mode date.
func (s *Store) GetDailyFirstDate() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.DailyFirstDate
}

// Save writes state to disk iff there are pending changes.
func (s *Store) Save() error {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	s.state.Version = currentVersion
	data, err := json.MarshalIndent(s.state, "", "  ")
	s.mu.Unlock()
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write state %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("rename %s: %w", s.path, err)
	}
	s.mu.Lock()
	s.dirty = false
	s.mu.Unlock()
	return nil
}

// SaveIfDirty writes only if dirty. Convenience method.
func (s *Store) SaveIfDirty() error {
	s.mu.Lock()
	d := s.dirty
	s.mu.Unlock()
	if !d {
		return nil
	}
	return s.Save()
}

// All returns all session IDs sorted (for diagnostics).
func (s *Store) All() []SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SessionState, 0, len(s.state.Sessions))
	for _, v := range s.state.Sessions {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].SessionID < out[j].SessionID
	})
	return out
}
