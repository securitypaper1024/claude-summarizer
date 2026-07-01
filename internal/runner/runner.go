package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/admin/claude-summarizer/internal/config"
	"github.com/admin/claude-summarizer/internal/feishu"
	"github.com/admin/claude-summarizer/internal/session"
	"github.com/admin/claude-summarizer/internal/store"
	"github.com/admin/claude-summarizer/internal/summarize"
)

// Runner orchestrates one daily sweep: scan recent sessions → bucket the day's
// dialogue by date → summarize each day by theme → (over)write ONE Feishu doc
// per day. This replaces the v1 "one doc per session" model.
type Runner struct {
	cfg        *config.Config
	store      *store.Store
	summarizer *summarize.Summarizer
	feishu     *feishu.Client
	logger     *slog.Logger
	mu         sync.Mutex // guard overlapping runs
}

func New(cfg *config.Config, st *store.Store, sum *summarize.Summarizer, fc *feishu.Client, logger *slog.Logger) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{cfg: cfg, store: st, summarizer: sum, feishu: fc, logger: logger}
}

// Stats is a summary of one RunOnce execution.
type Stats struct {
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	FilesScanned  int       `json:"files_scanned"`  // recent session files parsed this run
	Insufficient  int       `json:"insufficient"`   // day buckets below min_new_events
	FeedbackLoop  int       `json:"feedback_loop"`  // summarizer's own sessions skipped
	SummarizedNew int       `json:"summarized_new"` // daily docs newly created
	Updated       int       `json:"updated"`        // daily docs overwritten
	Unchanged     int       `json:"unchanged"`      // day docs skipped (content hash unchanged)
	Failed        int       `json:"failed"`
	Errors        []string  `json:"errors,omitempty"`
}

// RunOnce does one daily sweep.
//   - onlySession: when non-empty, restricts the scan to that one session (debug).
//   - onlyDate: when non-empty (YYYY-MM-DD), regenerates ONLY that date, scanning
//     every file regardless of mtime (debug/backfill). Otherwise it targets
//     {yesterday, today}.
func (r *Runner) RunOnce(ctx context.Context, onlySession, onlyDate string) (*Stats, error) {
	if !r.mu.TryLock() {
		return nil, errors.New("a previous run is still in progress; skipping")
	}
	defer r.mu.Unlock()

	stats := &Stats{StartedAt: time.Now()}
	defer func() { stats.FinishedAt = time.Now() }()

	r.logger.Info("run_once start", "only_session", onlySession, "only_date", onlyDate)

	prompt, err := r.cfg.DailyPromptText()
	if err != nil {
		return stats, fmt.Errorf("load daily prompt: %w", err)
	}

	loc := r.cfg.Location()
	now := time.Now().In(loc)

	// targetSet: which dates to (re)generate this run. mtimeCutoff: files older
	// than this are skipped (they can't carry target-date events).
	// Default = {yesterday, today} so the 00:00 tick picks up late last-night
	// content via "yesterday"; dates before daily_first_date are excluded so we
	// don't duplicate content already covered by old per-session docs.
	// onlyDate overrides to a single date and scans every file (backfill/debug).
	var targetSet map[string]bool
	var mtimeCutoff time.Time
	if onlyDate != "" {
		targetSet = map[string]bool{onlyDate: true}
	} else {
		if r.store.GetDailyFirstDate() == "" {
			r.store.SetDailyFirstDate(now.Format("2006-01-02"))
		}
		firstDate := r.store.GetDailyFirstDate()
		targetSet = map[string]bool{}
		for _, d := range []string{now.Add(-24 * time.Hour).Format("2006-01-02"), now.Format("2006-01-02")} {
			if d >= firstDate { // ISO YYYY-MM-DD compares chronologically
				targetSet[d] = true
			}
		}
		mtimeCutoff = startOfDay(now).Add(-24 * time.Hour) // start of yesterday
	}

	files, err := session.Scan(r.cfg.SessionRoot)
	if err != nil {
		return stats, fmt.Errorf("scan sessions: %w", err)
	}

	// mtimeCutoff (zero when onlyDate targets a historical date) keeps the
	// default per-run scan to recent files that can carry yesterday/today events.
	sig := r.cfg.Summary.FeedbackLoopSignature

	buckets := make(map[string][]session.GroupedEvent)
	for _, f := range files {
		if ctx.Err() != nil {
			break
		}
		if onlySession != "" && f.SessionID != onlySession {
			continue
		}
		if !mtimeCutoff.IsZero() && f.Mtime.Before(mtimeCutoff) {
			continue // out of scope, not an error
		}
		prev, _ := r.store.Get(f.SessionID)
		if prev.FeedbackLoop {
			stats.FeedbackLoop++
			continue
		}
		stats.FilesScanned++
		events, perr := session.ParseFile(f.Path)
		if perr != nil {
			stats.Failed++
			msg := fmt.Sprintf("parse %s: %v", f.SessionID, perr)
			stats.Errors = append(stats.Errors, msg)
			r.logger.Error("parse failed", "session", f.SessionID, "err", perr)
			r.store.SetLastError(f.SessionID, msg)
			continue
		}

		// Feedback-loop detection: the summarizer's own `claude -p` calls look
		// like a session whose first user message IS the prompt itself.
		if sig != "" {
			if first := session.FirstUserText(events); strings.HasPrefix(strings.TrimSpace(first), sig) {
				stats.FeedbackLoop++
				r.logger.Info("skip feedback-loop session", "session", f.SessionID)
				r.store.Upsert(f.SessionID, func(s store.SessionState) store.SessionState {
					s.ProjectDir = f.ProjectDir
					s.LastMtime = f.Mtime
					s.FeedbackLoop = true
					s.LastError = "feedback_loop_skipped"
					return s
				})
				continue
			}
		}

		// Bucket this session's dialogue into the target dates.
		for _, ev := range events {
			if !ev.HasDialogue() {
				continue
			}
			d := session.LocalDateKey(ev, loc)
			if targetSet[d] {
				buckets[d] = append(buckets[d], session.GroupedEvent{
					ProjectDir: f.ProjectDir,
					SessionID:  f.SessionID,
					Event:      ev,
				})
			}
		}

		// Refresh per-session metadata. Vestigial for the daily model, but kept
		// coherent (and LastEventIdx advances so re-runs stay cheap).
		r.store.Upsert(f.SessionID, func(s store.SessionState) store.SessionState {
			s.ProjectDir = f.ProjectDir
			s.LastMtime = f.Mtime
			s.LastEventIdx = maxIdx(events, prev.LastEventIdx)
			return s
		})
	}

	// Regenerate each target day that has dialogue (oldest first).
	dates := make([]string, 0, len(buckets))
	for d := range buckets {
		dates = append(dates, d)
	}
	sort.Strings(dates)

	for _, d := range dates {
		if ctx.Err() != nil {
			break
		}
		items := buckets[d]
		transcript := session.DailyTranscript(d, items, loc)
		if transcript == "" {
			continue
		}
		if len(transcript) > r.cfg.Summary.MaxCharsPerSession {
			transcript = transcript[:r.cfg.Summary.MaxCharsPerSession]
		}
		if len(items) < r.cfg.Summary.MinNewEvents {
			stats.Insufficient++
			r.logger.Debug("insufficient dialogue for day; skip",
				"date", d, "dialogue", len(items), "min", r.cfg.Summary.MinNewEvents)
			continue
		}

		hash := hashTranscript(transcript)
		prevDoc, docExisted := r.store.GetDailyDoc(d)
		if docExisted && prevDoc.Hash == hash && prevDoc.DocToken != "" {
			stats.Unchanged++
			r.logger.Info("day doc unchanged; skip", "date", d)
			continue
		}

		summary, serr := r.summarizer.Summarize(ctx, prompt, transcript)
		if serr != nil {
			stats.Failed++
			msg := fmt.Sprintf("summarize day %s: %v", d, serr)
			stats.Errors = append(stats.Errors, msg)
			r.logger.Error("summarize day failed", "date", d, "err", serr)
			continue
		}

		writeAt := time.Now().In(loc)
		bodyMD := metaLine(d, writeAt, distinctSessions(items)) + "\n\n" + strings.TrimSpace(summary) + "\n"

		if !docExisted || prevDoc.DocToken == "" {
			doc, cerr := r.feishu.Create(ctx, dailyTitle(d), bodyMD)
			if cerr != nil {
				stats.Failed++
				msg := fmt.Sprintf("feishu create day %s: %v", d, cerr)
				stats.Errors = append(stats.Errors, msg)
				r.logger.Error("feishu create day failed", "date", d, "err", cerr)
				continue
			}
			stats.SummarizedNew++
			r.logger.Info("created daily doc", "date", d, "url", doc.URL, "sessions", distinctSessions(items))
			r.store.UpsertDailyDoc(d, func(s store.DailyDocState) store.DailyDocState {
				s.DocToken = doc.Token
				s.DocURL = doc.URL
				s.Hash = hash
				s.LastRegeneratedAt = writeAt
				s.SummarizedCount = 1
				return s
			})
		} else {
			if oerr := r.feishu.Overwrite(ctx, prevDoc.DocToken, dailyTitle(d), bodyMD); oerr != nil {
				stats.Failed++
				msg := fmt.Sprintf("feishu overwrite day %s: %v", d, oerr)
				stats.Errors = append(stats.Errors, msg)
				r.logger.Error("feishu overwrite day failed", "date", d, "doc", prevDoc.DocToken, "err", oerr)
				continue
			}
			stats.Updated++
			r.logger.Info("overwrote daily doc", "date", d, "doc", prevDoc.DocToken, "sessions", distinctSessions(items))
			r.store.UpsertDailyDoc(d, func(s store.DailyDocState) store.DailyDocState {
				s.Hash = hash
				s.LastRegeneratedAt = writeAt
				s.SummarizedCount++
				return s
			})
		}
	}

	r.store.MarkRun(time.Now())
	if serr := r.store.Save(); serr != nil {
		r.logger.Error("state save failed", "err", serr)
	}

	stats.FinishedAt = time.Now()
	r.logger.Info("run_once done",
		"scanned", stats.FilesScanned,
		"insufficient", stats.Insufficient,
		"feedback_loop", stats.FeedbackLoop,
		"new", stats.SummarizedNew,
		"updated", stats.Updated,
		"unchanged", stats.Unchanged,
		"failed", stats.Failed,
		"duration", stats.FinishedAt.Sub(stats.StartedAt).String())
	return stats, nil
}

// startOfDay returns midnight in t's location.
func startOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// maxIdx returns the highest event Idx in events, or floor if events is empty.
func maxIdx(events []session.Event, floor int) int {
	m := floor
	for _, ev := range events {
		if ev.Idx > m {
			m = ev.Idx
		}
	}
	return m
}

func distinctSessions(items []session.GroupedEvent) int {
	seen := map[string]struct{}{}
	for _, it := range items {
		seen[it.SessionID] = struct{}{}
	}
	return len(seen)
}

func hashTranscript(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func metaLine(date string, writeAt time.Time, sessions int) string {
	return fmt.Sprintf("> 📅 %s · 涉及 %d 个会话 · 更新于 %s · 覆盖生成",
		date, sessions, writeAt.Format("2006-01-02 15:04"))
}

func dailyTitle(date string) string {
	return "Claude 每日总结 · " + date
}
