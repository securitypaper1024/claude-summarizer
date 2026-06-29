package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// EventType is the type field of a JSONL record.
type EventType string

const (
	EventUser      EventType = "user"
	EventAssistant EventType = "assistant"
	EventSystem    EventType = "system"
)

// Event is the normalized representation of a single JSONL record.
type Event struct {
	Idx       int       `json:"idx"`
	Type      EventType `json:"type"`
	Role      string    `json:"role,omitempty"` // user | assistant
	Text      string    `json:"text,omitempty"` // normalized text content
	Timestamp time.Time `json:"timestamp,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
	GitBranch string    `json:"git_branch,omitempty"`
}

// HasDialogue reports whether the event carries user/assistant dialogue
// worth summarizing.
func (e Event) HasDialogue() bool {
	return (e.Type == EventUser || e.Type == EventAssistant) && strings.TrimSpace(e.Text) != ""
}

// rawEvent is the on-disk shape; Content is intentionally RawMessage because
// Claude Code writes it as either a string or an array of blocks.
type rawEvent struct {
	Type      string          `json:"type"`
	Message   json.RawMessage `json:"message,omitempty"`
	Timestamp string          `json:"timestamp,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Cwd       string          `json:"cwd,omitempty"`
	GitBranch string          `json:"gitBranch,omitempty"`
	UUID      string          `json:"uuid,omitempty"`
}

type rawMessage struct {
	Role    string          `json:"role,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
}

type block struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// tool_result content can be string OR []block
	Content json.RawMessage `json:"content,omitempty"`
}

// ParseFile reads a JSONL session file and returns parsed events (all types).
// Lines that fail to unmarshal are skipped silently (Claude Code occasionally
// writes partial lines during crashes). The returned events preserve original
// line order, and Idx is the 1-based line number.
func ParseFile(path string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseReader(f)
}

// ParseReader parses JSONL from r.
func ParseReader(r io.Reader) ([]Event, error) {
	var out []Event
	br := bufio.NewReaderSize(r, 1<<20)
	lineNo := 0
	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return out, err
		}
		lineNo++
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if err == io.EOF {
				break
			}
			continue
		}
		var raw rawEvent
		if jerr := json.Unmarshal([]byte(trimmed), &raw); jerr != nil {
			// skip malformed line
			if err == io.EOF {
				break
			}
			continue
		}
		ev := Event{
			Idx:       lineNo,
			Type:      EventType(raw.Type),
			SessionID: raw.SessionID,
			Cwd:       raw.Cwd,
			GitBranch: raw.GitBranch,
		}
		if raw.Timestamp != "" {
			if t, terr := time.Parse(time.RFC3339Nano, raw.Timestamp); terr == nil {
				ev.Timestamp = t
			}
		}
		if len(raw.Message) > 0 {
			var msg rawMessage
			if merr := json.Unmarshal(raw.Message, &msg); merr == nil {
				ev.Role = msg.Role
				ev.Text = normalizeContent(msg.Content)
			}
		}
		out = append(out, ev)
		if err == io.EOF {
			break
		}
	}
	return out, nil
}

// normalizeContent flattens the polymorphic content field into a single string.
func normalizeContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// try string first
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	// try array of blocks
	var blocks []block
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var b strings.Builder
		for _, blk := range blocks {
			b.WriteString(renderBlock(blk))
			b.WriteString("\n")
		}
		return strings.TrimSpace(b.String())
	}
	return ""
}

func renderBlock(b block) string {
	switch b.Type {
	case "text":
		return b.Text
	case "thinking":
		// skip thinking content to keep summary focused on actions
		return ""
	case "tool_use":
		input := truncateJSON(b.Input, 400)
		if b.Name != "" {
			return fmt.Sprintf("[tool_use %s] %s", b.Name, input)
		}
		return fmt.Sprintf("[tool_use] %s", input)
	case "tool_result":
		content := normalizeContent(b.Content)
		if strings.TrimSpace(content) == "" {
			return ""
		}
		content = truncateText(content, 800)
		return fmt.Sprintf("[tool_result] %s", content)
	default:
		if b.Text != "" {
			return b.Text
		}
		return ""
	}
}

func truncateJSON(raw json.RawMessage, max int) string {
	if len(raw) == 0 {
		return ""
	}
	s := strings.TrimSpace(string(raw))
	return truncateText(s, max)
}

func truncateText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "...(truncated)"
}

// DialogueText renders a slice of events as a single readable transcript,
// skipping non-dialogue events. Each event is prefixed with its role.
func DialogueText(events []Event) string {
	var b strings.Builder
	for _, ev := range events {
		if !ev.HasDialogue() {
			continue
		}
		role := ev.Role
		if role == "" {
			role = string(ev.Type)
		}
		fmt.Fprintf(&b, "### %s\n%s\n\n", role, ev.Text)
	}
	return strings.TrimSpace(b.String())
}

// FirstUserText returns the text of the first user event, useful for picking
// a document title.
func FirstUserText(events []Event) string {
	for _, ev := range events {
		if ev.Type == EventUser && strings.TrimSpace(ev.Text) != "" {
			return ev.Text
		}
	}
	return ""
}

// FirstChineseUserText returns the first user event whose text contains at
// least one CJK character. Useful for picking a Chinese doc title even when
// the very first message is an English command like "say hi". Returns the
// text and a found flag.
func FirstChineseUserText(events []Event) (string, bool) {
	for _, ev := range events {
		if ev.Type != EventUser {
			continue
		}
		text := strings.TrimSpace(ev.Text)
		if text == "" {
			continue
		}
		if ContainsChinese(text) {
			return text, true
		}
	}
	return "", false
}

// ContainsChinese reports whether s contains any Han / CJK character.
func ContainsChinese(s string) bool {
	for _, r := range s {
		if isHan(r) {
			return true
		}
	}
	return false
}

// isHan covers common Chinese-character Unicode blocks.
func isHan(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || // CJK Unified Ideographs
		(r >= 0x3400 && r <= 0x4DBF) || // CJK Unified Ideographs Extension A
		(r >= 0x20000 && r <= 0x2A6DF) || // Extension B
		(r >= 0xF900 && r <= 0xFAFF) // CJK Compatibility Ideographs
}

// FilterDialogue returns only events with HasDialogue() == true.
func FilterDialogue(events []Event) []Event {
	out := events[:0]
	for _, ev := range events {
		if ev.HasDialogue() {
			out = append(out, ev)
		}
	}
	return out
}

// LocalDateKey returns "YYYY-MM-DD" for ev.Timestamp expressed in loc, or "" if
// the event has no timestamp. Used to bucket events into per-day documents.
func LocalDateKey(ev Event, loc *time.Location) string {
	if ev.Timestamp.IsZero() {
		return ""
	}
	return ev.Timestamp.In(loc).Format("2006-01-02")
}

// GroupedEvent pairs a parsed event with the session/project it came from, for
// building a cross-session daily transcript.
type GroupedEvent struct {
	ProjectDir string
	SessionID  string
	Event      Event
}

// DailyTranscript renders a date's worth of cross-session dialogue as a single
// readable transcript, grouped by session under a project/session header. The
// model uses this to merge content by theme regardless of which session it came
// from. Sessions are ordered by their earliest event time (encounter order as a
// tiebreaker); events within a session stay in Idx order.
func DailyTranscript(date string, items []GroupedEvent, loc *time.Location) string {
	if len(items) == 0 {
		return ""
	}

	type sessGroup struct {
		project string
		sid     string
		first   time.Time
		events  []Event
	}
	groups := map[string]*sessGroup{}
	var order []string
	for _, it := range items {
		if !it.Event.HasDialogue() {
			continue
		}
		g, ok := groups[it.SessionID]
		if !ok {
			g = &sessGroup{project: it.ProjectDir, sid: it.SessionID}
			groups[it.SessionID] = g
			order = append(order, it.SessionID)
		}
		g.events = append(g.events, it.Event)
		ts := it.Event.Timestamp
		if !ts.IsZero() && (g.first.IsZero() || ts.Before(g.first)) {
			g.first = ts
		}
	}
	if len(order) == 0 {
		return ""
	}

	sort.SliceStable(order, func(i, j int) bool {
		a, b := groups[order[i]], groups[order[j]]
		if !a.first.IsZero() && !b.first.IsZero() {
			return a.first.Before(b.first)
		}
		return false // keep encounter order when times missing
	})

	var b strings.Builder
	fmt.Fprintf(&b, "## 📅 %s · 共 %d 个会话\n", date, len(order))
	for _, sid := range order {
		g := groups[sid]
		b.WriteString("\n")
		header := fmt.Sprintf("### 🗂 %s / %s", g.project, shortSession(g.sid))
		if !g.first.IsZero() && loc != nil {
			header += "（自 " + g.first.In(loc).Format("15:04") + "）"
		}
		b.WriteString(header)
		b.WriteString("\n")
		for _, ev := range g.events {
			role := ev.Role
			if role == "" {
				role = string(ev.Type)
			}
			fmt.Fprintf(&b, "**%s**: %s\n\n", role, ev.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

// shortSession returns the first 8 chars of a session id for compact headers.
func shortSession(sid string) string {
	if len(sid) <= 8 {
		return sid
	}
	return sid[:8]
}
